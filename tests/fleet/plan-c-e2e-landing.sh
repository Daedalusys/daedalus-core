#!/usr/bin/env bash
# shellcheck shell=bash
# Landing-check leg for tests/fleet/plan-c-e2e.sh: pick a target package whose
# files land under /boot and verify the agent refuses before install. Sourced
# by the main script; moved verbatim from plan-c-e2e.sh.
# ------------------------------------------------------- 落点体检腿(真机) ----
#
# 这一腿验的是:控制面按**包名**把一条 package intent 判成 low 之后,agent 在装
# 之前按**落点**再兜一层 —— 包会落到 /boot(内核/引导器/固件/init)就拒绝。
#
# 为什么必须真机:落点清单来自目标机自己的包管理器(rpm -ql / dpkg-query -L),
# 假宿主只能证明解析逻辑,证明不了"这台机上这个包的清单里真的有 /boot"。
#
# 为什么目标包要现查、不能写死:BIOS 与 UEFI 装的引导器包不同
# (grub-pc / grub-efi-amd64 / grub2-efi-x64),写死必然有一半环境拿不到
# "已装"的包 —— 那样会退化到下载路径,联网与"工具缺失即跳过体检"都会让这一腿
# 失去意义(甚至可能真的把引导器装上去)。

# pick_landing_target:在已登记的目标机里挑一台,返回 "机器名<TAB>包名"。
#
# 挑选条件:已装 + 落点清单含 /boot + 包名不在控制面高危前缀表里。
# 命中高危前缀表的包会被控制面判 high,走的是"有回滚点才放行"的通道,不做落点
# 体检 —— 这一腿要的是"控制面判 low、agent 拒绝"这个组合,必须排除。
# try_landing_pkg <机器名> <包名>:命中条件就打印 "机器名<TAB>包名" 并返回 0。
try_landing_pkg() {
    local machine="$1" pkg="$2"
    # 控制面高危前缀表里的包会被判 high,走"有回滚点才放行"的通道,不体检。
    case "$pkg" in
        kernel*|linux-image*|linux-headers*|linux-modules*|linux-firmware*|linux-generic*|linux-signed*|systemd*|dbus*|NetworkManager*|selinux*|polkit*|policykit*|openssh*) return 1 ;;
    esac
    # 已装 + 落点归属两步都要核:
    #   - dpkg -S 认的包未必仍在 installed 状态(removed-but-not-purged 留在文件库);
    #   - dpkg -S 是子串匹配,会把 /usr/lib/bootloader 这类也带进来,所以"这个包
    #     自己的清单里真有 /boot 或 /boot/..."必须单独确认。
    if ! guest_exec "$machine" "rpm -q '$pkg' >/dev/null 2>&1 || dpkg-query -W -f='\${Status}' '$pkg' 2>/dev/null | grep -q 'install ok installed'" >/dev/null 2>&1; then
        return 1
    fi
    if guest_exec "$machine" "if command -v rpm >/dev/null 2>&1; then rpm -ql '$pkg'; else dpkg-query -L '$pkg'; fi | grep -qE '^/boot(\$|/)'" >/dev/null 2>&1; then
        printf '%s\t%s\n' "$machine" "$pkg"
        return 0
    fi
    return 1
}

pick_landing_target() {
    local machine out pkg probe_cmd
    probe_cmd="$(cat <<'REMOTE'
if command -v rpm >/dev/null 2>&1; then
    rpm -qa --filesbypkg 2>/dev/null | grep -E '[[:space:]]/boot(/|$)' | sed -E 's/[[:space:]]+\/boot.*//' | sort -u
else
    dpkg -S /boot/ /boot 2>/dev/null | cut -d: -f1 | tr ',' '\n' | tr -d ' ' | sort -u
fi
REMOTE
)"
    # 目标机顺序可由 DAEDALUS_LANDING_MACHINE 覆盖(默认 rhel9-a → ubuntu24-a →
    # debian12-a)。apt 分支与 rpm 分支的落点来源不同(本地清单 vs 下载后列),
    # 要分别取证时用它指定一台机器。
    local machines="${DAEDALUS_LANDING_MACHINE:-rhel9-a ubuntu24-a debian12-a}"
    for machine in $machines; do
        [ -n "${NODE_IDS[$machine]:-}" ] || continue
        out="$(guest_exec "$machine" "$probe_cmd" 2>/dev/null)" || out=""
        # 先按固定顺序试引导器主包:它们的 /boot 落点是**真文件**(grubx64.efi /
        # shimx64.efi),证据比"只落一个目录"的配置包直观。
        for pkg in shim-x64 shim grub2-efi-x64 grub-efi-amd64 grub2-pc grub-pc \
                   grub2-common grub-common efi-filesystem; do
            printf '%s\n' "$out" | grep -qx "$pkg" || continue
            try_landing_pkg "$machine" "$pkg" && return 0
        done
        # 兜底:该机上任意"已装 + 落点含 /boot + 不在高危表"的包。
        while IFS= read -r pkg; do
            [ -n "$pkg" ] || continue
            try_landing_pkg "$machine" "$pkg" && return 0
        done <<<"$out"
    done
    return 1
}

# run_landing_check_leg <临时目录>:控制面判 low、agent 按落点拒。
#
# 判据分两半:
#   控制面侧 —— status=dirty、outcome=persistent、文案点名 critical path
#               且**不是**「无回滚点」(那是控制面准入拒的,不是落点体检);
#   目标机侧 —— 包版本与 /boot 下文件的 mtime 都没变(RPC 到了,执行器没动它),
#               agent 审计链**增长了**(与 atomic 那台的零增长相反)且留着原文。
run_landing_check_leg() {
    local tmp="$1" picked machine target node json pid
    local before_ver before_mtime after_ver after_mtime b_lines a_lines line probe
    step "落点体检腿:控制面按包名判 low,agent 按落点兜底拒(高危在装之前被挡住)"
    if ! picked="$(pick_landing_target)"; then
        bad "落点体检腿:没有目标机存在「已装 + 落点含 /boot + 不在高危包名表」的包"
        return 0
    fi
    machine="${picked%%	*}"
    target="${picked#*	}"
    node="${NODE_IDS[$machine]:-}"
    if [ -z "$node" ]; then
        bad "落点体检腿:目标机 $machine 未登记"
        return 0
    fi
    ok "落点体检腿:目标 = $target @ $machine(已装、落点含 /boot、不在控制面高危包名表)"

    # 前置快照:版本 + /boot 下第一个文件的 mtime。这一腿的硬要求是"包没被动过",
    # 快照拍在提交之前,改没改由提交后重拍对照。
    # 包管理器两套查询用 if/else,不用 "A || B":管道里 head 的退出码永远是 0,
    # A 命令根本不存在时也会静默吞掉,B 一条都不会跑 —— 第一版就栽在这里
    # (apt 机上 probe 恒为空,腿直接判"前置条件不成立")。
    local q_ver q_list
    q_ver="if command -v rpm >/dev/null 2>&1; then rpm -q --qf '%{VERSION}-%{RELEASE}' $target; else dpkg-query -W -f='\${Version}' $target; fi"
    q_list="if command -v rpm >/dev/null 2>&1; then rpm -ql $target; else dpkg-query -L $target; fi"
    before_ver="$(guest_exec "$machine" "$q_ver" 2>/dev/null || true)"
    probe="$(guest_exec "$machine" "$q_list | grep -E '^/boot($|/)' | head -n 1" 2>/dev/null || true)"
    if [ -z "$probe" ]; then
        bad "落点体检腿:取不到 $target 的 /boot 落点(前置条件不成立)"
        return 0
    fi
    # /boot 与 /boot/efi 在 RHEL 上是 700 root:root,非 root 连 stat 都读不到 ——
    # 读不到就会把"查不了"伪装成"没变",故必须 sudo,且读不到直接判 FAIL。
    before_mtime="$(guest_exec "$machine" "sudo stat -c %Y '$probe'" 2>/dev/null || true)"
    ok "前置快照:$target = ${before_ver:-?};$probe mtime = ${before_mtime:-?}"

    b_lines="$(guest_audit_count "$machine" 2>/dev/null || true)"
    if [ -z "$b_lines" ]; then
        bad "落点体检腿:读不到 $machine 的 agent 审计链行数(核实通道不通)"
        return 0
    fi
    ok "落点体检腿前置:$machine 的 agent 审计链 = $b_lines 行"

    if ! jq --arg t "$target" --arg m "$machine" \
        '.intents[0].target = $t
         | .intents[0].expected_diff = ("拒绝下发:" + $t + " 会落到 /boot(agent 侧兜底拒绝)\n")
         | .machines[0].machine_id = $m' \
        "$FIXTURES/plan-landing-critical.json" > "$tmp/landing-src.json"; then
        bad "渲染落点体检夹具失败(jq)"
        return 0
    fi
    if ! render_plan "$tmp/landing-src.json" "$tmp/landing.json"; then
        bad "渲染落点体检夹具失败(机器名 → node_id 映射)"
        return 0
    fi
    if ! json="$("$HOST_BIN" plan submit "$tmp/landing.json")"; then
        bad "plan-landing-critical.json → plan submit 失败(控制面报错)"
        return 0
    fi
    LAST_PLAN_JSON="$json"
    echo "  plan submit plan-landing-critical.json: $json"
    pid="$(jq -r '.plan_id' <<<"$json")"

    assert_jq "落点体检腿 → 控制面按包名判 low(max_risk=low;判 high 就走别的通道了)" \
        '.max_risk == "low"' "$json"
    assert_jq "落点体检腿 → status=dirty" '.status == "dirty"' "$json"
    assert_jq "落点体检腿 → 单台持久失败(outcome=persistent / result=persistent_failure)" \
        '(.results | length) == 1 and .results[0].outcome == "persistent" and .results[0].result == "persistent_failure"' \
        "$json"
    assert_jq "落点体检腿 → 文案点名 critical path(是 agent 按落点拒的)" \
        '(.results[0].message | contains("critical path"))' "$json"
    assert_jq "落点体检腿 → 文案不含控制面准入的中文措辞「无回滚点」" \
        '(.results[0].message | contains("无回滚点")) | not' "$json"
    # 判据是 critical path:agent 的失败外壳里**也会**带一句英文
    # "no rollback point for kind=package"(所有 apply 失败都有),那不是
    # 控制面准入拒的信号 —— 控制面准入拒的是中文「无回滚点」。

    # 独立核实①:目标机上包没被动过(版本与 /boot 下文件的 mtime 都未变)。
    after_ver="$(guest_exec "$machine" "$q_ver" 2>/dev/null || true)"
    after_mtime="$(guest_exec "$machine" "sudo stat -c %Y '$probe'" 2>/dev/null || true)"
    if [ -n "$before_ver" ] && [ "$before_ver" = "$after_ver" ]; then
        ok "目标机实况:$target 版本未变($after_ver)"
    else
        bad "目标机实况:$target 版本变了(${before_ver:-?} → ${after_ver:-?}):落点体检没挡住"
    fi
    if [ -n "$before_mtime" ] && [ "$before_mtime" = "$after_mtime" ]; then
        ok "目标机实况:$probe mtime 未变($after_mtime)"
    else
        bad "目标机实况:$probe mtime 变了(${before_mtime:-?} → ${after_mtime:-?})"
    fi

    # 独立核实②:审计链**增长**了(这条 intent 确实到过那台机),且留痕里点名落点。
    # 与 atomic 那台"零增长"正好相反 —— 那条是"没发出去",这条是"到了但被挡住"。
    a_lines="$(guest_audit_count "$machine" 2>/dev/null || true)"
    if [ -n "$a_lines" ] && [ "$a_lines" -gt "$b_lines" ]; then
        ok "agent 审计链 $b_lines → $a_lines 行:intent 确实到过那台机(与 atomic 那台的零增长相反)"
    else
        bad "agent 审计链没有增长($b_lines → ${a_lines:-?}):intent 没到过那台机"
    fi
    if line="$(guest_exec "$machine" "sudo grep -h \"$pid\" /var/lib/daedalus-agent/audit/chain.jsonl | grep -i 'critical path' | tail -n 1" 2>/dev/null)" && [ -n "$line" ]; then
        ok "agent 审计链留痕(原文):$line"
    else
        bad "agent 审计链上没有本 Plan($pid)的落点拒绝记录(控制面文案不足以证明是 agent 判的)"
    fi
}
