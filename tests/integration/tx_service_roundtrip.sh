#!/usr/bin/env bash
# =============================================================================
# tx_service_roundtrip.sh -- daedalus-tx end-to-end integration test
#
# The whole path only uses the CLI surface:
#   daedalus-tx begin
#     → propose <id> service.set '{"name":"daedalus-itest","desired_state":"started"}' --unit-dir ~/.config/systemd/user
#     → apply <id> → status <id> → rollback <id> → status <id>
#
# Assertions (each named):
#   (a) after apply, status reports applied and step OpResult.returncode == 0
#   (b) after rollback, status reports rolled_back
#   (c) daedalus-audit verify exits 0 on the test-only log (both chains intact)
#   (d) the test log has exactly 3 entries with the same tx_id (begin/apply/rollback, per stamping rules;
#       propose/status are outer entries with empty TxID) and the tx sub-chain links them in order
#   plus real ActiveState assertions: inactive before apply -> active after apply -> inactive after rollback
#   (the fixture has RemainAfterExit=yes; otherwise a oneshot exits back to inactive and active cannot be asserted).
#
# Gating and isolation:
#   - user systemd session probe fails -> print "SKIP: no user manager" and exit 77
#     (headless CI without a user session must not read SKIP as PASS or a real failure);
#   - journal and audit each get an independent mktemp -d, injected via DAEDALUS_TX_DIR /
#     DAEDALUS_AUDIT_LOG_PATH env vars; never touch /var or $HOME state dirs;
#   - pre-clean stale residue before copying the fixture into ~/.config/systemd/user/; an EXIT trap forces
#     teardown (stop + delete fixture + daemon-reload + clean temp dirs) on failure paths too.
#
# Usage:
#   bash tests/integration/tx_service_roundtrip.sh                  # happy path, expected exit 0
#   bash tests/integration/tx_service_roundtrip.sh --tamper-step-args
#       # failure fixture: after a full roundtrip tamper one in-tx entry's args value; assert verify exits non-zero
#       # and stderr gives a named broken-chain diagnostic; the script propagates non-zero as planned (fixed exit 1).
# =============================================================================
set -uo pipefail

# ---- paths and constants ----
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)   # 仓库根(脚本住在 tests/integration/ 下)
# After the three-repo split this repo root = Go module root, no longer the daedalus/core/ subdir of the old Daedalusys monorepo;
# a hardcoded subpath made ensure_binaries' go build fail on cd (measured in Todo 5).
CORE="$ROOT"
BIN="$CORE/bin"
UNIT="daedalus-itest.service"
USER_UNIT_DIR="$HOME/.config/systemd/user"
FIXTURE="$ROOT/tests/integration/units/$UNIT"
TX_BIN="$BIN/daedalus-tx"
AUDIT_BIN="$BIN/daedalus-audit"

# roundtrip artifacts (referenced by (c)(d) assertions and tamper mode)
TXID=""
AUDIT_LOG=""

# All temp isolation dirs created by this process (registered one by one; teardown rm -rf them together)
TDIRS=()

# ---- output helpers ----
ok()   { echo "PASS: $*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

# ---- forced teardown (EXIT trap; failure paths pass through it too) ----
# Fixed order: stop (tolerant) -> delete fixture -> daemon-reload -> clean temp dirs;
# on the happy path (rc=0) a teardown failure must flip the exit code non-zero ("script exits 0 only after teardown
# succeeds"); if already non-zero, keep the original failure code unchanged.
teardown() {
    local rc=$? d
    systemctl --user stop "$UNIT" >/dev/null 2>&1 || true
    rm -f "$USER_UNIT_DIR/$UNIT"
    if ! systemctl --user daemon-reload; then
        echo "TEARDOWN: systemctl --user daemon-reload 失败(用户单元目录可能有残留)" >&2
        (( rc == 0 )) && rc=1
    fi
    for d in "${TDIRS[@]:-}"; do
        [[ -n "$d" ]] && rm -rf "$d"
    done
    exit "$rc"
}

# ---- binary readiness (build only when missing or stale; same flags as just go-build) ----
# Staleness criterion: any .go under cmd/ or internal/ newer than the target binary -> rebuild.
is_stale() {
    local target=$1
    [[ ! -x "$target" ]] && return 0
    [[ -n "$(find "$CORE/cmd" "$CORE/internal" -name '*.go' -newer "$target" -print -quit)" ]]
}

ensure_binaries() {
    local name pkg
    for pair in "daedalus-tx ./cmd/daedalus-tx" "daedalus-audit ./cmd/daedalus-audit"; do
        name=${pair%% *}; pkg=${pair##* }
        if is_stale "$BIN/$name"; then
            echo "==> 构建 $name(缺失或已过期)"
            ( cd "$CORE" && CGO_ENABLED=0 GOTOOLCHAIN=local go build -o "bin/$name" "$pkg" ) \
                || fail "go build $name 失败"
        fi
    done
}

# ---- fixture setup ----
setup_fixture() {
    mkdir -p "$USER_UNIT_DIR" || fail "无法创建 $USER_UNIT_DIR"
    # Pre-clean stale residue (from a previous abnormal abort) so this placement matches the checked-in fixture byte for byte
    rm -f "$USER_UNIT_DIR/$UNIT"
    cp "$FIXTURE" "$USER_UNIT_DIR/$UNIT" || fail "夹具复制失败"
    systemctl --user daemon-reload || fail "setup: daemon-reload 失败"
    # Reset state: if the previous run left the unit active (RemainAfterExit stays), propose's
    # BeforeState snapshot is not inactive and the rollback verb and ActiveState assertions are all distorted.
    systemctl --user stop "$UNIT" >/dev/null 2>&1 || true
}

# Read current ActiveState (systemctl show single-line KEY=VALUE; bash parameter expansion strips the prefix)
active_state() {
    local out
    out=$(systemctl --user show "$UNIT" --property=ActiveState) \
        || { echo "<查询失败>"; return 1; }
    out=${out#ActiveState=}
    echo "${out%$'\n'}"
}

# ---- transaction roundtrip core (shared by happy and tamper modes) ----
# Each call gets a fresh set of isolation dirs: $iso/tx (journal root) + $iso/audit (audit only).
run_roundtrip() {
    local iso out rc
    iso=$(mktemp -d) || fail "mktemp -d 失败"
    TDIRS+=("$iso")
    mkdir -p "$iso/tx" "$iso/audit"
    export DAEDALUS_TX_DIR="$iso/tx"
    export DAEDALUS_AUDIT_LOG_PATH="$iso/audit/audit.jsonl"
    AUDIT_LOG="$DAEDALUS_AUDIT_LOG_PATH"

    # begin: stdout is exactly one {"tx_id":"<16hex>"}
    out=$("$TX_BIN" begin); rc=$?
    (( rc == 0 )) || fail "begin 退出码 $rc: $out"
    TXID=$(jq -r '.tx_id // empty' <<<"$out")
    [[ "$TXID" =~ ^[a-f0-9]{16}$ ]] || fail "begin 未产出合法 tx_id: $out"
    ok "begin → tx_id=$TXID"

    # propose (args are verbatim the two-key JSON contract; --unit-dir = integration test escape hatch)
    out=$("$TX_BIN" propose "$TXID" service.set \
        '{"name":"daedalus-itest","desired_state":"started"}' \
        --unit-dir "$USER_UNIT_DIR"); rc=$?
    (( rc == 0 )) || fail "propose 退出码 $rc: $out"
    ok "propose service.set(started) 已登记"

    # Baseline before apply: the fixture must be inactive (setup already reset it)
    local st; st=$(active_state)
    [[ "$st" == "inactive" ]] || fail "apply 前 ActiveState 应为 inactive, 实得 $st"

    # apply: verb directly runs systemctl --user start
    out=$("$TX_BIN" apply "$TXID" --unit-dir "$USER_UNIT_DIR"); rc=$?
    (( rc == 0 )) || fail "apply 退出码 $rc: $out"
    st=$(active_state)
    [[ "$st" == "active" ]] || fail "apply 后 ActiveState 应变 active, 实得 $st"
    ok "apply 后 ActiveState=active"

    # (a) status = applied and step OpResult.returncode == 0
    out=$("$TX_BIN" status "$TXID"); rc=$?
    (( rc == 0 )) || fail "status(apply 后) 退出码 $rc: $out"
    [[ "$(jq -r '.status' <<<"$out")" == "applied" ]] \
        || fail "(a) apply 后 journal status 应为 applied, 实得 $(jq -r '.status' <<<"$out")"
    [[ "$(jq -r '.steps[0].op_result.returncode' <<<"$out")" == "0" ]] \
        || fail "(a) 步骤 OpResult.returncode 应为 0, 实得 $(jq -r '.steps[0].op_result.returncode' <<<"$out")"
    ok "(a) status=applied 且 OpResult.returncode=0"

    # rollback: restore semantics -> stop (see T22 inverse-verb ruling), state machine applied -> rolled_back
    out=$("$TX_BIN" rollback "$TXID" --unit-dir "$USER_UNIT_DIR"); rc=$?
    (( rc == 0 )) || fail "rollback 退出码 $rc: $out"

    # (b) status = rolled_back; ActiveState falls back to inactive
    out=$("$TX_BIN" status "$TXID"); rc=$?
    (( rc == 0 )) || fail "status(rollback 后) 退出码 $rc: $out"
    [[ "$(jq -r '.status' <<<"$out")" == "rolled_back" ]] \
        || fail "(b) rollback 后 journal status 应为 rolled_back, 实得 $(jq -r '.status' <<<"$out")"
    st=$(active_state)
    [[ "$st" == "inactive" ]] || fail "rollback 后 ActiveState 应恢复 inactive, 实得 $st"
    ok "(b) status=rolled_back 且 ActiveState 恢复 inactive"
}

# ---- (c) both-chain verification + (d) exactly 3 same-tx entries with linked sub-chain ----
assert_chain_happy() {
    if ! "$AUDIT_BIN" verify --log-path "$AUDIT_LOG"; then
        fail "(c) daedalus-audit verify 对测试专属日志非零退出(链断了?)"
    fi
    ok "(c) verify 退出 0(全局链 + 事务子链完好)"

    # (d)-1 count: exactly 3 stamped entries with the same tx_id, tools = begin/apply/rollback
    local -a tools
    mapfile -t tools < <(jq -r --arg id "$TXID" \
        'select(.tx_id == $id) | .tool' "$AUDIT_LOG" | sort)
    (( ${#tools[@]} == 3 )) || fail "(d) 同 tx_id 条目应恰 3 条, 实得 ${#tools[@]} 条: ${tools[*]}"
    [[ "${tools[0]}" == "daedalus_tx_apply" && "${tools[1]}" == "daedalus_tx_begin" \
        && "${tools[2]}" == "daedalus_tx_rollback" ]] \
        || fail "(d) 条目工具集应 begin/apply/rollback, 实得 ${tools[*]}"

    # (d)-2 sub-chain links in order: apply.tx_prev_hash == begin.entry_hash and
    # rollback.tx_prev_hash == apply.entry_hash (verify already walked the whole chain; re-check by name here)
    local hb ha ra hr
    # (jq conjunction keyword is `and`, there is no `&&` operator -- jq 1.6 rejects it at compile time)
    hb=$(jq -r  --arg id "$TXID" 'select(.tx_id == $id and .tool == "daedalus_tx_begin")   | .entry_hash'   "$AUDIT_LOG")
    ha=$(jq -r  --arg id "$TXID" 'select(.tx_id == $id and .tool == "daedalus_tx_apply")    | .tx_prev_hash' "$AUDIT_LOG")
    ra=$(jq -rs --arg id "$TXID" 'map(select(.tx_id == $id and .tool == "daedalus_tx_apply"))    | .[0].entry_hash'   "$AUDIT_LOG")
    hr=$(jq -r  --arg id "$TXID" 'select(.tx_id == $id and .tool == "daedalus_tx_rollback")  | .tx_prev_hash' "$AUDIT_LOG")
    [[ -n "$hb" && "$ha" == "$hb" ]] || fail "(d) apply 的 tx_prev_hash 未指向 begin 的 entry_hash"
    [[ -n "$ra" && "$hr" == "$ra" ]] || fail "(d) rollback 的 tx_prev_hash 未指向 apply 的 entry_hash"
    ok "(d) 恰 3 条同 tx_id 条目(begin/apply/rollback)且事务子链逐条串接"
}

# ---- failure fixture mode: tamper one in-tx entry's args value -> verify must reject ----
# Tamper point: only change the args value (append one char to the adapter name); top-level tx_id/
# entry_hash/prev_hash stay intact -- the recomputed hash must disagree with the recorded hash, so verify gives
# a named broken-chain diagnostic (global chain "hash mismatch" / "chain broken" wording). Tampering is done on a **log copy**,
# the original temp log stays self-consistent, cleanup still belongs to the trap.
run_tamper() {
    local tampered="$AUDIT_LOG.tampered" err rc
    jq -c --arg id "$TXID" \
        'if type == "object" and .tx_id == $id and .tool == "daedalus_tx_apply"
         then .args.adapter = (.args.adapter + "t")
         else . end' \
        "$AUDIT_LOG" > "$tampered" || fail "篡改副本生成失败"

    err=$("$AUDIT_BIN" verify --log-path "$tampered" 2>&1 >/dev/null); rc=$?
    (( rc != 0 )) || fail "(tamper) 篡改 in-tx args 后 verify 竟退出 0 —— 篡改不可见, 证据边界失守"
    [[ "$err" == *"哈希不符"* || "$err" == *"链断裂"* ]] \
        || fail "(tamper) verify 非零但 stderr 无具名断链诊断: $err"
    ok "(tamper) verify 退出 $rc, 具名诊断: $err"

    # Planned failure QA: after detection the script propagates non-zero exit 1 (trap still runs teardown)
    echo "RESULT: 篡改检测达成, 按计划传播非零退出"
    exit 1
}

# ---- main flow ----
main() {
    local mode=${1:-}
    case "$mode" in
        "")                  : ;; # 快乐路径
        --tamper-step-args)  : ;; # 失败夹具
        *)  echo "用法: $0 [--tamper-step-args]" >&2; exit 2 ;;
    esac

    # User systemd session probe (plan review round 1): failure is SKIP 77 before any build/placement,
    # and no trap is registered yet -- no residue to clean, code 77 must exit as-is.
    if ! systemctl --user show-environment >/dev/null 2>&1; then
        echo "SKIP: no user manager"
        exit 77
    fi

    trap teardown EXIT
    ensure_binaries
    setup_fixture
    run_roundtrip

    if [[ "$mode" == "--tamper-step-args" ]]; then
        run_tamper    # 永不返回(内部 exit 1)
    fi

    assert_chain_happy
    echo "RESULT: tx_service_roundtrip 全链路 PASS"
    exit 0
}

main "$@"
