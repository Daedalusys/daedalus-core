#!/usr/bin/env bash
# shellcheck shell=bash
# Helper functions for tests/mcp/tx-e2e.sh: evidence writer, assertions,
# second-user/identity helpers and JSON field extractors. Sourced after the
# CLI variables are set; bodies are moved verbatim from tx-e2e.sh.
say() { printf '%s\n' "$*" >> "$EV"; }
step() { say ""; say "## $*"; }
note() { say "- $*"; }
check() { # check <名称> <期望> <实际>
  local name="$1" want="$2" got="$3"
  if [ "$want" = "$got" ]; then
    PASS=$((PASS+1)); say "- ✅ $name"
  else
    FAIL=$((FAIL+1)); FAILURES+=("$name: 期望 [$want] 实际 [$got]")
    say "- ❌ $name —— 期望 [$want] 实际 [$got]"
  fi
}
run() { # run <说明> <命令...> —— 记录命令与退出码,返回值即退出码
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
show_raw() { # show_raw <原始输出> <退出码> —— 把一次命令的输出原样留进证据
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

# cleanup_second_user 只清本次创建的用户:调用方用 E2E_SECOND_USER 指向既有用户时
# 一律不动。提前失败(比如会话没起来)也必须走这里 —— 否则临时用户会留在机器上,
# 下一轮就变成"既有用户",再也删不掉。
cleanup_second_user() {
  [ "${SECOND_CREATED:-0}" = 1 ] || return 0
  as_second systemctl --user disable --now "$UNIT_CONFIRM" "$UNIT_HUMAN" >/dev/null 2>&1 || true
  sudo loginctl disable-linger "$SECOND_USER" >/dev/null 2>&1 || true
  sudo systemctl stop "user@$SECOND_UID.service" >/dev/null 2>&1 || true
  # 待办/消费标记落在 tmpfs 里,但 uid 会被下一个新用户复用:留着会让
  # 「目录属主不是本人」在下一轮变成莫名其妙的 fail-closed。
  sudo rm -rf "$PENDING_DIR/$SECOND_UID" "$CONSUMED_DIR/$SECOND_UID" 2>/dev/null || true
  sleep 1
  sudo userdel -r "$SECOND_USER" 2>/dev/null || true
}

UNIT_AUTO="$UNIT_PREFIX-auto.service"
UNIT_CONFIRM="$UNIT_PREFIX-confirm.service"
UNIT_HUMAN="$UNIT_PREFIX-human.service"
UNIT_DANGER="sshd-e2e.service"

mcp_call() { # mcp_call <工具> <参数 JSON> —— 输出 JSON 文本
  local extra=()
  [ -n "$POLICY" ] && extra+=(--env "DAEDALUS_POLICY_PATH=$POLICY")
  python3 "$CLIENT" --bin "$MCP_BIN" "${extra[@]}" --call "$1" --args "$2" 2>/dev/null
}

# as_second 以第二个用户的身份执行命令,并把它**自己的**会话环境给齐:
# 执行者身份来自进程 euid,而 systemctl --user 要的是该用户自己的运行时目录与
# user bus —— 少了这两个,命令会落到"无会话"的那条老路上(上一轮的形态)。
as_second() {
  sudo -n -u "$SECOND_USER" env HOME="$SECOND_HOME_DIR" \
    XDG_RUNTIME_DIR="$SECOND_RUNTIME_DIR" \
    DBUS_SESSION_BUS_ADDRESS="$SECOND_BUS" "$@"
}

# mcp_call_as 以另一个用户身份问同一台服务器:换用户 = 换执行者。
# 客户端与二进制要放在家目录之外的世界可读路径:目标用户进不了调用者的家目录(0700)。
mcp_call_as() { # mcp_call_as <用户> <工具> <参数 JSON>
  local extra=()
  [ -n "$POLICY" ] && extra+=(--env "DAEDALUS_POLICY_PATH=$SECOND_STAGE/policy.toml")
  as_second python3 "$SECOND_STAGE/tx-e2e-client.py" --bin "$SECOND_STAGE/daedalus-tx-mcp" \
    "${extra[@]}" --call "$2" --args "$3" 2>/dev/null
}

json_get() { # json_get <json> <表达式: result.content[0].text 里 JSON 的键路径>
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

# pl_field 从 `daedalus-tx pending list` 的 JSON 里取某条待办的字段。
# pending list 是全用户的视图(按请求者归属显示),所以它的键路径与单条 show 不同。
pl_field() { # pl_field <json> <pending-id> <字段>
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

# jq_file 从一份 JSON 文件里取顶层字段(批准记录/条子这类单份文件)。
jq_file() { # jq_file <路径> <键>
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
