#!/usr/bin/env bash
# shellcheck shell=bash
# Real-machine matrix helpers for tests/fleet/plan-c-e2e.sh: guest ssh
# probes, plan rendering/registration and the per-leg drivers. Sourced by the
# main script; moved verbatim from plan-c-e2e.sh.
# --------------------------------------------------------------- matrix ----

declare -A NODE_IDS=()
declare -A ADDRS=()

# --------------------------------------------------- target verification (ssh) ----
#
# The control plane's tx_id / status only prove "the control plane thinks it
# succeeded". The helpers below connect straight to the target and verify with
# live package manager state and the agent's own audit chain -- only then is a
# lying or lagging control plane visible.

# guest_alias <fixture machine name>: look up the ssh host alias from DAEDALUS_FLEET_GUEST_ALIASES.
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

# guest_exec <fixture machine name> <remote-command>: missing alias returns non-zero (caller records FAIL).
guest_exec() {
    local name="$1" cmd="$2" alias
    alias="$(guest_alias "$name")"
    if [ -z "$alias" ]; then
        echo "guest_exec: $name 没有 ssh 别名(设 DAEDALUS_FLEET_GUEST_ALIASES)" >&2
        return 1
    fi
    ssh -o BatchMode=yes -o ConnectTimeout=10 "$alias" "$cmd"
}

# guest_audit_count <fixture machine name>: line count of the agent's local hash chain.
#
# "Did this intent reach this machine" has only one trustworthy agent-side
# credential: this chain -- no new line = RPC did not arrive (a fail-closed
# rejection also writes a line, so "no record" is itself evidence). A missing
# file (never written) counts as 0 lines. The implementation lives in
# lib/agent-audit.sh; agent-e2e's high-risk leg uses the same one.
guest_audit_count() {
    local alias
    alias="$(guest_alias "$1")"
    if [ -z "$alias" ]; then
        echo "guest_audit_count: $1 没有 ssh 别名(设 DAEDALUS_FLEET_GUEST_ALIASES)" >&2
        return 1
    fi
    agent_audit_count "$alias" ssh -o BatchMode=yes -o ConnectTimeout=10
}

# reset_nginx_baseline <fixture machine name>: strip nginx cleanly from the target (idempotent).
#
# To prove "this run really installed it", leaving the previous run's nginx on the
# target turns the assertion into a no-op pass. Re-check state after removal:
# return non-zero if the check fails, never pretend the baseline is clean.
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
# Fixtures are templates: machine names are fixture-defined and the real node_id is
# self-reported by the agent at Register (control-plane Registry.Get knows only
# node_id, not machine name). Reject incomplete mapping -- submitting an unmapped
# original name only earns a "not registered" that masks the real typo.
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
    # Validate only after replacement: callers pass node_id while the fixture holds template names, and they only match after rendering.
    if [ -n "$first" ] && ! jq -e --arg f "$first" \
        '[.machines[].machine_id] | index($f) != null' "$dst" >/dev/null; then
        echo "render_plan: 要排第一批的机器 $first 不在夹具里" >&2
        return 1
    fi
}

# build_node_id_map builds the jq map from registered node_ids: machine name -> node_id.
build_node_id_map() {
    NODE_ID_MAP="$(for k in "${!NODE_IDS[@]}"; do
        jq -cn --arg k "$k" --arg v "${NODE_IDS[$k]}" '{($k):$v}'
    done | jq -s 'add // {}')"
    export NODE_ID_MAP
}

# register_hosts <name=addr>...: node add per host (control-plane initiated Register).
register_hosts() {
    step "登记被控机(daedalus-host node add)"
    for pair in "$@"; do
        local name="${pair%%=*}" addr="${pair#*=}"
        # agent_id uses the machine name: on a real machine replace it with the local
        # /var/lib/daedalus-agent/state/agent_id value. support_level needs a distro from
        # the operator (the proto Register response carries no OsInfo).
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

# register_atomic <name> <addr>: re-register the same machine as atomic.
#
# Admission looks at the node kind in the registry (intentHasRollbackPoint reads
# n.Kind), not the kind declared in the Plan; to demo the atomic branch the
# registry row must really say atomic. Same agent process not restarted -> node_id
# unchanged, registry row overwritten, no extra machine.
# support_level deliberately omits --distro: unknown distro grading means no
# supported (same as the first registration).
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

# verify_node_list: node list count and support_level honesty.
verify_node_list() {
    step "node list 契约"
    local want="$1" json
    # On a control-plane error record FAIL and continue: aborting the whole round would skip every later assertion, and a red run would not show where it stuck.
    if ! json="$("$HOST_BIN" node list)"; then
        bad "node list 失败(控制面报错)"
        return 0
    fi
    assert_jq "节点数 = $want" ".nodes | length == $want" "$json"
    assert_jq "每行都带 support_level 且取值合法" \
        'all(.nodes[]; .support_level == "supported" or .support_level == "experimental")' "$json"
    echo "  node list: $json"
}

# submit_and_check <rendered Plan file> <expected status> <extra jq assertion>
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

# run_recovery_skip <node_id to skip> <advance output path>
# Human-review recovery leg: if the high-risk leg did not submit, there is nothing
# to skip -- record FAIL directly instead of rehearsing on the previous PlanRun
# (that would treat the low-risk leg's plan_id as the high-risk one).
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

# run_version_mismatch_leg <tmpdir>: positive evidence for criterion C (daedalus-agent#32).
#
# Declaring version=9.9.9 is a necessarily unsatisfied demand: the agent installs
# anyway (Ubuntu 24.04 repo has 1.24.0; the declaration does not change what gets
# installed), checks the actual version stem after install, and reports
# PERSISTENT_FAILURE honestly if mismatched -- no repo swap, no downgrade, no auto
# rollback. All assertions land on the agent side (package manager facts + agent
# audit chain), trusting no control-plane status text.
run_version_mismatch_leg() {
    local tmp="$1" machine=ubuntu24-a json ver line
    step "口径 C 腿:声明版本与实际不符 → 如实 PERSISTENT(包仍被装上)"
    if [ -z "${NODE_IDS[$machine]:-}" ]; then
        bad "口径 C 腿缺少目标机 $machine(--hosts 少了它)"
        return 0
    fi
    # Clean the baseline first: with nginx already installed this leg degrades to a no-op and "installed" is no longer evidence.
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

    # Independent check 1: the package really got installed -- criterion C is "check after install", the failure does not undo the install.
    if ver="$(guest_exec "$machine" 'dpkg-query -W -f="\${Version}" nginx' 2>&1)" && [ -n "$ver" ]; then
        ok "目标机实况:$machine 的 nginx 版本 = $ver"
        case "$ver" in
            1.24.0*) ok "目标机实况:版本主干 1.24.0 = Ubuntu 24.04 源里的实际版本(≠ 声明的 9.9.9)" ;;
            *) bad "目标机实况:nginx 版本 $ver 与预期的 1.24.0* 不符" ;;
        esac
    else
        bad "目标机实况:nginx 没装上($ver)—— 那就不是「装完核对版本」的证据"
    fi
    # Independent check 2: the agent audit chain has this failure, and the cause is
    # the version compare. Filter by this Plan's id; same-named text from an older
    # round does not count.
    if line="$(guest_exec "$machine" "sudo grep -h \"$pid\" /var/lib/daedalus-agent/audit/chain.jsonl | grep \"declared=9.9.9\" | tail -n 1")" &&
        [ -n "$line" ]; then
        ok "agent 审计链留痕(原文):$line"
    else
        bad "agent 审计链上没有本 Plan 的 declared=9.9.9 失败记录(控制面文案不足以证明是 agent 判的)"
    fi
}

# run_mixed_leg <tmpdir>: mixed Plan -- the agent host really lands, the atomic host stops before dispatch.
#
# Admission uses the **registry node kind** (intentHasRollbackPoint reads n.Kind),
# so first re-register vmc as atomic; vmu stays agent. The atomic host must
# receive not one RPC -- proven by the agent-side audit chain line count, not only
# by trusting the control plane's "not dispatched" claim.
#
# Prerequisite: nginx must be absent on the agent host. If the high-risk package
# is a no-op (package already there), the executor cannot produce a rollback
# handle and the agent rejects as "high-risk with no handle" -- that leg becomes
# a different thing.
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

    # Independent check 1: 0 RPC to the atomic host -- agent audit chain line count unchanged, and the chain has no entry for this Plan.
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

    # Independent check 2: the agent host really installed it, and the agent audit chain has this apply.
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
