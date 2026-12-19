#!/usr/bin/env bash
# shellcheck shell=bash
# Landing-check leg for tests/fleet/plan-c-e2e.sh: pick a target package whose
# files land under /boot and verify the agent refuses before install. Sourced
# by the main script; moved verbatim from plan-c-e2e.sh.
# ------------------------------------------------- landing check leg (real) ----
#
# This leg verifies: after the control plane judges a package intent low by
# **package name**, the agent taps a second layer by **landing path** before
# install -- if the package would land on /boot (kernel/bootloader/firmware/init)
# it rejects.
#
# Why a real machine: the landing list comes from the target's own package manager
# (rpm -ql / dpkg-query -L); a fake host can only prove the parsing logic, not
# that "this package on this machine really has /boot in its list".
#
# Why the target package is probed live, not hard-coded: BIOS and UEFI install
# different bootloader packages (grub-pc / grub-efi-amd64 / grub2-efi-x64), and a
# hard-coded choice necessarily misses the "installed" package on half the
# environments -- that degrades to the download path, where network and "tool
# missing means skip the check" make this leg meaningless (it might even really
# install the bootloader).

# pick_landing_target: pick one of the registered targets, returning "machine<TAB>package".
#
# Selection conditions: installed + landing list contains /boot + package name not
# in the control plane's high-risk prefix table. A package hitting the high-risk
# prefix table is judged high by the control plane and goes down the "rollback
# point required" path without the landing check -- this leg wants "control plane
# judges low, agent rejects", so those must be excluded.
# try_landing_pkg <machine> <package>: on match print "machine<TAB>package" and return 0.
try_landing_pkg() {
    local machine="$1" pkg="$2"
    # Packages in the control-plane high-risk prefix table are judged high, take the "rollback point required" path and skip the landing check.
    case "$pkg" in
        kernel*|linux-image*|linux-headers*|linux-modules*|linux-firmware*|linux-generic*|linux-signed*|systemd*|dbus*|NetworkManager*|selinux*|polkit*|policykit*|openssh*) return 1 ;;
    esac
    # Both steps must be checked: installed + landing ownership:
    #   - a package known to dpkg -S may not be in installed state (removed-but-not-purged stays in the files db);
    #   - dpkg -S is a substring match that also pulls in /usr/lib/bootloader and such, so "this package's
    #     own list really has /boot or /boot/..." must be confirmed separately.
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
    # Target order can be overridden by DAEDALUS_LANDING_MACHINE (default rhel9-a ->
    # ubuntu24-a -> debian12-a). The apt and rpm branches have different landing
    # sources (local list vs post-download listing); use it to target one machine
    # when gathering separate evidence.
    local machines="${DAEDALUS_LANDING_MACHINE:-rhel9-a ubuntu24-a debian12-a}"
    for machine in $machines; do
        [ -n "${NODE_IDS[$machine]:-}" ] || continue
        out="$(guest_exec "$machine" "$probe_cmd" 2>/dev/null)" || out=""
        # First try bootloader main packages in a fixed order: their /boot landings
        # are **real files** (grubx64.efi / shimx64.efi), more direct evidence than
        # config packages that land only a directory.
        for pkg in shim-x64 shim grub2-efi-x64 grub-efi-amd64 grub2-pc grub-pc \
                   grub2-common grub-common efi-filesystem; do
            printf '%s\n' "$out" | grep -qx "$pkg" || continue
            try_landing_pkg "$machine" "$pkg" && return 0
        done
        # Fallback: any package on this machine that is "installed + landing includes /boot + not in high-risk table".
        while IFS= read -r pkg; do
            [ -n "$pkg" ] || continue
            try_landing_pkg "$machine" "$pkg" && return 0
        done <<<"$out"
    done
    return 1
}

# run_landing_check_leg <tmpdir>: control plane judges low, agent rejects by landing.
#
# The criterion has two halves:
#   control-plane side -- status=dirty, outcome=persistent, message names critical path
#               and is **not** the "no rollback point" message (that is control-plane admission rejection, not the landing check);
#   target side -- package version and mtime of files under /boot unchanged (RPC arrived, executor did not touch it),
#               agent audit chain **grew** (opposite of the atomic host's zero growth) and keeps the original text.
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

    # Pre-snapshot: version + mtime of the first file under /boot. The hard
    # requirement of this leg is "the package was not touched"; snapshot before
    # submit, compare after to see whether anything changed.
    # Use if/else for the two package-manager queries, not "A || B": head in a
    # pipeline always exits 0, so a missing A command is silently swallowed and B
    # never runs -- the first version fell into this (probe always empty on apt
    # machines and the leg judged "precondition failed").
    local q_ver q_list
    q_ver="if command -v rpm >/dev/null 2>&1; then rpm -q --qf '%{VERSION}-%{RELEASE}' $target; else dpkg-query -W -f='\${Version}' $target; fi"
    q_list="if command -v rpm >/dev/null 2>&1; then rpm -ql $target; else dpkg-query -L $target; fi"
    before_ver="$(guest_exec "$machine" "$q_ver" 2>/dev/null || true)"
    probe="$(guest_exec "$machine" "$q_list | grep -E '^/boot($|/)' | head -n 1" 2>/dev/null || true)"
    if [ -z "$probe" ]; then
        bad "落点体检腿:取不到 $target 的 /boot 落点(前置条件不成立)"
        return 0
    fi
    # /boot and /boot/efi are 700 root:root on RHEL; non-root cannot even stat
    # them -- unreadable would disguise "cannot check" as "unchanged", so sudo is
    # required and unreadable means immediate FAIL.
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
    # The criterion is critical path: the agent's failure envelope **also** carries
    # the English "no rollback point for kind=package" (every apply failure does),
    # and that is not the control-plane admission rejection signal -- the latter is
    # the Chinese wording.

    # Independent check 1: the package was not touched on the target (version and mtime of the file under /boot unchanged).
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

    # Independent check 2: the audit chain **grew** (this intent really reached the
    # machine) and the trace names the landing. Opposite of the atomic host's "zero
    # growth" -- that one was "not sent", this one is "arrived but blocked".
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
