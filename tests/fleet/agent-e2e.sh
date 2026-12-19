#!/usr/bin/env bash
#
# Agent-side heterogeneous E2E driver: install daedalus-agent on Ubuntu / Debian /
# RHEL hosts, send one low-risk Plan via the control plane, and **verify on the
# target independently** that the change really happened.
#
# Why independent verification is mandatory: the agent-side apply used to be a
# stub that only logged and returned nil (applyStub), making ApplyIntent report
# SUCCESS while nothing changed, so the control plane judged the Plan complete.
# This script therefore **trusts no self-report** from the control plane or agent
# (status / result / tx_id do not count), only package-manager facts measured on
# the target (dpkg-query / rpm -q). It complements plan-c-e2e.sh: that checks
# control-plane orchestration, this checks the managed host really changed.
#
# Usage:
#   tests/fleet/agent-e2e.sh --selftest
#       No ssh, no real machine. Reuses core's local fake-agent E2E criterion
#       (tests/integration TestFleetE2E: real mTLS + real Scheduler + real
#       fixtures), then unit-tests this script's judgement primitives, with a
#       "lying agent" negative control.
#   tests/fleet/agent-e2e.sh --hosts ubuntu=<ssh-alias>[@<dial-address>] [debian12=... rhel9=...]
#       Real matrix: install agent -> node add -> node list -> low-risk Plan +
#       independent target verification -> high-risk Plan (container: no built-in
#       rollback point, no executor credential) dirty on the spot, with the target
#       agent audit chain unchanged across submit (zero RPC sent).
#       Requires:
#         - control-plane mTLS client credentials: DAEDALUS_FLEET_CLIENT_CERT / _KEY / DAEDALUS_FLEET_CA
#         - agent shipping package (pick one; **missing both or giving both exits 1**):
#             DAEDALUS_AGENT_RELEASE=vX.Y.Z  fetch from GitHub Release, verify SHA256SUMS
#                                            (release path; after install assert each host reports `<version> commit=`)
#             DAEDALUS_AGENT_TARBALL=<path>  local tarball (dev bypass with bin/ and scripts/; unverified, no version assertion)
#           Fetching runs on the driver machine, so it needs a working gh (already gh auth login);
#           targets need no gh -- the driver ships the package via ssh.
#         - targets have systemd and passwordless sudo (install.sh prerequisites)
#         - **all target agents must share one CA**: an agent bootstraps its own CA on first
#           start, while the control plane holds one client cert for every node in a Plan; with
#           separate CAs no plan submit connects. Before install, lay the same CA and each host's
#           issued server cert into /etc/daedalus-agent/tls/ (overwriting ca.pem/agent.pem/agent.key;
#           mTLS opens only when cert_path/key_path/ca_path/ca_key_path are all non-empty). Server
#           cert SAN must cover the control-plane dial address host (localhost here). Targets need
#           a usable package index: a cloud image's prebuilt index may point at withdrawn versions.
# Exit codes: 0 all assertions pass; non-zero means some assertion failed (printed per line).
#
# Evidence: after a real-machine run, fill observations truthfully into tests/fleet/EVIDENCE/<date>-agent-e2e.md.
# Do not hide deviations from expectations; file an issue for defects and put its number in the evidence file.

set -euo pipefail

# A real-machine driver fears "silent abort": under set -e any unexpected failure
# ends the run with a partial log, hiding which step failed. Leave an ERR clue
# naming the line for post-mortem.
trap 'echo "agent-e2e: 第 $LINENO 行意外失败(exit=$?)" >&2' ERR

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
FIXTURES="$HERE/fixtures"
HOST_BIN="${DAEDALUS_HOST_BIN:-$ROOT/bin/daedalus-host}"
SSH="${DAEDALUS_SSH:-ssh}"
JQ="${DAEDALUS_JQ:-jq}"
AGENT_PORT="${DAEDALUS_AGENT_PORT:-9443}"
WANT_PKG="${DAEDALUS_E2E_PACKAGE:-nginx}"
POLICY_FILE="$ROOT/files/system/opt/daedalus/shared/policy.toml"

# Fetch layer: release asset name derivation / download + checksum / post-install
# version assertion. The three functions are defined only here; the real matrix
# and selftest share the same judgement code.
# shellcheck source=tests/fleet/lib/agent-release.sh
. "$HERE/lib/agent-release.sh"

# Target-machine audit-chain evidence (count lines): shared with plan-c's mixed
# leg; the high-risk leg's "zero RPC" criterion is built on it.
# shellcheck source=tests/fleet/lib/agent-audit.sh
. "$HERE/lib/agent-audit.sh"

# The agent shipping tarball resolved for this run (absolute path), filled by
# resolve_agent_tarball. Resolved once per run: re-downloading in release mode is
# pure waste, and per-host copies would produce multiple versions of "which
# package was installed".
AGENT_TARBALL_RESOLVED=""

# Judge risk with the repo's real policy.toml instead of falling back to built-in
# defaults -- the decision table is itself the single source of truth, and a copy
# would mask issues like "policy change affects Plan judgment". Do not override
# an explicit DAEDALUS_POLICY_PATH.
if [ -z "${DAEDALUS_POLICY_PATH:-}" ] && [ -r "$POLICY_FILE" ]; then
    export DAEDALUS_POLICY_PATH="$POLICY_FILE"
fi

pass=0
fail=0

ok()   { echo "  ok   - $*"; pass=$((pass + 1)); }
bad()  { echo "  FAIL - $*" >&2; fail=$((fail + 1)); }
step() { echo; echo "== $*"; }

# assert_jq <desc> <jq expression> <JSON>
assert_jq() {
    local desc="$1" expr="$2" json="$3"
    if printf '%s' "$json" | "$JQ" -e "$expr" >/dev/null 2>&1; then
        ok "$desc"
    else
        bad "$desc(jq: $expr)"
        echo "    实际输出: $json" >&2
    fi
}

# Topic files hold the extracted primitives/plan/target/selftest/matrix blocks;
# sourced in the same order they appeared inline before.
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-primitives.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-plan.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-target.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-selftest.sh"
. "$(dirname "${BASH_SOURCE[0]}")/agent-e2e-matrix.sh"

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
        --package) shift; WANT_PKG="${1:-nginx}" ;;
        -h|--help) sed -n '2,42p' "${BASH_SOURCE[0]}"; exit 0 ;;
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
            echo "用法:tests/fleet/agent-e2e.sh --hosts key=<ssh别名>[@<可拨地址>] ..." >&2
            exit 2
        fi
        if [ ! -x "$HOST_BIN" ]; then
            echo "找不到 daedalus-host 二进制($HOST_BIN);先 just go-build,或用 DAEDALUS_HOST_BIN 指定。" >&2
            exit 2
        fi
        for v in DAEDALUS_FLEET_CLIENT_CERT DAEDALUS_FLEET_CLIENT_KEY DAEDALUS_FLEET_CA; do
            if [ -z "${!v:-}" ]; then
                echo "缺少控制面 mTLS 客户端凭证:$v" >&2
                exit 2
            fi
        done
        # The fetch source must be fixed **before installing**: on a config error
        # (both given / neither given) fail with exit 1 up front, rather than
        # discover there is no package halfway through and leave a half-modified round.
        if ! resolve_agent_tarball; then
            exit 1
        fi
        # Each matrix run gets its own fleet root: node_id rotates on every
        # Register, and reusing a registry would count stale rows from the previous
        # round in the "node count" assertion.
        export DAEDALUS_FLEET_DIR
        DAEDALUS_FLEET_DIR="$(mktemp -d)"
        echo "fleet 根目录:$DAEDALUS_FLEET_DIR"
        run_matrix "${hosts[@]}"
        ;;
    *)
        sed -n '2,42p' "${BASH_SOURCE[0]}"
        exit 2
        ;;
esac

# After summarising, this is no longer an "unexpected failure": clear the ERR clue so a normal non-zero exit is not reported as an anomaly.
trap - ERR
echo
echo "agent-e2e: $pass 通过 / $fail 失败"
[ "$fail" -eq 0 ]
