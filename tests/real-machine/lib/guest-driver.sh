# shellcheck shell=bash
# =============================================================================
# guest-driver.sh -- shared driver: disposable verify image -> qcow2 -> QEMU guest -> SSH
# =============================================================================
# What it solves
#   The probes that only a real guest can falsify (sandbox counter-example / audit real
#   inode / destructive plugins / write guard / read-only plugins / plugin inventory /
#   copilot / bootc install+upgrade) all need the same setup: derive a disposable image
#   **with login credentials** -> qcow2 -> QEMU -> wait for SSH. Implemented once here; the probes only write their own assertions.
#
# Why a derived image
#   Release images have no login credentials (78-dev-user.sh is credential-gated and CI
#   passes none), yet the probes must run inside the guest. The derived image replicates
#   78-dev-user.sh's groups/user/sudoers/tmpfiles and exists locally only: not pushed to a registry, not part of the release artifacts, password random and discarded after use (the evidence keeps only the fingerprint).
#
# Usage (on an x86-64-v3 + KVM host, with rootful podman and root)
#   source tests/real-machine/lib/guest-driver.sh
#   driver_init                 # idempotent: reuse the qcow2 already in the work dir
#   driver_boot                 # start QEMU and wait for SSH; exports DRIVER_QEMU_PID
#   gssh uname -r               # run inside the guest
#   gssh_scp /local/path /remote/path
#   driver_verdict PASS "A3-1 ..."
#   driver_exit                 # cumulative: any FAIL makes the exit code non-zero
#
# Environment variables
#   VERIFY_IMAGE        base image (default ghcr.io/daedalusys/daedalus-os:latest)
#   VERIFY_WORK         work dir (default: daedalus-guest-driver under the caller's home)
#   VERIFY_MEM          boot memory MiB (default 4096)
#   VERIFY_BOOT_TIMEOUT per-step ceiling in seconds for SSH/reboot waits (default 240)
#   VERIFY_SSH_PORT     host port for hostfwd (default 2223; avoids iso-verify.sh's 2222)
#   DRIVER_QEMU_SNAPSHOT    1 routes boot writes to a temporary overlay (base qcow2 stays clean)
#   DRIVER_QEMU_EXTRA_ARGS  raw argument string appended to the qemu command line (e.g. an extra disk)
# =============================================================================

# The fingerprint tool is bound to the image under test: reusing a qcow2 requires that it
# was built from the **current** image. A missing library would report "cannot get fingerprint" and point at the image, so fail explicitly first.
_fp_lib="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/artifact-fingerprint.sh"
[ -r "$_fp_lib" ] || {
    echo "缺少指纹工具库: $_fp_lib(本库必须与 guest-driver.sh 同目录)" >&2
    exit 2
}
# shellcheck source=artifact-fingerprint.sh
. "$_fp_lib"
# Exporting the OCI archive goes through the bounded+retry helper: an export that hangs (slow disk, IO contention) must not block forever.
# shellcheck source=/dev/null
. "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/net-retry.sh"

# Groups/user/password match the essentials of 78-dev-user.sh (see the driver_derive comment below).
DRIVER_USER="verify"

# Work dir and log: the evidence must be readable by the **caller** (CI upload-artifact reads it
# as the runner user), while this driver runs as root, so hand the work dir back to the user who invoked sudo.
_inv="${SUDO_USER:-$USER}"
_inv_home="$(getent passwd "$_inv" 2>/dev/null | cut -d: -f6)"; [ -n "${_inv_home:-}" ] || _inv_home="$HOME"
DRIVER_WORK="${VERIFY_WORK:-$_inv_home/daedalus-guest-driver}"
mkdir -p "$DRIVER_WORK" || { echo "无法创建工作目录 $DRIVER_WORK" >&2; exit 2; }
_owner="$_inv:$(id -gn "$_inv" 2>/dev/null || echo "$_inv")"
chown -R "$_owner" "$DRIVER_WORK" 2>/dev/null || true

DRIVER_LOG="${DRIVER_LOG:-$DRIVER_WORK/guest-driver.log}"
: > "$DRIVER_LOG"

log()  { printf '%s\n' "$*" >>"$DRIVER_LOG"; }
say()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; log ""; log "== $* =="; }
info() { printf '   %s\n' "$*"; log "   $*"; }
ok()   { printf '\033[1;32m   OK %s\033[0m\n' "$*"; log "   OK $*"; }
warn() { printf '\033[1;33m   !! %s\033[0m\n' "$*"; log "   !! $*"; }
bad()  { printf '\033[1;31m   XX %s\033[0m\n' "$*" >&2; log "   XX $*"; }
die()  { bad "$*"; driver_cleanup; exit 1; }

DRIVER_SSH_PORT="${VERIFY_SSH_PORT:-2223}"
DRIVER_MEM="${VERIFY_MEM:-4096}"
DRIVER_BOOT_TIMEOUT="${VERIFY_BOOT_TIMEOUT:-240}"
DRIVER_IMAGE="${VERIFY_IMAGE:-ghcr.io/daedalusys/daedalus-os:latest}"

DRIVER_QEMU_PID=""
DRIVER_FAIL_N=0
DRIVER_BOOTED=0

driver_cleanup() {
    if [ -n "${DRIVER_QEMU_PID:-}" ]; then
        kill "$DRIVER_QEMU_PID" 2>/dev/null
        sleep 1
        kill -9 "$DRIVER_QEMU_PID" 2>/dev/null
        DRIVER_QEMU_PID=""
    fi
    # Hand the work dir back to the caller (evidence must be readable by non-root; the failure path does the same).
    chown -R "${_owner:-root}" "$DRIVER_WORK" 2>/dev/null || true
}

# derive <from-ref> <new-tag> <extra-containerfile-lines> -- derive a disposable verify image.
# Mirrors 78-dev-user.sh: the video/render groups may be half-initialized, so /etc/group
# must be patched first (otherwise useradd -G fails); the home dir must come from tmpfiles (bootc does not seed /var from the image).
driver_derive() {
    local from="$1" tag="$2" extra="$3"
    cat > "$DRIVER_WORK/Containerfile" <<EOF
FROM $from
RUN set -eux; \\
    grep -qE '^video:'  /etc/group || echo 'video:x:39:'   >> /etc/group; \\
    grep -qE '^render:' /etc/group || echo 'render:x:105:' >> /etc/group; \\
    (id ${DRIVER_USER} >/dev/null 2>&1 || useradd -m -G wheel,video,render -s /bin/bash ${DRIVER_USER}); \\
    echo '${DRIVER_USER}:${DRIVER_VPASS}' | chpasswd; \\
    printf '${DRIVER_USER} ALL=(ALL) NOPASSWD:ALL\n' > /etc/sudoers.d/${DRIVER_USER}; chmod 0440 /etc/sudoers.d/${DRIVER_USER}; \\
    printf 'd /var/home 0755 root root -\nd /var/home/${DRIVER_USER} 0700 ${DRIVER_USER} ${DRIVER_USER} -\n' > /etc/tmpfiles.d/${DRIVER_USER}.conf; \\
    systemctl enable sshd${extra:+; $extra}
EOF
    podman build --security-opt label=disable -t "$tag" -f "$DRIVER_WORK/Containerfile" "$DRIVER_WORK" >>"$DRIVER_LOG" 2>&1 \
        || { bad "派生镜像 $tag 构建失败,见 $DRIVER_LOG"; driver_cleanup; exit 1; }
}

# driver_init -- idempotent: reuse the qcow2 and the derived image when they are ready
# **and** were built from the current image under test (saves the ~7GB rebuild on re-runs).
# Exports: DRIVER_QCOW2 / DRIVER_IMAGE_BASE
driver_init() {
    local vm="$DRIVER_WORK/verify-image"
    local out="$DRIVER_WORK/output"
    DRIVER_PASS_FILE="$DRIVER_WORK/.verify-pass"
    DRIVER_IMAGE_BASE="localhost/daedalus-verify:base"
    DRIVER_IMAGE_TARGET="localhost/daedalus-verify:switch-target"
    DRIVER_SERIAL="$DRIVER_WORK/serial-console.log"
    : > "$DRIVER_SERIAL"
    DRIVER_QCOW2="$(find "$out/qcow2" -name '*.qcow2' 2>/dev/null | head -1)"

    # The reuse criterion must include "built from the current image under test": looking only
    # at whether the file exists lets a stale qcow2 from a previous run pose as this image's artifact, which falsifies the gate verdict.
    local fp_file="$DRIVER_WORK/.qcow2-fingerprint" fp_now
    if fp_now="$(artifact_fingerprint "$DRIVER_IMAGE")"; then :; else
        bad "取不到被测镜像 $DRIVER_IMAGE 的指纹"; exit 1
    fi
    # The artifact must be the **only** one: with several .qcow2 files in the dir, taking the first
    # by name can grab a stale one and the fingerprint gets written onto it. Both the reuse and the rebuild path enforce this.
    local qcow2_count
    qcow2_count="$(find "$out/qcow2" -name '*.qcow2' -type f 2>/dev/null | wc -l | tr -d ' ')"
    if [ "${VERIFY_FORCE_REBUILD:-0}" = "1" ]; then
        say "VERIFY_FORCE_REBUILD=1 → 丢弃旧产物重建"
        rm -f "$DRIVER_QCOW2" 2>/dev/null || true
        podman rmi -f "$DRIVER_IMAGE_BASE" >/dev/null 2>&1 || true
        DRIVER_QCOW2=""
        artifact_fp_remove "$fp_file"
    elif artifact_fp_match "$fp_file" "$fp_now" && [ "$qcow2_count" = 1 ] \
         && [ -s "${DRIVER_QCOW2:-}" ] && [ -s "$DRIVER_PASS_FILE" ] \
         && podman image exists "$DRIVER_IMAGE_BASE"; then
        ok "复用已构建产物(qcow2 与被测镜像指纹一致: $fp_now)"
        DRIVER_VPASS="$(cat "$DRIVER_PASS_FILE")"
        return 0
    else
        say "产物指纹不一致或产物不唯一 → 重建。旧=$(artifact_fp_describe "$fp_file") 新=$fp_now 现有产物数=$qcow2_count"
        rm -f "$DRIVER_QCOW2" 2>/dev/null || true
        podman rmi -f "$DRIVER_IMAGE_BASE" >/dev/null 2>&1 || true
        DRIVER_QCOW2=""
        # Delete the fingerprint before deciding to rebuild: if the build fails halfway, the next
        # round must not reuse the half-built artifact, let alone stamp it with this image's fingerprint.
        artifact_fp_remove "$fp_file"
    fi

    mkdir -p "$vm" "$out/qcow2"
    [ -s "$DRIVER_PASS_FILE" ] || { head -c12 /dev/urandom | od -An -tx1 | tr -d ' \n' >"$DRIVER_PASS_FILE"; chmod 600 "$DRIVER_PASS_FILE"; }
    DRIVER_VPASS="$(cat "$DRIVER_PASS_FILE")"

    say "driver_init · 派生一次性 verify 镜像(本地,不推 registry)"
    # Freshness of the image under test is owned by artifact_fingerprint above; checking
    # "does it exist locally" again here would bypass the remote comparison and let old content pose as this image.
    driver_derive "$DRIVER_IMAGE" "$DRIVER_IMAGE_BASE" ""
    ok "派生镜像就绪: $DRIVER_IMAGE_BASE(verify 用户: $DRIVER_USER,密码随机)"

    say "driver_init · 出 qcow2(从 base 派生镜像)"
    rm -f "$out/qcow2"/*.qcow2
    podman run --rm --privileged --security-opt label=disable \
        -v "$out/qcow2:/output" \
        -v /var/lib/containers/storage:/var/lib/containers/storage \
        quay.io/centos-bootc/bootc-image-builder:latest \
        --local --type qcow2 --output /output "$DRIVER_IMAGE_BASE" >>"$DRIVER_LOG" 2>&1 \
        || { bad "bootc-image-builder 失败,见 $DRIVER_LOG"; exit 1; }
    # The artifact must be the one this builder produced: if other .qcow2 files remain (old ones
    # that failed to delete, extra output from the builder), taking the first by name can grab
    # a stale one, and the fingerprint below would be written onto it -- presenting a stale artifact as this run's result.
    qcow2_count="$(find "$out/qcow2" -name '*.qcow2' -type f | wc -l | tr -d ' ')"
    [ "$qcow2_count" = 1 ] || { bad "产物目录里有 $qcow2_count 个 .qcow2,期望恰好 1 个(见 $DRIVER_LOG)"; exit 1; }
    DRIVER_QCOW2="$(find "$out/qcow2" -name '*.qcow2' -type f | head -1)"
    [ -n "${DRIVER_QCOW2:-}" ] || { bad "builder 没产出 qcow2"; exit 1; }
    [ -s "$DRIVER_QCOW2" ] || { bad "builder 产出的 qcow2 是空文件: $DRIVER_QCOW2"; exit 1; }
    ok "qcow2: $DRIVER_QCOW2($(du -h "$DRIVER_QCOW2" | cut -f1))"
    # Write the fingerprint last: a failure midway leaves no fingerprint claiming "artifact present but build incomplete".
    artifact_fp_write "$fp_file" "$fp_now"
}

# driver_oci_archive <tag> <out-path> -- pack the image as an OCI archive (for scp into the guest).
driver_oci_archive() {
    local tag="$1" path="$2"
    net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
        podman save --format oci-archive -o "$path" "$tag" >>"$DRIVER_LOG" 2>&1 \
        || { bad "podman save $tag 失败"; exit 1; }
    ok "OCI 归档: $path($(du -h "$path" | cut -f1))"
}

# driver_boot -- start QEMU (writable, reboots allowed) and wait for SSH. Exports DRIVER_QEMU_PID.
# With DRIVER_QEMU_SNAPSHOT=1 writes land in a temporary overlay: the base qcow2 stays clean
# and several probes can safely share one qcow2 (the overlay survives reboots, so boot/reboot sequences work as usual).
driver_boot() {
    # A previous probe that died hard may leave a qemu holding the same port; only clear our own port.
    pkill -f "hostfwd=tcp::${DRIVER_SSH_PORT}-:22" 2>/dev/null && sleep 1
    local drive_opts="if=virtio,format=qcow2"
    [ "${DRIVER_QEMU_SNAPSHOT:-0}" = 1 ] && drive_opts="$drive_opts,snapshot=on"
    qemu-system-x86_64 -machine q35,accel=kvm -cpu host -m "$DRIVER_MEM" -smp 2 \
        -nographic -drive file="$DRIVER_QCOW2",$drive_opts \
        -netdev user,id=net0,hostfwd=tcp::${DRIVER_SSH_PORT}-:22 -device virtio-net,netdev=net0 \
        ${DRIVER_QEMU_EXTRA_ARGS:-} \
        </dev/null >"$DRIVER_SERIAL" 2>&1 &
    DRIVER_QEMU_PID=$!
    info "qemu pid=$DRIVER_QEMU_PID,串口 → $DRIVER_SERIAL"

    cat > "$DRIVER_WORK/askpass.sh" <<EOF
#!/bin/sh
cat "$DRIVER_PASS_FILE"
EOF
    chmod 700 "$DRIVER_WORK/askpass.sh"
    export SSH_ASKPASS="$DRIVER_WORK/askpass.sh" SSH_ASKPASS_REQUIRE=force DISPLAY=:0
    DRIVER_SSH_OPTS=(-p "$DRIVER_SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
                     -o ConnectTimeout=8 -o LogLevel=ERROR -o PreferredAuthentications=password -o PubkeyAuthentication=no)
    if ! driver_wait_ssh "$DRIVER_BOOT_TIMEOUT"; then
        bad "等 SSH 超时;串口尾部:"
        tail -20 "$DRIVER_SERIAL" | sed 's/^/      /'
        driver_cleanup; exit 1
    fi
    DRIVER_BOOTED=1
    ok "SSH 可达(${DRIVER_USER}@127.0.0.1:${DRIVER_SSH_PORT})"
}

# gssh <cmd...> -- run inside the guest (gssh -o ... 'cmd', or gssh cmd1 '&&' cmd2).
gssh() { ssh "${DRIVER_SSH_OPTS[@]}" "${DRIVER_USER}@127.0.0.1" "$@" </dev/null; }

# gssh_scp <local> <remote> -- copy a file into the guest.
gssh_scp() {
    scp -P "$DRIVER_SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
        "$1" "${DRIVER_USER}@127.0.0.1:$2" >>"$DRIVER_LOG" 2>&1
}

# driver_wait_ssh <seconds> -- poll until SSH answers.
driver_wait_ssh() {
    local t="$1" i=0
    while [ "$i" -lt "$t" ]; do
        gssh true >/dev/null 2>&1 && return 0
        sleep 3; i=$((i+3))
    done
    return 1
}

# driver_reboot_and_wait <old boot_id> <seconds> -- wait for SSH after the guest rebooted and the
# boot_id changed; prints the new boot_id to stdout on success.
driver_reboot_and_wait() {
    local old="$1" t="$2" i=0 b
    while [ "$i" -lt "$t" ]; do
        if gssh true >/dev/null 2>&1; then
            b="$(gssh 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | tr -d '\r')"
            [ -n "$b" ] && [ "$b" != "$old" ] && { printf '%s' "$b"; return 0; }
        fi
        sleep 3; i=$((i+3))
    done
    return 1
}

# driver_verdict <PASS|FAIL> <message> -- verdicts accumulate: any FAIL makes driver_exit non-zero.
driver_verdict() {
    local v="$1"; shift
    printf '%s  %s\n' "$v" "$*"
    log "$v $*"
    [ "$v" = FAIL ] && DRIVER_FAIL_N=$((DRIVER_FAIL_N + 1))
    return 0
}

# driver_exit -- single teardown: clean up QEMU, hand the work dir back, exit code from the accumulated verdicts.
driver_exit() {
    driver_cleanup
    if [ "$DRIVER_FAIL_N" -gt 0 ]; then
        printf '\n判定: FAIL(%d 条)\n' "$DRIVER_FAIL_N"
        exit 1
    fi
    printf '\n判定: PASS\n'
    exit 0
}
