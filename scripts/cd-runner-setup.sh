#!/usr/bin/env bash
# =============================================================================
# cd-runner-setup.sh -- install a GitHub Actions self-hosted runner on the CD target host
# =============================================================================
# What it installs
#   A self-hosted runner labeled `daedalus-kvm`, used by daedalus-core's
#   `deploy-verify-kvm` job to run real KVM boot verification (qcow2 -> qemu -> serial login:).
#
# Why real hardware is required
#   AlmaLinux 10's glibc hard-requires x86-64-v3 (avx2/bmi1/bmi2/fma/movbe/xsave),
#   so hosted runners and most dev machines cannot boot the target image; qemu -cpu host must also be v3.
#
# This script is dispatched by scripts/cd-verify.sh runner (scp + ssh -t to /tmp, then run),
# and can also run directly on the target. sudo prompts interactively -- use `ssh -t`.
#
# Usage (on the target)
#   bash cd-runner-setup.sh --preflight-only   # host capability check only; installs nothing, needs no sudo
#   sudo -v                                    # cache sudo credentials so later steps do not reprompt
#   DAEDALUS_RUNNER_TOKEN=<token> bash cd-runner-setup.sh
#   # or read from a file (recommended: keeps the token out of ps)
#   bash cd-runner-setup.sh --token-file /tmp/.daedalus-runner-token
#
# Environment variables
#   DAEDALUS_REPO      target repo (default Daedalusys/daedalus-core)
#   RUNNER_VER         runner version (default 2.338.2)
#   RUNNER_NAME        runner name (default hostname)
#   RUNNER_LABELS      extra labels (default daedalus-kvm)
#   RUNNER_DIR         install dir (default /opt/actions-runner -- **do not use home**:
#                      under Fedora SELinux Enforcing systemd cannot execute files in ~,
#                      and svc fails with 203/EXEC)
#   GRANT_NOPASSWD     set 0 to skip passwordless sudo for the current user (default 1 = grant)
#   RUNNER_MIRROR      GitHub release accelerator mirror prefix (default https://gh-proxy.com)
#   RUNNER_DOWNLOAD_BASE  explicit download base prefix (empty = direct + mirror fallback)
#
# Exit codes
#   0 installed and started
#   2 prerequisite missing (not x86-64-v3 / no /dev/kvm / low disk / missing token)
# =============================================================================
set -euo pipefail

REPO="${DAEDALUS_REPO:-Daedalusys/daedalus-core}"
RUNNER_VER="${RUNNER_VER:-2.338.2}"
RUNNER_NAME="${RUNNER_NAME:-$(hostname -s)}"
RUNNER_LABELS="${RUNNER_LABELS:-daedalus-kvm}"
RUNNER_DIR="${RUNNER_DIR:-/opt/actions-runner}"
GRANT_NOPASSWD="${GRANT_NOPASSWD:-1}"
TOKEN_FILE="${TOKEN_FILE:-/tmp/.daedalus-runner-token}"
# Cross-border GitHub release downloads often drop (SSL unexpected eof). Fall back in order:
#   explicit RUNNER_DOWNLOAD_BASE -> direct GitHub -> RUNNER_MIRROR accelerator.
RUNNER_DOWNLOAD_BASE="${RUNNER_DOWNLOAD_BASE:-}"
RUNNER_MIRROR="${RUNNER_MIRROR:-https://gh-proxy.com}"
# Packages to install: podman/qemu may already be present; bootc/ostree are for the
# bootc switch-deployment verification, install all at once to avoid a second trip.
PACKAGES=(podman qemu-kvm qemu-img bootc ostree)

say()  { printf '\n\033[1;36m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
ok()   { printf '\033[1;32m   OK %s\033[0m\n' "$*"; }
warn() { printf '\033[1;33m   !! %s\033[0m\n' "$*"; }
bad()  { printf '\033[1;31m   XX %s\033[0m\n' "$*" >&2; }

# fetch_tar <url> <dest> -- download with retries and verify it is valid gzip (prevents
# extracting a partial file or a proxy HTML error page as a tarball).
fetch_tar() {
    local url="$1" dest="$2"
    curl -fL --retry 4 --retry-delay 3 --retry-all-errors \
         --connect-timeout 20 --max-time 900 \
         -o "$dest" "$url" || return 1
    tar -tzf "$dest" >/dev/null 2>&1 || return 1
    return 0
}

TOKEN=""
PREFLIGHT_ONLY=0
while [ $# -gt 0 ]; do
    case "$1" in
        --token-file) TOKEN_FILE="${2:-}"; shift 2 ;;
        --token)      TOKEN="${2:-}"; shift 2 ;;
        --preflight-only) PREFLIGHT_ONLY=1; shift ;;
        -h|--help)    sed -n '2,40p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "未知参数: $1" >&2; exit 2 ;;
    esac
done
# Read the token up front but do not require it yet: host check / sudo / package
# install do not need it; a dry run (no token) should check host capabilities first,
# not fail with "missing token" at step one.
if [ -z "$TOKEN" ] && [ -r "$TOKEN_FILE" ]; then
    TOKEN="$(cat "$TOKEN_FILE")"
    # The token is one-shot; shred it after reading
    shred -u "$TOKEN_FILE" 2>/dev/null || rm -f "$TOKEN_FILE"
fi

# ------------------------------------------------------- prerequisite check ---
say "Phase 0 · 靶机体检"
[ "$(uname -m)" = x86_64 ] || { bad "架构 $(uname -m) 不是 x86_64"; exit 2; }
missing=""
for f in avx2 bmi1 bmi2 fma movbe xsave; do
    grep -qw "$f" /proc/cpuinfo || missing="$missing $f"
done
[ -z "$missing" ] || { bad "CPU 不支持 x86-64-v3,缺:$missing —— 跑不了 AlmaLinux 10 目标镜像"; exit 2; }
ok "CPU 支持 x86-64-v3($(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ //'))"

[ -c /dev/kvm ] && [ -r /dev/kvm ] && [ -w /dev/kvm ] \
    && ok "/dev/kvm 可读写" \
    || { bad "/dev/kvm 不可读写 —— KVM 引导跑不了(检查是否在 kvm 组)"; exit 2; }

avail_gb="$(df -BG --output=avail "$HOME" 2>/dev/null | tail -1 | tr -dc '0-9')"
[ "${avail_gb:-0}" -ge 40 ] || { bad "家目录可用空间 ${avail_gb:-?} GB < 40 GB(qcow2 + podman 解包不够)"; exit 2; }
ok "家目录可用 ${avail_gb} GB"

if [ "$PREFLIGHT_ONLY" = 1 ]; then
    say "只体检模式,停止(不装任何东西、不需要 sudo)"
    exit 0
fi

# ---------------------------------------------------------- sudo credentials ---
say "Phase 1 · sudo 与免密"
sudo -v || { bad "sudo 不可用(本脚本需要 sudo 装包与装 systemd 服务)"; exit 2; }
if [ "$GRANT_NOPASSWD" = "1" ]; then
    SUDOERS_FILE="/etc/sudoers.d/daedalus-runner"
    # Write unconditionally (idempotent); **do not** use `sudo -n true` to detect
    # "already passwordless": the sudo -v above just cached credentials in this
    # session, so that sudo -n falsely succeeds, the drop-in is never written,
    # and non-interactive sudo in the CD job fails.
    warn "写入 $SUDOERS_FILE:$(id -un) ALL=(ALL) NOPASSWD: ALL(撤销:rm -f $SUDOERS_FILE)"
    printf '%s ALL=(ALL) NOPASSWD: ALL\n' "$(id -un)" | sudo tee "$SUDOERS_FILE" >/dev/null
    sudo chmod 440 "$SUDOERS_FILE"
    sudo -n true || { bad "免密 sudo 写入后仍不可用"; exit 2; }
    ok "已为 $(id -un) 配置免密 sudo"
else
    if sudo -n true 2>/dev/null; then
        ok "sudo 已免密"
    else
        warn "GRANT_NOPASSWD=0 且 sudo 需密码 —— deploy-verify-kvm job 里的 sudo 会失败"
    fi
fi

# --------------------------------------------------------- package install ---
say "Phase 2 · 工具链"
if command -v dnf >/dev/null 2>&1; then
    sudo dnf install -y "${PACKAGES[@]}" || { bad "dnf install 失败"; exit 2; }
else
    bad "没有 dnf —— 本脚本按 EL 系(Fedora/RHEL/Alma)写;其他发行版请手工装:${PACKAGES[*]}"
    exit 2
fi
for b in podman qemu-system-x86_64 qemu-img; do
    command -v "$b" >/dev/null 2>&1 || { bad "装完仍缺 $b"; exit 2; }
done
ok "podman / qemu / qemu-img 就位"
command -v bootc >/dev/null 2>&1 && ok "bootc 就位(P2 的 bootc 换部署验证用)" \
    || warn "bootc 未就位(P2 才需要,不影响 P1)"

# ------------------------------------------------------------------ runner ---
say "Phase 3 · 安装 runner"
[ -n "$TOKEN" ] || { bad "缺注册 token(用 --token-file 或 --token 提供);前置体检已通过,补 token 后重跑即可"; exit 2; }

# The old install (Fedora SELinux Enforcing) made svc fail with 203/EXEC:
# systemd cannot execute files in ~. So pin the dir to /opt and restorecon
# the labels after unpacking.
UNIT_NAME="actions.runner.${REPO//\//-}.${RUNNER_NAME}.service"
UNIT_PATH="/etc/systemd/system/$UNIT_NAME"
# A failed previous run leaves a unit file in /etc/systemd/system, and svc.sh
# install refuses to overwrite it (Failed: error: exists ...). disable alone is
# not enough; remove the file then daemon-reload.
if [ -e "$UNIT_PATH" ] || systemctl list-unit-files "$UNIT_NAME" --no-legend 2>/dev/null | grep -q .; then
    info "存在旧的服务单元 $UNIT_NAME,先停用并删除"
    sudo systemctl disable --now "$UNIT_NAME" >/dev/null 2>&1 || true
    sudo rm -f "$UNIT_PATH"
    sudo systemctl daemon-reload 2>/dev/null || true
fi

if [ ! -x "$RUNNER_DIR/config.sh" ]; then
    info "准备安装目录 $RUNNER_DIR"
    sudo mkdir -p "$RUNNER_DIR"
    sudo chown "$(id -un):$(id -gn)" "$RUNNER_DIR"
    tarball="$RUNNER_DIR/runner.tar.gz"
    url="https://github.com/actions/runner/releases/download/v${RUNNER_VER}/actions-runner-linux-x64-${RUNNER_VER}.tar.gz"
    # Cross-border GitHub release downloads often drop mid-transfer (curl 56 /
    # SSL unexpected eof); fall back source by source: explicit -> direct -> mirror.
    got=0
    if [ -n "$RUNNER_DOWNLOAD_BASE" ]; then
        info "下载(1/3)指定源: ${RUNNER_DOWNLOAD_BASE}"
        fetch_tar "${RUNNER_DOWNLOAD_BASE}/${url}" "$tarball" && got=1 \
            || warn "指定源失败,继续下一个"
    fi
    if [ "$got" = 0 ]; then
        info "下载(2/3)直连 GitHub: $url"
        fetch_tar "$url" "$tarball" && got=1 \
            || warn "直连失败(跨境网络常见),换加速镜像"
    fi
    if [ "$got" = 0 ]; then
        info "下载(3/3)加速镜像: ${RUNNER_MIRROR}/${url}"
        fetch_tar "${RUNNER_MIRROR}/${url}" "$tarball" && got=1 \
            || warn "加速镜像也失败"
    fi
    [ "$got" = 1 ] || { bad "runner 下载失败(所有源都不通);可试 RUNNER_MIRROR=<你的镜像> 重跑"; exit 2; }
    tar -xzf "$tarball" -C "$RUNNER_DIR" || { bad "解压 runner 失败"; exit 2; }
    rm -f "$tarball"
    ok "runner v${RUNNER_VER} 已解压到 $RUNNER_DIR"
else
    ok "复用已存在的 runner 安装目录 $RUNNER_DIR"
fi
# restorecon both new and reused dirs: a reused dir's labels may still be the
# home type, making svc fail 203/EXEC under SELinux (the first version of this
# script hit this). restorecon is idempotent and cheap.
sudo restorecon -R "$RUNNER_DIR" 2>/dev/null || warn "restorecon 不可用,若 svc 仍 203/EXEC 需手工处理标签"

cd "$RUNNER_DIR"
# Skip registration when already configured (.runner exists): rerunning
# config.sh fails hard with "Cannot configure the runner because it is already
# configured". To re-register, run ./config.sh remove first. /opt is reused
# across runs, so this makes reruns idempotent.
if [ -f .runner ]; then
    ok "runner 已配置(.runner 存在),跳过注册;如需换名/换标签请先 ./config.sh remove"
else
    [ -n "$TOKEN" ] || { bad "缺注册 token(用 --token-file 或 --token 提供);本轮未配置过 runner,必须给"; exit 2; }
    ./config.sh \
        --url "https://github.com/$REPO" \
        --token "$TOKEN" \
        --name "$RUNNER_NAME" \
        --labels "$RUNNER_LABELS" \
        --unattended \
        --replace \
        --work _work \
        || { bad "runner 注册失败(标签重复?token 过期?)"; exit 2; }
    ok "runner 已注册: $RUNNER_NAME(标签 $RUNNER_LABELS)"
fi

# -------------------------------------------------- network stall detection ---
say "Phase 3.5 · git 网络停滞检测"
# Self-hosted runners fetching github.com sometimes hang: a git fetch inside a
# checkout sat 136 seconds before "unexpected eof", turning the
# deploy-verify-kvm leg red (measured 2026-11-16).
# git only falls back at the TCP layer by default; a stalled transfer can hang
# long. Cut on low speed: abort below 1KB/s for 60 seconds -- fast failure +
# rerun beats hanging silently.
# Set it for both the current user (runner user) and root: the workflow runs
# checkouts as the runner and other steps under sudo.
# It could be set manually on the host only, but that is lost on a runner
# reinstall -- so it must live in this script.
git config --global http.lowSpeedLimit 1000
git config --global http.lowSpeedTime 60
sudo git config --global http.lowSpeedLimit 1000 \
    || warn "root 的 git 停滞检测没设成(不影响 checkout —— 它在 runner 用户下跑)"
sudo git config --global http.lowSpeedTime 60 || true
ok "git 停滞检测: $(git config --global --get http.lowSpeedLimit) B/s × $(git config --global --get http.lowSpeedTime) s"

say "Phase 4 · 装成 systemd 服务"
if ! sudo ./svc.sh install "$(id -un)"; then
    # Extra fallback: svc.sh fails hard on an existing unit file; remove it and retry
    warn "svc.sh install 失败,清掉旧 unit 文件后重试"
    sudo rm -f "$UNIT_PATH"
    sudo systemctl daemon-reload 2>/dev/null || true
    sudo ./svc.sh install "$(id -un)" || { bad "svc.sh install 失败"; exit 2; }
fi
sudo ./svc.sh start   || { bad "svc.sh start 失败"; exit 2; }
sleep 3
# Do not trust svc.sh's exit code alone: it can return 0 even when the service
# actually failed (hit this round: reported "started" while systemd showed
# 203/EXEC). systemctl is-active is authoritative.
if sudo systemctl is-active --quiet "$UNIT_NAME"; then
    ok "runner 服务 active($UNIT_NAME)"
else
    bad "runner 服务未 active —— 看 'systemctl status $UNIT_NAME'"
    sudo systemctl status "$UNIT_NAME" --no-pager -l 2>&1 | head -15 | sed 's/^/      /'
    exit 2
fi

# ---------------------------------------------------------------- wrap-up ---
say "Phase 5 · 验证"
info "靶机侧自检(不依赖 GitHub):"
info "  sudo bash <core仓>/tests/real-machine/bootc-verify.sh --only-preflight"
info "  期望:CPU 支持 x86-64-v3 / /dev/kvm 可读写 / 退出码 0"
info "仓库侧确认 runner 在线:"
info "  gh api repos/$REPO/actions/runners --jq '.runners[] | \"\\(.name) \\(.status) \\(.labels|map(.name)|join(\",\"))\"'"

cat <<EOF

   靶机:   $(hostname -s)  ($(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ //'))
   runner: $RUNNER_NAME  标签 $RUNNER_LABELS
   目录:   $RUNNER_DIR
   仓库:   $REPO

   下一步(在开发机上):bash scripts/cd-verify.sh p1
EOF
