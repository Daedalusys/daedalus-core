#!/usr/bin/env bash
#
# Plan C heterogeneous managed E2E: the control plane (fleet client / node registry / bucketed scheduler / plan CLI)
# initiates and tracks one cross-machine Plan across three heterogeneous managed hosts.
#
# Usage:
#   tests/fleet/plan-c-e2e.sh --selftest
#       No ssh, no real machine: fixture checks + the core's real mTLS end-to-end
#       criterion (tests/integration/fleet_e2e_test.go: loopback TCP + mutual certs + real
#       Scheduler + real fixtures). Runs on CI and dev machines.
#   tests/fleet/plan-c-e2e.sh --hosts ubuntu24=10.0.0.11 debian12=10.0.0.12 rhel9=10.0.0.13
#       Real matrix: register each host -> criterion C (declared version mismatch) -> low-risk Plan -> landing check
#       (control plane judges low, agent rejects by package landing) -> high-risk Plan (one host without rollback point)
#       -> human-review recovery -> mixed Plan (agent lands + atomic stops).
#       Requires: each machine installed and active via daedalus-agent's install.sh; this control-plane
#       machine has mTLS client credentials (DAEDALUS_FLEET_CLIENT_CERT / _KEY / DAEDALUS_FLEET_CA).
#
# Environment variables:
#   DAEDALUS_FLEET_GUEST_ALIASES
#       fixture machine name -> ssh host alias map (of the form "ubuntu24-a=vmu legacy-no-snapshot=vmc").
#       The control-plane address (--hosts) is the agent gRPC port; "how to log in and verify" is a separate
#       concern. Criterion C and mixed legs verify independently on the target (installed? intent received?)
#       and a missing alias is FAIL -- unverifiable is not green, and control-plane reports cannot substitute.
#
# Exit codes: 0 all assertions pass; non-zero means some assertion step failed (printed per line).
#
# Evidence: after a real-machine run, fill observations into the template under tests/fleet/EVIDENCE/ (truthfully,
# including deviations from expectations and the corresponding issue number).

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
FIXTURES="$ROOT/tests/fleet/fixtures"
HOST_BIN="${DAEDALUS_HOST_BIN:-$ROOT/bin/daedalus-host}"

# Target-machine audit-chain evidence (count lines) shares one implementation with
# agent-e2e's high-risk leg: both prove "intent reached that machine" by whether
# the chain grows, one implementation only.
# shellcheck source=tests/fleet/lib/agent-audit.sh
. "$ROOT/tests/fleet/lib/agent-audit.sh"

pass=0
fail=0

ok()   { echo "  ok   - $*"; pass=$((pass + 1)); }
bad()  { echo "  FAIL - $*" >&2; fail=$((fail + 1)); }
step() { echo; echo "== $*"; }

# assert_jq <desc> <jq expression> <JSON on stdin>
assert_jq() {
    local desc="$1" expr="$2" json="$3"
    if echo "$json" | jq -e "$expr" >/dev/null 2>&1; then
        ok "$desc"
    else
        bad "$desc(jq: $expr)"
        echo "    实际输出: $json" >&2
    fi
}

# Topic files hold the extracted selftest/matrix/landing blocks; sourced in the
# same order they appeared inline before.
. "$(dirname "${BASH_SOURCE[0]}")/plan-c-e2e-selftest.sh"
. "$(dirname "${BASH_SOURCE[0]}")/plan-c-e2e-matrix.sh"
. "$(dirname "${BASH_SOURCE[0]}")/plan-c-e2e-landing.sh"

run_matrix() {
    local hosts=("$@")
    register_hosts "${hosts[@]}"
    verify_node_list "${#hosts[@]}"

    local TMPD
    TMPD="$(mktemp -d)"

    # Criterion C leg runs before the low-risk leg: at this point vmu's nginx is
    # still baseline (absent), so "verify version after install" is clean evidence;
    # after one run vmu already has nginx and doing it again is just a no-op.
    run_version_mismatch_leg "$TMPD"

    # The low-risk leg carries no version demand: Plan intents are **global** (one
    # intent set for all machines), while Ubuntu 24.04 is 1.24.0 / Debian 12 is
    # 1.22.1 / RHEL 9 is 1.20.1 -- declaring any version makes the other two fail
    # honestly under criterion C. To test the version criterion use the dedicated leg above.
    step "低危腿:package.set nginx(low)"
    if render_plan "$FIXTURES/plan-low-nginx.json" "$TMPD/low.json"; then
        submit_and_check "$TMPD/low.json" complete \
            'all(.results[]; .tx_id != "")'
    else
        bad "渲染低危夹具失败"
    fi

    # The landing-check leg runs after the low-risk leg: it installs and removes
    # nothing (rejection happens before the executor) and does not race the other legs.
    run_landing_check_leg "$TMPD"

    step "高危腿:container(high,该 kind 既无内建回滚点也无执行器凭据 → 下发前拒)"
    local nosnap="${NODE_IDS[legacy-no-snapshot]:-}"
    if [ -z "$nosnap" ]; then
        bad "没有名为 legacy-no-snapshot 的被控机(--hosts 少了它)"
    elif render_plan "$FIXTURES/plan-high-container.json" "$TMPD/high.json" "$nosnap"; then
        submit_and_check "$TMPD/high.json" dirty \
            'any(.results[]; (.message | ascii_downcase | contains("snapshot")))'
    else
        bad "渲染高危夹具失败"
    fi

    step "人审恢复(spec §4.3 三选一;本脚本演练 --skip)"
    # --skip takes a machine_id from the Plan, which after rendering is the managed host's node_id.
    run_recovery_skip "${nosnap:-}" "$TMPD/advance.json"
    echo
    echo "  提示:回滚路径由人执行(控制面不代跑远程回滚)。dirty 时 plan status 会给出"
    echo "        每台已成功节点的本地命令:daedalus-tx rollback <tx_id>。"

    # The mixed leg must come after the container leg: both use vmc; the former
    # requires it registered as agent, the latter re-registers it as atomic (rows
    # are overwritten by node_id, so reversed order sends the container leg down
    # another branch).
    run_mixed_leg "$TMPD"
}


# ------------------------------------------------------------------ main ----

mode=""
hosts=()
while [ $# -gt 0 ]; do
    case "$1" in
        --selftest) mode=selftest ;;
        --hosts)
            mode=matrix
            shift
            while [ $# -gt 0 ] && [[ "$1" != --* ]]; do hosts+=("$1"); shift; done
            continue
            ;;
        -h|--help) sed -n '2,20p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *) echo "未知参数:$1" >&2; exit 2 ;;
    esac
    shift
done

case "$mode" in
    selftest)
        run_selftest
        ;;
    matrix)
        if [ "${#hosts[@]}" -eq 0 ]; then
            echo "用法:tests/fleet/plan-c-e2e.sh --hosts name=addr [name=addr ...]" >&2
            exit 2
        fi
        if [ ! -x "$HOST_BIN" ]; then
            echo "找不到 daedalus-host 二进制($HOST_BIN);先 just go-build,或用 DAEDALUS_HOST_BIN 指定。" >&2
            exit 2
        fi
        run_matrix "${hosts[@]}"
        ;;
    *)
        sed -n '2,20p' "${BASH_SOURCE[0]}"
        exit 2
        ;;
esac

echo
echo "plan-c-e2e: $pass 通过 / $fail 失败"
[ "$fail" -eq 0 ]
