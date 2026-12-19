#!/usr/bin/env bash
# shellcheck shell=bash
# Helper functions for tests/mcp/tx-e2e.sh: evidence writer, assertions,
# second-user/identity helpers and JSON field extractors. Sourced after the
# CLI variables are set; bodies are moved verbatim from tx-e2e.sh.
say() { printf '%s\n' "$*" >> "$EV"; }
step() { say ""; say "## $*"; }
note() { say "- $*"; }
check() { # check <name> <expected> <actual>
  local name="$1" want="$2" got="$3"
  if [ "$want" = "$got" ]; then
    PASS=$((PASS+1)); say "- ✅ $name"
  else
    FAIL=$((FAIL+1)); FAILURES+=("$name: 期望 [$want] 实际 [$got]")
    say "- ❌ $name —— 期望 [$want] 实际 [$got]"
  fi
}
run() { # run <description> <command...> -- record command and exit code, return that exit code
  local desc="$1"; shift
  say ""
  say "\`$ $* \`"
  local out rc
  out="$("$@" 2>&1)"; rc=$?
  say ""
  say '```'
  say "$out"
  say '```'
  say "退出码: $rc"
  return $rc
}
show_raw() { # show_raw <raw output> <exit code> -- keep one command output verbatim as evidence
  say ""
  say '```'
  say "$1"
  say '```'
  say "退出码: $2"
}
finish() {
  say ""
  say "## 汇总"
  say "- 通过 $PASS,失败 $FAIL"
  for f in "${FAILURES[@]:-}"; do [ -n "$f" ] && say "- ❌ $f"; done
  say ""
  say "证据文件: $EV"
  [ "$FAIL" -eq 0 ]
}

# cleanup_second_user only cleans up the user created this run: when the caller sets E2E_SECOND_USER to an existing user
# it does nothing. Early failures (e.g. session never came up) must also go through here -- otherwise a temporary user stays on the box
# and becomes an "existing user" next round, impossible to delete.
cleanup_second_user() {
  [ "${SECOND_CREATED:-0}" = 1 ] || return 0
  as_second systemctl --user disable --now "$UNIT_CONFIRM" "$UNIT_HUMAN" >/dev/null 2>&1 || true
  sudo loginctl disable-linger "$SECOND_USER" >/dev/null 2>&1 || true
  sudo systemctl stop "user@$SECOND_UID.service" >/dev/null 2>&1 || true
  # Pending/consumed markers live in tmpfs, but the uid will be reused by the next new user: leaving them makes
  # "dir owner is not self" turn into a mysterious fail-closed next round.
  sudo rm -rf "$PENDING_DIR/$SECOND_UID" "$CONSUMED_DIR/$SECOND_UID" 2>/dev/null || true
  sleep 1
  sudo userdel -r "$SECOND_USER" 2>/dev/null || true
}

UNIT_AUTO="$UNIT_PREFIX-auto.service"
UNIT_CONFIRM="$UNIT_PREFIX-confirm.service"
UNIT_HUMAN="$UNIT_PREFIX-human.service"
UNIT_DANGER="sshd-e2e.service"

mcp_call() { # mcp_call <tool> <args JSON> -- output JSON text
  local extra=()
  [ -n "$POLICY" ] && extra+=(--env "DAEDALUS_POLICY_PATH=$POLICY")
  python3 "$CLIENT" --bin "$MCP_BIN" "${extra[@]}" --call "$1" --args "$2" 2>/dev/null
}

# as_second runs a command as the second user and supplies **its own** session environment:
# the actor identity comes from process euid, while systemctl --user needs that user's runtime dir and
# user bus -- without those two, the command falls onto the old "no session" path (last round's shape).
as_second() {
  sudo -n -u "$SECOND_USER" env HOME="$SECOND_HOME_DIR" \
    XDG_RUNTIME_DIR="$SECOND_RUNTIME_DIR" \
    DBUS_SESSION_BUS_ADDRESS="$SECOND_BUS" "$@"
}

# mcp_call_as asks the same server as another user: changing user = changing actor.
# Client and binaries must sit on a world-readable path outside the home dir: the target user cannot enter the caller's home dir (0700).
mcp_call_as() { # mcp_call_as <user> <tool> <args JSON>
  local extra=()
  [ -n "$POLICY" ] && extra+=(--env "DAEDALUS_POLICY_PATH=$SECOND_STAGE/policy.toml")
  as_second python3 "$SECOND_STAGE/tx-e2e-client.py" --bin "$SECOND_STAGE/daedalus-tx-mcp" \
    "${extra[@]}" --call "$2" --args "$3" 2>/dev/null
}

json_get() { # json_get <json> <expression: JSON key path inside result.content[0].text>
  python3 - "$1" "$2" <<'PY'
import json, sys
raw, path = sys.argv[1], sys.argv[2]
try:
    outer = json.loads(raw)
except Exception:
    print(""); raise SystemExit(0)
text = ""
try:
    text = outer["result"]["content"][0]["text"]
except Exception:
    pass
try:
    inner = json.loads(text)
except Exception:
    print(text.strip()[:200]); raise SystemExit(0)
cur = inner
for part in path.split("."):
    if part == "":
        continue
    if isinstance(cur, list):
        try:
            cur = cur[int(part)]
            continue
        except Exception:
            print(""); raise SystemExit(0)
    if not isinstance(cur, dict) or part not in cur:
        print(""); raise SystemExit(0)
    cur = cur[part]
print(cur if not isinstance(cur, (dict, list)) else json.dumps(cur, ensure_ascii=False))
PY
}

# pl_field extracts one pending item's field from `daedalus-tx pending list` JSON.
# pending list is the all-users view (shown by requester ownership), so its key path differs from single show.
pl_field() { # pl_field <json> <pending-id> <field>
  python3 - "$1" "$2" "$3" <<'PY'
import json, sys
raw, pid, field = sys.argv[1], sys.argv[2], sys.argv[3]
try:
    doc = json.loads(raw)
except Exception:
    print(""); raise SystemExit(0)
for entry in doc.get("pending", []):
    if entry.get("id") == pid:
        val = entry.get(field, "")
        print(val if not isinstance(val, (dict, list)) else json.dumps(val, ensure_ascii=False))
        raise SystemExit(0)
print("")
PY
}

# jq_file extracts a top-level field from a JSON file (single-record files like approvals/grants).
jq_file() { # jq_file <path> <key>
  python3 - "$1" "$2" <<'PY'
import json, sys
try:
    doc = json.load(open(sys.argv[1]))
except Exception:
    print(""); raise SystemExit(0)
val = doc.get(sys.argv[2], "")
print(val if not isinstance(val, (dict, list)) else json.dumps(val, ensure_ascii=False))
PY
}
