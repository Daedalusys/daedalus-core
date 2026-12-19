#!/usr/bin/env bash
# shellcheck shell=bash
# Real-machine preparation for tests/mcp/tx-e2e.sh: preflight, /run/daedalus
# dirs, second user session, autonomy table and test units. Sourced after
# tx-e2e-lib.sh; moved verbatim from tx-e2e.sh.
# ---------------------------------------------------------------- preflight
step "preflight:环境能力"
note "uid=$(id -u) user=$(id -un) systemd=$(systemctl --version | head -1)"
if systemctl --user list-units >/dev/null 2>&1; then
  note "systemctl --user 可用(有活着的用户会话)"
  check "preflight:systemctl --user" ok ok
else
  check "preflight:systemctl --user" ok unavailable
  say "用户会话不可用 ⇒ systemctl --user 无处可去,后续场景无法验真"
  finish
  exit 1
fi
if sudo -n true 2>/dev/null; then
  note "sudo 免密可用"
else
  say "sudo 不可免密 ⇒ 签发/批准/目录这些 root 侧动作验不了"
fi

# ---------------------------------------------------------------- 目录与身份
step "准备:/run/daedalus 目录与签发者组"
sudo install -d -m 0755 -o root -g root /run/daedalus
sudo getent group daedalus-signers >/dev/null 2>&1 || sudo groupadd -f daedalus-signers
sudo install -d -m 1775 -o root -g daedalus-signers "$GRANTS_DIR"
# 待办根目录 1777(粘滞位,同 /tmp 语义):每个用户在里面建自己的 <uid> 子目录。
sudo install -d -m 1777 -o root -g root "$PENDING_DIR"
sudo install -d -m 0755 -o root -g root "$APPROVALS_DIR"
# 消费标记的父目录也必须由部署建出来且对所有用户可写:插件要在里面建自己的
# <uid> 子目录,父目录缺失时第三档会 fail-closed(状态变成"批准用过但执行不了")。
sudo install -d -m 1777 -o root -g root "$CONSUMED_DIR"
sudo usermod -aG daedalus-signers "$(id -un)" 2>/dev/null || true

# ---------------------------------------------------------------- 第二用户
step "准备:第二个用户(真用户 + 真会话)"
if ! getent passwd "$SECOND_USER" >/dev/null 2>&1; then
  # 家目录与 login shell 都要:user manager 要在家目录里读单元文件与写状态。
  sudo useradd -m -s /bin/bash "$SECOND_USER" && SECOND_CREATED=1
fi
SECOND_UID="$(id -u "$SECOND_USER" 2>/dev/null || true)"
if [ -z "$SECOND_UID" ]; then
  check "准备:第二用户就位" yes no
  finish
  exit 1
fi
SECOND_HOME_DIR="$(getent passwd "$SECOND_USER" | cut -d: -f6)"
[ -n "$SECOND_HOME_DIR" ] || SECOND_HOME_DIR="/home/$SECOND_USER"
SECOND_RUNTIME_DIR="/run/user/$SECOND_UID"
SECOND_BUS="unix:path=$SECOND_RUNTIME_DIR/bus"
note "第二用户: $SECOND_USER(uid=$SECOND_UID home=$SECOND_HOME_DIR)"

# linger 让 user manager 在没有登录会话时也活着 —— 这是「第二个用户真的有自己
# 一条 user bus」的前提。只在本次创建的用户上打开,既有用户一律不动。
if [ "$SECOND_CREATED" = 1 ]; then
  run "打开第二用户的 linger" sudo loginctl enable-linger "$SECOND_USER" || true
fi
# 既有会话就复用;没有就把 user manager 起起来(不动用户本身)。
sudo -n systemctl start "user@$SECOND_UID.service" >/dev/null 2>&1 || true
SESSION_OK=no
for _ in $(seq 1 30); do
  # 判定必须**以第二用户身份**做:/run/user/<uid> 是 0700,调用者连 stat 那个
  # socket 都会被拒 —— 用调用者的身份探,永远探不到自己刚起的会话。
  if as_second test -S "$SECOND_RUNTIME_DIR/bus" &&
     as_second systemctl --user show-environment >/dev/null 2>&1; then
    SESSION_OK=yes
    break
  fi
  sleep 1
done
check "准备:第二用户的 user bus 可用" yes "$SESSION_OK"
if [ "$SECOND_CREATED" = 1 ]; then
  check "准备:第二用户 Linger=yes" "Linger=yes" \
    "$(loginctl show-user "$SECOND_USER" 2>/dev/null | grep -m1 '^Linger=' || echo missing)"
fi
if [ "$SESSION_OK" != yes ]; then
  say "第二用户没有可用的 user 会话 ⇒ 待办分目录/批准归属/账本分册这些场景无法验真"
  cleanup_second_user
  finish
  exit 1
fi

# 目标用户进不了调用者的家目录(0700),所以客户端与二进制要另放一份世界可读的。
SECOND_STAGE="${TMPDIR:-/tmp}/daedalus-e2e-second-stage"
rm -rf "$SECOND_STAGE"
mkdir -p "$SECOND_STAGE"
cp "$CLIENT" "$SECOND_STAGE/tx-e2e-client.py"
cp "$MCP_BIN" "$SECOND_STAGE/daedalus-tx-mcp"
chmod 0644 "$SECOND_STAGE/tx-e2e-client.py"
chmod 0755 "$SECOND_STAGE/daedalus-tx-mcp" "$SECOND_STAGE"
# 策略文件也要放到世界可读的位置:目标用户连调用者家目录都进不去,
# 给它原路径等于让它读不到策略、直接拒启。
if [ -n "$POLICY" ]; then
  cp "$POLICY" "$SECOND_STAGE/policy.toml"
  chmod 0644 "$SECOND_STAGE/policy.toml"
fi

# 上一次跑留下的待办/批准/条子/消费标记会污染本次判定(批准在有效期内仍会被认;
# 消费标记会让"第一次使用"直接变成已消费)—— 全清,包括其他用户的子目录。
sudo rm -rf "$PENDING_DIR"/* "$CONSUMED_DIR"/* 2>/dev/null || true
sudo rm -f "$APPROVALS_DIR"/*.json "$GRANTS_DIR"/*.json 2>/dev/null || true
ls -ld /run/daedalus "$GRANTS_DIR" "$PENDING_DIR" "$APPROVALS_DIR" "$CONSUMED_DIR" >> "$EV"

# ---------------------------------------------------------------- 档位表
step "准备:档位表 $AUTONOMY_PATH"
sudo install -d -m 0755 -o root -g root /etc/daedalus
TMP_AUTO="$(mktemp)"
cat > "$TMP_AUTO" <<EOF
# 真机 E2E 档位表 —— 三个测试单元各走一档。
[[rule]]
scope = "systemd:user:start:$UNIT_AUTO"
tier = "auto"

[[rule]]
scope = "systemd:user:restart:$UNIT_CONFIRM"
tier = "confirm"

[[rule]]
scope = "systemd:user:restart:$UNIT_HUMAN"
tier = "human"

# stop 在 SDK 的默认表里是第二档;本轮"参数变了"那条断言要在第三档上验,
# 所以显式把它也定成第三档(E2E 自己的档位表,不涉及产品默认值)。
[[rule]]
scope = "systemd:user:stop:$UNIT_HUMAN"
tier = "human"

# 非 root 签发者:范围/时长/次数都有上限(超出即拒)。
[[signer]]
user = "$(id -un)"
max_scope = ["systemd:user:restart:$UNIT_CONFIRM"]
max_ttl = "1h"
max_uses = 5
EOF
sudo install -m 0644 -o root -g root "$TMP_AUTO" "$AUTONOMY_PATH"
rm -f "$TMP_AUTO"
note "档位表已装: auto=$UNIT_AUTO / confirm=$UNIT_CONFIRM / human=$UNIT_HUMAN"

# ---------------------------------------------------------------- 测试单元
step "准备:用户域测试单元(两个用户各自的 user 域)"
write_unit() { # write_unit <目录> <文件名>
  cat > "$1/$2" <<'EOF'
[Unit]
Description=Daedalus tx E2E 测试单元

[Service]
Type=simple
ExecStart=/usr/bin/sleep infinity

[Install]
WantedBy=default.target
EOF
}
UNIT_DIR="$HOME/.config/systemd/user"
mkdir -p "$UNIT_DIR"
for u in "$UNIT_AUTO" "$UNIT_CONFIRM" "$UNIT_HUMAN"; do
  write_unit "$UNIT_DIR" "$u"
done
systemctl --user daemon-reload
for u in "$UNIT_AUTO" "$UNIT_CONFIRM" "$UNIT_HUMAN"; do
  systemctl --user enable "$u" >/dev/null 2>&1
  systemctl --user stop "$u" >/dev/null 2>&1
done
systemctl --user list-unit-files "$UNIT_PREFIX*" --no-pager >> "$EV" 2>&1

# 第二用户同一套单元名:作用域只到单元名,不含用户名,所以两个 user 域里同名单元
# 走同一条档位规则 —— 这样才验得到「同一意图在两个用户下是两件事」。
SECOND_UNIT_DIR="$SECOND_HOME_DIR/.config/systemd/user"
sudo install -d -m 0755 -o "$SECOND_USER" -g "$SECOND_USER" "$SECOND_UNIT_DIR"
for u in "$UNIT_CONFIRM" "$UNIT_HUMAN"; do
  sudo tee "$SECOND_UNIT_DIR/$u" >/dev/null <<'EOF'
[Unit]
Description=Daedalus tx E2E 测试单元

[Service]
Type=simple
ExecStart=/usr/bin/sleep infinity

[Install]
WantedBy=default.target
EOF
  sudo chown "$SECOND_USER:$SECOND_USER" "$SECOND_UNIT_DIR/$u"
  sudo chmod 0644 "$SECOND_UNIT_DIR/$u"
done
as_second systemctl --user daemon-reload
for u in "$UNIT_CONFIRM" "$UNIT_HUMAN"; do
  as_second systemctl --user enable "$u" >/dev/null 2>&1
  as_second systemctl --user stop "$u" >/dev/null 2>&1
done
as_second systemctl --user list-unit-files "$UNIT_PREFIX*" --no-pager >> "$EV" 2>&1
