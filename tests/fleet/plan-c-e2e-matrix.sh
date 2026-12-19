#!/usr/bin/env bash
# shellcheck shell=bash
# Real-machine matrix helpers for tests/fleet/plan-c-e2e.sh: guest ssh
# probes, plan rendering/registration and the per-leg drivers. Sourced by the
# main script; moved verbatim from plan-c-e2e.sh.
# -------------------------------------------------------------- 真机矩阵 ----

declare -A NODE_IDS=()
declare -A ADDRS=()

# ---------------------------------------------------- 目标机独立核实(ssh) ----
#
# 控制面回报的 tx_id / status 只证明"控制面认为成功了"。下面这组助手直连目标机,
# 用包管理器实况与 agent 自己的审计链核实 —— 控制面说谎或只是落后时才看得出来。

# guest_alias <夹具机器名>:从 DAEDALUS_FLEET_GUEST_ALIASES 取 ssh 主机别名。
guest_alias() {
    local name="$1" pair
    for pair in ${DAEDALUS_FLEET_GUEST_ALIASES:-}; do
        if [ "${pair%%=*}" = "$name" ]; then
            printf '%s' "${pair#*=}"
            return 0
        fi
    done
    printf ''
}

# guest_exec <夹具机器名> <远端命令>:别名缺失即返回非 0(调用方据此记 FAIL)。
guest_exec() {
    local name="$1" cmd="$2" alias
    alias="$(guest_alias "$name")"
    if [ -z "$alias" ]; then
        echo "guest_exec: $name 没有 ssh 别名(设 DAEDALUS_FLEET_GUEST_ALIASES)" >&2
        return 1
    fi
    ssh -o BatchMode=yes -o ConnectTimeout=10 "$alias" "$cmd"
}

# guest_audit_count <夹具机器名>:agent 本地哈希链的行数。
#
# 「这条 intent 到没到过这台机」在 agent 侧唯一可信的凭据就是这条链:链上没有
# 新行 = RPC 没到(fail-closed 的拒绝也会写一行,故"没有记录"本身就是证据)。
# 文件不存在(一次都没写过)按 0 行算。实现本体在 lib/agent-audit.sh,
# agent-e2e 的高危腿用的是同一份。
guest_audit_count() {
    local alias
    alias="$(guest_alias "$1")"
    if [ -z "$alias" ]; then
        echo "guest_audit_count: $1 没有 ssh 别名(设 DAEDALUS_FLEET_GUEST_ALIASES)" >&2
        return 1
    fi
    agent_audit_count "$alias" ssh -o BatchMode=yes -o ConnectTimeout=10
}

# reset_nginx_baseline <夹具机器名>:把 nginx 从目标机摘干净(幂等)。
#
# 要证明"这一次真的装上了",目标机上留着上一轮的 nginx 会把断言变成 no-op 的
# 空过。卸载完再复核一次现状:复核不通就返回非 0,绝不假装基线干净。
reset_nginx_baseline() {
    local name="$1" cmd
    case "$name" in
        ubuntu24*|debian12*) cmd='sudo DEBIAN_FRONTEND=noninteractive apt-get remove -y -qq nginx' ;;
        rhel9*|centos*|legacy-no-snapshot) cmd='sudo dnf -y remove nginx' ;;
        *) echo "reset_nginx_baseline: 未知发行版 $name" >&2; return 1 ;;
    esac
    guest_exec "$name" "$cmd" >/dev/null 2>&1 || true
    guest_exec "$name" 'dpkg-query -W -f="\${Status}" nginx 2>/dev/null | grep -q "install ok installed" && exit 1
rpm -q nginx >/dev/null 2>&1 && exit 1
exit 0'
}

# render_plan <src> <dst> [snapshotless_first]
# 夹具是模板:机器名由夹具自定,真 node_id 由 agent 在 Register 时自报
# (控制面 Registry.Get 只认 node_id,不认机器名)。映射不全时拒提交 ——
# 把未映射的原名交上去只会换来一条"未注册",掩盖真正的拼写错误。
render_plan() {
    local src="$1" dst="$2" first="${3:-}" map missing
    map="${NODE_ID_MAP:-}"
    [ -n "$map" ] || map='{}'
    missing="$(jq -r --argjson m "$map" \
        '.machines[].machine_id | select(. as $x | ($m|has($x))|not)' "$src")"
    if [ -n "$missing" ]; then
        echo "render_plan: 夹具机器 $(echo "$missing" | tr '\n' ' ')未在 --hosts 中登记" >&2
        return 1
    fi
    jq --argjson m "$map" --arg first "$first" '
        .machines |= map(.machine_id = ($m[.machine_id]))
        | if $first == "" then .
          else .machines |= (map(select(.machine_id == $first)) + map(select(.machine_id != $first)))
          end' "$src" > "$dst" || return 1
    # 替换后才校验:调用方传的是 node_id,夹具里写的是模板名,只有渲染后两者才对得上。
    if [ -n "$first" ] && ! jq -e --arg f "$first" \
        '[.machines[].machine_id] | index($f) != null' "$dst" >/dev/null; then
        echo "render_plan: 要排第一批的机器 $first 不在夹具里" >&2
        return 1
    fi
}

# build_node_id_map 把登记回读到的 node_id 拼成 jq 用的映射:机器名 → node_id。
build_node_id_map() {
    NODE_ID_MAP="$(for k in "${!NODE_IDS[@]}"; do
        jq -cn --arg k "$k" --arg v "${NODE_IDS[$k]}" '{($k):$v}'
    done | jq -s 'add // {}')"
    export NODE_ID_MAP
}

# register_hosts <name=addr>...:逐台 node add(控制面主动 Register)。
register_hosts() {
    step "登记被控机(daedalus-host node add)"
    for pair in "$@"; do
        local name="${pair%%=*}" addr="${pair#*=}"
        # agent_id 用机器名:真机上应换成本机 /var/lib/daedalus-agent/state/agent_id 的值。
        # support_level 需要操作者给发行版(proto 的 Register 响应不回带 OsInfo)。
        local distro version
        case "$name" in
            ubuntu24*) distro=ubuntu; version=24.04 ;;
            debian12*) distro=debian; version=12 ;;
            rhel9*)    distro=rhel;   version=9 ;;
            *)         distro="";     version="" ;;
        esac
        local out
        if out="$("$HOST_BIN" node add "$addr" --agent-id "$name" \
            --distro "$distro" --distro-version "$version" --hostname "$name")"; then
            NODE_IDS["$name"]="$(jq -r '.node.node_id' <<<"$out")"
            ADDRS["$name"]="$addr"
            ok "node add $name($addr) → node_id=${NODE_IDS[$name]}"
        else
            bad "node add $name($addr)"
        fi
    done
    build_node_id_map
}

# register_atomic <name> <addr>:把同一台机按 atomic 形态重新登记。
#
# 准入看的是注册表里的节点形态(intentHasRollbackPoint 读 n.Kind),不是 Plan 里
# 声明的 kind;要演示 atomic 分支就必须让注册行真的写着 atomic。同一 agent 进程
# 未重启 → node_id 不变,registry 行被覆盖,不会多出一台。
# support_level 故意不给 --distro:不知道发行版分级就不打 supported(与首轮登记同款)。
register_atomic() {
    local name="$1" addr="$2" out
    if out="$("$HOST_BIN" node add "$addr" --agent-id "$name" --kind atomic --hostname "$name")"; then
        NODE_IDS["$name"]="$(jq -r '.node.node_id' <<<"$out")"
        ADDRS["$name"]="$addr"
        ok "node add $name($addr) --kind atomic → node_id=${NODE_IDS[$name]}"
        build_node_id_map
    else
        bad "node add $name($addr) --kind atomic"
        return 1
    fi
}

# verify_node_list:node list 的台数与 support_level 诚实度。
verify_node_list() {
    step "node list 契约"
    local want="$1" json
    # 控制面报错时记 FAIL 并继续:整轮中断会让后面的断言一条都不跑,红跑看不出卡在哪。
    if ! json="$("$HOST_BIN" node list)"; then
        bad "node list 失败(控制面报错)"
        return 0
    fi
    assert_jq "节点数 = $want" ".nodes | length == $want" "$json"
    assert_jq "每行都带 support_level 且取值合法" \
        'all(.nodes[]; .support_level == "supported" or .support_level == "experimental")' "$json"
    echo "  node list: $json"
}

# submit_and_check <已渲染的 Plan 文件> <期望 status> <额外 jq 断言>
submit_and_check() {
    local planfile="$1" want="$2" extra="$3" json name
    name="$(basename "$planfile")"
    if ! json="$("$HOST_BIN" plan submit "$planfile")"; then
        bad "$name → plan submit 失败(控制面报错)"
        return 0
    fi
    assert_jq "$name → status=$want" ".status == \"$want\"" "$json"
    assert_jq "$name → $extra" "$extra" "$json"
    echo "  plan submit $name: $json"
    LAST_PLAN_JSON="$json"
}

# run_recovery_skip <被 skip 的 node_id> <advance 输出落盘路径>
# 人审恢复腿:高危腿没提交就没什么可 skip 的 —— 此时直接记 FAIL,
# 不能拿上一次的 PlanRun 接着演练(会把"低危腿的 plan_id"当成高危腿的)。
run_recovery_skip() {
    local legacy="$1" out="$2" plan_id
    if [ -z "${LAST_PLAN_JSON:-}" ]; then
        bad "高危腿未提交,跳过 --skip 演练(没有可推进的 Plan)"
        return 0
    fi
    plan_id="$(jq -r '.plan_id' <<<"$LAST_PLAN_JSON")"
    if "$HOST_BIN" plan advance "$plan_id" --skip "$legacy" | tee "$out" | jq -e . >/dev/null; then
        ok "plan advance --skip $legacy"
        assert_jq "被 skip 的节点已从待跑批次摘掉" \
            "[.batches[].node_ids[]] | index(\"$legacy\") == null" "$(cat "$out")"
        assert_jq "剩余批次只剩另一台(不是\"本来就没有\"的空过)" \
            "(.batches | length) == 1" "$(cat "$out")"
        assert_jq "被 skip 的结果标成人已接受" \
            "any(.results[]; .node_id == \"$legacy\" and (.message | startswith(\"skipped-by-human:\")))" \
            "$(cat "$out")"
    else
        bad "plan advance --skip $legacy"
    fi
}

# run_version_mismatch_leg <临时目录>:口径 C 的正面证据(daedalus-agent#32)。
#
# 声明 version=9.9.9 是必然不满足的诉求:agent 照常安装(Ubuntu 24.04 源里是
# 1.24.0,声明并不改变装什么),装完核对实际版本主干,不符就如实报
# PERSISTENT_FAILURE —— 不换源、不降级、不自动回滚。断言全部落在 agent 端
# (包管理器实况 + agent 审计链),不采信控制面的 status 文案。
run_version_mismatch_leg() {
    local tmp="$1" machine=ubuntu24-a json ver line
    step "口径 C 腿:声明版本与实际不符 → 如实 PERSISTENT(包仍被装上)"
    if [ -z "${NODE_IDS[$machine]:-}" ]; then
        bad "口径 C 腿缺少目标机 $machine(--hosts 少了它)"
        return 0
    fi
    # 先清基线:nginx 已装时这条腿会退化成 no-op,"装上了"就不再是证据。
    if ! reset_nginx_baseline "$machine"; then
        bad "口径 C 腿:清理 $machine 的 nginx 基线失败(断言会退化成空过,故记 FAIL)"
        return 0
    fi
    ok "基线:$machine 上 nginx 已确认未安装"

    if ! render_plan "$FIXTURES/plan-version-mismatch.json" "$tmp/version.json"; then
        bad "渲染口径 C 夹具失败"
        return 0
    fi
    if ! json="$("$HOST_BIN" plan submit "$tmp/version.json")"; then
        bad "plan-version-mismatch.json → plan submit 失败(控制面报错)"
        return 0
    fi
    LAST_PLAN_JSON="$json"
    echo "  plan submit plan-version-mismatch.json: $json"
    local pid
    pid="$(jq -r '.plan_id' <<<"$json")"
    assert_jq "口径 C 腿 → status=dirty(单台持久失败)" \
        '.status == "dirty"' "$json"
    assert_jq "口径 C 腿 → 结果 PERSISTENT_FAILURE(控制面词表 persistent_failure)" \
        '(.results | length) == 1 and .results[0].outcome == "persistent" and .results[0].result == "persistent_failure"' \
        "$json"
    assert_jq "口径 C 腿 → 文案含 declared=9.9.9 与 actual=" \
        '(.results[0].message | contains("declared=9.9.9")) and (.results[0].message | contains("actual="))' \
        "$json"

    # 独立核实①:包确实被装上了 —— 口径 C 是"装完再核对",失败不撤销安装。
    if ver="$(guest_exec "$machine" 'dpkg-query -W -f="\${Version}" nginx' 2>&1)" && [ -n "$ver" ]; then
        ok "目标机实况:$machine 的 nginx 版本 = $ver"
        case "$ver" in
            1.24.0*) ok "目标机实况:版本主干 1.24.0 = Ubuntu 24.04 源里的实际版本(≠ 声明的 9.9.9)" ;;
            *) bad "目标机实况:nginx 版本 $ver 与预期的 1.24.0* 不符" ;;
        esac
    else
        bad "目标机实况:nginx 没装上($ver)—— 那就不是「装完核对版本」的证据"
    fi
    # 独立核实②:agent 审计链上有这次失败,且原因就是版本比对。
    # 按本 Plan 的 id 过滤,旧轮次留下的同名文案不算数。
    if line="$(guest_exec "$machine" "sudo grep -h \"$pid\" /var/lib/daedalus-agent/audit/chain.jsonl | grep \"declared=9.9.9\" | tail -n 1")" &&
        [ -n "$line" ]; then
        ok "agent 审计链留痕(原文):$line"
    else
        bad "agent 审计链上没有本 Plan 的 declared=9.9.9 失败记录(控制面文案不足以证明是 agent 判的)"
    fi
}

# run_mixed_leg <临时目录>:混合 Plan —— agent 那台真落地,atomic 那台在下发前停手。
#
# 准入用的是**注册表里的节点形态**(intentHasRollbackPoint 读 n.Kind),所以先把
# vmc 按 atomic 重新登记一次;vmu 保持 agent。atomic 那台一次 RPC 都不该收到 ——
# 用 agent 侧审计链的行数证明,而不是只信控制面"没下发"的说法。
#
# 前提:agent 那台的 nginx 必须未装。高危 package 若是 no-op(包已到位),执行器
# 产不出回滚句柄,agent 会按"高危无句柄"拒绝 —— 那条腿就变成了另一件事。
run_mixed_leg() {
    local tmp="$1" agent_m=ubuntu24-a atomic_m=legacy-no-snapshot
    local agent atomic addr json before after agent_ver lines
    step "混合腿:agent 落地 + atomic 停手(整批 dirty,停在 atomic 那一批)"
    agent="${NODE_IDS[$agent_m]:-}"
    atomic="${NODE_IDS[$atomic_m]:-}"
    addr="${ADDRS[$atomic_m]:-}"
    if [ -z "$agent" ] || [ -z "$atomic" ] || [ -z "$addr" ]; then
        bad "混合腿缺少目标机(--hosts 需要 $agent_m 与 $atomic_m)"
        return 0
    fi
    register_atomic "$atomic_m" "$addr" || return 0
    if ! reset_nginx_baseline "$agent_m"; then
        bad "混合腿:清理 $agent_m 的 nginx 基线失败(高危 no-op 会被 agent 按无句柄拒绝)"
        return 0
    fi
    ok "基线:$agent_m 上 nginx 已确认未安装"

    before="$(guest_audit_count "$atomic_m")"
    if [ -z "$before" ]; then
        bad "混合腿:读不到 $atomic_m 的 agent 审计链行数(核实通道不通)"
        return 0
    fi
    ok "混合腿前置:$atomic_m 的 agent 审计链 = $before 行"

    if ! render_plan "$FIXTURES/plan-mixed-atomic-agent.json" "$tmp/mixed.json"; then
        bad "渲染混合夹具失败"
        return 0
    fi
    if ! json="$("$HOST_BIN" plan submit "$tmp/mixed.json")"; then
        bad "plan-mixed-atomic-agent.json → plan submit 失败(控制面报错)"
        return 0
    fi
    LAST_PLAN_JSON="$json"
    echo "  plan submit plan-mixed-atomic-agent.json: $json"
    local pid
    pid="$(jq -r '.plan_id' <<<"$json")"

    assert_jq "混合腿 → status=dirty" '.status == "dirty"' "$json"
    assert_jq "混合腿 → 两个子批、agent 那台在第一批" \
        "(.batches | length) == 2 and (.batches[0].node_ids == [\"$agent\"])" "$json"
    assert_jq "混合腿 → agent 那台真落地:成功 + 非空 tx_id(注册形态 agent)" \
        "any(.results[]; .node_id == \"$agent\" and .node_kind == \"agent\" and .outcome == \"success\" and .tx_id != \"\")" \
        "$json"
    assert_jq "混合腿 → atomic 那台停手:持久失败、无 tx_id、注册形态 atomic" \
        "any(.results[]; .node_id == \"$atomic\" and .node_kind == \"atomic\" and .outcome == \"persistent\" and .tx_id == \"\")" \
        "$json"
    assert_jq "混合腿 → 拒绝文案点名「无回滚点」" \
        "any(.results[]; .node_id == \"$atomic\" and (.message | contains(\"无回滚点\")))" \
        "$json"
    assert_jq "混合腿 → 只有这两条结果(没有第三个节点被动过)" \
        "(.results | length) == 2" "$json"

    # 独立核实①:atomic 那台 0 次 RPC —— agent 审计链行数不变,且链上找不到本 Plan。
    after="$(guest_audit_count "$atomic_m")"
    if [ "$before" = "$after" ]; then
        ok "atomic 那台 0 次 RPC:agent 审计链 $before → $after 行(未增长)"
    else
        bad "atomic 那台审计链从 $before 增到 $after 行:拒绝前不该有任何 RPC 到达"
    fi
    if lines="$(guest_exec "$atomic_m" "sudo grep -c \"$pid\" /var/lib/daedalus-agent/audit/chain.jsonl || true")" &&
        [ "${lines:-1}" = "0" ]; then
        ok "atomic 那台审计链里没有本 Plan($pid)的任何一行(0)"
    else
        bad "atomic 那台审计链里出现了本 Plan($pid)的记录(计数 ${lines:-?})"
    fi

    # 独立核实②:agent 那台真的装上了,且 agent 审计链有这次 apply。
    if agent_ver="$(guest_exec "$agent_m" 'dpkg-query -W -f="\${Version}" nginx' 2>&1)" && [ -n "$agent_ver" ]; then
        ok "agent 那台实况:nginx 已装 = $agent_ver"
    else
        bad "agent 那台实况:nginx 未装上($agent_ver)—— 控制面说成功不算数"
    fi
    if lines="$(guest_exec "$agent_m" "sudo grep -c \"$pid\" /var/lib/daedalus-agent/audit/chain.jsonl || true")" &&
        [ "${lines:-0}" -ge 1 ]; then
        ok "agent 那台审计链里有这次 apply 的记录($pid 共 $lines 行,身份即 intent_id)"
    else
        bad "agent 那台审计链里找不到本 Plan($pid)的记录(计数 ${lines:-?})"
    fi
}
