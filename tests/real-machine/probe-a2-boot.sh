#!/usr/bin/env bash
# probe-a2-boot.sh -- boot the disk produced by `bootc install to-disk`, then upgrade on it.
#
# What it falsifies
#   The 2026-11-17 A2 calibration proved `bootc install to-disk` succeeds and that the target
#   disk carries an ostree deployment -- but that disk was never booted. This probe boots it in a
#   second QEMU process and then upgrades the deployment that lives on that very disk.
#
# Why a second guest
#   The registry used by the upgrade must be reachable from the guest that owns the installed
#   deployment. A registry inside guest1 is invisible to guest2, so guest2 runs its own registry
#   at the same address; the ref string is what must match, not the registry instance.
#
# Usage: sudo VERIFY_WORK=/tmp/probe-a2-boot bash tests/real-machine/probe-a2-boot.sh
set -uo pipefail
# Whole-leg wall clock, logged on exit so CI can budget this probe against its job timeout.
A2B_T0="$(date +%s)"
A2B_EXIT_LOGGED=0
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-a2-boot.log"

# a2b_log_elapsed -- print and append the leg's elapsed seconds on every exit path.
# Installed before anything can exit, so an early failure still leaves a duration behind.
# The append is failure-tolerant: the first exits run before the work dir exists.
# The subshell guard keeps a command substitution from logging the leg as finished early.
a2b_log_elapsed() {
    local rc=$?
    [ "${BASH_SUBSHELL:-0}" -eq 0 ] || return 0
    local dt=$(( $(date +%s) - A2B_T0 ))
    # Guest2's qemu is not the driver's child: reclaim it here or it keeps 8 GiB of memory
    # and port 2224 busy for the next leg on the shared CI runner.
    if [ -n "${A2B_QEMU_PID:-}" ] && kill -0 "$A2B_QEMU_PID" 2>/dev/null; then
        kill "$A2B_QEMU_PID" 2>/dev/null || true
        sleep 1
        kill -9 "$A2B_QEMU_PID" 2>/dev/null || true
    fi
    # The exit status belongs to the evidence: a leg that died before a2b_exit still records it.
    [ "${A2B_EXIT_LOGGED:-0}" = "1" ] || \
        printf 'EXIT=%s\n' "$rc" 2>/dev/null >>"$DRIVER_LOG" || true
    printf '\nA2B_ELAPSED_SECONDS=%s\n' "$dt"
    # stderr is redirected first: on the earliest exits the work dir does not exist yet and
    # the append must fail silently instead of printing a shell error.
    printf '\nA2B_ELAPSED_SECONDS=%s\n' "$dt" 2>/dev/null >>"$DRIVER_LOG" || true
}
trap a2b_log_elapsed EXIT

# Port resolution and occupancy probing come from the shared lib: a taken port must be reported
# before qemu starts, otherwise it only surfaces as "waiting for SSH timed out".
# shellcheck source=lib/ssh-port.sh
source "$HERE/lib/ssh-port.sh"
VERIFY_SSH_PORT="$(ssh_port_resolve 2223)" || exit 2
export VERIFY_SSH_PORT
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"

# a2b_exit -- archive the verdict roll-up and the exit code, then leave with that code.
# driver_exit prints the roll-up to stdout only; capturing it here puts the verdict line
# and the exit status into the driver log, so the archived evidence carries both halves.
a2b_exit() {
    local tmp rc
    tmp="$(mktemp)"
    ( driver_exit ) >"$tmp" 2>&1
    rc=$?
    cat "$tmp"
    cat "$tmp" 2>/dev/null >>"$DRIVER_LOG" || true
    printf 'EXIT=%s\n' "$rc" 2>/dev/null >>"$DRIVER_LOG" || true
    A2B_EXIT_LOGGED=1
    rm -f "$tmp"
    exit "$rc"
}

# ---- A2B-0 · environment collection (host) -----------------------------------
# The evidence file quotes these numbers, so they must be taken from the log of THIS run.
say "A2B-0 · 环境采集(宿主)"
{
    echo "--- uname -a ---"; uname -a
    echo "--- hostname ---"; hostname
    echo "--- nproc ---"; nproc
    echo "--- free -h ---"; free -h
    echo "--- qemu-system-x86_64 --version ---"; qemu-system-x86_64 --version 2>&1 | head -2
    echo "--- podman version (host) ---"; podman version 2>&1
    echo "--- bootc --version (host) ---"
    if command -v bootc >/dev/null 2>&1; then bootc --version 2>&1; else echo "n/a(宿主无 bootc)"; fi
} 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"

driver_init

# ---- A2B-0 · images under test ----------------------------------------------
# The source image and the derived verify image are what the guest actually ran;
# their ids and digests are recorded from the local store, never from memory.
say "A2B-0 · 环境采集(被测镜像)"
{
    echo "--- source image ($DRIVER_IMAGE) ---"
    podman image inspect "$DRIVER_IMAGE" --format 'Id={{.Id}} Digest={{.Digest}} RepoDigests={{.RepoDigests}}' 2>&1 \
        || echo "n/a(本地没有这个 ref)"
    echo "--- derived verify image ($DRIVER_IMAGE_BASE) ---"
    podman image inspect "$DRIVER_IMAGE_BASE" --format 'Id={{.Id}} Digest={{.Digest}}' 2>&1 \
        || echo "n/a(本地没有这个 ref)"
} 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"

# ---- constants and target disk ---------------------------------------------
# The single ref string shared by the install source (guest1) and the later guest2 push: upgrade
# follows the deployment origin verbatim, so the string must match character for character.
A2B_REF="127.0.0.1:5000/daedalus-verify:latest"
# The install target is a host-side qcow2 file rebuilt on every run -- never a host disk.
# The name avoids the A2 probe's a2-vdb.qcow2 in the shared work dir.
A2B_VDB="$DRIVER_WORK/a2-boot-vdb.qcow2"
rm -f "$A2B_VDB"
qemu-img create -f qcow2 "$A2B_VDB" 20G >/dev/null
# The vdb drive carries no snapshot=on: writes must land in the host file for guest2 to boot it.
# DRIVER_QEMU_SNAPSHOT=1 only applies to the base image disk (DRIVER_QCOW2).
export DRIVER_QEMU_EXTRA_ARGS="-drive file=$A2B_VDB,if=virtio,format=qcow2"
DRIVER_QEMU_SNAPSHOT=1
# Same rationale as the A2 probe: guest1 loads the 2.2GB image, runs a registry and builds.
DRIVER_MEM="${VERIFY_MEM:-8192}"

ssh_port_guard "$DRIVER_SSH_PORT" || exit 3
driver_boot

# ---- guest1-side helpers ---------------------------------------------------
A2B_REG_NAME=a2b-registry
A2B_REG_VOL=a2b-registry-data
A2B_REG_PORT=5000
# Registry image candidates, sent from the host into the guest (the guest has no outside network).
A2B_REG_CANDIDATES=(
    "public.ecr.aws/docker/library/registry:2"
    "docker.io/library/registry:2"
)
A2B_REG_IMAGE=""

# guest_a2b_registry_up -- start a local registry inside guest1 on port 5000.
# The data lives in a named volume, not a bind mount: under SELinux enforcing a bind mount is
# refused (registry reports 500 `mkdir /var/lib/registry/docker: permission denied`).
guest_a2b_registry_up() {
    local img="" c regtar
    for c in "${A2B_REG_CANDIDATES[@]}"; do
        gssh "sudo podman image exists '$c'" >/dev/null 2>&1 && { img="$c"; break; }
    done
    if [ -z "$img" ]; then
        for c in "${A2B_REG_CANDIDATES[@]}"; do
            regtar="$DRIVER_WORK/a2b-registry-$(printf '%s' "$c" | tr '/:' '__').tar"
            if [ ! -s "$regtar" ]; then
                podman image exists "$c" >/dev/null 2>&1 || \
                    net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
                        podman pull --retry 3 --retry-delay 5s "$c" >>"$DRIVER_LOG" 2>&1 || continue
                # Write a temp name first, then rename: a save killed midway leaves a half archive.
                rm -f "$regtar.part"
                net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
                    podman save --format oci-archive -o "$regtar.part" "$c" >>"$DRIVER_LOG" 2>&1 || continue
                mv -f "$regtar.part" "$regtar"
            fi
            gssh_scp "$regtar" /home/verify/a2b-registry.tar >/dev/null 2>&1 || continue
            gssh "sudo podman load -i /home/verify/a2b-registry.tar" >/dev/null 2>&1 || continue
            gssh "sudo podman image exists '$c'" >/dev/null 2>&1 && { img="$c"; break; }
        done
    fi
    [ -n "$img" ] || { warn "guest1 内拿不到 registry 镜像(候选: ${A2B_REG_CANDIDATES[*]})"; return 1; }
    A2B_REG_IMAGE="$img"
    gssh "sudo podman rm -f $A2B_REG_NAME >/dev/null 2>&1; sudo podman run -d --name $A2B_REG_NAME -p $A2B_REG_PORT:$A2B_REG_PORT -v $A2B_REG_VOL:/var/lib/registry '$img'" >/dev/null 2>&1 || return 1
    local i=0 probe_out="" probe_rc=1
    while [ "$i" -lt 90 ]; do
        # The readiness probe's own answer is the evidence that the registry replied,
        # so body and exit code are archived instead of being discarded.
        probe_out="$(gssh "sudo podman exec $A2B_REG_NAME wget -q -O- http://127.0.0.1:$A2B_REG_PORT/v2/ 2>&1")"
        probe_rc=$?
        if [ "$probe_rc" -eq 0 ]; then
            printf '      [registry /v2/ 探测] wget 退出码=%s 响应体=%s\n' "$probe_rc" "$(printf '%s' "$probe_out" | tr -d '\r' | head -c 200)" | tee -a "$DRIVER_LOG"
            return 0
        fi
        sleep 2; i=$((i+2))
    done
    return 1
}

# ---- A2B-1 · local registry inside guest1 ----------------------------------
say "A2B-1 · guest1 内本地 registry"
if guest_a2b_registry_up \
    && gssh "sudo mkdir -p /etc/containers/registries.conf.d && printf '[[registry]]\nlocation = \"127.0.0.1:$A2B_REG_PORT\"\ninsecure = true\n' | sudo tee /etc/containers/registries.conf.d/999-a2-boot.conf >/dev/null" >/dev/null 2>&1; then
    gssh "cat /etc/containers/registries.conf.d/999-a2-boot.conf" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    ok "本地 registry 就绪(127.0.0.1:$A2B_REG_PORT,镜像 ${A2B_REG_IMAGE:-?})"
    driver_verdict PASS "A2B-1 guest1 内 registry 就绪 (127.0.0.1:5000)"
else
    driver_verdict FAIL "A2B-1 guest1 内 registry 未就绪 (127.0.0.1:5000)"
    a2b_exit
fi

# ---- A2B-1b · push source image to $A2B_REF, pull it back locally -----------
say "A2B-1b · 源镜像 push 成 $A2B_REF 再 pull 回本地"
SRC_TAR="$DRIVER_WORK/a2b-source.tar"
driver_oci_archive "$DRIVER_IMAGE_BASE" "$SRC_TAR"
if ! gssh_scp "$SRC_TAR" /home/verify/a2b-source.tar; then
    driver_verdict FAIL "A2B-1b 源镜像归档送进 guest1 失败"
    a2b_exit
fi
# The guest root disk is only 8.4G: drop the archive right after load (same as the A2 probe).
# The local registry is http on loopback, so both push and pull need --tls-verify=false.
PUSH_OUT="$(gssh "sudo podman load -i /home/verify/a2b-source.tar 2>&1 | tail -2; sudo rm -f /home/verify/a2b-source.tar; sudo podman tag localhost/daedalus-verify:base '$A2B_REF' 2>&1; sudo podman push --tls-verify=false '$A2B_REF' 2>&1 | tail -3; sudo podman pull --tls-verify=false '$A2B_REF' 2>&1 | tail -2; echo '---refs---'; sudo podman images --format '{{.Repository}}:{{.Tag}}'" 2>&1)"
printf '%s\n' "$PUSH_OUT" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
A2B_LOCAL_REFS="$(printf '%s\n' "$PUSH_OUT" | sed -n '/^---refs---$/,$p' | tail -n +2 | tr -d '\r')"
if printf '%s\n' "$A2B_LOCAL_REFS" | grep -qxF "$A2B_REF"; then
    driver_verdict PASS "A2B-1b 本地已回读到 $A2B_REF"
else
    driver_verdict FAIL "A2B-1b 本地没有 $A2B_REF 这个 ref"
    a2b_exit
fi

# ---- A2B-2 · bootc install to-disk against /dev/vdb -----------------------
say "A2B-2 · bootc install to-disk /dev/vdb"
# Run bootc inside the image being installed (the shape bootc's --help demands).
INST_OUT="$(gssh "sudo timeout 1500 podman run --rm --privileged --pid=host --security-opt label=disable -v /var/lib/containers/storage:/var/lib/containers/storage --entrypoint /usr/bin/bootc '$A2B_REF' install to-disk --wipe /dev/vdb 2>&1; echo RC=\$?" 2>&1)"
# The whole install output is archived: a truncated tail cannot show where a failing
# install stopped. Only a very long output is shortened, and then the cut is marked.
A2B_INST_LINES="$(printf '%s\n' "$INST_OUT" | wc -l | tr -d ' ')"
if [ "${A2B_INST_LINES:-0}" -gt 200 ]; then
    printf '%s\n' "$INST_OUT" | head -150 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    printf '      …(截断:共 %s 行,省略中段)…\n' "$A2B_INST_LINES" | tee -a "$DRIVER_LOG"
    printf '%s\n' "$INST_OUT" | tail -40 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
else
    printf '%s\n' "$INST_OUT" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
fi
INS_RC="$(printf '%s\n' "$INST_OUT" | sed -n 's/^RC=//p' | tail -1 | tr -d '\r')"
info "install rc=${INS_RC:-?}"
if [ "${INS_RC:-1}" != "0" ]; then
    driver_verdict FAIL "A2B-2 install rc=${INS_RC:-?}"
    a2b_exit
fi

# ---- locate vdb root partition, read back deployment commit and origin -----
say "A2B-2/3 · vdb 根分区上的部署 commit 与 origin"
# The root partition is not assumed to be the first xfs partition: mount each xfs candidate
# read-only and pick the one that holds ostree/deploy.
PART="$(gssh "lsblk -ln -o NAME,FSTYPE /dev/vdb 2>&1" 2>&1)"
info "目标盘分区: $(printf '%s' "$PART" | tr '\n' ' ')"
ROOT_PART=""
for p in $(printf '%s\n' "$PART" | awk '$2=="xfs"{print $1}'); do
    probe="$(gssh "sudo mkdir -p /mnt/a2bprobe && sudo mount -o ro /dev/$p /mnt/a2bprobe 2>/dev/null && (ls -d /mnt/a2bprobe/ostree/deploy 2>/dev/null || echo NOT_ROOT); sudo umount /mnt/a2bprobe 2>/dev/null" 2>&1)"
    printf '%s\n' "$probe" | sed "s/^/      [候选根分区 $p] /" | tee -a "$DRIVER_LOG"
    if printf '%s' "$probe" | grep -q "ostree/deploy"; then ROOT_PART="$p"; break; fi
done

A2B_VDB_COMMIT=""
A2B_VDB_ORIGIN=""
if [ -n "$ROOT_PART" ]; then
    A2B_ROOT_MNT=/mnt/a2broot
    DEPLOY_OUT="$(gssh "sudo mkdir -p $A2B_ROOT_MNT && sudo mount -o ro /dev/$ROOT_PART $A2B_ROOT_MNT && { echo '---ostree-status---'; sudo ostree admin status --sysroot=$A2B_ROOT_MNT 2>&1 | head -12; echo '---origin---'; sudo sh -c 'cat $A2B_ROOT_MNT/ostree/deploy/*/deploy/*.origin 2>/dev/null | head -8'; echo '---loader-entries---'; sudo sh -c 'cat $A2B_ROOT_MNT/boot/loader/entries/*.conf 2>/dev/null'; echo '---end---'; }; sudo umount $A2B_ROOT_MNT" 2>&1)"
    printf '%s\n' "$DEPLOY_OUT" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    # `ostree admin status` prints `default <sha>.0`; the commit sha is the part before `.0`.
    A2B_VDB_COMMIT="$(printf '%s\n' "$DEPLOY_OUT" | sed -n 's/^[[:space:]]*default \([0-9a-f]\{64\}\)\.0.*/\1/p' | head -1 | tr -d '\r')"
    A2B_VDB_ORIGIN="$(printf '%s\n' "$DEPLOY_OUT" | sed -n '/^---origin---$/,/^---loader-entries---$/p' | grep -m1 '^container-image-reference=' | tr -d '\r')"
    LOADER_ENTRIES="$(printf '%s\n' "$DEPLOY_OUT" | sed -n '/^---loader-entries---$/,/^---end---$/p')"
    if printf '%s\n' "$LOADER_ENTRIES" | grep -q 'console=ttyS0'; then
        info "loader entries 含 console=ttyS0"
    else
        warn "loader entries 缺 console=ttyS0"
    fi
    if printf '%s\n' "$LOADER_ENTRIES" | grep -q 'root=UUID='; then
        info "loader entries 含 root=UUID="
    else
        warn "loader entries 缺 root=UUID="
    fi
fi
info "A2B_VDB_COMMIT=${A2B_VDB_COMMIT:-<空>}"
info "A2B_VDB_ORIGIN=${A2B_VDB_ORIGIN:-<空>}"

# A2B-2 passes only when install returned 0 AND the root partition holds a deployment.
if [ -n "$ROOT_PART" ] && [ -n "$A2B_VDB_COMMIT" ]; then
    driver_verdict PASS "A2B-2 install rc=0 且 vdb 根分区($ROOT_PART)上有 ostree 部署(commit=$A2B_VDB_COMMIT)"
else
    driver_verdict FAIL "A2B-2 install rc=0 但 vdb 根分区(${ROOT_PART:-<无>})上没有 ostree 部署"
fi

# A2B-3 compares the origin line verbatim; any other origin cannot be upgraded later.
A2B_ORIGIN_EXPECTED="container-image-reference=ostree-unverified-registry:$A2B_REF"
if [ "$A2B_VDB_ORIGIN" = "$A2B_ORIGIN_EXPECTED" ]; then
    driver_verdict PASS "A2B-3 vdb 部署 origin 是 registry ref($A2B_VDB_ORIGIN)"
else
    driver_verdict FAIL "A2B-3 vdb 部署 origin 不是 registry ref（实测=${A2B_VDB_ORIGIN:-<空>}，期望=ostree-unverified-registry:$A2B_REF）"
    a2b_exit
fi

# ---- A2B-4 · guest1 flush + graceful poweroff + host-side disk persisted --
say "A2B-4 · guest1 正常关机并核对宿主侧 a2-boot-vdb.qcow2 落盘"

# Step 1: flush guest1 filesystems, then capture the pre-shutdown block view as evidence.
info "A2B-4 step1 · guest1 sync 与关停前 lsblk"
gssh "sudo sync; lsblk -o NAME,SIZE,TYPE,FSTYPE /dev/vdb" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"

# a2b_qemu_alive <pid> -- true while the qemu process exists and is not a reaped-pending zombie.
a2b_qemu_alive() {
    local pid="$1" st
    kill -0 "$pid" 2>/dev/null || return 1
    st="$(ps -o stat= -p "$pid" 2>/dev/null | tr -d '[:space:]')"
    [ -n "$st" ] && [ "${st#Z}" = "$st" ]
}

# Step 2: ask guest1 to power off (not kill -9); force-kill only after the timeout and say so.
info "A2B-4 step2 · guest1 内 systemctl poweroff,轮询 qemu 退出(上限 ${DRIVER_BOOT_TIMEOUT}s)"
A2B_SHUT_PID="$DRIVER_QEMU_PID"
gssh "sudo systemctl poweroff" >/dev/null 2>&1 || true
A2B_SHUT_WAIT=0
while [ "$A2B_SHUT_WAIT" -lt "$DRIVER_BOOT_TIMEOUT" ]; do
    a2b_qemu_alive "$A2B_SHUT_PID" || break
    sleep 2
    A2B_SHUT_WAIT=$((A2B_SHUT_WAIT + 2))
done
if a2b_qemu_alive "$A2B_SHUT_PID"; then
    warn "A2B-4 强杀: guest1 在 ${DRIVER_BOOT_TIMEOUT}s 内未自行关机,driver_cleanup 强杀 qemu(可能丢脏页,后续 A2B-4 落盘证据要打折)"
    driver_cleanup
else
    wait "$A2B_SHUT_PID" 2>/dev/null || true
    info "A2B-4 guest1 正常关机,qemu 在 ${A2B_SHUT_WAIT}s 内退出(pid=$A2B_SHUT_PID)"
fi
# Cleared so driver_exit's cleanup does not report a second kill on an already-dead pid.
DRIVER_QEMU_PID=""

# Step 3: assert the host-side target disk really persisted (verdict A2B-4).
A2B_VDB_MIN_BYTES=$((1024 * 1024 * 1024))
A2B_VDB_SIZE=0
[ -f "$A2B_VDB" ] && A2B_VDB_SIZE="$(stat -c %s "$A2B_VDB" 2>/dev/null || echo 0)"
ls -l "$A2B_VDB" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
A2B_INFO_ERR_FILE="$DRIVER_WORK/a2b-qemu-img-info.err"
A2B_QEMU_INFO="$(qemu-img info "$A2B_VDB" 2>"$A2B_INFO_ERR_FILE")"
A2B_QEMU_INFO_RC=$?
A2B_QEMU_INFO_ERR="$(cat "$A2B_INFO_ERR_FILE" 2>/dev/null)"
rm -f "$A2B_INFO_ERR_FILE"
printf '%s\n' "$A2B_QEMU_INFO" | head -5 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
[ -n "$A2B_QEMU_INFO_ERR" ] && printf '%s\n' "$A2B_QEMU_INFO_ERR" | sed 's/^/      [stderr] /' | tee -a "$DRIVER_LOG"
info "A2B-4 实测字节数: $A2B_VDB_SIZE(下限 ${A2B_VDB_MIN_BYTES}, qemu-img info rc=${A2B_QEMU_INFO_RC})"
if [ -f "$A2B_VDB" ] && [ "$A2B_VDB_SIZE" -gt 0 ] && [ "$A2B_QEMU_INFO_RC" -eq 0 ] \
    && [ -z "$A2B_QEMU_INFO_ERR" ] && [ "$A2B_VDB_SIZE" -ge "$A2B_VDB_MIN_BYTES" ]; then
    driver_verdict PASS "A2B-4 宿主侧盘已落盘 ($A2B_VDB 实测 $A2B_VDB_SIZE 字节, qemu-img info 无错误)"
else
    driver_verdict FAIL "A2B-4 宿主侧盘落盘不成立 (存在=$([ -f "$A2B_VDB" ] && echo yes || echo no), 实测字节=$A2B_VDB_SIZE, 下限=$A2B_VDB_MIN_BYTES, qemu-img rc=$A2B_QEMU_INFO_RC, qemu-img stderr=${A2B_QEMU_INFO_ERR:-<空>})"
fi

# Step 4: record the final Task 1 variable values for Task 3/4 verbatim comparison.
say "A2B-4 step4 · Task 1 变量最终值"
info "A2B_VDB_COMMIT=${A2B_VDB_COMMIT:-<空>}"
info "A2B_VDB_ORIGIN=${A2B_VDB_ORIGIN:-<空>}"
info "A2B_REF=$A2B_REF"

# ---- guest2: boot the installed disk, then upgrade on it ----------------------
# The guest2 half lives in its own file so the leg stays under the 600-line shell gate.
# shellcheck source=lib/a2b-guest2.sh
source "$HERE/lib/a2b-guest2.sh"
