#!/usr/bin/env bash
# =============================================================================
# tx-e2e.sh —— 外部 AI agent 受控变更通道的**真机**端到端验收
# =============================================================================
#
# 验的是三档判定的真实行为(不是模拟):
#   第一档 auto   —— AI 自己就执行,单元真的起来;
#   第二档 confirm —— 没条子被拒并给出所需范围;补一张条子后放行;条子绑人;
#   第三档 human  —— AI 出待办、**没有**批准记录就不执行;人批准后按同一 argv
#                    执行一次,再用就作废。
#
# 为什么是「真机」:这套通道的判定依赖 `systemctl --user`(要求调用者在活着的
# 用户会话里)与真实的 /run 目录权限。真机才有这些;宿主上的假 systemctl 验不了。
#
# 第二个用户是**真用户**(家目录 + login shell + linger 起的 user manager):
# 待办按 uid 分目录、批准按请求者核对、用量账本按人分文件 —— 这三件事只有在
# 「两个用户各自有自己的 user 域」时才算真验过。上一轮用 nologin + `sudo -u`
# 的临时用户只验了绑定判定,验不到「各自一条 user bus」。
#
# 用法(在目标机上,普通用户身份,sudo 免密):
#   tx-e2e.sh --bin-dir <含 daedalus-tx 与 daedalus-tx-mcp 的目录> \
#             [--policy <policy.toml 路径>] [--evidence <输出 md 路径>]
#
# 环境变量:
#   E2E_UNIT_PREFIX=daedalus-tx-e2e     测试单元名前缀(默认)
#   E2E_AUTONOMY_PATH=/etc/daedalus/agent-autonomy.toml
#   E2E_GRANTS_DIR=/run/daedalus/grants
#   E2E_PENDING_DIR=/run/daedalus/pending   (根目录;每个用户是其中的 <uid> 子目录)
#   E2E_APPROVALS_DIR=/run/daedalus/approvals
#   E2E_CONSUMED_DIR=/run/daedalus/consumed (根目录;每个用户是其中的 <uid> 子目录)
#   E2E_SECOND_USER=daedalus-e2e-other     第二个用户(不存在则本次创建,用完删掉)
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
# 第二个用户用来验「绑定到别人的条子用不了」「待办按人分目录」「批准按请求者核对」
# 「每人一本账」。默认本次创建,用完连同家目录一起删掉。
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

# ---------------------------------------------------------------- 清理
step "清理"
systemctl --user disable --now "$UNIT_AUTO" "$UNIT_CONFIRM" "$UNIT_HUMAN" >/dev/null 2>&1
rm -f "$UNIT_DIR/$UNIT_AUTO" "$UNIT_DIR/$UNIT_CONFIRM" "$UNIT_DIR/$UNIT_HUMAN"
systemctl --user daemon-reload
sudo rm -f "$AUTONOMY_PATH" 2>/dev/null || true
cleanup_second_user
rm -rf "${SECOND_STAGE:-}" 2>/dev/null || true

finish
