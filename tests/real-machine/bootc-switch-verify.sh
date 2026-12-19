#!/usr/bin/env bash
# =============================================================================
# bootc-switch-verify.sh -- real-machine verification of the bootc deployment chain: boot -> switch -> rollback
# =============================================================================
# What it solves
#   "Atomic updates + one-click rollback" is the product's core claim, yet `bootc switch` / `bootc rollback`
#   had **zero coverage** in the repo and had never run on any machine. bootc-verify.sh only proves "boots to a
#   login prompt" -- that is the first hop; switching deployments and rolling back are hops two and three.
#
# Why a dedicated verify image is needed
#   CI-built release images carry **no login credentials** (78-dev-user.sh is credential-gated and CI passes none),
#   while `bootc switch/rollback` must run inside the guest -> we must be able to log in to the guest.
#   So this script derives a **disposable** image locally (replicating 78-dev-user.sh's user/groups/sudoers/
#   tmpfiles), only for verification: never pushed to a registry, not a release artifact, random password discarded after use.
#
# Why no registry is needed
#   `bootc switch --transport oci-archive <tar>` can switch deployments directly from an OCI archive
#   (the transport was verified inside a real guest). The switch target image is packed with `podman save` and
#   scp'd into the guest: no credentials, no external registry, end to end.
#
# Usage (on an x86-64-v3 + KVM host, needs sudo)
#   sudo ./bootc-switch-verify.sh                 # full flow
#   ./bootc-switch-verify.sh --only-preflight     # preflight only
#   sudo VERIFY_WORK=/tmp/x ./bootc-switch-verify.sh
#
# The derived image/qcow2/QEMU/SSH machinery comes from the shared driver tests/real-machine/lib/guest-driver.sh
# (same one as tests/real-machine/probe-*.sh); this script keeps only the switch/rollback assertions.
#
# Environment variables
#   VERIFY_WORK          work dir (default: daedalus-switch-verify under $SUDO_USER's home)
#   VERIFY_IMAGE         base image (default ghcr.io/daedalusys/daedalus-os:latest)
#   VERIFY_MEM           boot memory MiB (default 4096)
#   VERIFY_BOOT_TIMEOUT  per-step ceiling in seconds waiting for SSH/reboot (default 240)
#
# Exit codes
#   0  full chain passes (boot -> switch takes effect -> rollback restores)
#   1  verification failed (a step's expectation did not hold)
#   2  prerequisite not met
#   3  hostfwd port conflict (host port already taken; environment issue, unrelated to the artifact, qemu not started)
# =============================================================================
set -uo pipefail

# The historical port and work-dir defaults are pinned by this script (the probe suite defaults to 2223/daedalus-guest-driver,
# the two do not collide); derived image/qcow2/boot/SSH are all delegated to the shared driver.
# Port resolution and occupancy probing come from the shared lib: a taken port must be reported before qemu starts,
# otherwise it only surfaces as "waiting for SSH timed out", indistinguishable from "the artifact failed to boot".
# shellcheck source=/dev/null
. "$(dirname -- "${BASH_SOURCE[0]}")/lib/ssh-port.sh"
VERIFY_SSH_PORT="$(ssh_port_resolve 2222)" || exit 2
export VERIFY_SSH_PORT
_inv="${SUDO_USER:-$USER}"
_inv_home="$(getent passwd "$_inv" 2>/dev/null | cut -d: -f6)"; [ -n "${_inv_home:-}" ] || _inv_home="$HOME"
VERIFY_WORK="${VERIFY_WORK:-$_inv_home/daedalus-switch-verify}"
export VERIFY_WORK
# Evidence file names are a contract with reviewers; keep unchanged (the driver lib default is guest-driver.log).
export DRIVER_LOG="$VERIFY_WORK/bootc-switch-verify.log"
# shellcheck source=lib/guest-driver.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/guest-driver.sh"

ONLY_PREFLIGHT=0

while [ $# -gt 0 ]; do
    case "$1" in
        --only-preflight) ONLY_PREFLIGHT=1; shift ;;
        -h|--help) sed -n '2,34p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "未知参数: $1" >&2; exit 2 ;;
    esac
done

WORK="$DRIVER_WORK"
LOG="$DRIVER_LOG"
trap driver_cleanup EXIT

# ------------------------------------------------------------------ preflight --
say "Phase 0 · preflight"
[ "$(uname -m)" = x86_64 ] || { bad "只覆盖 x86_64"; exit 2; }
miss=""; for f in avx2 bmi1 bmi2 fma movbe xsave; do grep -qw "$f" /proc/cpuinfo || miss="$miss $f"; done
[ -z "$miss" ] || { bad "CPU 非 x86-64-v3,缺:$miss"; exit 2; }
ok "CPU 支持 x86-64-v3"
[ -c /dev/kvm ] && [ -r /dev/kvm ] && [ -w /dev/kvm ] || { bad "/dev/kvm 不可读写"; exit 2; }
ok "/dev/kvm 可读写"
for b in qemu-system-x86_64 podman qemu-img ssh scp; do
    command -v "$b" >/dev/null 2>&1 || { bad "缺工具 $b"; exit 2; }
done
ok "qemu / podman / qemu-img / ssh / scp 就位"
info "工作目录: $WORK"
if [ "$ONLY_PREFLIGHT" = 1 ]; then say "只体检模式,停止"; exit 0; fi
[ "$(id -u)" -eq 0 ] || { bad "需要 root(派生镜像/出 qcow2 都要 rootful podman):请 sudo"; exit 2; }

# ------------------------------------------------------- Phase 1 · derived image ----
# Disposable verify image (replicating 78-dev-user.sh's groups/user/sudoers/tmpfiles) and qcow2
# are all delegated to the shared driver: see tests/real-machine/lib/guest-driver.sh.
driver_init
D1="$DRIVER_IMAGE_BASE"
VUSER="$DRIVER_USER"

say "Phase 1.1 · 派生切换目标镜像(带 marker)"
D2="$DRIVER_IMAGE_TARGET"
driver_derive "$D1" "$D2" "echo \"switch-target $D2\" > /usr/share/daedalus-verify-marker"
ok "切换目标镜像就绪: $D2(verify 用户: $VUSER,密码随机)"

# OCI archive of the switch target (for scp into the guest)
say "Phase 2.1 · 打包切换目标为 OCI 归档"
ARCHIVE="$WORK/switch-target.tar"
driver_oci_archive "$D2" "$ARCHIVE"

# ---------------------------------------------------- Phase 3 · boot + SSH -------
SERIAL="$DRIVER_SERIAL"
ADV="$WORK/advice.log"
advise() { printf '%s\n' "$*" | tee -a "$ADV"; }

say "Phase 3 · 引导 qcow2(可写,允许重启)+ 等 SSH"
# Port occupancy must be reported before qemu starts: otherwise qemu failing to start only looks like "waiting for SSH
# timed out", indistinguishable from "qcow2 will not boot", while the real cause is a host port held by another process.
# Report only, do not clean: on a shared host the listener on that port may be someone else's qemu; this gate must not kill it.
ssh_port_guard "$VERIFY_SSH_PORT" || exit 3
driver_boot
QCOW2="$DRIVER_QCOW2"

# --------------------------------------------------- Phase 4 · deployment A ---
say "Phase 4 · 基线 deployment(A)"
BOOT_ID_A="$(gssh 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | tr -d '\r')"
STATUS_A="$(gssh 'sudo bootc status' 2>/dev/null)"
DIGEST_A="$(printf '%s' "$STATUS_A" | sed -n 's/.*imageDigest: *\(sha256:[0-9a-f]*\).*/\1/p' | head -1)"
MARKER_A="$(gssh 'test -f /usr/share/daedalus-verify-marker && echo PRESENT || echo ABSENT' 2>/dev/null | tr -d '\r')"
info "boot_id(A): $BOOT_ID_A"
info "digest(A) : $DIGEST_A"
info "guest 根分区: $(gssh 'df -h / | tail -1' 2>/dev/null | tr -s ' ')"
info "marker(A) : $MARKER_A   期望 ABSENT(基线镜像没有 marker)"
[ -n "$DIGEST_A" ] || { bad "拿不到 A 的 imageDigest"; printf '%s\n' "$STATUS_A" | head -20 | sed 's/^/      /'; exit 1; }
[ "$MARKER_A" = ABSENT ] || { bad "基线不该有 marker"; exit 1; }
ok "A 基线符合预期"

# ------------------------------------------------- Phase 5 · switch to B ------
say "Phase 5 · scp 切换目标 + bootc switch --apply"
gssh_scp "$ARCHIVE" "/home/${VUSER}/switch-target.tar" || { bad "scp 归档进 guest 失败"; exit 1; }
ok "归档已进 guest:/home/${VUSER}/switch-target.tar"

SW="$(gssh "sudo bootc switch --transport oci-archive /home/${VUSER}/switch-target.tar --apply" 2>&1)"
info "switch 输出: $(printf '%s' "$SW" | tr '\n' ' ' | head -c 200)"
ok "已发起 switch(--apply 会重启)"
BOOT_ID_B="$(driver_reboot_and_wait "$BOOT_ID_A" "$DRIVER_BOOT_TIMEOUT")" \
    || { bad "switch 后未观察到重启+SSH 回来;串口尾部:"; tail -20 "$SERIAL" | sed 's/^/      /'; exit 1; }
STATUS_B="$(gssh 'sudo bootc status' 2>/dev/null)"
DIGEST_B="$(printf '%s' "$STATUS_B" | sed -n 's/.*imageDigest: *\(sha256:[0-9a-f]*\).*/\1/p' | head -1)"
MARKER_B="$(gssh 'test -f /usr/share/daedalus-verify-marker && echo PRESENT || echo ABSENT' 2>/dev/null | tr -d '\r')"
info "boot_id(B): $BOOT_ID_B"
info "digest(B) : $DIGEST_B"
info "marker(B) : $MARKER_B   期望 PRESENT(切换目标带 marker)"
[ "$MARKER_B" = PRESENT ] || { bad "switch 后 marker 不在 —— 没有真的切到目标镜像"; exit 1; }
[ "$DIGEST_B" != "$DIGEST_A" ] || { bad "switch 前后 digest 相同 —— 没换成"; exit 1; }
ok "switch 生效: 部署已切到目标镜像,marker 出现"

# ---------------------------------------------- Phase 6 · rollback back to A -
say "Phase 6 · bootc rollback --apply"
gssh 'sudo bootc rollback --apply' >>"$LOG" 2>&1
ok "已发起 rollback(--apply 会重启)"
BOOT_ID_C="$(driver_reboot_and_wait "$BOOT_ID_B" "$DRIVER_BOOT_TIMEOUT")" \
    || { bad "rollback 后未观察到重启+SSH 回来;串口尾部:"; tail -20 "$SERIAL" | sed 's/^/      /'; exit 1; }
STATUS_C="$(gssh 'sudo bootc status' 2>/dev/null)"
DIGEST_C="$(printf '%s' "$STATUS_C" | sed -n 's/.*imageDigest: *\(sha256:[0-9a-f]*\).*/\1/p' | head -1)"
MARKER_C="$(gssh 'test -f /usr/share/daedalus-verify-marker && echo PRESENT || echo ABSENT' 2>/dev/null | tr -d '\r')"
info "boot_id(C): $BOOT_ID_C"
info "digest(C) : $DIGEST_C"
info "marker(C) : $MARKER_C   期望 ABSENT(已回滚到基线)"
[ "$MARKER_C" = ABSENT ] || { bad "rollback 后 marker 仍在 —— 没真的回滚"; exit 1; }
[ "$DIGEST_C" = "$DIGEST_A" ] || { bad "rollback 后的 digest 不等于基线(A=$DIGEST_A, C=$DIGEST_C)"; exit 1; }
ok "rollback 生效: 部署已回到基线"

# ------------------------------------------------------------------ Summary ---
say "Summary"
cat <<EOF
   判定          : SWITCH_ROLLBACK_OK
   基线 digest(A): $DIGEST_A
   切换 digest(B): $DIGEST_B   marker=$( [ "$MARKER_B" = PRESENT ] && echo 出现 )
   回滚 digest(C): $DIGEST_C   marker=$MARKER_C
   qcow2         : $QCOW2
   串口日志      : $SERIAL
   完整日志      : $LOG
   工作目录      : $WORK
EOF
advise "证据:serial-console.log(三次引导)、bootc-switch-verify.log;digest 三段见上。"
# Teardown: return the work dir (with the mode-600 .verify-pass and root-owned logs) to the caller,
# otherwise CI's upload-artifact running as the runner user gets Permission denied.
chown -R "$_owner" "$WORK" 2>/dev/null || true
exit 0
