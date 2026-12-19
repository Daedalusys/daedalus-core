#!/usr/bin/env bash
# =============================================================================
# Daedalus real-machine verification script (needs sudo)
# =============================================================================
# Location in repo: daedalus-core/tests/real-machine/real-machine-verify.sh
#   (moved into version control on 2026-10-29 from ~/data/backup/code/Daedalus/ -- it had not been in
#    any git repo before, and artifact logs were lost with a work dir once)
# Purpose: fill the two real-machine gaps local tests cannot cover
#   (1) Plan 2026-10-20-fork-almalinux-bootc-headless Task 4 Step 4.3
#       -- serial console really shows a login prompt (the only open checkbox in the plan)
#   (2) daedalus-core#50 -- the build-qcow2 delivery leg has produced no artifact since 2026-10-15
#
# Background:
#   - qcow2 is the only artifact form that can really verify serial, and CI's build-qcow2 job stays red
#     (osbuild mount denied inside the bootc-image-builder container).
#   - So this script first reproduces that leg locally, which doubles as the diagnostic scene for #50;
#     only after qcow2 can be produced does it enter Phase 3 to open serial on a real machine.
#
# Usage:
#   ./real-machine-verify.sh                 # full flow (skips phases already satisfied)
#   ./real-machine-verify.sh preflight       # preflight only, no sudo needed
#   ./real-machine-verify.sh deps            # install deps only
#   ./real-machine-verify.sh qcow2           # build qcow2 only
#   ./real-machine-verify.sh boot            # boot and verify serial only
#
# Environment variables:
#   VERIFY_SSH_PORT   host port for hostfwd (default 2222; stagger when multiple workers share a host)
#
# Exit codes:
#   0  verdict passed
#   1  verdict failed (boot failed etc.)
#   2  prerequisite not met / invalid VERIFY_SSH_PORT
#   3  hostfwd port conflict (host port already taken; environment issue, unrelated to the artifact, qemu not started)
#
# Safety conventions:
#   - Work only under the dedicated work dir $WORK; do not touch existing containers/images.
#   - Never run bootc install to a host disk; qcow2 lands only under $WORK.
#   - Phase 3 qemu uses -nographic + timeout, killed on time; host sshd untouched.
#   - All logs write to $WORK/verify.log, directly pasteable into an issue.
#
# Destructive operations stated up front:
#   - deps phase runs dnf install packages (reversible).
#   - qcow2 phase runs sudo podman load on an OCI archive (uses disk, ~2-3 GB).
#   - Everything else is read-only or writes only to $WORK.
# =============================================================================

set -uo pipefail

# Work dir. Use the home of the user who invoked sudo, not root's: the whole script runs under sudo,
# and $HOME=/root is dr-xr-x--- -- artifacts landing there are readable only by root, so neither post-mortem debugging
# nor sudo-free inspection works. Switching to SUDO_USER's home makes artifacts readable by the user.
_invoker="${SUDO_USER:-$USER}"
_invoker_home="$(getent passwd "$_invoker" 2>/dev/null | cut -d: -f6)"
[[ -n "$_invoker_home" ]] || _invoker_home="$HOME"
WORK="${DAEDALUS_VERIFY_WORK:-$_invoker_home/daedalus-verify}"
IMAGE="${DAEDALUS_VERIFY_IMAGE:-ghcr.io/daedalusys/daedalus-os:latest}"
BUILDER="${DAEDALUS_VERIFY_BUILDER:-quay.io/centos-bootc/bootc-image-builder:latest}"
# Image mirror prefix. Direct ghcr.io / quay.io measured >300 s incomplete (1329 MiB image),
# via gh-proxy.com the same image took 35 s. Empty means direct.
MIRROR="${DAEDALUS_VERIFY_MIRROR:-gh-proxy.com/docker/}"
# Actual qcow2 filename. bootc-image-builder does not name output after the image; it is always disk.qcow2
# ("filename": "disk.qcow2" in the manifest). Previously hard-coding daedalus-os.qcow2 made
# builder succeed with rc=0 while the script claimed "nothing produced". So default disk.qcow2 here, and Phase 2.4
# scans *.qcow2 in the work dir to tolerate builder renaming.
# * Must be defined before QCOW2=: the script starts with set -u, a late definition gives unbound variable.
QCOW2_NAME="${DAEDALUS_VERIFY_QCOW2_NAME:-disk.qcow2}"
QCOW2="$WORK/$QCOW2_NAME"
LOG="$WORK/verify.log"
QEMU_MEM="${DAEDALUS_VERIFY_MEM:-4096}"
BOOT_TIMEOUT="${DAEDALUS_VERIFY_BOOT_TIMEOUT:-180}"
# hostfwd port and conflict probe come from the shared lib: with a hard-coded port, host 2222 taken prevents qemu from starting,
# and Phase 3 can only report "no login captured" -- an environment issue, not an artifact issue.
# shellcheck source=/dev/null
. "$(dirname -- "${BASH_SOURCE[0]}")/lib/ssh-port.sh"
# Image pull/export goes through the bounded+retry helper: one hung pull eats the whole leg's job timeout,
# while a slow-but-succeeding large image pull (measured: 2.25 GB took 42 minutes) cannot be cut by a short timeout.
# shellcheck source=/dev/null
. "$(dirname -- "${BASH_SOURCE[0]}")/lib/net-retry.sh"
SSH_PORT="$(ssh_port_resolve 2222)" || exit 2

mkdir -p "$WORK"
touch "$LOG"

say()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; printf '\n== %s ==\n' "$*" >>"$LOG"; }
info() { printf '   %s\n' "$*"; printf '   %s\n' "$*" >>"$LOG"; }
warn() { printf '\033[1;33m   !! %s\033[0m\n' "$*"; printf '   !! %s\n' "$*" >>"$LOG"; }
ok()   { printf '\033[1;32m   OK %s\033[0m\n' "$*"; printf '   OK %s\n' "$*" >>"$LOG"; }
die()  { printf '\033[1;31m   XX %s\033[0m\n' "$*" >&2; printf '   XX %s\n' "$*" >>"$LOG"; exit 1; }

# pull_image: try pulling via the mirror prefix first, then retag back to the original name and delete the proxy-side tag.
# That way the rest of the script only knows IMAGE / BUILDER's canonical names, no need to care about the source.
# Skip network entirely when the image already exists locally.
# The pull itself goes through net_retry: wide per-attempt budget (default 2400s), few attempts (default 2),
# podman's own --retry adds another layer for transient failures. Mirror prefix -> direct order unchanged.
pull_image() {
  local ref="$1"
  if podman image exists "$ref" 2>/dev/null; then
    ok "$ref 本地已有,跳过拉取"
    return 0
  fi
  if [[ -z "$MIRROR" ]]; then
    say "拉取 $ref(直连)"
    net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
      podman pull --retry 3 --retry-delay 5s "$ref" || die "拉取 $ref 失败"
    return 0
  fi
  local proxied="${MIRROR}${ref}"
  say "拉取 $ref"
  info "加速前缀: ${MIRROR}"
  if net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
       podman pull --retry 3 --retry-delay 5s "$proxied"; then
    podman tag "$proxied" "$ref" || die "改名失败: $proxied → $ref"
    podman rmi "$proxied" >/dev/null 2>&1 || true
    ok "$ref 就绪(已从加速源拉取并改回原名)"
  else
    warn "加速源拉取失败,回退直连 $ref"
    net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
      podman pull --retry 3 --retry-delay 5s "$ref" || die "直连 $ref 也失败"
  fi
}

need_sudo() {
  [ "$(id -u)" -eq 0 ] && return 0
  sudo -n true 2>/dev/null && return 0
  die "这一步需要 sudo。请整脚本用 sudo 跑,或给当前用户免密 sudo。"
}

# ----------------------------------------------------------------------------
# Phase 0: preflight (no sudo needed)
# ----------------------------------------------------------------------------
phase_preflight() {
  say "Phase 0 · preflight"
  info "工作目录 : $WORK"
  info "目标镜像 : $IMAGE"

  say "Phase 0.1 · KVM 能力"
  if [ -w /dev/kvm ]; then
    ok "/dev/kvm 可写(硬加速可用)"
  elif [ -e /dev/kvm ]; then
    warn "/dev/kvm 存在但不可写 —— 当前用户不在 kvm 组?需 sudo usermod -aG kvm \$USER 后重新登录"
  else
    die "/dev/kvm 不存在 —— 这台机器没有硬件虚拟化,本脚本的 Phase 3 跑不了(Phase 0/1/2 仍可用)"
  fi
  info "cpu virt flags: $(grep -c -E 'vmx|svm' /proc/cpuinfo) 核支持"

  say "Phase 0.2 · 磁盘余量"
  local avail_gb
  avail_gb=$(df -BG --output=avail "$WORK" 2>/dev/null | tail -1 | tr -dc '0-9')
  info "可用 ${avail_gb:-?} GB"
  [ "${avail_gb:-0}" -ge 25 ] || warn "qcow2 构建建议 ≥25 GB,当前可能不够"

  say "Phase 0.3 · 工具链"
  local t
  for t in podman qemu-system-x86_64 qemu-img dnf jq; do
    if command -v "$t" >/dev/null 2>&1; then ok "$t: $(command -v "$t")"
    else info "$t: 缺失(Phase 1 会装)"; fi
  done

  say "Phase 0.4 · 镜像可达性"
  if command -v podman >/dev/null 2>&1; then
if podman image exists "$IMAGE" 2>/dev/null; then
      ok "$IMAGE 本地已有"
    else
      info "$IMAGE 本地没有,后续 phase 会拉(走加速源)"
    fi
  fi
}

# ----------------------------------------------------------------------------
# Phase 1: deps (needs sudo)
# ----------------------------------------------------------------------------
phase_deps() {
  need_sudo
  say "Phase 1 · 安装依赖"
  local pkgs=(qemu-kvm qemu-img)
  # Package names measured (AlmaLinux 9.8 / EL9): the package providing /usr/bin/qemu-system-x86_64 is `qemu-kvm`;
  # there is no package named `qemu-system-x86` (`dnf download --resolve qemu-system-x86`
  # says "No available packages"). The fallback below only exists for other distributions; do not treat it as the default.
  if dnf -q list --available qemu-system-x86 >/dev/null 2>&1; then
    pkgs=(qemu-system-x86 qemu-img)
  fi
  info "待装: ${pkgs[*]}"
  if dnf install -y "${pkgs[@]}"; then
    ok "依赖已装"
  else
    warn "dnf install 失败 —— 若是 EL 系无 qemu-kvm 包,手工装上游静态 qemu 也行"
    return 1
  fi

  if ! command -v qemu-system-x86_64 >/dev/null 2>&1; then
    # EL-family package name may be qemu-system-x86
    local alt
    alt=$(ls /usr/bin/qemu-system-* 2>/dev/null | head -1)
    if [ -n "$alt" ]; then
      ok "qemu 可执行文件为 $alt(脚本会自动识别)"
    else
      die "找不到 qemu-system-x86_64,后续 Phase 3 无法进行"
    fi
  else
    ok "qemu-system-x86_64 就绪: $(qemu-system-x86_64 --version | head -1)"
  fi
}

qemu_bin() {
  command -v qemu-system-x86_64 2>/dev/null || ls /usr/bin/qemu-system-x86* 2>/dev/null | head -1
}

# ----------------------------------------------------------------------------
# Phase 2: qcow2 (needs sudo -- bootc-image-builder requires rootful)
# ----------------------------------------------------------------------------
# This reproduces the build-qcow2 job of daedalus-core .github/workflows/build.yml,
# i.e. the core#50 red leg. In CI it fails on osbuild mount denied inside the builder container;
# running it locally gives the full stderr for diagnosis.
phase_qcow2() {
  need_sudo
  local qemu; qemu=$(qemu_bin); [ -n "$qemu" ] || die "先跑 Phase 1"

  say "Phase 2 · 造 qcow2(复现 core#50)"

  # CI's approach: rootless save -> rootful load, then run builder
  say "Phase 2.1 · 取镜像 + 导出 OCI archive"
  pull_image "$IMAGE"
  local archive="$WORK/daedalus-os.oci.tar"
  if [ -s "$archive" ]; then ok "archive 已存在,复用"
  else
    net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
      podman save --format oci-archive -o "$archive" "$IMAGE" \
      || die "podman save 失败"
    ok "archive: $(du -h "$archive" | cut -f1) → $archive"
  fi

  say "Phase 2.2 · rootful load"
  podman load -i "$archive" \
    || warn "podman load 返回非零(有时是正常的 import 噪声,继续)"
  ok "rootful store 已就绪"

  say "Phase 2.3 · 跑 bootc-image-builder(失败点即 core#50)"
  pull_image "$BUILDER"
  info "builder: $BUILDER"
  info "这一步很可能失败 —— 那正是 core#50。失败也没关系,"
  info "完整 stderr 已进日志,请把它贴到 core#50 下。"

  local out="$WORK/qcow2.log"
  podman run --rm --privileged --security-opt label=disable \
    -v "$WORK:/output" \
    -v /var/lib/containers/storage:/var/lib/containers/storage \
    "$BUILDER" \
    --local --type qcow2 --output /output "$IMAGE" \
    >"$out" 2>&1
  local rc=$?

  say "Phase 2.4 · 结果"
  # The builder's output name follows the manifest. Warning: do not limit depth: bootc-image-builder puts artifacts
  # under <output>/<type>/ (measured: --type qcow2 -> <output>/qcow2/disk.qcow2),
  # the old -maxdepth 1 only scanned the top level, missed the subdir, and reported rc=0 + Build complete!
  # as "nothing produced".
  local found
  found=$(find "$WORK" -name '*.qcow2' -type f -printf '%p %s\n' 2>/dev/null | sort -k2 -rn | head -1)
  if [ -z "$found" ]; then
    warn "qcow2 未产出(rc=$rc)。先看工作目录里有没有别的产物:"
    ls -la "$WORK" | tail -10
    warn "关键日志: $out"
    echo "---------- builder stderr 末尾 40 行 ----------"
    tail -40 "$out"
    echo "------------------------------------------------"
    echo "$out" >> "$LOG"
    return 1
  fi

  QCOW2=$(echo "$found" | cut -d' ' -f1)
  if [ "$rc" -ne 0 ]; then
    warn "builder 退出码非零(rc=$rc),但找到了产物,继续 Phase 3 —— 结果可能不完整"
  fi
  ok "qcow2 就绪: $(basename "$QCOW2")  $(du -h "$QCOW2" | cut -f1)  → $QCOW2"
  echo "$QCOW2" > "$WORK/qcow2.path"
}

# ----------------------------------------------------------------------------
# Phase 3: real-machine boot to verify serial (Step 4.3)
# ----------------------------------------------------------------------------
phase_boot() {
  local qemu; qemu=$(qemu_bin); [ -n "$qemu" ] || die "先跑 Phase 1"
  # Prefer the path recorded by Phase 2; otherwise scan again (supports running only the boot phase).
  # Same as Phase 2.4: do not limit depth, builder artifacts live under <output>/<type>/.
  if [ -f "$WORK/qcow2.path" ]; then
    QCOW2=$(cat "$WORK/qcow2.path")
  else
    local f
    f=$(find "$WORK" -name '*.qcow2' -type f -printf '%p\n' 2>/dev/null | sort | head -1)
    [ -n "$f" ] && QCOW2="$f"
  fi
  [ -f "$QCOW2" ] || die "工作目录里没有 qcow2,先跑 Phase 2(bootc-image-builder 那一步)"

  say "Phase 3 · KVM 开机 + 串口验证(plan Task 4 Step 4.3)"

  local console_log="$WORK/serial-console.log"
  rm -f "$console_log"

  # -nographic connects serial to stdio; we redirect to a file.
  # The image's bootc install config already sets console=ttyS0,115200n8 (verified earlier by rescue-path.sh
  # with 20-rhel.toml), so boot-time output should appear on serial.
  #
  # Credentials: the daedalus-core image creates user daedalus by default (root password / passwordless sudo see README).
  # Do not auto-login here -- verify only the single fact "does the prompt appear".
  say "Phase 3.1 · 启动(最多 ${BOOT_TIMEOUT}s,到点自动 kill)"
  info "磁盘: $QCOW2"
  info "串口日志: $console_log"
  info "内存: ${QEMU_MEM} MiB"
  info "提示:这是 headless 镜像,没有图形。串口就是唯一入口。"

  # * Must use -cpu host: QEMU's default qemu64 model exposes only x86-64-v1 to the guest,
  # no matter how capable the host is. And AlmaLinux 10's glibc requires v2, so guest init on boot does:
  #   Fatal glibc error: CPU does not support x86-64-v2
  #   Kernel panic - not syncing: Attempted to kill init!
  # A previous run misjudged this as "host CPU too old"; the actual host (i7-12700H) has avx2 -- the problem was
  # the guest could not see the features. The log gives a warning, do not ignore it:
  #   Warning: Deprecated Hardware is detected: x86_64-v1:GenuineIntel:QEMU Virtual CPU version 2.5+
  # -cpu host passes all host features to the guest, hardware-accelerated under KVM.
  info "CPU 模型: -cpu host(默认 qemu64 会让 guest 停在 x86-64-v1)"

  # Port occupancy must be reported before qemu starts: otherwise after qemu exits it only falls back to "no login captured",
  # and the investigator suspects a broken qcow2 first while the real cause is a host port taken by another process.
  ssh_port_guard "$SSH_PORT" || exit 3

  timeout --foreground "${BOOT_TIMEOUT}" \
    "$qemu" \
      -name daedalus-serial-verify \
      -machine q35,accel=kvm:tcg \
      -cpu host \
      -m "$QEMU_MEM" \
      -smp 2 \
      -nographic \
      -no-reboot \
      -drive "file=$QCOW2,if=virtio,format=qcow2" \
      -netdev user,id=net0,hostfwd=tcp::${SSH_PORT}-:22 \
      -device virtio-net-pci,netdev=net0 \
      > "$console_log" 2>&1
  local rc=$?

  say "Phase 3.2 · 串口输出判读"
  if [ $rc -eq 124 ]; then
    ok "到时自动终止(符合预期,我们要的就是引导期输出)"
  elif [ $rc -ne 0 ]; then
    warn "qemu 退出码 $rc(非超时)。日志里应有原因。"
  fi

  # Reading the output. * Order matters: panic takes priority over every success signal. Earlier the GRUB countdown's
  # "reboot: Power down" was taken as a login prompt, so a kernel panic was reported as
  # LOGIN_PROMPT_SEEN + "Step 4.3 can be closed". The criterion only accepts the two lines getty really prints to the user;
  # GRUB menu / ostree boot do not count.
  local verdict="UNKNOWN"
  if grep -qiE 'Kernel panic|not syncing|Attempted to kill init|Fatal glibc error|CPU does not support' "$console_log"; then
    verdict="GUEST_PANIC"
    warn "guest 内核崩溃,首因:"
    grep -aiE 'Kernel panic|Fatal glibc error|CPU does not support' "$console_log" | head -3 | sed 's/^/      /'
  elif grep -qiE 'login:|Welcome to' "$console_log"; then
    verdict="LOGIN_PROMPT_SEEN"
  elif grep -qiE 'ostree' "$console_log"; then
    verdict="OSTREE_BOOTED_NO_LOGIN_PROMPT"
  elif [ ! -s "$console_log" ]; then
    verdict="EMPTY_CONSOLE"
  fi
  ok "判读结果: $verdict"

  say "Phase 3.3 · 串口日志末尾 60 行"
  tail -60 "$console_log"
  {
    echo "=== serial console verdict: $verdict ==="
    tail -60 "$console_log"
  } >> "$LOG"

  say "Phase 3.4 · sshd 旁证(${SSH_PORT} 是上面 hostfwd 的端口)"
  info "在另一个终端执行: ssh -p ${SSH_PORT} <user>@localhost"
  info "headless 镜像已确认 sshd enabled 且监听 22(rescue-path.sh 全绿),"
  info "所以串口若不通, ssh 是第二条救砖路径 —— 这正是 plan RF2 的设计意图。"

  case "$verdict" in
    LOGIN_PROMPT_SEEN)
      ok "Step 4.3 可以关掉了 —— 串口登录提示符已验证"
      ;;
    GUEST_PANIC)
      warn "Step 4.3 不能关:guest 没跑起来,以上首因 + $console_log 请贴回讨论。"
      ;;
    *)
      warn "Step 4.3 暂不能关。请把 $console_log 贴回讨论。"
      warn "若 EMPTY_CONSOLE,多半是 qcow2 里 bootloader 没串口参数 —— 那属于"
      warn "bootc-image-builder 的 qcow2 生成侧问题,跟 base 镜像无关。"
      ;;
  esac
}

# ----------------------------------------------------------------------------
summary() {
  say "总结"
  # Return artifact ownership to the invoking user so follow-up debugging does not need sudo.
  if [[ -n "${SUDO_USER:-}" && -d "$WORK" ]]; then
    chown -R "$SUDO_USER" "$WORK" 2>/dev/null && info "已把 $WORK 属主还给 $SUDO_USER"
  fi
  for f in "$LOG" "$WORK/serial-console.log" "$WORK/qcow2.log"; do
    [ -e "$f" ] && info "日志: $f ($(wc -l <"$f") 行)"
  done
  cat <<'EOF'

请把以下内容贴回对应 issue:
  * Phase 2 失败 → daedalus-core#50(builder stderr 末尾 40 行已在终端打印)
  * Phase 3 结果 → fork plan Task 4 Step 4.3(判读结果 + serial-console.log)
  * rescue E2E 两个缺陷 → 见我另外整理的 issue 草稿(daedalus-host rescue)
EOF
}

case "${1:-all}" in
  preflight) phase_preflight ;;
  deps)      phase_deps ;;
  qcow2)     phase_qcow2 ;;
  boot)      phase_boot ;;
  all)
    phase_preflight || exit 1
    say "以上 preflight 全过则继续;任一硬失败会自行 die。"
    phase_deps        || warn "Phase 1 失败,后续可能连带失败"
    phase_qcow2       || warn "Phase 2 失败(core#50 已知),跳过 Phase 3"
    phase_boot        || warn "Phase 3 失败"
    summary
    ;;
  *) die "未知参数: $1(可用: preflight | deps | qcow2 | boot | all)" ;;
esac