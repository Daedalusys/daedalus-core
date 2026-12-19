#!/usr/bin/env bash
# shellcheck shell=bash
# Scenario flow for tests/mcp/tx-e2e.sh (first-tier auto through the per-user
# ledger check). Sourced after tx-e2e-boot.sh; moved verbatim from tx-e2e.sh.
# ---------------------------------------------------------------- scenario 1
step "场景 1(第一档 auto):预览 + 执行,单元应真的起来"
R1="$(mcp_call tx_preview "{\"kind\":\"service\",\"name\":\"$UNIT_AUTO\",\"desired_state\":\"started\"}")"
note "tx_preview → $(json_get "$R1" tier)"
check "场景1:preview 判为 auto" auto "$(json_get "$R1" tier)"
R1B="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_AUTO\",\"desired_state\":\"started\"}")"
note "tx_apply → $(json_get "$R1B" outcome)"
check "场景1:apply 判为 applied" applied "$(json_get "$R1B" outcome)"
if systemctl --user is-active --quiet "$UNIT_AUTO"; then
  check "场景1:单元真的在跑" active active
else
  check "场景1:单元真的在跑" active inactive
fi

# ---------------------------------------------------------------- scenario 2
step "场景 2(第二档 confirm):无条子被拒 → 补条子 → 放行"
R2="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\"}")"
say "R2 原始: $R2"
note "无条子 apply → error=$(json_get "$R2" error) required_scope=$(json_get "$R2" required_scope)"
check "场景2:无条子被拒" grant_required "$(json_get "$R2" error)"
if [ -n "$(json_get "$R2" required_scope)" ]; then
  check "场景2:给出所需范围" yes yes
else
  check "场景2:给出所需范围" yes no
fi
if systemctl --user is-active --quiet "$UNIT_CONFIRM"; then
  check "场景2:被拒后单元没动" untouched moved
else
  check "场景2:被拒后单元没动" untouched untouched
fi

# Grants are signed by a **signer**. Both shapes must be verified:
#   user-signed (no sudo): owner = user, judged by that user's [[signer]] limits (so the table above must list them);
#   root-signed (sudo -i): owner = root (root can always sign, not bound by [[signer]]).
GRANT_RAW="$("$TX_BIN" grant add --scope "systemd:user:restart:$UNIT_CONFIRM" --ttl 10m --count 1 2>&1)"
GRANT_RC=$?
show_raw "$GRANT_RAW" "$GRANT_RC"
GRANT_ID="$(printf '%s' "$GRANT_RAW" | python3 -c "import json,sys;print(json.load(sys.stdin)['id'])" 2>/dev/null)"
note "条子 id = $GRANT_ID"
GRANT_FILE="$(ls -1 "$GRANTS_DIR"/*.json 2>/dev/null | head -1)"
if [ -n "$GRANT_FILE" ]; then
  note "条子文件: $GRANT_FILE"
  ls -l "$GRANT_FILE" >> "$EV"
  OWNER="$(stat -c %U "$GRANT_FILE")"
  check "条子属主=真实发起人" "$(id -un)" "$OWNER"
else
  check "条子签发成功" yes no
fi

# 2a: the system path has no ledger dir yet -> the ledger would fall into the user's HOME -> must fail closed
# The ledger dir must really not exist; otherwise a 1777 dir left by the last run makes the ledger land on the system path
# and this assertion stays green forever without verifying anything.
sudo rm -rf /var/lib/daedalus/tx
R2B="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\",\"grant_id\":\"$GRANT_ID\"}")"
say "R2B 原始: $R2B"
note "账本落 HOME 时 apply → error=$(json_get "$R2B" error)"
check "场景2a:账本落 HOME ⇒ 拒绝执行" grant_usage_failed "$(json_get "$R2B" error)"
if systemctl --user is-active --quiet "$UNIT_CONFIRM"; then
  check "场景2a:被拒后单元没动" untouched moved
else
  check "场景2a:被拒后单元没动" untouched untouched
fi

# 2b: create the system-path ledger dir per tmpfiles -> allow
sudo install -d -m 1777 -o root -g root /var/lib/daedalus/tx
R2C="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\",\"grant_id\":\"$GRANT_ID\"}")"
say "R2C 原始: $R2C"
note "账本在系统路径 apply → outcome=$(json_get "$R2C" outcome) grant_id=$(json_get "$R2C" grant_id)"
check "场景2b:有匹配条子放行" applied "$(json_get "$R2C" outcome)"

# Root-signed grant: owner=root, but "who it is for" must be specified -- a root grant without it works for nobody.
ROOT_FOR_US_RAW="$(sudo env -u SUDO_USER "$TX_BIN" grant add --for "$(id -un)" \
  --scope "systemd:user:restart:$UNIT_CONFIRM" --ttl 10m --count 1 2>&1)"
ROOT_FOR_US_RC=$?
show_raw "$ROOT_FOR_US_RAW" "$ROOT_FOR_US_RC"
check "场景2c:root 签 --for 成功" 0 "$ROOT_FOR_US_RC"
ROOT_FOR_US_ID="$(printf '%s' "$ROOT_FOR_US_RAW" | python3 -c "import json,sys;print(json.load(sys.stdin)['id'])" 2>/dev/null)"
ROOT_GRANT="$GRANTS_DIR/$ROOT_FOR_US_ID.json"
if [ -f "$ROOT_GRANT" ]; then
  check "场景2c:root 签的条子属主=root" root "$(stat -c %U "$ROOT_GRANT")"
  check "场景2c:for_uid 指向本用户" "$(id -u)" "$(jq_file "$ROOT_GRANT" for_uid)"
else
  check "场景2c:root 签的条子属主=root" root none
  check "场景2c:for_uid 指向本用户" "$(id -u)" none
fi

# Root grant with no --for: it would be a node-wide pass, must be rejected on the spot (exit code 2).
NOFOR_RC=0
run "root 不带 --for(应被拒)" sudo env -u SUDO_USER "$TX_BIN" grant add \
  --scope "systemd:user:restart:$UNIT_CONFIRM" --ttl 10m --count 1 || NOFOR_RC=$?
check "场景2c:root 不写 --for 被拒(退出码 2)" 2 "$NOFOR_RC"

# The root grant signed for this user must really work: the most common production signing shape.
R2Y="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\",\"grant_id\":\"$ROOT_FOR_US_ID\"}")"
say "R2Y 原始: $R2Y"
check "场景2c:root 给本用户签的条子放行" applied "$(json_get "$R2Y" outcome)"

# ---------------------------------------------------------------- scenario 2d
step "场景 2d(绑定):给别人签的条子本用户用不了 —— 真机越权的那条路径"
FOREIGN_ID=""
FOREIGN_RAW="$(sudo env -u SUDO_USER "$TX_BIN" grant add --for "$SECOND_USER" \
  --scope "systemd:user:restart:$UNIT_CONFIRM" --ttl 10m --count 1 2>&1)"
FOREIGN_RC=$?
show_raw "$FOREIGN_RAW" "$FOREIGN_RC"
FOREIGN_ID="$(printf '%s' "$FOREIGN_RAW" | python3 -c "import json,sys;print(json.load(sys.stdin)['id'])" 2>/dev/null)"
note "给 $SECOND_USER(uid=$SECOND_UID)签的条子 id = $FOREIGN_ID"
# Stop the unit first: 2c just restarted it, and without stopping it we cannot verify "untouched after rejection".
systemctl --user stop "$UNIT_CONFIRM" >/dev/null 2>&1
R2X="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\",\"grant_id\":\"$FOREIGN_ID\"}")"
say "R2X 原始: $R2X"
check "场景2d:借用别人的条子被拒" grant_for_other_user "$(json_get "$R2X" error)"
if systemctl --user is-active --quiet "$UNIT_CONFIRM"; then
  check "场景2d:被拒后单元没动" stopped moved
else
  check "场景2d:被拒后单元没动" stopped stopped
fi

# ---------------------------------------------------------------- scenario 2e
step "场景 2e(可发现):agent 能自己列出「手上能用哪些条子」"
G_SELF="$(mcp_call tx_grants '{}')"
say "tx_grants(本用户) 原始: $G_SELF"
check "场景2e:清单里的执行者=本用户" "$(id -u)" "$(json_get "$G_SELF" executor.uid)"
SELF_IDS="$(json_get "$G_SELF" grants)"
case "$SELF_IDS" in
  *"\"$ROOT_FOR_US_ID\""*) check "场景2e:本用户可用的条子在清单里" yes yes ;;
  *) check "场景2e:本用户可用的条子在清单里" yes no ;;
esac
if [ -n "$FOREIGN_ID" ]; then
  case "$SELF_IDS" in
    *"\"$FOREIGN_ID\""*) check "场景2e:别人的条子不出现在清单里" yes no ;;
    *) check "场景2e:别人的条子不出现在清单里" yes yes ;;
  esac
fi

# One ledger per person: the second user asks the same server as themselves and sees their own ledger and binding.
if [ -n "$FOREIGN_ID" ]; then
  G_OTHER="$(mcp_call_as "$SECOND_USER" tx_grants '{}')"
  say "tx_grants($SECOND_USER) 原始: $G_OTHER"
  check "场景2f:第二个用户的执行者身份=自己" "$SECOND_UID" "$(json_get "$G_OTHER" executor.uid)"
  OTHER_IDS="$(json_get "$G_OTHER" grants)"
  case "$OTHER_IDS" in
    *"\"$ROOT_FOR_US_ID\""*) check "场景2f:第二个用户看不到本用户的条子" yes no ;;
    *) check "场景2f:第二个用户看不到本用户的条子" yes yes ;;
  esac
  case "$OTHER_IDS" in
    *"\"$FOREIGN_ID\""*) check "场景2f:第二个用户能看到给他签的条子" yes yes ;;
    *) check "场景2f:第二个用户能看到给他签的条子" yes no ;;
  esac
fi

# ---------------------------------------------------------------- scenario 2g
step "场景 2g(正向绑定):root 给第二用户签条子,第二用户在自己的 user 域里执行"
SECOND_GRANT_RAW="$(sudo env -u SUDO_USER "$TX_BIN" grant add --for "$SECOND_USER" \
  --scope "systemd:user:restart:$UNIT_CONFIRM" --ttl 10m --count 1 2>&1)"
SECOND_GRANT_RC=$?
show_raw "$SECOND_GRANT_RAW" "$SECOND_GRANT_RC"
check "场景2g:root 给第二用户签条子成功" 0 "$SECOND_GRANT_RC"
SECOND_GRANT_ID="$(printf '%s' "$SECOND_GRANT_RAW" | python3 -c "import json,sys;print(json.load(sys.stdin)['id'])" 2>/dev/null)"
SECOND_GRANT_FILE="$GRANTS_DIR/$SECOND_GRANT_ID.json"
if [ -f "$SECOND_GRANT_FILE" ]; then
  ls -l "$SECOND_GRANT_FILE" >> "$EV"
  check "场景2g:条子 for_uid=第二用户 uid" "$SECOND_UID" "$(jq_file "$SECOND_GRANT_FILE" for_uid)"
  check "场景2g:条子属主=root" root "$(stat -c %U "$SECOND_GRANT_FILE")"
else
  check "场景2g:条子 for_uid=第二用户 uid" "$SECOND_UID" none
  check "场景2g:条子属主=root" root none
fi
if as_second systemctl --user is-active --quiet "$UNIT_CONFIRM"; then
  note "第二用户域里的 $UNIT_CONFIRM 已经是 active(不是本次执行造成)"
  SECOND_BEFORE=moved
else
  SECOND_BEFORE=inactive
fi
check "场景2g:执行前第二用户域里的单元没在跑" inactive "$SECOND_BEFORE"
R2G="$(mcp_call_as "$SECOND_USER" tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\",\"grant_id\":\"$SECOND_GRANT_ID\"}")"
say "tx_apply($SECOND_USER, 条子) 原始: $R2G"
note "第二用户用条子 apply → outcome=$(json_get "$R2G" outcome) grant_id=$(json_get "$R2G" grant_id)"
check "场景2g:第二用户用给他的条子执行" applied "$(json_get "$R2G" outcome)"
if as_second systemctl --user is-active --quiet "$UNIT_CONFIRM"; then
  check "场景2g:第二用户域里的单元真的起来了" active active
else
  check "场景2g:第二用户域里的单元真的起来了" active inactive
fi
# The same grant is unusable by this user: binding is checked before usage, so even after the grant was consumed
# this user still gets "not for you", not "exhausted".
R2H="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_CONFIRM\",\"desired_state\":\"restarted\",\"grant_id\":\"$SECOND_GRANT_ID\"}")"
say "R2H 原始: $R2H"
check "场景2g:同一张条子本用户用不了" grant_for_other_user "$(json_get "$R2H" error)"

# ---------------------------------------------------------------- scenario 3
step "场景 3(第三档 human):出待办 → 无批准不执行 → 人批准 → 执行一次"
R3="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"restarted\"}")"
say "R3 原始: $R3"
note "human 档 apply → error=$(json_get "$R3" error) tier=$(json_get "$R3" tier) pending_id=$(json_get "$R3" pending_id)"
check "场景3:判为需要人批准" human_approval_required "$(json_get "$R3" error)"
PENDING_ID="$(json_get "$R3" pending_id)"
if systemctl --user is-active --quiet "$UNIT_HUMAN"; then
  check "场景3:未批准不执行" untouched moved
else
  check "场景3:未批准不执行" untouched untouched
fi
PENDING_FILE="$PENDING_DIR/$(id -u)/$PENDING_ID.json"
if [ -n "$PENDING_ID" ] && [ -f "$PENDING_FILE" ]; then
  check "场景3:待办已落盘" yes yes
  PENDING_SHA="$(json_get "$R3" argv_sha256)"
  if [ -z "$PENDING_SHA" ]; then
    PENDING_SHA="$(python3 -c "import json,sys,hashlib;d=json.load(open(sys.argv[1]));print(hashlib.sha256(b'\x00'.join(a.encode() for a in d['argv'])).hexdigest())" "$PENDING_FILE")"
  fi
  note "待办 argv 指纹: $PENDING_SHA"
  run "人批准(带 --expect-sha256)" sudo -i "$TX_BIN" approve "$PENDING_ID" --expect-sha256 "$PENDING_SHA"
  if [ -f "$APPROVALS_DIR/$PENDING_ID.json" ]; then
    check "场景3:批准记录已落盘" yes yes
    ls -l "$APPROVALS_DIR/$PENDING_ID.json" >> "$EV"
  else
    check "场景3:批准记录已落盘" yes no
  fi
  # After approval, argv must exactly match the approved one: changing a parameter must be rejected.
  R3B="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"restarted\"}")"
  note "批准后 apply → outcome=$(json_get "$R3B" outcome)"
  check "场景3:批准后执行" applied "$(json_get "$R3B" outcome)"
  # Approval is one-time: a second use of the same approval must be rejected, and must report "already used" --
  # not be conflated with "approved a different command".
  CONSUMED_MARK="$CONSUMED_DIR/$(id -u)/$PENDING_ID"
  if [ -f "$CONSUMED_MARK" ]; then
    check "场景3:消费标记已落盘" yes yes
    ls -l "$CONSUMED_MARK" >> "$EV"
  else
    check "场景3:消费标记已落盘" yes no
  fi
  R3A="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"restarted\"}")"
  say "R3A 原始: $R3A"
  note "同一份批准第二次使用 → error=$(json_get "$R3A" error)"
  check "场景3:同一份批准第二次使用被拒" approval_consumed "$(json_get "$R3A" error)"
else
  check "场景3:待办已落盘" yes no
fi

# ---------------------------------------------------------------- scenario 3b
step "场景 3b(待办带人):两个用户对同一意图不得撞同一个待办 id"
R3_OTHER="$(mcp_call_as "$SECOND_USER" tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"restarted\"}")"
say "tx_apply($SECOND_USER, human 档) 原始: $R3_OTHER"
OTHER_PENDING="$(json_get "$R3_OTHER" pending_id)"
note "第二用户的待办 id = $OTHER_PENDING;本用户的待办 id = ${PENDING_ID:-}"
if [ -n "$OTHER_PENDING" ] && [ "$OTHER_PENDING" != "${PENDING_ID:-}" ]; then
  check "场景3b:两个用户的待办 id 不撞" yes yes
else
  check "场景3b:两个用户的待办 id 不撞" yes no
fi

# ---------------------------------------------------------------- scenario 3c
step "场景 3c(归属):待办按人分目录、批准记录带请求者、清单按归属显示"
OTHER_FILE="$PENDING_DIR/$SECOND_UID/$OTHER_PENDING.json"
# The second user's pending dir is 0700: the caller cannot even stat files inside, so this check
# must be done by root -- probing as the caller always finds "does not exist".
if sudo test -f "$OTHER_FILE"; then
  check "场景3c:第二用户待办落在自己的 uid 子目录" yes yes
  sudo ls -l "$OTHER_FILE" >> "$EV" 2>&1
else
  check "场景3c:第二用户待办落在自己的 uid 子目录" yes no
fi
if [ -f "$PENDING_FILE" ]; then
  check "场景3c:本用户待办落在自己的 uid 子目录" yes yes
  ls -l "$PENDING_FILE" >> "$EV"
else
  check "场景3c:本用户待办落在自己的 uid 子目录" yes no
fi
# The old layout had pending directly in the root dir: any p-*.json still there means per-user dirs did not take effect.
if [ -n "${PENDING_ID:-}" ] && [ -f "$PENDING_DIR/$PENDING_ID.json" ]; then
  check "场景3c:待办不再落在待办根目录" absent present
else
  check "场景3c:待办不再落在待办根目录" absent absent
fi
# Subdirs must be 0700 and owned by the user: others cannot read them or pre-create same-named files to block placement.
check "场景3c:本用户待办目录 0700 且属主=本人" "700 $(id -un)" \
  "$(stat -c '%a %U' "$PENDING_DIR/$(id -u)" 2>/dev/null || echo missing)"
check "场景3c:第二用户待办目录 0700 且属主=本人" "700 $SECOND_USER" \
  "$(stat -c '%a %U' "$PENDING_DIR/$SECOND_UID" 2>/dev/null || echo missing)"

# Root's cross-dir view: an approver must see all users' requests at once and know who asked for each.
PL_RAW="$(sudo "$TX_BIN" pending list 2>&1)"
PL_RC=$?
show_raw "$PL_RAW" "$PL_RC"
check "场景3c:root pending list 退出码 0" 0 "$PL_RC"
PL_IDS="$(python3 - "$PL_RAW" <<'PY'
import json, sys
try:
    doc = json.loads(sys.argv[1])
except Exception:
    print(""); raise SystemExit(0)
print(" ".join(sorted(e.get("id", "") for e in doc.get("pending", []))))
PY
)"
note "pending list 里的 id: $PL_IDS"
case " $PL_IDS " in
  *" ${PENDING_ID:-<none>} "*) check "场景3c:清单里有本用户的待办" yes yes ;;
  *) check "场景3c:清单里有本用户的待办" yes no ;;
esac
case " $PL_IDS " in
  *" ${OTHER_PENDING:-<none>} "*) check "场景3c:清单里有第二用户的待办" yes yes ;;
  *) check "场景3c:清单里有第二用户的待办" yes no ;;
esac
check "场景3c:清单里本用户待办的 requested_by" "$(id -un)" "$(pl_field "$PL_RAW" "${PENDING_ID:-}" requested_by)"
check "场景3c:清单里本用户待办的 requested_by_uid" "$(id -u)" "$(pl_field "$PL_RAW" "${PENDING_ID:-}" requested_by_uid)"
check "场景3c:清单里第二用户待办的 requested_by" "$SECOND_USER" "$(pl_field "$PL_RAW" "${OTHER_PENDING:-}" requested_by)"
check "场景3c:清单里第二用户待办的 requested_by_uid" "$SECOND_UID" "$(pl_field "$PL_RAW" "${OTHER_PENDING:-}" requested_by_uid)"

# Approve the second user's pending: the approval record must name "whose request was approved"; authority is the pending file owner.
OTHER_SHA="$(pl_field "$PL_RAW" "${OTHER_PENDING:-}" argv_sha256)"
run "人批准第二用户的待办" sudo -i "$TX_BIN" approve "$OTHER_PENDING" --expect-sha256 "$OTHER_SHA"
OTHER_APPROVAL="$APPROVALS_DIR/$OTHER_PENDING.json"
if [ -f "$OTHER_APPROVAL" ]; then
  ls -l "$OTHER_APPROVAL" >> "$EV"
  check "场景3c:批准记录 requested_by_uid=第二用户" "$SECOND_UID" "$(jq_file "$OTHER_APPROVAL" requested_by_uid)"
  check "场景3c:批准记录 requested_by=第二用户账号名" "$SECOND_USER" "$(jq_file "$OTHER_APPROVAL" requested_by)"
else
  check "场景3c:批准记录 requested_by_uid=第二用户" "$SECOND_UID" none
  check "场景3c:批准记录 requested_by=第二用户账号名" "$SECOND_USER" none
fi

# tx_pending lists only one's own: others' pending cannot even be read at the filesystem layer (0700).
TP_OTHER="$(mcp_call_as "$SECOND_USER" tx_pending '{}')"
say "tx_pending($SECOND_USER) 原始: $TP_OTHER"
TP_OTHER_ITEMS="$(json_get "$TP_OTHER" items)"
case "$TP_OTHER_ITEMS" in
  *"${OTHER_PENDING:-<none>}"*) check "场景3c:第二用户 tx_pending 里有自己的待办" yes yes ;;
  *) check "场景3c:第二用户 tx_pending 里有自己的待办" yes no ;;
esac
case "$TP_OTHER_ITEMS" in
  *"${PENDING_ID:-<none>}"*) check "场景3c:第二用户 tx_pending 不含本用户的待办" yes no ;;
  *) check "场景3c:第二用户 tx_pending 不含本用户的待办" yes yes ;;
esac
TP_SELF="$(mcp_call tx_pending '{}')"
say "tx_pending(本用户) 原始: $TP_SELF"
TP_SELF_ITEMS="$(json_get "$TP_SELF" items)"
case "$TP_SELF_ITEMS" in
  *"${PENDING_ID:-<none>}"*) check "场景3c:本用户 tx_pending 里有自己的待办" yes yes ;;
  *) check "场景3c:本用户 tx_pending 里有自己的待办" yes no ;;
esac
case "$TP_SELF_ITEMS" in
  *"${OTHER_PENDING:-<none>}"*) check "场景3c:本用户 tx_pending 不含第二用户的待办" yes no ;;
  *) check "场景3c:本用户 tx_pending 不含第二用户的待办" yes yes ;;
esac

# ---------------------------------------------------------------- scenario 3e
step "场景 3e(正向):第二用户用「批给他的」那份批准执行"
R3E="$(mcp_call_as "$SECOND_USER" tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"restarted\"}")"
say "tx_apply($SECOND_USER, 已批准) 原始: $R3E"
note "第二用户已批准 apply → outcome=$(json_get "$R3E" outcome) approved_by=$(json_get "$R3E" approved_by)"
check "场景3e:第二用户用被批准的待办执行" applied "$(json_get "$R3E" outcome)"
if as_second systemctl --user is-active --quiet "$UNIT_HUMAN"; then
  check "场景3e:第二用户域里的单元真的动了" active active
else
  check "场景3e:第二用户域里的单元真的动了" active inactive
fi

# ---------------------------------------------------------------- scenario 3d
step "场景 3d(参数变了):人批准的是被改写过的 argv,agent 执行时指纹对不上"
# The owner of the pending file can rewrite its whole content before/after human review. What the human sees is the
# argv and fingerprint from `pending show`, so here they approve the **rewritten** entry: the approval record fingerprint
# now refers to another command, and when the agent executes the real intent it must hit a fingerprint mismatch => approval_mismatch, not execute.
R3D="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"stopped\"}")"
P3_ID="$(json_get "$R3D" pending_id)"
P3_FILE="$PENDING_DIR/$(id -u)/$P3_ID.json"
say "tx_apply(stopped) 原始: $R3D"
note "新待办 id = $P3_ID 文件 = $P3_FILE"
check "场景3d:stop 也判为第三档" human "$(json_get "$R3D" tier)"
if [ -n "$P3_ID" ] && [ -f "$P3_FILE" ]; then
  P3_SHA="$(json_get "$R3D" argv_sha256)"
  cp "$P3_FILE" "$SECOND_STAGE/p3-original.json"
  chmod 0644 "$SECOND_STAGE/p3-original.json"
  python3 - "$P3_FILE" <<'PY'
import json, sys
path = sys.argv[1]
with open(path) as fh:
    doc = json.load(fh)
doc["argv"] = ["systemctl", "--user", "restart", "sshd-e2e-other.service"]
with open(path, "w") as fh:
    json.dump(doc, fh, ensure_ascii=False)
PY
  note "待办 argv 已改写为 $(python3 -c "import json,sys;print(json.load(open(sys.argv[1]))['argv'])" "$P3_FILE")"
  P3_SHOW="$(sudo "$TX_BIN" pending show "$P3_ID" 2>&1)"
  show_raw "$P3_SHOW" $?
  TAMPERED_SHA="$(printf '%s' "$P3_SHOW" | python3 -c "import json,sys;print(json.load(sys.stdin).get('argv_sha256',''))" 2>/dev/null)"
  note "人看到的指纹 = $TAMPERED_SHA(原始指纹 = $P3_SHA)"
  run "人批准被改写的那一条" sudo -i "$TX_BIN" approve "$P3_ID" --expect-sha256 "$TAMPERED_SHA"
  R3DM="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"stopped\"}")"
  say "agent 执行时 apply 原始: $R3DM"
  note "agent 执行时 apply → error=$(json_get "$R3DM" error)"
  check "场景3d:参数变了 ⇒ approval_mismatch" approval_mismatch "$(json_get "$R3DM" error)"
  if systemctl --user is-active --quiet "$UNIT_HUMAN"; then
    check "场景3d:指纹不符时不执行" active active
  else
    check "场景3d:指纹不符时不执行" active stopped
  fi
  # Restore the real-intent argv and let the human re-approve with the real fingerprint: the same path is then still usable,
  # proving the red above was "approved a different command", not that the channel is broken.
  cp "$SECOND_STAGE/p3-original.json" "$P3_FILE"
  chmod 0644 "$P3_FILE"
  P3_SHOW_OK="$(sudo "$TX_BIN" pending show "$P3_ID" 2>&1)"
  P3_SHA_OK="$(printf '%s' "$P3_SHOW_OK" | python3 -c "import json,sys;print(json.load(sys.stdin).get('argv_sha256',''))" 2>/dev/null)"
  run "人按真实指纹重批" sudo -i "$TX_BIN" approve "$P3_ID" --expect-sha256 "$P3_SHA_OK"
  R3DO="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"stopped\"}")"
  say "重批后 apply 原始: $R3DO"
  check "场景3d:按真实指纹重批后可用" applied "$(json_get "$R3DO" outcome)"
else
  check "场景3d:参数变了 ⇒ approval_mismatch" approval_mismatch none
fi

# ---------------------------------------------------------------- scenario 3f
step "场景 3f(伪造归属):落在受害者 id 上的待办被批准后,受害者本人不得执行"
# The pending id includes the actor uid, but the filename can be written by hand: someone can place a pending in **their own**
# dir with an id equal to the victim's id. The gate is "requester in the approval record" -- if it was approved for someone else,
# the victim must be rejected when executing, not allowed just because the fingerprint happens to match.
if [ -n "${PENDING_ID:-}" ] && [ -f "$PENDING_DIR/$(id -u)/$PENDING_ID.json" ]; then
  cp "$PENDING_DIR/$(id -u)/$PENDING_ID.json" "$SECOND_STAGE/p1-forged.json"
fi
if [ -f "$SECOND_STAGE/p1-forged.json" ]; then
  chmod 0644 "$SECOND_STAGE/p1-forged.json"
  # The victim's copy was already consumed; move it away first, otherwise the same id appears in two user dirs and
  # root's approve rejects the whole thing as "duplicate = forged" (also correct behavior, but this case would not be verified).
  rm -f "$PENDING_DIR/$(id -u)/$PENDING_ID.json"
  as_second cp "$SECOND_STAGE/p1-forged.json" "$PENDING_DIR/$SECOND_UID/$PENDING_ID.json"
  note "伪造件属主=$(sudo stat -c '%U' "$PENDING_DIR/$SECOND_UID/$PENDING_ID.json" 2>/dev/null || echo missing)"
  P1_SHOW="$(sudo "$TX_BIN" pending show "$PENDING_ID" 2>&1)"
  show_raw "$P1_SHOW" $?
  check "场景3f:root 看到的请求者是第二用户" "$SECOND_UID" \
    "$(printf '%s' "$P1_SHOW" | python3 -c "import json,sys;print(json.load(sys.stdin).get('requested_by_uid',''))" 2>/dev/null)"
  # Human approves the fingerprint they see -- from show output, not a stale script variable.
  P1_SHA="$(printf '%s' "$P1_SHOW" | python3 -c "import json,sys;print(json.load(sys.stdin).get('argv_sha256',''))" 2>/dev/null)"
  run "人把这份伪造待办批了" sudo -i "$TX_BIN" approve "$PENDING_ID" --expect-sha256 "$P1_SHA"
  systemctl --user stop "$UNIT_HUMAN" >/dev/null 2>&1
  R3F="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_HUMAN\",\"desired_state\":\"restarted\"}")"
  say "受害者本人 apply 原始: $R3F"
  note "受害者本人 apply → error=$(json_get "$R3F" error)"
  check "场景3f:批给别人的批准受害者用不了" approval_for_other_user "$(json_get "$R3F" error)"
  if systemctl --user is-active --quiet "$UNIT_HUMAN"; then
    check "场景3f:被拒后单元没动" stopped moved
  else
    check "场景3f:被拒后单元没动" stopped stopped
  fi
else
  check "场景3f:批给别人的批准受害者用不了" approval_for_other_user none
fi

# ---------------------------------------------------------------- scenario 4
step "场景 4(危险名单):命中 policy.toml 的 high_risk_services ⇒ 至少第三档"
R4="$(mcp_call tx_preview "{\"kind\":\"service\",\"name\":\"$UNIT_DANGER\",\"desired_state\":\"started\"}")"
note "危险单元 preview → tier=$(json_get "$R4" tier)"
TIER_DANGER="$(json_get "$R4" tier)"
check "场景4:危险名单降档(至少第三档)" human "$TIER_DANGER"

# ---------------------------------------------------------------- scenario 5
step "场景 5(拒绝信息可区分):四类拒绝各给不同理由"
R5="$(mcp_call tx_apply "{\"kind\":\"service\",\"name\":\"$UNIT_DANGER\",\"desired_state\":\"stopped\"}")"
note "危险单元 apply → error=$(json_get "$R5" error)"
if [ -n "$(json_get "$R5" error)" ]; then check "场景5:拒绝带可区分码" yes yes; else check "场景5:拒绝带可区分码" yes no; fi

# ---------------------------------------------------------------- scenario 6
step "场景 6(每人一本账):两个用户各有一本用量账本"
LEDGER_SELF="/var/lib/daedalus/tx/usage-$(id -u).jsonl"
LEDGER_OTHER="/var/lib/daedalus/tx/usage-$SECOND_UID.jsonl"
if [ -f "$LEDGER_SELF" ]; then
  check "场景6:本用户的账本存在" yes yes
  ls -l "$LEDGER_SELF" >> "$EV"
  check "场景6:本用户账本属主=本人" "$(id -un)" "$(stat -c %U "$LEDGER_SELF")"
else
  check "场景6:本用户的账本存在" yes no
fi
if [ -f "$LEDGER_OTHER" ]; then
  check "场景6:第二用户的账本存在" yes yes
  ls -l "$LEDGER_OTHER" >> "$EV"
  check "场景6:第二用户账本属主=第二用户" "$SECOND_USER" "$(stat -c %U "$LEDGER_OTHER")"
  # The ledger is a 0600 private file: reading it needs root (or the owner). Reading as the caller gets EACCES,
  # turning "whose grant the ledger records" into a meaningless red.
  check "场景6:第二用户账本记的是他自己的条子" yes \
    "$(sudo python3 - "$LEDGER_OTHER" "$SECOND_GRANT_ID" <<'PY'
import json, sys
path, gid = sys.argv[1], sys.argv[2]
hit = False
for line in open(path, encoding="utf-8"):
    line = line.strip()
    if not line:
        continue
    try:
        hit = hit or json.loads(line).get("grant_id") == gid
    except Exception:
        continue
print("yes" if hit else "no")
PY
)"
else
  check "场景6:第二用户的账本存在" yes no
fi
# Two users in tier 2 use different files: names split by uid, each owns their ledger.
if [ -f "$LEDGER_SELF" ] && [ -f "$LEDGER_OTHER" ]; then
  if [ "$LEDGER_SELF" = "$LEDGER_OTHER" ]; then
    check "场景6:两本账本不是同一个文件" two one
  else
    check "场景6:两本账本不是同一个文件" two two
  fi
fi
