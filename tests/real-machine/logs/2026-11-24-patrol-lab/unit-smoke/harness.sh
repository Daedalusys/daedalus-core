#!/bin/bash
# Smoke-test daedalus-patrol.service semantics (StateDirectory / UMask / ExecStartPre chain /
# BindReadOnlyPaths / LoadCredential) on the lab guest (real systemd 252 + root).
# The shadow unit's [Unit] and [Service] sections match the real unit line for line; only ExecStart
# is replaced by a probe (the lab image has no opencode and no daedalus-patrol binary).
set -u

UNIT=patrol-unit-smoke

mkdir -p /etc/credstore
printf 'smoke-user' > /etc/credstore/smtp-username
printf 'smoke-pass' > /etc/credstore/smtp-password
chmod 600 /etc/credstore/smtp-username /etc/credstore/smtp-password

cat > /usr/local/bin/patrol-probe <<'PROBEEOF'
#!/bin/sh
# Emulates the AI client: creates the data dir under HOME, writes logs/session DB, and reads the host's read-only config.
set -u
echo "uid=$(id -u) umask=$(umask) HOME=$HOME"
mkdir -p "$HOME/.local/share/opencode/log"
echo "probe" > "$HOME/.local/share/opencode/log/2026-11-25.log"
echo "db"    > "$HOME/.local/share/opencode/storage.db"
echo "--- credentials (LoadCredential) ---"
ls -l "$CREDENTIALS_DIRECTORY" 2>&1
echo "--- modes ---"
stat -c '%a %U:%G %n' \
    /var/lib/daedalus-patrol /var/lib/daedalus-patrol/home \
    "$HOME/.local/share/opencode" \
    "$HOME/.local/share/opencode/log" "$HOME/.local/share/opencode/log/2026-11-25.log" \
    "$HOME/.local/share/opencode/storage.db" 2>&1
if [ -f "$HOME/.local/share/opencode/auth.json" ]; then
    stat -c '%a %n' "$HOME/.local/share/opencode/auth.json"
else
    echo "auth.json=absent"
fi
echo "--- bind target exists? ---"
ls -d "$HOME/.config/opencode" 2>&1
echo "--- host config through the read-only bind ---"
stat -c '%a %U:%G %n' "$HOME/.config/opencode/opencode.json" 2>&1
cat "$HOME/.config/opencode/opencode.json" 2>&1
echo "--- mount table ---"
findmnt -T "$HOME/.config/opencode" 2>&1 | head -4
echo "--- state dir writable (fleet sentinel) ---"
touch /var/lib/daedalus/.smoke-sentinel && echo "state_rw=yes" || echo "state_rw=no"
rm -f /var/lib/daedalus/.smoke-sentinel
echo "--- host config NOT writable through the bind ---"
touch "$HOME/.config/opencode/.smoke-probe" 2>/dev/null && echo "bind_rw=yes" || echo "bind_rw=no"
touch /root/.config/opencode/.smoke-probe 2>/dev/null && echo "hostpath_rw=yes" || echo "hostpath_rw=no"
echo "--- leftover from the previous round ---"
cat "$HOME/.local/share/opencode/log/stale.log" 2>&1 || true
echo "probe done"
PROBEEOF
chmod 0755 /usr/local/bin/patrol-probe

cat > /etc/systemd/system/$UNIT.service <<'UNITEOF'
[Unit]
Description=Daedalus 巡检 unit smoke (mirror of daedalus-patrol.service)
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
EnvironmentFile=-/etc/daedalus/patrol.env
Environment=PATH=/root/.local/bin:/root/.bun/bin:/usr/local/bin:/usr/bin:/bin
Environment=HOME=/var/lib/daedalus-patrol/home
StateDirectory=daedalus-patrol daedalus
UMask=0077
ExecStartPre=/bin/install -d -m 0700 /var/lib/daedalus-patrol/home
ExecStartPre=/bin/rm -rf /var/lib/daedalus-patrol/home/.local/share/opencode
ExecStartPre=/bin/mkdir -p /var/lib/daedalus-patrol/home/.config /var/lib/daedalus-patrol/home/.local/share/opencode
BindReadOnlyPaths=-/root/.config/opencode:/var/lib/daedalus-patrol/home/.config/opencode
ExecStartPre=/bin/sh -c 'if [ -f /root/.local/share/opencode/auth.json ]; then /bin/cp -f /root/.local/share/opencode/auth.json /var/lib/daedalus-patrol/home/.local/share/opencode/auth.json || exit 1; /bin/chmod 600 /var/lib/daedalus-patrol/home/.local/share/opencode/auth.json; fi'
LoadCredential=smtp-username:/etc/credstore/smtp-username
LoadCredential=smtp-password:/etc/credstore/smtp-password
TimeoutStartSec=15min
TimeoutStopSec=30s
ProtectSystem=strict
ProtectHome=read-only
PrivateTmp=yes
NoNewPrivileges=yes
ProtectControlGroups=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
RestrictSUIDSGID=yes
LockPersonality=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources @obsolete
ExecStart=/usr/local/bin/patrol-probe
UNITEOF
systemctl daemon-reload

# Print only this round's new journal lines: slice by line count, not --since (which is only
# second-granular and would count the previous round's tail into this round).
run() {   # run <tag> <description>
    local tag=$1 desc=$2 before
    echo "########## $tag: $desc ##########"
    systemctl reset-failed $UNIT.service 2>/dev/null
    before=$(journalctl -u $UNIT.service --no-pager -o cat 2>/dev/null | wc -l)
    systemctl start $UNIT.service
    echo "start_exit=$?"
    systemctl show $UNIT.service -p Result -p ExecMainStatus -p StateDirectory \
        -p UMask -p ProtectSystem -p ProtectHome -p BindReadOnlyPaths
    echo "--- journal (this invocation only) ---"
    journalctl -u $UNIT.service --no-pager -o cat 2>/dev/null | tail -n +$((before + 1))
    echo
}

# A: host has no opencode config dir (bind source missing, `-` prefix skips, home not pre-created by systemd either)
if [ -e /root/.config/opencode ]; then mv /root/.config/opencode /root/.config/opencode.smoke-bak; fi
rm -rf /var/lib/daedalus-patrol
run A "host has NO /root/.config/opencode (bind source missing)"

# B: host has config + auth.json; data dir pre-seeded with previous-round leftovers, verify per-round rebuild
mkdir -p /root/.config/opencode
printf '{"marker":"host-config"}\n' > /root/.config/opencode/opencode.json
mkdir -p /root/.local/share/opencode
printf '{"smoke":{"type":"api","key":"sk-smoke-FAKE"}}\n' > /root/.local/share/opencode/auth.json
chmod 600 /root/.local/share/opencode/auth.json
mkdir -p /var/lib/daedalus-patrol/home/.local/share/opencode/log
echo "stale-from-previous-round" > /var/lib/daedalus-patrol/home/.local/share/opencode/log/stale.log
run B "host HAS config + auth.json, data dir has leftovers"

# C: credential copy fragment (fragment level, not unit level -- creating ENOSPC/EACCES is out of lab scope)
echo "########## C: auth.json copy fragment ##########"
mkdir -p /root/.local/share/opencode
printf '{}\n' > /root/.local/share/opencode/auth.json
/bin/sh -c 'if [ -f /root/.local/share/opencode/auth.json ]; then /bin/cp -f /root/.local/share/opencode/auth.json /proc/daedalus-patrol/auth.json || exit 1; fi' 2>/dev/null
echo "cp_failure_exit=$?  (期望非 0:复制失败要让单元失败)"
rm -f /root/.local/share/opencode/auth.json
/bin/sh -c 'if [ -f /root/.local/share/opencode/auth.json ]; then /bin/cp -f /root/.local/share/opencode/auth.json /var/lib/daedalus-patrol/home/.local/share/opencode/auth.json || exit 1; fi'
echo "cp_source_missing_exit=$?  (期望 0:用内联 provider 凭据的部署没有 auth.json)"
echo

# Cleanup
systemctl stop $UNIT.service 2>/dev/null
rm -f /etc/systemd/system/$UNIT.service /usr/local/bin/patrol-probe
rm -rf /etc/credstore /root/.config/opencode /root/.local/share/opencode/auth.json /var/lib/daedalus-patrol
systemctl daemon-reload
if [ -e /root/.config/opencode.smoke-bak ]; then mv /root/.config/opencode.smoke-bak /root/.config/opencode; fi
echo "=== cleanup done ==="
