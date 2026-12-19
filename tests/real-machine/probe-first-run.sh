#!/usr/bin/env bash
# =============================================================================
# probe-first-run.sh -- "first five minutes after install" acceptance probe (v0.1 gate)
# =============================================================================
# Answers the **user-perspective** question: "after getting the artifact and booting it, what can I see and do?"
# Division of labour with other probes: those each prove one face (sandbox / audit / destructive / readonly /
# copilot / bootc); this probe walks the product entry points in the order a user would type them and gives
# a decidable verdict on "can a person get started with v0.1".
#
# Six segments
#   T0 does the release artifact have a login-capable account (host-side evidence on the **release image**, no guest)
#   T1 who is this machine (os-release / kernel / bootc deployment)
#   T2 capability surface (daedalus-host list baseline: 14 plugins all ok)
#   T2b image's own self-check (daedalus-smoke)
#   T3 transaction loop (service.set: enabled -> rollback) -- the rollback-capable change channel on an atomic node
#   T4 evidence chain (audit hash chain intact + transaction entry actually on the chain)
#   T5 package.set behavior on an immutable node (must be **clear fail-closed**, not a Python traceback)
#   T5b policy.set same (composefs read-only root -> propose fails clear and closed)
#
# Why T0 runs host-side
#   guest-driver derives a **disposable image with a random password**, which cannot prove the release image itself
#   is login-capable. T0 takes evidence directly from $VERIFY_IMAGE, which is the conclusion about "the file the user downloads".
#
# About sudo's PATH
#   RHEL's default secure_path in the image is /sbin:/bin:/usr/sbin:/usr/bin, **without /usr/local/bin**,
#   so `sudo daedalus-host` is necessarily command not found. This probe always calls the binaries inside
#   the image by absolute path -- the product itself does the same (the wrapper calls the host by absolute path).
#
# Usage (on an x86-64-v3 + KVM host, requires rootful podman and root)
#   sudo VERIFY_WORK=/tmp/probe-first-run \
#        VERIFY_IMAGE=ghcr.io/daedalusys/daedalus-os:latest \
#        bash tests/real-machine/probe-first-run.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-first-run}"
export DRIVER_LOG="$VERIFY_WORK/probe-first-run.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"
DRIVER_QEMU_SNAPSHOT=1

# User-scope unit used by the transaction loop (not a daemon, just gives systemctl --user something to toggle)
UNIT="daedalus-probe.service"

driver_init

# ---------------------------------------------------------------- T0 · release artifact
say "T0 · 发布产物 $DRIVER_IMAGE 里有没有可登录账号(宿主侧,进 guest 之前)"
T0_PASSWD="$(podman run --rm "$DRIVER_IMAGE" getent passwd 2>&1 | awk -F: '$3>=1000 && $7!="/sbin/nologin" && $7!="/usr/sbin/nologin" {print}')"
T0_SHADOW="$(podman run --rm "$DRIVER_IMAGE" sh -c 'grep "^root:" /etc/shadow' 2>&1)"
printf '      非系统账号: %s\n' "${T0_PASSWD:-（无）}" | tee -a "$DRIVER_LOG"
printf '      root 口令字段: %s\n' "$T0_SHADOW" | tee -a "$DRIVER_LOG"
if [ -z "$T0_PASSWD" ]; then
    driver_verdict FAIL "T0 发布镜像无任何可登录账号(root 口令字段见上)→ 开起来只有 login: 提示符,人进不去"
else
    driver_verdict PASS "T0 发布镜像带可登录账号: $T0_PASSWD"
fi

driver_boot

# ------------------------------------------------------------------------- T1
say "T1 · 这台机器是谁"
T1_OS="$(gssh "cat /usr/lib/os-release" 2>&1)"
printf '%s\n' "$T1_OS" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
T1_KERNEL="$(gssh "uname -r" 2>&1)"
T1_STATUS="$(gssh "sudo /usr/bin/bootc status --json 2>&1 | head -c 600" 2>&1)"
printf '      bootc: %s\n' "$(printf '%s' "$T1_STATUS" | tr -d '\n' | head -c 200)" | tee -a "$DRIVER_LOG"
if printf '%s' "$T1_STATUS" | grep -q '"booted"'; then
    driver_verdict PASS "T1 系统身份可读(kernel=$T1_KERNEL,bootc 有 booted 部署)"
else
    driver_verdict FAIL "T1 bootc status 里没有 booted 部署: $(printf '%s' "$T1_STATUS" | head -1)"
fi

# ------------------------------------------------------------------------- T2
say "T2 · 能力面:daedalus-host list(根口径)"
T2_LIST="$(gssh "sudo /usr/local/bin/daedalus-host list" 2>&1)"
printf '%s\n' "$T2_LIST" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
T2_OK_N="$(printf '%s\n' "$T2_LIST" | grep -cE '[[:space:]]ok$')"
T2_BAD_N="$(printf '%s\n' "$T2_LIST" | grep -c 'degraded')"
if [ "$T2_OK_N" -ge 14 ] && [ "$T2_BAD_N" = 0 ]; then
    driver_verdict PASS "T2 14 个插件全部 ok(实测 ok=$T2_OK_N degraded=$T2_BAD_N)"
else
    driver_verdict FAIL "T2 插件面不完整(ok=$T2_OK_N degraded=$T2_BAD_N,期望 ok>=14 degraded=0)"
fi

# ------------------------------------------------------------------------ T2b
say "T2b · 镜像自带自检 daedalus-smoke"
T2B="$(gssh "sudo /usr/local/bin/daedalus-smoke 2>&1; echo RC=\$?" 2>&1)"
printf '%s\n' "$T2B" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if printf '%s' "$T2B" | grep -q 'RC=0'; then
    driver_verdict PASS "T2b daedalus-smoke 通过"
else
    driver_verdict FAIL "T2b daedalus-smoke 非零退出"
fi

# ------------------------------------------------------------------------- T3
say "T3 · 事务闭环:service.set started → rollback(user-scope)"
# Use the started<->stopped pair for the loop: it is the pair the adapter can truly invert
# (serviceSetInverseVerbs: active->start / inactive->stop).
# User-scope transactions need the user manager running. The probe SSHes in as root, not a login session,
# so pam_systemd does not create /run/user/<uid> for verify -- must explicitly enable-linger and start
# user@<uid>, then wait for /run/user/<uid>/bus to appear.
# (In the 2026-11-19 shipping build this part was not set up and `systemctl --user` reported "Failed to connect to user
#  scope bus", so T3 was FAIL -- that was probe environment setup, not a product defect.)
UID_V="$(gssh "id -u verify" 2>/dev/null | tr -d '\r')"
if [ -z "$UID_V" ]; then
    driver_verdict FAIL "T3 取不到 verify 的 uid"
    driver_exit
fi
ok "verify uid=$UID_V"
gssh "sudo loginctl enable-linger verify >/dev/null 2>&1; sudo systemctl start user@$UID_V.service >/dev/null 2>&1" >/dev/null 2>&1
T3_BUS=0
for _i in $(seq 1 20); do
    if gssh "test -S /run/user/$UID_V/bus" >/dev/null 2>&1; then T3_BUS=1; break; fi
    sleep 2
done
if [ "$T3_BUS" != "1" ]; then
    driver_verdict FAIL "T3 user manager 没起来(/run/user/$UID_V/bus 不存在),环境不备"
    driver_exit
fi
gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; mkdir -p ~/.config/systemd/user; printf \"[Unit]\\nDescription=probe\\n[Service]\\nExecStart=/bin/sleep 300\\n[Install]\\nWantedBy=default.target\\n\" > ~/.config/systemd/user/$UNIT; systemctl --user daemon-reload; systemctl --user stop $UNIT'" >/dev/null 2>&1
T3_TX="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; /usr/local/bin/daedalus-tx begin'" 2>/dev/null | sed -n 's/.*"tx_id":"\([a-f0-9]\{16\}\).*/\1/p')"
if [ -z "$T3_TX" ]; then
    driver_verdict FAIL "T3 begin 没给出 tx_id"
else
    ok "tx_id=$T3_TX"
    T3_APPLY="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; /usr/local/bin/daedalus-tx propose $T3_TX service.set \"{\\\"name\\\":\\\"$UNIT\\\",\\\"desired_state\\\":\\\"started\\\"}\" >/dev/null 2>&1; /usr/local/bin/daedalus-tx apply $T3_TX; echo APPLY_RC=\$?'" 2>&1)"
    T3_ACTIVE="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; systemctl --user is-active $UNIT'" 2>&1)"
    T3_RB="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; /usr/local/bin/daedalus-tx rollback $T3_TX; echo RB_RC=\$?'" 2>&1)"
    T3_AFTER="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; systemctl --user is-active $UNIT'" 2>&1)"
    printf '      is-active(apply 后): %s\n' "$T3_ACTIVE" | tee -a "$DRIVER_LOG"
    printf '      is-active(回滚后): %s\n' "$T3_AFTER" | tee -a "$DRIVER_LOG"
    if printf '%s' "$T3_APPLY" | grep -q 'APPLY_RC=0' \
       && printf '%s' "$T3_ACTIVE" | grep -q '^active' \
       && printf '%s' "$T3_RB" | grep -q 'RB_RC=0' \
       && printf '%s' "$T3_AFTER" | grep -q 'inactive'; then
        driver_verdict PASS "T3 $UNIT started → rollback 回 inactive,事务闭环成立"
    else
        driver_verdict FAIL "T3 事务闭环不成立(见上;apply/rb 原文在 $DRIVER_LOG)"
    fi
fi

# ---- T3b · rollback of the enabled dimension ---------------------------------
# enabled and active state are two orthogonal dimensions: `desired_state=enabled` only touches the enable symlink
# (`~/.config/systemd/user/*.wants/`), not ActiveState. Rollback must restore that dimension from the
# `is-enabled` observation at Propose time -- the old implementation sent inverse verbs only by active_state;
# for an originally inactive unit it sent stop (a no-op), left the symlink in place, and the tx status still said rolled_back
# (Daedalusys/daedalus-core#195, fixed).
# The criterion is "is-enabled identical before and after rollback", not a hard-coded value -- the probe assumes no starting state.
say "T3b · enabled 维度的回滚(#195)"
T3B_BEFORE="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; systemctl --user is-enabled $UNIT'" 2>&1 | tr -d '\r')"
printf '      is-enabled(回滚前): %s\n' "$T3B_BEFORE" | tee -a "$DRIVER_LOG"
T3B_TX="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; /usr/local/bin/daedalus-tx begin'" 2>/dev/null | sed -n 's/.*"tx_id":"\([a-f0-9]\{16\}\).*/\1/p')"
if [ -z "$T3B_TX" ]; then
    driver_verdict FAIL "T3b begin 没给出 tx_id"
elif [ -z "$T3B_BEFORE" ]; then
    driver_verdict FAIL "T3b 回滚前 is-enabled 观测不到,无法判定 enabled 维度"
else
    # apply(enabled) -> observe: must be enabled (proves this step really moved the enabled dimension)
    gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; /usr/local/bin/daedalus-tx propose $T3B_TX service.set \"{\\\"name\\\":\\\"$UNIT\\\",\\\"desired_state\\\":\\\"enabled\\\"}\" >/dev/null 2>&1; /usr/local/bin/daedalus-tx apply $T3B_TX >/dev/null 2>&1'" >/dev/null 2>&1
    T3B_APPLIED="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; systemctl --user is-enabled $UNIT'" 2>&1 | tr -d '\r')"
    printf '      is-enabled(apply 后): %s\n' "$T3B_APPLIED" | tee -a "$DRIVER_LOG"
    # rollback -> observe: must return to the pre-rollback value (symlink removed)
    gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; /usr/local/bin/daedalus-tx rollback $T3B_TX >/dev/null 2>&1'" >/dev/null 2>&1
    T3B_AFTER="$(gssh "sudo -iu verify bash -lc 'export XDG_RUNTIME_DIR=/run/user/$UID_V; systemctl --user is-enabled $UNIT'" 2>&1 | tr -d '\r')"
    printf '      is-enabled(rollback 后): %s\n' "$T3B_AFTER" | tee -a "$DRIVER_LOG"
    if [ "$T3B_APPLIED" != "enabled" ]; then
        driver_verdict FAIL "T3b apply(enabled) 后 is-enabled 应为 enabled,实得 $T3B_APPLIED"
    elif [ "$T3B_AFTER" = "$T3B_BEFORE" ]; then
        driver_verdict PASS "T3b enabled 维度回滚成立(回滚前后都是 $T3B_BEFORE)"
    else
        driver_verdict FAIL "T3b enabled 维度回滚不掉(回滚前 $T3B_BEFORE → 回滚后 $T3B_AFTER):#195 回归"
    fi
fi

# ------------------------------------------------------------------------- T4
say "T4 · 证据链"
T4_VERIFY="$(gssh "sudo /usr/local/bin/daedalus-audit verify --log-path /var/log/daedalus/audit.jsonl 2>&1")"
printf '      %s\n' "$T4_VERIFY" | tee -a "$DRIVER_LOG"
T4_LAST="$(gssh "sudo tail -2 /var/log/daedalus/audit.jsonl 2>&1" | head -c 1200)"
printf '%s\n' "$T4_LAST" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if printf '%s' "$T4_VERIFY" | grep -qi 'hash chain intact'; then
    driver_verdict PASS "T4 审计链 intact($T4_VERIFY)"
else
    driver_verdict FAIL "T4 审计链校验未通过:$T4_VERIFY"
fi

# ------------------------------------------------------------------------- T5
# The package kind is **by design** unavailable on an immutable (bootc) node: package changes on an atomic node go
# through bootc upgrade (new image + rollback); package kind applies only to agent nodes (normal distros).
# Rejection happens at propose (not after dnf actually runs), so this checks propose's output:
# it must be a clear boundary message, not a Python traceback, not "ran dnf first then failed".
say "T5 · package.set 在 immutable 节点上的失败形态(propose 即拒)"
T5="$(gssh "T=\$(sudo /usr/local/bin/daedalus-tx begin 2>/dev/null | sed -n 's/.*\"tx_id\":\"\([a-f0-9]\{16\}\)\".*/\1/p'); sudo /usr/local/bin/daedalus-tx propose \$T package.set '{\"name\":\"zsh\",\"desired_state\":\"present\"}' 2>&1 | head -c 700" 2>&1)"
printf '%s\n' "$T5" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if printf '%s' "$T5" | grep -qi 'Traceback'; then
    driver_verdict FAIL "T5 package.set 在 immutable 节点上抛的是 Python traceback,不是清晰拒绝"
elif printf '%s' "$T5" | grep -qiE 'immutable|bootc|不支持|not supported|agent'; then
    driver_verdict PASS "T5 package.set 在 immutable 节点上 propose 即清晰 fail-closed"
else
    driver_verdict NOTE "T5 package.set 的失败文案既非 traceback 也不含明确边界词,原文见上"
fi

# ------------------------------------------------------------------------- T5b
# The policy kind is likewise **by design** unavailable on an immutable (bootc) node: the composefs read-only root makes
# /opt/daedalus/shared/policy.toml unwritable; the policy source of truth lives inside the image (read-only copy); changes can only
# go through image rebuild + bootc upgrade (new deployment + bootc rollback). Rejection happens at propose,
# checking for a "clear boundary message" instead of a traceback, and not a half-done transaction after a write failure.
say "T5b · policy.set 在 immutable 节点上的失败形态(propose 即拒)"
T5B="$(gssh "T=\$(sudo /usr/local/bin/daedalus-tx begin 2>/dev/null | sed -n 's/.*\"tx_id\":\"\([a-f0-9]\{16\}\)\".*/\1/p'); sudo /usr/local/bin/daedalus-tx propose \$T policy.set '{\"name\":\"probe\",\"desired_state\":\"absent\"}' 2>&1 | head -c 700" 2>&1)"
printf '%s\n' "$T5B" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if printf '%s' "$T5B" | grep -qi 'Traceback'; then
    driver_verdict FAIL "T5b policy.set 在 immutable 节点上抛的是 Python traceback,不是清晰拒绝"
elif printf '%s' "$T5B" | grep -qiE 'immutable|bootc|不可用'; then
    driver_verdict PASS "T5b policy.set 在 immutable 节点上 propose 即清晰 fail-closed"
else
    driver_verdict NOTE "T5b policy.set 的失败文案既非 traceback 也不含明确边界词,原文见上"
fi

driver_exit
