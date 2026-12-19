#!/usr/bin/env bash
# =============================================================================
# tx-e2e.sh -- real-machine end-to-end acceptance for the external AI agent controlled-change channel
# =============================================================================
#
# Verifies the real behavior of the three-tier decision (not simulation):
#   tier 1 auto    -- AI executes itself and the unit really starts;
#   tier 2 confirm -- without a grant rejected with the required scope; after adding a grant allowed; grant bound to a person;
#   tier 3 human   -- AI creates a pending request, **no** approval record means no execution; after human approval runs once
#                     with the same argv, then a second use is invalid.
#
# Why "real machine": these decisions depend on `systemctl --user` (requires the caller to be in a live
# user session) and real /run dir permissions. Only a real machine has those; a fake systemctl on the host cannot verify them.
#
# The second user is a **real user** (home dir + login shell + linger-started user manager):
# pending split into per-uid dirs, approval checked by requester, usage ledger in per-person files -- these three are only
# truly verified when "two users each have their own user domain". Last round's nologin + `sudo -u`
# temporary user only verified binding, not "each with its own user bus".
#
# Usage (on target machine, as a normal user, passwordless sudo):
#   tx-e2e.sh --bin-dir <dir containing daedalus-tx and daedalus-tx-mcp> \
#             [--policy <policy.toml path>] [--evidence <output md path>]
#
# Env vars:
#   E2E_UNIT_PREFIX=daedalus-tx-e2e     test unit name prefix (default)
#   E2E_AUTONOMY_PATH=/etc/daedalus/agent-autonomy.toml
#   E2E_GRANTS_DIR=/run/daedalus/grants
#   E2E_PENDING_DIR=/run/daedalus/pending   (root dir; per user is a <uid> subdir inside)
#   E2E_APPROVALS_DIR=/run/daedalus/approvals
#   E2E_CONSUMED_DIR=/run/daedalus/consumed (root dir; per user is a <uid> subdir inside)
#   E2E_SECOND_USER=daedalus-e2e-other     second user (created this run if missing, deleted after use)
# =============================================================================
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLIENT="${E2E_CLIENT:-$REPO_ROOT/tests/mcp/tx-e2e-client.py}"

BIN_DIR=""
POLICY=""
EVIDENCE=""
UNIT_PREFIX="${E2E_UNIT_PREFIX:-daedalus-tx-e2e}"
AUTONOMY_PATH="${E2E_AUTONOMY_PATH:-/etc/daedalus/agent-autonomy.toml}"
GRANTS_DIR="${E2E_GRANTS_DIR:-/run/daedalus/grants}"
PENDING_DIR="${E2E_PENDING_DIR:-/run/daedalus/pending}"
APPROVALS_DIR="${E2E_APPROVALS_DIR:-/run/daedalus/approvals}"
CONSUMED_DIR="${E2E_CONSUMED_DIR:-/run/daedalus/consumed}"
# The second user verifies "a grant bound to someone else is unusable", "pending split into per-user dirs", "approval checked by requester"
# and "one ledger per person". Created this run by default and deleted with home dir after use.
SECOND_USER="${E2E_SECOND_USER:-daedalus-e2e-other}"
SECOND_CREATED=0
SECOND_UID=""
SECOND_HOME_DIR=""
SECOND_RUNTIME_DIR=""
SECOND_BUS=""

while [ $# -gt 0 ]; do
  case "$1" in
    --bin-dir) BIN_DIR="$2"; shift 2 ;;
    --policy) POLICY="$2"; shift 2 ;;
    --evidence) EVIDENCE="$2"; shift 2 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

[ -n "$BIN_DIR" ] || { echo "--bin-dir 必填" >&2; exit 2; }
TX_BIN="$BIN_DIR/daedalus-tx"
MCP_BIN="$BIN_DIR/daedalus-tx-mcp"
[ -x "$TX_BIN" ] || { echo "缺少可执行: $TX_BIN" >&2; exit 2; }
[ -x "$MCP_BIN" ] || { echo "缺少可执行: $MCP_BIN" >&2; exit 2; }
[ -f "$CLIENT" ] || { echo "缺少客户端: $CLIENT" >&2; exit 2; }

mkdir -p "$(dirname "${EVIDENCE:-$PWD/tx-e2e-evidence.md}")"
EV="${EVIDENCE:-$PWD/tx-e2e-evidence.md}"
: > "$EV"

PASS=0
FAIL=0
declare -a FAILURES=()

# Topic files hold the extracted helper/boot/scenario blocks; sourced in the
# same order they appeared inline before.
. "$(dirname "${BASH_SOURCE[0]}")/tx-e2e-lib.sh"
. "$(dirname "${BASH_SOURCE[0]}")/tx-e2e-boot.sh"
. "$(dirname "${BASH_SOURCE[0]}")/tx-e2e-scenarios.sh"

# ---------------------------------------------------------------- cleanup
step "清理"
systemctl --user disable --now "$UNIT_AUTO" "$UNIT_CONFIRM" "$UNIT_HUMAN" >/dev/null 2>&1
rm -f "$UNIT_DIR/$UNIT_AUTO" "$UNIT_DIR/$UNIT_CONFIRM" "$UNIT_DIR/$UNIT_HUMAN"
systemctl --user daemon-reload
sudo rm -f "$AUTONOMY_PATH" 2>/dev/null || true
cleanup_second_user
rm -rf "${SECOND_STAGE:-}" 2>/dev/null || true

finish
