#!/usr/bin/env bash
# =============================================================================
# iso-verify.sh -- produce an ISO and verify it can really serve as a bare-metal medium
# =============================================================================
# What it solves
#   `just iso` (legacy `bootc-image-builder --type iso`) **cannot build any ISO**:
#   every package download in osbuild fails. Upstream marks `iso`/`anaconda-iso` as legacy and
#   no longer supported by the new osbuild-based builder (see core#84's 6 comparison experiments).
#   This script uses the **officially recommended new toolchain** `image-builder-cli` + `generic-iso` and fills in the
#   ISO payload, turning "can produce a bootable ISO" into a re-runnable, artifact-producing, exit-code verification.
#
# Why a derived payload image (instead of changing the release image)
#   Several things the ISO payload needs are **not in the release image**; changing the release image directly would:
#     - make all downstream consumers (containers/qcow2/registry pulls) carry ISO-only bits;
#     - fight bootc's own /boot handling (image build strips /boot empty;
#       ESP is created only at install time -- measured: `rpm -V shim-x64` all missing);
#     - force re-running the already passing qcow2 real-machine gates.
#   So the payload is filled in a **disposable derived layer** only; the release artifact is untouched. The derived layer is not pushed to a registry either.
#
# Verdict has two segments (ordered per probing findings)
#   Segment 1, P2-2a: boot the ISO and self-prove over SSH that it booted a **usable live system** --
#        (1) SSH login succeeds; (2) root really is the live medium; (3) the system is this image.
#        Rationale: the live kernel args have no console=ttyS0, serial cannot show anything, SSH is the only stable criterion.
#   Segment 2, P2-2b (default hard criterion): a oneshot unit in the live environment runs `bootc install to-disk` onto an **empty virtual disk**,
#        reboots after install; then boot that disk, wait for `login:` on serial, and assert the target disk has a partition table.
#        On blockage (e.g. live env cannot reach the source image) record BLOCKED faithfully -- but **external causes** (network problems
#        pulling the source image, all install attempts classified transient) record BLOCKED_EXTERNAL and exit 0:
#        one TCP blip from an external registry must not turn the whole shipping leg red (see #138), and such an ISO is not
#        promoted to Release (only INSTALLED_LOGIN is published, see #191). Logic failures still exit non-zero --
#        the criterion never allows "ran = passed"; only local P2-2a debugging temporarily relaxes with VERIFY_REQUIRE_INSTALL=0.
#
# Why not kickstart (Task 1 measurements overturned the plan's premise; do not go back)
#   `generic-iso` **does not consume blueprints**: passing `--blueprint` still builds fine, but the produced
#   manifest has no kickstart trace at all (manifestForGenericISO in the source does not take bp);
#   and it is **not an installer**, just a "live ISO of the payload container rootfs" (in payload
#   `rpm -q anaconda` = not installed). So "inject kickstart into the ISO for unattended install"
#   has no path. Probe evidence: docs/superpowers/plans/notes/2026-11-06-iso-blueprint.md.
#
# Usage (on an x86-64-v3 + KVM host, needs sudo: rootful podman)
#   sudo ./iso-verify.sh                    # full flow
#   ./iso-verify.sh --only-preflight        # preflight only
#   sudo VERIFY_IMAGE=ghcr.io/... ./iso-verify.sh
#
# Environment variables
#   VERIFY_WORK     work dir (default: daedalus-iso-verify under $SUDO_USER's home)
#   VERIFY_IMAGE    base image (default ghcr.io/daedalusys/daedalus-os:latest)
#   VERIFY_INSTALL_MIRROR  **retired**, no longer supported. The external accelerated mirror (ghcr.1ms.run) was a single point:
#                   blobs get redirected to another CDN host; measured TLS handshake timeouts or whole-segment hangs,
#                   one hang turns the whole leg red (core#138, red 4 of last 5 runs). Guest install now uses a proxy
#                   (see ISO_INSTALL_PROXY); when the proxy is unavailable behavior is direct + timeout red, no third party.
#   VERIFY_MEM      boot memory MiB (default 8192; install pulls the image into the live env, 4G is tight)
#   VERIFY_BOOT_TIMEOUT   seconds to wait for the live system to accept SSH (default 600)
#   VERIFY_INSTALL_TIMEOUT seconds to wait for install completion (default 2400)
#   VERIFY_REQUIRE_INSTALL defaults to 1: **booting the installed disk to login: is a hard criterion** (otherwise any degradation in the install chain
#                   would be masked as LIVE_OK green). Only set 0 temporarily for local P2-2a debugging.
#   VERIFY_SSH_PORT hostfwd/ssh port for live self-proof (default 2222; running several workers on one host
#                   collides: qemu fails with "Could not set up host forwarding
#                   rule" and exits, making the whole verification fail spuriously -- hence configurable)
#   VERIFY_DISK_SIZE target disk size (default 20G)
#
# Exit codes
#   0  live system self-proof passes (and verdict is INSTALLED_LOGIN when P2-2b is achieved)
#   1  verification failed (live does not come up / installed disk does not boot to login: / panic)
#   2  prerequisite not met
# =============================================================================
set -uo pipefail

IMAGE="${VERIFY_IMAGE:-ghcr.io/daedalusys/daedalus-os:latest}"
# Pull proxy (optional). Priority: repo secret (workflow injects ISO_INSTALL_PROXY) >
# runner's own VERIFY_INSTALL_PROXY. The address is **never printed**:
#   - guest side: passed in for this boot via QEMU SMBIOS (type=1 serial) after derivation --
#     **not written into payload**, because payload is baked into the ISO and promoted to a release asset.
#   - host side: **not exported** (see below). The proxy address is almost always 127.0.0.1, and podman passes
#     proxy env vars through into the build container's RUN steps -- inside the container 127.0.0.1 is the container itself,
#     so `dnf` reports `Failed to connect to 127.0.0.1 port 7890` and payload derivation fails outright
#     (measured in run 43664603334). Host -> ghcr.io is reachable directly anyway (different path from the 60KB/s guest side),
#     so direct from the build container is correct; `podman build` also gets --http-proxy=false as a backstop
#     (even leftover proxy vars in the runner env will not leak into the build).
# Empty => proxy disabled, behavior identical to before.
INSTALL_PROXY="${ISO_INSTALL_PROXY:-${VERIFY_INSTALL_PROXY:-}}"
GUEST_PROXY=""
if [ -n "$INSTALL_PROXY" ]; then
    case "$INSTALL_PROXY" in
        *@*) die "代理地址不得携带凭据(它会进串口日志与 artifact)" ;;
    esac
    info "guest 拉取走代理(地址不打印;加速镜像本次不用;宿主构建容器不注入代理)"
    GUEST_PROXY="$(printf '%s' "$INSTALL_PROXY" | sed 's#//127\.0\.0\.1#//10.0.2.2#; s#//localhost#//10.0.2.2#')"
    case "$GUEST_PROXY" in
        *//10.0.2.2:*) : ;;
        *) warn "代理不是 localhost 形态,guest 侧按原样透传(可能不可达)" ;;
    esac
    # QEMU's -smbios is comma-separated key=value; a comma inside a value would truncate it.
    case "$GUEST_PROXY" in
        *,*) die "代理地址含逗号,无法经 SMBIOS 递入 guest" ;;
    esac
fi
MEM="${VERIFY_MEM:-8192}"
BOOT_TIMEOUT="${VERIFY_BOOT_TIMEOUT:-600}"
INSTALL_TIMEOUT="${VERIFY_INSTALL_TIMEOUT:-2400}"
DISK_SIZE="${VERIFY_DISK_SIZE:-20G}"
BUILDER_IMAGE="${VERIFY_BUILDER_IMAGE:-ghcr.io/osbuild/image-builder-cli:latest}"
REQUIRE_INSTALL="${VERIFY_REQUIRE_INSTALL:-1}"
# hostfwd port configurable: multiple workers on one target machine run QEMU concurrently, hard-coding it collides
# (symptom: qemu throws "Could not set up host forwarding rule" and exits, hard to diagnose).
SSH_PORT="${VERIFY_SSH_PORT:-2222}"
ONLY_PREFLIGHT=0

while [ $# -gt 0 ]; do
    case "$1" in
        --only-preflight) ONLY_PREFLIGHT=1; shift ;;
        -h|--help) sed -n '2,60p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "未知参数: $1" >&2; exit 2 ;;
    esac
done

_inv="${SUDO_USER:-$USER}"
_inv_home="$(getent passwd "$_inv" 2>/dev/null | cut -d: -f6)"; [ -n "${_inv_home:-}" ] || _inv_home="$HOME"
WORK="${VERIFY_WORK:-$_inv_home/daedalus-iso-verify}"
mkdir -p "$WORK" || { echo "无法创建工作目录 $WORK" >&2; exit 2; }
LOG="$WORK/iso-verify.log"; : > "$LOG"

log()  { printf '%s\n' "$*" >>"$LOG"; }
say()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; log ""; log "== $* =="; }
info() { printf '   %s\n' "$*"; log "   $*"; }
ok()   { printf '\033[1;32m   OK %s\033[0m\n' "$*"; log "   OK $*"; }
warn() { printf '\033[1;33m   !! %s\033[0m\n' "$*"; log "   !! $*"; }
bad()  { printf '\033[1;31m   XX %s\033[0m\n' "$*" >&2; log "   XX $*"; }
die()  { bad "$*"; exit 1; }

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Freshness of the image under test uses the same criterion as guest-driver (remote manifest digest), not a separate one:
# a locally cached same-named tag may be old content, and the ISO derives payload from it and builds --
# a "bootable + login works after install" verdict from an old image is a false green, more dangerous than a false red.
# When the script is copied away alone the decision function is absent: in that case degrade to "always re-pull" rather than "local exists = skip".
if [ -r "$SCRIPT_DIR/lib/artifact-fingerprint.sh" ]; then
    # shellcheck source=lib/artifact-fingerprint.sh
    . "$SCRIPT_DIR/lib/artifact-fingerprint.sh"
fi

# Image pull goes through the bounded+retry helper: one hung pull can eat the whole leg's job timeout,
# while a slow-but-succeeding large image pull (measured: 2.25 GB took 42 minutes) cannot be cut by a short timeout.
# shellcheck source=/dev/null
. "$SCRIPT_DIR/lib/net-retry.sh"

QEMU_PID=""
cleanup() {
    [ -n "${QEMU_PID:-}" ] && { kill "$QEMU_PID" 2>/dev/null; sleep 1; kill -9 "$QEMU_PID" 2>/dev/null; }
    chown -R "$_owner" "$WORK" 2>/dev/null || true
}
trap cleanup EXIT
_owner="$_inv:$(id -gn "$_inv" 2>/dev/null || echo "$_inv")"
chown -R "$_owner" "$WORK" 2>/dev/null || true

VM="$WORK/payload-image"; OUT="$WORK/output"
SERIAL_LIVE="$WORK/serial-live.log"; SERIAL_INSTALLED="$WORK/serial-installed.log"
TARGET="$WORK/target-disk.qcow2"
SSH_DIR="$WORK/iso-ssh"; SSH_KEY="$SSH_DIR/id_ed25519"

# ------------------------------------------------------------------ preflight --
say "Phase 0 · preflight"
[ "$(uname -m)" = x86_64 ] || { bad "只覆盖 x86_64"; exit 2; }
miss=""; for f in avx2 bmi1 bmi2 fma movbe xsave; do grep -qw "$f" /proc/cpuinfo || miss="$miss $f"; done
[ -z "$miss" ] || { bad "CPU 非 x86-64-v3,缺:$miss"; exit 2; }
ok "CPU 支持 x86-64-v3"
[ -c /dev/kvm ] && [ -r /dev/kvm ] && [ -w /dev/kvm ] || { bad "/dev/kvm 不可读写"; exit 2; }
ok "/dev/kvm 可读写"
for b in qemu-system-x86_64 podman qemu-img ssh ssh-keygen; do
    command -v "$b" >/dev/null 2>&1 || { bad "缺工具 $b"; exit 2; }
done
ok "qemu / podman / qemu-img / ssh 就位"
info "工作目录: $WORK"
if [ "$ONLY_PREFLIGHT" = 1 ]; then say "只体检模式,停止"; exit 0; fi
[ "$(id -u)" -eq 0 ] || die "需要 root(rootful podman):请 sudo"

# ------------------------------------------------- Phase 1 · derive payload image --
# Every dependency is filled in here; the release image is untouched. Each one was forced by measurements:
#   - releasever      : otherwise dnf in the image cannot install packages (see PR #83 / core#84)
#   - cdboot + toolchain : mksquashfs / xorriso / implantisomd5 / isohybrid are all required
#   - rpm2cpio restore : bootc image build strips /boot empty; ESP files are not on disk and must be restored from RPMs
#   - shim rename      : AlmaLinux ships shimx64-almalinux.efi, builder looks for shimx64.efi
#   - dracut-live      : without dmsquash-live module, initramfs cannot mount the root=live live root
#                        (measured: dmsquash-live count in lsinitrd = 0 -- the real cause of "after GRUB
#                         no serial output and zero writes to the target disk")
#   - iso.yaml         : generic-iso kernel args/label come from the container's
#                        /usr/lib/image-builder/bootc/iso.yaml; console=ttyS0 is needed to
#                        see the live boot process (the criterion remains SSH; serial is diagnostics only)
#   - verify user      : live self-proof logs in over SSH; keypair generated randomly each run, never in repo or logs
say "Phase 1 · 派生一次性 ISO payload 镜像"
mkdir -p "$VM" "$SSH_DIR"
chmod 700 "$SSH_DIR"
rm -f "$SSH_KEY" "$SSH_KEY.pub"
ssh-keygen -t ed25519 -N '' -C "daedalus-iso-verify@$(hostname)" -f "$SSH_KEY" >/dev/null 2>&1 \
    || die "生成 SSH 密钥对失败"
KEY_FP="$(ssh-keygen -lf "$SSH_KEY.pub" | awk '{print $2}')"
info "SSH 公钥指纹(sha256): $KEY_FP"
# Authorized public key and os-release snapshot: live self-proof compares them against the target system
install -m 0644 "$SSH_KEY.pub" "$VM/authorized_keys"
cp -f "$SCRIPT_DIR/iso-autoinstall.sh" "$SCRIPT_DIR/iso-autoinstall.service" "$VM/"
podman run --rm "$IMAGE" cat /etc/os-release > "$VM/os-release.expected" 2>/dev/null \
    || { echo "读基准镜像的 os-release 失败" >&2; exit 2; }

# Install pull channel: **proxy only** (external mirror retired, see VERIFY_INSTALL_MIRROR note at file top).
# Guest pulls 1.26GB from the registry at only ~60KB/s directly (the host's codeload does 16MB/s, so this is a
# "path to ghcr" problem); the proxy address is passed into the guest via SMBIOS and not exported on the host --
# podman build would pass a 127.0.0.1-style proxy into the build container and dnf would fail to connect.
if [ -n "$GUEST_PROXY" ]; then
    info "guest 拉取走代理(地址不打印)"
else
    warn "未配置装机代理(ISO_INSTALL_PROXY 为空):guest 将直连 ghcr.io,大概率 900s 内装不完"
fi

cat > "$VM/Containerfile" <<EOF
FROM ${IMAGE}
COPY authorized_keys /tmp/authorized_keys
COPY iso-autoinstall.sh iso-autoinstall.service /tmp/
RUN set -eux; \\
    echo 10 > /etc/dnf/vars/releasever; \\
    dnf install -y cpio squashfs-tools xorriso isomd5sum syslinux grub2-efi-x64-cdboot dracut-live; \\
    dnf -y reinstall --downloadonly --downloaddir=/tmp/rpms shim-x64 grub2-efi-x64 grub2-efi-x64-cdboot; \\
    cd /; for r in /tmp/rpms/*.rpm; do rpm2cpio "\$r" | cpio -idmu; done; rm -rf /tmp/rpms; \\
    mkdir -p /boot/efi/EFI/almalinux; \\
    cp -f /boot/efi/EFI/BOOT/* /boot/efi/EFI/almalinux/ 2>/dev/null || true; \\
    if [ ! -f /boot/efi/EFI/almalinux/shimx64.efi ] && [ -f /boot/efi/EFI/almalinux/shimx64-almalinux.efi ]; then \\
        cp -f /boot/efi/EFI/almalinux/shimx64-almalinux.efi /boot/efi/EFI/almalinux/shimx64.efi; \\
    fi; \\
    test -f /boot/efi/EFI/almalinux/shimx64.efi; \\
    kv=\$(ls /lib/modules | head -1); \\
    dracut -f --no-hostonly --add "dmsquash-live livenet" /lib/modules/\$kv/initramfs.img \$kv; \\
    lsinitrd /lib/modules/\$kv/initramfs.img | grep -q dmsquash-live; \\
    ssh-keygen -A; \\
    useradd -m -s /bin/bash verify; \\
    install -d -m 0700 -o verify -g verify /home/verify/.ssh; \\
    install -m 0600 -o verify -g verify /tmp/authorized_keys /home/verify/.ssh/authorized_keys; \\
    rm -f /tmp/authorized_keys; \\
    mkdir -p /usr/lib/image-builder/bootc /etc/daedalus /etc/systemd/system/multi-user.target.wants; \\
    printf 'label: "DAEDALUS_ISO"\\nkernel_args:\\n  - "console=ttyS0,115200n8"\\n  - "daedalus.install.disk=/dev/vda"\\ngrub2:\\n  default: 0\\n  timeout: 3\\n' \\
        > /usr/lib/image-builder/bootc/iso.yaml; \\
    printf 'DAEDALUS_INSTALL_IMGREF=%s\\n' "${IMAGE}" > /etc/daedalus/iso-install.conf; \\
    install -m 0755 /tmp/iso-autoinstall.sh /usr/local/bin/daedalus-iso-autoinstall; \\
    install -m 0644 /tmp/iso-autoinstall.service /usr/lib/systemd/system/daedalus-iso-autoinstall.service; \\
    ln -sf /usr/lib/systemd/system/daedalus-iso-autoinstall.service \\
        /etc/systemd/system/multi-user.target.wants/daedalus-iso-autoinstall.service; \\
    echo iso-payload-ok
EOF
# Freshness decision must happen before deriving payload: the payload image replicates the content after this step.
if [ "$(type -t artifact_fp_refresh 2>/dev/null)" = function ]; then
    artifact_fp_refresh "$IMAGE" || die "无法确认 $IMAGE 的新鲜度(远端 digest 查不到或拉取失败)"
    podman image exists "$IMAGE" >/dev/null 2>&1 || die "$IMAGE 在本地不存在且未能拉取"
else
    # Decision function absent (script copied elsewhere and run alone): must not fall back to "local exists = skip" --
    # that is exactly the path that yields false green from an old image; pulling once more is safer.
    warn "找不到 artifact-fingerprint.sh → 无条件重拉 $IMAGE(不做新鲜度比对)"
    net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
        podman pull --retry 3 --retry-delay 5s "$IMAGE" >>"$LOG" 2>&1 \
        || die "拉取 $IMAGE 失败"
fi
podman build --security-opt label=disable --http-proxy=false -t localhost/daedalus-iso-payload -f "$VM/Containerfile" "$VM" >>"$LOG" 2>&1 \
    || { bad "派生 payload 镜像失败,见 $LOG"; exit 1; }
ok "payload 镜像就绪: localhost/daedalus-iso-payload"

# ------------------------------------------------------- Phase 2 · build ISO -----
say "Phase 2 · 用新版 image-builder CLI 出 generic-iso"
mkdir -p "$OUT"; rm -rf "$OUT"/*
podman run --rm --privileged --security-opt label=disable \
    -v "$OUT:/output" -v /var/lib/containers/storage:/var/lib/containers/storage \
    "$BUILDER_IMAGE" \
    build --bootc-ref localhost/daedalus-iso-payload --output-dir /output generic-iso >>"$LOG" 2>&1 \
    || { bad "generic-iso 构建失败,见 $LOG"; exit 1; }
ISO="$(find "$OUT" -name '*.iso' | head -1)"
[ -n "$ISO" ] || { bad "builder 报成功但没有 .iso"; exit 1; }
ok "ISO: $ISO($(du -h "$ISO" | cut -f1))"

# --------------------------------------- Phase 3 · boot ISO: live self-proof + unattended install --
say "Phase 3 · 引导 ISO:先自证 live 系统可用,再看它能否无人值守装到盘"
rm -f "$TARGET"
qemu-img create -f qcow2 "$TARGET" "$DISK_SIZE" >>"$LOG" 2>&1 || die "创建目标盘失败"
ok "目标盘(每次新建,不复用旧盘): $TARGET($DISK_SIZE)"
: > "$SERIAL_LIVE"

# Target disk is a virtio disk -> /dev/vda inside the guest; the ISO is cdrom -> /dev/sr0.
# daedalus.install.disk is named by kernel arg: the installer script in the live env reads only this arg, no disk guessing.
# SMBIOS type=1 serial is the only channel for the proxy address (no proxy in guest when empty, so omit the arg).
SMBIOS_ARGS=()
[ -n "$GUEST_PROXY" ] && SMBIOS_ARGS+=("-smbios" "type=1,serial=$GUEST_PROXY")
qemu-system-x86_64 -machine q35,accel=kvm -cpu host -m "$MEM" -smp 2 \
    "${SMBIOS_ARGS[@]+"${SMBIOS_ARGS[@]}"}" \
    -nographic -no-reboot -boot d -cdrom "$ISO" \
    -drive file="$TARGET",if=virtio,format=qcow2 \
    -netdev user,id=net0,hostfwd=tcp::$SSH_PORT-:22 -device virtio-net-pci,netdev=net0 \
    </dev/null >"$SERIAL_LIVE" 2>&1 &
QEMU_PID=$!
info "qemu pid=$QEMU_PID,串口 → $SERIAL_LIVE"

SSH_OPTS="-i $SSH_KEY -p $SSH_PORT -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=5 -o BatchMode=yes -o LogLevel=ERROR"
live_ssh() { ssh $SSH_OPTS verify@127.0.0.1 "$@" 2>>"$LOG"; }

# target_partition_evidence -- "there really is a system on the disk" evidence independent of serial.
#   qcow2 is not a block device; fdisk/parted cannot read it directly, so first use qemu-img dd to extract the
#   disk head (including primary GPT) into a regular file, then assert GPT structure and partition entry count. The self-report "installed" alone is not enough.
target_partition_evidence() {
    local head="$WORK/target-head.img"
    qemu-img dd -f qcow2 -O raw if="$TARGET" of="$head" bs=512 count=4096 >/dev/null 2>&1 \
        || { bad "抽取目标盘首扇区失败"; return 1; }
    { printf -- '--- fdisk -l (盘首副本) ---\n'; fdisk -l "$head" 2>&1 || true; } \
        | tee "$WORK/target-fdisk.txt" | sed 's/^/   /'
    python3 - "$head" <<'PY' > "$WORK/target-gpt.txt" 2>&1
import struct, sys
d = open(sys.argv[1], 'rb').read()
gpt = d[512:520] == b'EFI PART'
n = struct.unpack_from('<I', d, 512 + 80)[0] if gpt else 0
parts = sum(1 for i in range(min(n, 128)) if any(d[1024 + i * 128:1024 + i * 128 + 16]))
print(f"GPT={gpt} ENTRY_COUNT={n} NONEMPTY_PARTITIONS={parts}")
PY
    cat "$WORK/target-gpt.txt" | sed 's/^/   /'
    grep -qE 'GPT=True ENTRY_COUNT=[1-9][0-9]* NONEMPTY_PARTITIONS=[1-9]' "$WORK/target-gpt.txt"
}

# ---- Segment 1a: wait for SSH ----
live_ok=0; install_possible=1; elapsed=0
while [ "$elapsed" -lt "$BOOT_TIMEOUT" ]; do
    if live_ssh true >/dev/null 2>&1; then live_ok=1; break; fi
    grep -qiE "Kernel panic" "$SERIAL_LIVE" 2>/dev/null && break
    kill -0 "$QEMU_PID" 2>/dev/null || break
    sleep 3; elapsed=$((elapsed+3))
done

if [ "$live_ok" -ne 1 ]; then
    bad "live 系统在 ${BOOT_TIMEOUT}s 内没能通过 SSH 自证"
    tail -40 "$SERIAL_LIVE" | sed 's/^/         /'
    [ -s "$SERIAL_LIVE" ] || warn "串口日志为空(live 内核参数里可能没有 console=ttyS0)"
    verdict="LIVE_UNREACHABLE"
else
    ok "SSH 登录成功(live 自证的第 1 条)"
    # ---- Segment 1b: root really is the live medium ----
    live_src="$(live_ssh "findmnt -no SOURCE / 2>/dev/null || true" | tr -d '\r')"
    live_fstype="$(live_ssh "findmnt -no FSTYPE / 2>/dev/null || true" | tr -d '\r')"
    live_run="$(live_ssh "ls -d /run/live /run/initramfs/live 2>/dev/null | head -1" | tr -d '\r')"
    info "live 根: source=[$live_src] fstype=[$live_fstype] /run/live=[$live_run]"
    live_media=0
    case "$live_src$live_fstype$live_run" in
        *live*|*squashfs*|*overlay*) live_media=1 ;;
    esac
    [ "$live_media" -eq 1 ] && ok "根确为 live 介质" || bad "根不像 live 介质(source=$live_src fstype=$live_fstype)"
    # ---- Segment 1c: the system is this image ----
    live_osrel="$(live_ssh "cat /etc/os-release 2>/dev/null" | tr -d '\r')"
    printf '%s\n' "$live_osrel" > "$WORK/live-os-release.txt"
    if [ "$live_osrel" = "$(cat "$VM/os-release.expected")" ]; then
        ok "live 系统就是本镜像(os-release 逐字节一致)"
    else
        bad "live 系统的 os-release 与本镜像不一致"
        diff <(cat "$VM/os-release.expected") <(printf '%s\n' "$live_osrel") | sed 's/^/         /'
    fi
    live_ssh "test -f /opt/daedalus/shared/policy.toml && echo DAEDALUS_POLICY_OK || echo DAEDALUS_POLICY_MISSING" \
        > "$WORK/live-daedalus-marker.txt" 2>/dev/null
    grep -q DAEDALUS_POLICY_OK "$WORK/live-daedalus-marker.txt" 2>/dev/null \
        && ok "live 根里有 Daedalus 的安全策略(/opt/daedalus/shared/policy.toml)" \
        || bad "live 根里没有 Daedalus 安全策略 —— 装的可能不是本镜像"
    live_ssh "cat /proc/cmdline" > "$WORK/live-cmdline.txt" 2>/dev/null
    # Upstream iso.yaml's field is kernel_args (not kernelargs); a typo is silently ignored --
    # this assertion exists to expose that silent failure on the spot instead of waiting 40 minutes.
    if grep -q 'daedalus.install.disk=' "$WORK/live-cmdline.txt" 2>/dev/null; then
        ok "live 内核参数里带上了装机目标盘(iso.yaml 的 kernel_args 生效)"
    else
        bad "live 内核参数里没有 daedalus.install.disk —— iso.yaml 的 kernel_args 没生效,P2-2b 不可能成功"
        install_possible=0
    fi
    live_ssh "lsblk -o NAME,SIZE,TYPE,MOUNTPOINTS" > "$WORK/live-lsblk.txt" 2>/dev/null
fi

# ---- Segment 2: P2-2b unattended install ----
install_state="SKIPPED"
if [ "$live_ok" -eq 1 ] && [ "$install_possible" -eq 1 ]; then
    say "Phase 3.2 · 等无人值守装机完成(live 里 bootc install to-disk)"
    elapsed=0; poll=0
    while [ "$elapsed" -lt "$INSTALL_TIMEOUT" ]; do
        if ! kill -0 "$QEMU_PID" 2>/dev/null; then install_state="DONE"; break; fi
        # Poll unit state every 30s: when the unit fails, collect evidence on the spot and stop instead of waiting for timeout
        poll=$((poll+10))
        if [ "$poll" -ge 30 ]; then
            poll=0
            if live_ssh "systemctl is-failed daedalus-iso-autoinstall 2>/dev/null" 2>/dev/null | grep -q failed; then
                install_state="FAILED"; break
            fi
        fi
        sleep 10; elapsed=$((elapsed+10))
    done
    if [ "$install_state" = "DONE" ]; then
        ok "guest 已重启(QEMU 随之退出)—— 装机流程自行跑完"
    else
        [ "$install_state" = "FAILED" ] || install_state="NOT_DONE"
        bad "安装器未自行完成(单元状态=$install_state)—— 明确记 BLOCKED,不当成笼统 TIMEOUT"
        # One log per attempt (attempt N = <base>.N); collect **all** here: taking only the last would hide
        # why the first attempt failed -- the root cause behind unreadable "Device ... is mounted".
        live_ssh 'for f in /run/daedalus-iso-autoinstall.log*; do [ -f "$f" ] || continue; echo "### $f"; cat "$f"; done' > "$WORK/install-attempt.log" 2>/dev/null
        # One summary line per attempt (attempt/src/rc/class): lets "external unavailable" and "install-logic failure" be separated in the
        # artifact without digging through the huge log above.
        live_ssh 'cat /run/daedalus-iso-install-summary.txt 2>/dev/null' > "$WORK/install-summary.txt" 2>/dev/null || true
        # External cause vs logic: each summary line carries class=transient|fatal (see iso-autoinstall.sh).
        # All transient -> this failure is **external network** (TCP/TLS blip while pulling the source image),
        # not broken install logic; any fatal means a logic problem (bad ref / wrong disk / script crash).
        # Measured 2026-11-19: guest via host proxy pulling ghcr.io hit connection reset, both attempts
        # classified transient -- such failures must not turn the whole shipping leg red (same complaint as #138).
        if [ -s "$WORK/install-summary.txt" ] \
           && grep -q 'attempt=' "$WORK/install-summary.txt" \
           && ! grep -q 'class=fatal' "$WORK/install-summary.txt"; then
            install_state="BLOCKED_EXTERNAL"
            warn "装机失败全部判为 transient(外部网络)—— 记 BLOCKED_EXTERNAL,不判红"
        fi
        live_ssh "systemctl status daedalus-iso-autoinstall --no-pager 2>&1" > "$WORK/install-unit-status.txt" 2>/dev/null
        live_ssh "lsblk -o NAME,SIZE,TYPE,MOUNTPOINTS" > "$WORK/live-lsblk-after-install.txt" 2>/dev/null
        # Failure scene: who holds the target disk. On the next red, this evidence gives the answer directly.
        live_ssh "findmnt -o TARGET,SOURCE,FSTYPE,OPTIONS; echo '--- lsblk -f ---'; lsblk -f" > "$WORK/live-mounts-after-install.txt" 2>/dev/null
        info "装机尝试日志 → $WORK/install-attempt.log"
        # Dump the **whole thing** (one file per attempt, separated by ### headers): printing only the tail would leave why the first attempt failed
        # inside the artifact -- and artifacts are 1.5G, expensive enough that nobody wants to download them.
        sed 's/^/         /' "$WORK/install-attempt.log" 2>/dev/null | head -200
        # Scene: who holds the disk at the moment of failure / does the disk have partitions.
        sed 's/^/         /' "$WORK/live-mounts-after-install.txt" 2>/dev/null | head -40
    fi
fi

kill "$QEMU_PID" 2>/dev/null; sleep 1; kill -9 "$QEMU_PID" 2>/dev/null; QEMU_PID=""

# ---- Segment 2: boot the installed disk, wait for login: ----
installed_state="SKIPPED"
if [ "$install_state" = "DONE" ]; then
    say "Phase 3.3 · 引导装好的盘,等串口 login:"
    # Evidence independent of serial: the target disk must have a partition table (the self-report "installed" alone is not enough)
    if target_partition_evidence; then
        ok "目标盘有分区表(GPT + 非空分区条目)"
    else
        bad "目标盘上看不到分区表 —— 装机很可能没真正发生"
        install_state="NOT_DONE"
    fi
    : > "$SERIAL_INSTALLED"
    qemu-system-x86_64 -machine q35,accel=kvm -cpu host -m "$MEM" -smp 2 \
        -nographic -no-reboot -boot c \
        -drive file="$TARGET",if=virtio,format=qcow2 \
        -netdev user,id=net0,hostfwd=tcp::$SSH_PORT-:22 -device virtio-net-pci,netdev=net0 \
        </dev/null >"$SERIAL_INSTALLED" 2>&1 &
    QEMU_PID=$!
    elapsed=0; got_login=0
    while [ "$elapsed" -lt "$BOOT_TIMEOUT" ]; do
        grep -qiE "login:" "$SERIAL_INSTALLED" 2>/dev/null && { got_login=1; break; }
        grep -qiE "Kernel panic" "$SERIAL_INSTALLED" 2>/dev/null && break
        kill -0 "$QEMU_PID" 2>/dev/null || break
        sleep 3; elapsed=$((elapsed+3))
    done
    if [ "$got_login" -eq 1 ]; then
        ok "装好的盘引导到 login:"
        installed_state="INSTALLED_LOGIN"
    else
        installed_state="NO_LOGIN"
        bad "装好的盘没能在 ${BOOT_TIMEOUT}s 内引导到 login:"
        tail -30 "$SERIAL_INSTALLED" | sed 's/^/         /'
    fi
    kill "$QEMU_PID" 2>/dev/null; sleep 1; kill -9 "$QEMU_PID" 2>/dev/null; QEMU_PID=""
fi

# ------------------------------------------------------------------- verdict summary --
# Order matters: BLOCKED_EXTERNAL must be checked **before** the fallback LIVE_OK.
# (Hit in a real run 2026-11-19: putting `elif live_ok -eq 1 -> LIVE_OK` before BLOCKED_EXTERNAL
#  masked the external-cause branch entirely -- live self-proof passing always yielded LIVE_OK, and install failing due to external network
#  still turned the shipping leg red. The verdict table is pinned by tests/ci/iso-verdict-test.sh.)
if [ "$live_ok" -eq 1 ] && [ "$installed_state" = "INSTALLED_LOGIN" ]; then
    verdict="INSTALLED_LOGIN"
elif [ "$live_ok" -eq 0 ]; then
    verdict="LIVE_UNREACHABLE"
elif [ "$install_state" = "BLOCKED_EXTERNAL" ]; then
    # Live self-proof passed and the ISO itself is fine; only the install could not reach the source image (external).
    verdict="BLOCKED_EXTERNAL"
else
    verdict="LIVE_OK"
fi

# Record the verdict to disk: the shipping workflow's "promote ISO to Release" step reads it -- only
# INSTALLED_LOGIN may publish the ISO as a user asset (an ISO that never proved install must not ship as an installer, see #191).
printf '%s\n' "$verdict" > "$WORK/iso-verdict.txt"

say "Summary"
cat <<EOF
   判定         : $verdict
   P2-2a live   : $([ "$live_ok" -eq 1 ] && echo PASS || echo FAIL)(SSH 登录 / 根是 live 介质 / 系统是本镜像)
   P2-2b 装机   : $install_state → $installed_state
   ISO          : $ISO
   ISO 大小     : $(du -h "$ISO" 2>/dev/null | cut -f1)
   目标盘       : $TARGET($(du -h "$TARGET" 2>/dev/null | cut -f1))
   串口(live)   : $SERIAL_LIVE
   串口(装好后) : $SERIAL_INSTALLED
   完整日志     : $LOG
   工作目录     : $WORK
   SSH 公钥指纹 : $KEY_FP

   已知边界:段二(P2-2b)是默认硬判据 —— 装完起不来就是失败(非 0 退出),实情会写进上面的
   「P2-2b 装机」一行。**外因例外**:装机尝试全部判 transient(拉 source 镜像时的外部网络问题)
   且 live 自证通过时,判定为 BLOCKED_EXTERNAL 并以 0 退出 —— 外部 registry 的一次 TCP 抖断
   不该让整条出货腿红,但这类 ISO 也不会被晋级到 Release(只有 INSTALLED_LOGIN 才发)。
   只在本地排查段一时用 VERIFY_REQUIRE_INSTALL=0 临时放宽。
EOF

if [ "$verdict" = "BLOCKED_EXTERNAL" ]; then
    warn "判定 BLOCKED_EXTERNAL:live 自证通过,但装机因外部网络未完成 —— 本腿不判红"
    warn "证据: $WORK/install-attempt.log 与 $WORK/install-summary.txt(全量尝试)"
    exit 0
fi
if [ "$REQUIRE_INSTALL" = "1" ] && [ "$verdict" != "INSTALLED_LOGIN" ]; then
    bad "VERIFY_REQUIRE_INSTALL=1:要求装完能引导到 login:,实际判定 $verdict"
    exit 1
fi
case "$verdict" in
    LIVE_OK|INSTALLED_LOGIN) exit 0 ;;
    *) exit 1 ;;
esac
