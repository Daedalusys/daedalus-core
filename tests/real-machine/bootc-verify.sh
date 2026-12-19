#!/usr/bin/env bash
# =============================================================================
# bootc-verify.sh -- verify on an x86-64-v3 host that a bootc image "really boots"
# =============================================================================
# What it solves
#   CI only produces qcow2 (daedalus-core build-qcow2 job) and never boots it;
#   on 2026-10-22 there was one manual boot success, but no log survived and the script was not in version control.
#   This script freezes "download/get the qcow2 -> boot under KVM -> capture the login prompt on serial -> keep evidence".
#
# Why x86-64-v3 is required
#   AlmaLinux 10's glibc hard-requires x86-64-v3 (avx2/bmi1/bmi2/fma/movbe/xsave).
#   On a host without avx2 the container fails with `Fatal glibc error: CPU does not support
#   x86-64-v3`, and qemu with the default qemu64 model (v1 only) hits the same rule -- so -cpu host is required.
#
# Usage (on the target host; needs root to install qemu and start KVM)
#   sudo ./bootc-verify.sh                     # full flow
#   sudo ./bootc-verify.sh --qcow2 /path/disk.qcow2    # use an existing qcow2, skip download/build
#   sudo ./bootc-verify.sh --only-preflight    # preflight only, install nothing, touch no disks
#   ./bootc-verify.sh --only-preflight --no-kvm   # for CI: on a runner without /dev/kvm only check arch + v3
#   ./bootc-verify.sh --help
#
# Environment variables
#   VERIFY_WORK          work dir (default: ~/daedalus-verify of the user who invoked sudo)
#   VERIFY_IMAGE         image used to build the qcow2 (default ghcr.io/daedalusys/daedalus-os:latest)
#   VERIFY_RUN_ID        CI run id to download the artifact from (unset = do not download, build locally)
#   VERIFY_MEM           boot memory MiB (default 4096)
#   VERIFY_BOOT_TIMEOUT  seconds to wait for the login prompt (default 180)
#   VERIFY_SSH_PORT      host port for hostfwd (default 2222; stagger when multiple workers share a host)
#
# Safety boundary
#   - Writes only to $VERIFY_WORK; touches no host block device (no bootc install, no dd to any disk).
#   - Mounts the qcow2 with snapshot=on: guest writes go to a temporary overlay, delivered bytes stay
#     unchanged, so the sha256 in the evidence can reproduce the delivered artifact itself (the script asserts the digest did not change).
#   - Package installation only runs dnf install podman qemu-kvm qemu-img (reversible).
#   - qemu ends via timeout + explicit kill; no leftover processes and it never occupies the host's port 22 (hostfwd uses 2222).
#   - Records lsblk before and after and compares at the end, proving the host disks were not written.
#
# Exit codes
#   0  boot succeeded (login prompt on serial, no kernel panic)
#   1  boot failed (panic / no output / no login before timeout)
#   2  prerequisite not met (not x86-64-v3, no /dev/kvm, not enough disk, missing tool that cannot be installed)
#   3  hostfwd port conflict (host port already taken; environment issue, unrelated to the artifact, qemu not started)
# =============================================================================

set -uo pipefail

WORK="${VERIFY_WORK:-}"
IMAGE="${VERIFY_IMAGE:-ghcr.io/daedalusys/daedalus-os:latest}"
RUN_ID="${VERIFY_RUN_ID:-}"
MEM="${VERIFY_MEM:-4096}"
BOOT_TIMEOUT="${VERIFY_BOOT_TIMEOUT:-180}"
# hostfwd port is configurable (default stays the historical 2222): when several workers run QEMU on one host
# it staggers them so they do not fight over the same host port. This script reads serial only, no SSH needed.
# Port resolution and occupancy probing come from the shared lib: a taken port must be reported before qemu starts,
# otherwise it only falls back to QEMU_EXITED, making the investigator suspect a broken qcow2 first.
# shellcheck source=/dev/null
. "$(dirname -- "${BASH_SOURCE[0]}")/lib/ssh-port.sh"
# Image pull/export goes through the bounded+retry helper: one hung pull can eat the whole leg's job timeout,
# while a slow-but-succeeding large image pull (measured: 2.25 GB took 42 minutes) cannot be cut by a short timeout.
# shellcheck source=/dev/null
. "$(dirname -- "${BASH_SOURCE[0]}")/lib/net-retry.sh"
SSH_PORT="$(ssh_port_resolve 2222)" || exit 2
QCOW2=""
# A qcow2 explicitly passed with --qcow2 is caller-supplied and outside the reuse criterion: its provenance is
# unknown to this script, and checking it against the image in this script would only fail a good artifact.
QCOW2_EXTERNAL=0
ONLY_PREFLIGHT=0
NO_KVM=0

c_say()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }
c_info() { printf '   %s\n' "$*"; }
c_ok()   { printf '\033[1;32m   OK %s\033[0m\n' "$*"; }
c_warn() { printf '\033[1;33m   !! %s\033[0m\n' "$*"; }
c_bad()  { printf '\033[1;31m   XX %s\033[0m\n' "$*" >&2; }

# EL9's QEMU system emulator is not called qemu-system-x86_64 but /usr/libexec/qemu-kvm
# (provided by qemu-kvm-core, no /usr/bin symlink). Debian/Ubuntu use qemu-system-x86_64.
# Resolve by availability, do not guess by distribution.
QEMU_BIN=""
resolve_qemu() {
    local c
    for c in qemu-system-x86_64 qemu-kvm /usr/libexec/qemu-kvm; do
        if command -v "$c" >/dev/null 2>&1; then QEMU_BIN="$(command -v "$c")"; return 0; fi
    done
    QEMU_BIN=""
    return 1
}

# The fingerprint tool is bound to the image under test: before reusing a qcow2 we must confirm it was built
# from the **current** image. This script may be copied elsewhere and run on its own (the logs even show scp to /tmp then sudo),
# in which case the decision function is absent -- treat that as "no reuse capability" (fall back to no reuse), never as "comparison passed".
_here="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
if [ -r "$_here/lib/artifact-fingerprint.sh" ]; then
    # shellcheck source=lib/artifact-fingerprint.sh
    . "$_here/lib/artifact-fingerprint.sh"
fi
artifact_fp_available() { [ "$(type -t artifact_fingerprint 2>/dev/null)" = function ]; }


usage() { sed -n '2,40p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0; }

while [ $# -gt 0 ]; do
    case "$1" in
        --qcow2)          [ -n "${2:-}" ] || { echo "--qcow2 需要文件路径(用 --help)" >&2; exit 2; }
                          QCOW2="$2"; QCOW2_EXTERNAL=1; shift 2 ;;
        --qcow2=*)        QCOW2="${1#*=}"; QCOW2_EXTERNAL=1; shift ;;
        --only-preflight) ONLY_PREFLIGHT=1; shift ;;
        --no-kvm)         NO_KVM=1; shift ;;
        -h|--help)        usage ;;
        *) echo "未知参数: $1(用 --help)" >&2; exit 2 ;;
    esac
done

# Work dir lives under the home of the user who invoked sudo: root's ~ is dr-xr-x---,
# artifacts landing there cannot be read back by that user, and logs cannot be pasted afterwards.
_invoker="${SUDO_USER:-$USER}"
_invoker_home="$(getent passwd "$_invoker" 2>/dev/null | cut -d: -f6)"
[ -n "${_invoker_home:-}" ] || _invoker_home="$HOME"
WORK="${WORK:-$_invoker_home/daedalus-verify}"
LOG="$WORK/bootc-verify.log"
SERIAL="$WORK/serial-console.log"
mkdir -p "$WORK" || { echo "无法创建工作目录 $WORK" >&2; exit 2; }
: > "$LOG"
_orig_owner="$_invoker:$(id -gn "$_invoker" 2>/dev/null || echo "$_invoker")"
chown -R "$_orig_owner" "$WORK" 2>/dev/null || true

log() { printf '%s\n' "$*" >>"$LOG"; }
say() { c_say "$*"; log ""; log "== $* =="; }
info(){ c_info "$*"; log "   $*"; }
ok()  { c_ok "$*"; log "   OK $*"; }
warn(){ c_warn "$*"; log "   !! $*"; }
bad() { c_bad "$*"; log "   XX $*"; }

# --no-kvm only combines with --only-preflight: the boot leg cannot work without /dev/kvm, and allowing it to
# "bypass" the boot check would open a hole for false greens (the exact shape this plan aims to eliminate).
if [ "$NO_KVM" = 1 ] && [ "$ONLY_PREFLIGHT" != 1 ]; then
    bad "--no-kvm 只与 --only-preflight 组合有效(引导腿无 KVM 必失败)"
    exit 2
fi

need_root() {
    [ "$(id -u)" -eq 0 ] && return 0
    c_bad "需要 root:请用 sudo 运行本脚本(装包与 /dev/kvm 都需要)"
    exit 2
}

# ---------------------------------------------------------------------------
say "Phase 0 · preflight"
info "工作目录 : $WORK"
info "目标镜像 : $IMAGE"
info "日志     : $LOG"

arch="$(uname -m)"
if [ "$arch" != "x86_64" ]; then
    bad "架构 $arch 不是 x86_64,本脚本只覆盖 amd64"
    exit 2
fi

missing_flags=""
for f in avx2 bmi1 bmi2 fma movbe xsave; do
    grep -qw "$f" /proc/cpuinfo || missing_flags="$missing_flags $f"
done
if [ -n "$missing_flags" ]; then
    bad "CPU 不支持 x86-64-v3,缺:$missing_flags"
    bad "AlmaLinux 10 起 glibc 硬性要求 v3;换一台 avx2 机器再跑"
    exit 2
fi
ok "CPU 支持 x86-64-v3($(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ //'))"

if [ -c /dev/kvm ] && [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
    ok "/dev/kvm 可读写(硬加速可用)"
elif [ "$NO_KVM" = 1 ]; then
    # Explicit degradation: only KVM is dropped; architecture and x86-64-v3 are still checked (those are AlmaLinux 10's
    # hard requirements). The boot verification leg still has to run on real hardware (this script's no-arg mode).
    warn "/dev/kvm 不可用(--no-kvm 显式降级):引导腿需在真机跑,本模式只验 CPU/架构"
else
    bad "/dev/kvm 不可用;无 KVM 时 -cpu host 不可用,引导会失败"
    exit 2
fi

avail_gb="$(df -BG --output=avail "$WORK" 2>/dev/null | tail -1 | tr -dc '0-9')"
info "工作目录可用空间: ${avail_gb:-?} GB"
if [ "${avail_gb:-0}" -lt 15 ]; then
    warn "可用空间 < 15 GB;qcow2 约 1.3 GB,但 podman 存储/解包会额外占用"
fi

say "Phase 0.1 · 宿主盘基线(用于事后证明未被写入)"
lsblk -o NAME,SIZE,TYPE,MOUNTPOINT >"$WORK/lsblk-before.txt" 2>&1
cat /proc/cmdline >"$WORK/cmdline-before.txt" 2>&1
[ -r /etc/fstab ] && cp /etc/fstab "$WORK/fstab-before.txt" 2>/dev/null || true
ok "已记录 lsblk / cmdline / fstab 基线"

if [ "$ONLY_PREFLIGHT" = 1 ]; then
    say "只体检模式,停止"
    info "日志: $LOG"
    exit 0
fi

need_root

# ---------------------------------------------------------------------------
say "Phase 1 · 工具链"
need_pkgs=""
command -v podman >/dev/null 2>&1 || need_pkgs="$need_pkgs podman"
resolve_qemu || need_pkgs="$need_pkgs qemu-kvm"
command -v qemu-img >/dev/null 2>&1 || need_pkgs="$need_pkgs qemu-img"
# Note: EL9 has no package named qemu-system-x86 (measured: dnf download says "No available packages"),
# the QEMU system emulator is provided by qemu-kvm, with the binary at /usr/libexec/qemu-kvm.
if [ -n "$need_pkgs" ]; then
    info "需要安装:$need_pkgs"
    if command -v dnf >/dev/null 2>&1; then
        # shellcheck disable=SC2086
        if ! dnf install -y $need_pkgs >>"$LOG" 2>&1; then
            bad "dnf install 失败,详见 $LOG"
            exit 2
        fi
    elif command -v apt-get >/dev/null 2>&1; then
        if ! apt-get update -y >>"$LOG" 2>&1 || ! apt-get install -y podman qemu-system-x86 qemu-utils >>"$LOG" 2>&1; then
            bad "apt-get install 失败,详见 $LOG"
            exit 2
        fi
    else
        bad "既没有 dnf 也没有 apt-get,无法自动安装"
        exit 2
    fi
fi
command -v podman >/dev/null 2>&1 && ok "podman → $(command -v podman)" || { bad "缺 podman"; exit 2; }
command -v qemu-img >/dev/null 2>&1 && ok "qemu-img → $(command -v qemu-img)" || { bad "缺 qemu-img"; exit 2; }
if resolve_qemu; then
    ok "qemu → $QEMU_BIN"
    "$QEMU_BIN" --version | head -1 | sed 's/^/   /' | tee -a "$LOG"
else
    bad "装了 qemu-kvm 仍找不到系统模拟器(试过 qemu-system-x86_64 / qemu-kvm / /usr/libexec/qemu-kvm)"
    bad "排查:rpm -ql qemu-kvm-core | grep -E 'qemu-(system|kvm)'"
    exit 2
fi

# ---------------------------------------------------------------------------
say "Phase 2 · 取得 qcow2"
# Artifact provenance flows into the Summary: the verdict must state whose image was booted.
QCOW2_SOURCE=""
if [ -n "$QCOW2" ]; then
    [ -f "$QCOW2" ] || { bad "--qcow2 指向的文件不存在: $QCOW2"; exit 2; }
    info "使用外部指定的 qcow2: $QCOW2"
    info "外部产物不做镜像指纹校验(来源由调用方负责)"
    QCOW2_SOURCE="external"
else
    QCOW2="$WORK/disk.qcow2"
    # The reuse criterion must include "this qcow2 was built from the current $IMAGE": the self-hosted runner's
    # work dir persists across runs, and checking only file existence lets a previous run's artifact pose as this run's result.
    FP_FILE="$WORK/.qcow2-fingerprint"
    if artifact_fp_available; then
        fp_now="$(artifact_fingerprint "$IMAGE")" || { bad "取不到被测镜像 $IMAGE 的指纹"; exit 2; }
        if [ "${VERIFY_FORCE_REBUILD:-0}" = "1" ]; then
            say "VERIFY_FORCE_REBUILD=1 → 丢弃旧产物重建"
            rm -f "$QCOW2"
        elif artifact_fp_match "$FP_FILE" "$fp_now" && [ -s "$QCOW2" ]; then
            ok "复用已有 $QCOW2($(du -h "$QCOW2" | cut -f1),与被测镜像指纹一致: $fp_now)"
            QCOW2_SOURCE="local-build"
        else
            [ -s "$QCOW2" ] && say "产物指纹不一致 → 重建。旧=$(artifact_fp_describe "$FP_FILE") 新=$fp_now"
            rm -f "$QCOW2"
        fi
    else
        # With no fingerprint tool available, degrade to "no reuse": never degrade to "cannot compare means match".
        warn "找不到指纹工具(artifact-fingerprint.sh)→ 本次不复用任何旧产物"
        rm -f "$QCOW2"
    fi

    if [ -z "$QCOW2_SOURCE" ] && [ -n "$RUN_ID" ] && command -v gh >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then
        # Only accept a caller-explicit run: auto-picking the latest successful run's qcow2 has no link to
        # $IMAGE yet gets treated as boot evidence for $IMAGE -- that is this incident's mismatch shape in another spot.
        # With no run specified, build locally so provenance can be declared.
        rid="$RUN_ID"
        info "下载 artifact daedalus-os-qcow2-headless(run $rid)"
        rm -rf "$WORK/dl" 2>/dev/null || true
        if gh run download "$rid" --repo Daedalusys/daedalus-core \
               -n daedalus-os-qcow2-headless -D "$WORK/dl" >>"$LOG" 2>&1; then
            found="$(find "$WORK/dl" -name '*.qcow2' -type f | head -1)"
            if [ -n "$found" ]; then
                mv "$found" "$QCOW2"
                ok "已取得 $QCOW2($(du -h "$QCOW2" | cut -f1))"
                QCOW2_SOURCE="ci-artifact"
            else
                bad "artifact 里没有 .qcow2(目录:$(ls -A "$WORK/dl" 2>/dev/null | head -5 | tr '\n' ' '))"
            fi
        else
            bad "gh run download 失败,详见 $LOG"
        fi
    elif [ -z "$QCOW2_SOURCE" ] && [ -z "$RUN_ID" ]; then
        info "未指定 VERIFY_RUN_ID → 不取 CI artifact(其与 $IMAGE 无可声明的关联),改为自己构建"
    elif [ -z "$QCOW2_SOURCE" ]; then
        warn "gh 不可用或未登录"
    fi

    if [ ! -f "$QCOW2" ]; then
        say "Phase 2.1 · 回退:本地用 bootc-image-builder 造 qcow2"
        info "会 podman pull $IMAGE(~7 GB)并 rootful 构建,耗时较长"
        net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
            podman pull --retry 3 --retry-delay 5s "$IMAGE" >>"$LOG" 2>&1 \
            || { bad "podman pull 失败,详见 $LOG"; exit 2; }
        net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
            podman save --format oci-archive -o "$WORK/daedalus-os.oci.tar" "$IMAGE" >>"$LOG" 2>&1 \
            || { bad "podman save 失败,详见 $LOG"; exit 2; }
        podman load -i "$WORK/daedalus-os.oci.tar" >>"$LOG" 2>&1 \
            || { bad "podman load 失败,详见 $LOG"; exit 2; }
        # Building pulls $IMAGE again, so the fingerprint must be computed from the post-pull content; otherwise an old digest gets recorded.
        if artifact_fp_available; then
            fp_now="$(artifact_fingerprint "$IMAGE")" \
                || { bad "取不到被测镜像 $IMAGE 的指纹"; exit 2; }
        fi
        podman run --rm --privileged \
            -v "$WORK":/output \
            -v /var/lib/containers/storage:/var/lib/containers/storage \
            --security-opt label=disable \
            quay.io/centos-bootc/bootc-image-builder:latest \
            --type qcow2 --local "$IMAGE" >>"$LOG" 2>&1 \
            || { bad "bootc-image-builder 失败,详见 $LOG"; exit 2; }
        # Only count artifacts under $WORK excluding dl/: an old download dir may hold a qcow2 from a previous
        # VERIFY_RUN_ID, and picking it up here stamps it with the current image's fingerprint --
        # that is exactly this incident's mismatch shape. (builder mounts /output into $WORK, so artifacts land under
        # $WORK/qcow2/...; do not search only the output/ subdir.)
        rm -rf "$WORK/dl" 2>/dev/null || true
        found="$(find "$WORK" -name '*.qcow2' -type f -not -path "$WORK/dl/*" 2>/dev/null | head -1)"
        [ -n "$found" ] || { bad "builder 报成功但 $WORK 下没有产出 .qcow2"; exit 2; }
        [ "$found" = "$QCOW2" ] || mv "$found" "$QCOW2"
        ok "已构建 $QCOW2($(du -h "$QCOW2" | cut -f1))"
        QCOW2_SOURCE="local-build"
        # Only artifacts this script built itself from $IMAGE have a declarable provenance; a downloaded
        # artifact comes from an unknown run/image, and writing a fingerprint for it would forge evidence.
        artifact_fp_available && artifact_fp_write "$FP_FILE" "$fp_now"
    fi
fi
info "qcow2 sha256: $(sha256sum "$QCOW2" | cut -d' ' -f1)"
# Baseline digest of the delivered artifact: must match before and after boot (snapshot=on guarantees qemu does not write the file),
# this assertion anchors the evidence chain -- the recorded digest must reproduce the delivered artifact itself.
QCOW2_SHA_BEFORE="$(sha256sum "$QCOW2" | cut -d' ' -f1)"

# ---------------------------------------------------------------------------
say "Phase 3 · KVM 引导 + 串口抓取"
info "机器: q35 + accel=kvm + -cpu host(必须 host,v1 CPU 会让 guest glibc panic)"
info "内存 ${MEM} MiB,等待 login 提示符最长 ${BOOT_TIMEOUT}s"
: > "$SERIAL"

# snapshot=on: guest writes go to a temporary overlay and never touch the delivered qcow2 itself.
# Without it the guest dirties the image on first boot, the final digest no longer matches the delivered artifact,
# breaking the evidence chain (TMPDIR points into the work dir so temp files do not fill /tmp).
# Port occupancy must be reported before qemu starts: otherwise a qemu exit falls back to QEMU_EXITED,
# indistinguishable from "the artifact will not boot", while the real cause is just a taken host port.
ssh_port_guard "$SSH_PORT" || exit 3
TMPDIR="$WORK" "$QEMU_BIN" \
    -machine q35,accel=kvm \
    -cpu host \
    -m "$MEM" -smp 2 \
    -nographic -no-reboot \
    -drive file="$QCOW2",if=virtio,format=qcow2,snapshot=on \
    -netdev user,id=net0,hostfwd=tcp::${SSH_PORT}-:22 \
    -device virtio-net,netdev=net0 \
    </dev/null >>"$SERIAL" 2>&1 &
qpid=$!
info "qemu pid=$qpid,二进制=$QEMU_BIN"
info "串口日志 → $SERIAL"

verdict=""
elapsed=0
while [ "$elapsed" -lt "$BOOT_TIMEOUT" ]; do
    if grep -qiE "Kernel panic|glibc.*x86-64-v(2|3)|CPU does not support" "$SERIAL" 2>/dev/null; then
        verdict="PANIC"; break
    fi
    if grep -qE "login: " "$SERIAL" 2>/dev/null; then
        verdict="LOGIN"; break
    fi
    kill -0 "$qpid" 2>/dev/null || { verdict="QEMU_EXITED"; break; }
    sleep 2; elapsed=$((elapsed+2))
done

[ -n "$verdict" ] || verdict="TIMEOUT_EMPTY"
if grep -qE "login: " "$SERIAL" 2>/dev/null; then verdict="LOGIN"; fi
if grep -qiE "Kernel panic|CPU does not support" "$SERIAL" 2>/dev/null; then verdict="PANIC"; fi

kill "$qpid" 2>/dev/null || true
sleep 1
kill -9 "$qpid" 2>/dev/null || true
wait "$qpid" 2>/dev/null || true

case "$verdict" in
    LOGIN)
        ok "串口出现 login 提示符 —— 镜像可引导"
        info "末尾 12 行:"
        tail -12 "$SERIAL" | sed 's/^/         /'
        ;;
    PANIC)
        bad "串口出现 kernel panic / CPU 不支持 —— 镜像不可引导"
        info "关键行:"
        grep -iE "Kernel panic|CPU does not support|glibc" "$SERIAL" | head -8 | sed 's/^/         /'
        ;;
    QEMU_EXITED)
        bad "qemu 提前退出(退出码见日志),未出现 login"
        tail -20 "$SERIAL" | sed 's/^/         /'
        ;;
    *)
        bad "等待 ${BOOT_TIMEOUT}s 未见 login 提示符"
        info "串口末尾 20 行(若为空说明连 bootloader 都没输出):"
        tail -20 "$SERIAL" | sed 's/^/         /'
        ;;
esac

# ---------------------------------------------------------------------------
say "Phase 4 · 宿主未被写入(对照基线)"
lsblk -o NAME,SIZE,TYPE,MOUNTPOINT >"$WORK/lsblk-after.txt" 2>&1
if diff -u "$WORK/lsblk-before.txt" "$WORK/lsblk-after.txt" >"$WORK/lsblk.diff" 2>&1; then
    ok "lsblk 与引导前一致(宿主盘未被写入)"
else
    warn "lsblk 有变化,请人工确认(差异见 $WORK/lsblk.diff);预期仅 loop/zram 之类临时设备"
    sed 's/^/         /' "$WORK/lsblk.diff" | head -20
fi

# Delivered artifact integrity: the qcow2 digest must match before and after boot (snapshot=on honored).
# A mismatch means the recorded digest cannot reproduce the delivered artifact, breaking the evidence chain -> fail.
QCOW2_SHA_AFTER="$(sha256sum "$QCOW2" | cut -d' ' -f1)"
QCOW2_INTACT=yes
if [ "$QCOW2_SHA_BEFORE" != "$QCOW2_SHA_AFTER" ]; then
    QCOW2_INTACT=no
    bad "qcow2 digest 在引导后变了 —— 交付产物被写脏,证据 digest 不可复现"
    bad "  引导前: $QCOW2_SHA_BEFORE"
    bad "  引导后: $QCOW2_SHA_AFTER"
else
    ok "qcow2 digest 引导前后一致(交付产物字节未变): $QCOW2_SHA_AFTER"
fi

say "Summary"
cat <<EOF
   判定     : $verdict
   qcow2    : $QCOW2
   sha256   : $QCOW2_SHA_AFTER(引导前 $QCOW2_SHA_BEFORE,产物完整=$QCOW2_INTACT)
   串口日志 : $SERIAL
   完整日志 : $LOG
   工作目录 : $WORK
EOF

# Report artifact provenance alongside the verdict: a qcow2 downloaded from a CI artifact was not built locally from $IMAGE;
# its source image is unknown, so treating it as evidence that "$IMAGE boots" does not hold.
case "$QCOW2_SOURCE" in
    local-build) echo "   产物来源: 本机从 $IMAGE 构建(指纹已校验)" ;;
    ci-artifact) echo "   产物来源: CI run $RUN_ID 的 artifact —— **不是**本机从 $IMAGE 构建,"
                  echo "              故本结论只证明「该 qcow2 可引导」,不证明「$IMAGE 可引导」" ;;
    *)           echo "   产物来源: 调用方显式指定(--qcow2)—— 与 $IMAGE 的关联由调用方负责" ;;
esac
cat <<EOF

   把这个目录整个带回来(或只带 serial-console.log + bootc-verify.log + lsblk-*.txt)
   即可作为引导证据入库。
EOF

# A dirtied artifact also counts as failure: the verdict is not only "can it boot" but also "is the evidence trustworthy".
if [ "$QCOW2_INTACT" != yes ]; then
    exit 1
fi

case "$verdict" in
    LOGIN) exit 0 ;;
    *)     exit 1 ;;
esac
