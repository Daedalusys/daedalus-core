#!/usr/bin/env bash
# Verify the headless variant image: no KDE / rescue packages present / xrdp unit masked / VARIANT tag
#
# Usage:
#   tests/build/headless-variant.sh [IMAGE_REF]
#   default IMAGE_REF=localhost/daedalus-os:headless
#
# Exit codes:
#   0 -- all hard constraints pass (no FAIL lines); WARN lines allowed
#   1 -- any hard constraint failed
#
# Design notes:
# - Must FAIL: any KDE/sddm package left, xrdp missing, xrdp still enabled in
#   multi-user.target.wants, or /etc/os-release missing VARIANT=headless (downstream daedalus-host rescue depends on it)
# - WARN only: xorgxrdp (sometimes absent from EPEL/COPR), xorg-x11-drv-vmware (explicit driver may not be installed);
#   both are explicitly allowed to degrade; all other hard constraints must pass.
# - systemctl is-enabled is unavailable inside chroot, so check /etc/systemd/system/multi-user.target.wants/
#   and the symlink target of /etc/systemd/system/xrdp.service with ls instead.
set -euo pipefail

IMAGE="${1:-localhost/daedalus-os:headless}"

echo "==> checking ${IMAGE} headless invariants"

# --- KDE / sddm residual check (must be absent) ---
podman run --rm "${IMAGE}" rpm -q sddm              >/dev/null 2>&1 \
    && { echo "FAIL: sddm installed"; exit 1; } || true
podman run --rm "${IMAGE}" rpm -q plasma-workspace  >/dev/null 2>&1 \
    && { echo "FAIL: plasma installed"; exit 1; } || true
podman run --rm "${IMAGE}" rpm -q kwin-wayland      >/dev/null 2>&1 \
    && { echo "FAIL: kwin installed"; exit 1; } || true

# --- rescue packages must exist (xrdp); the rest are WARN ---
podman run --rm "${IMAGE}" rpm -q xrdp              >/dev/null 2>&1 \
    || { echo "FAIL: xrdp not installed (救砖缺失)"; exit 1; }
podman run --rm "${IMAGE}" rpm -q xorgxrdp          >/dev/null 2>&1 \
    || echo "WARN: xorgxrdp not installed (enable-vnc may degrade)"
podman run --rm "${IMAGE}" rpm -q xorg-x11-drv-vmware >/dev/null 2>&1 \
    || echo "WARN: xorg-x11-drv-vmware not installed (救砖无显式 vmware 驱动)"

# --- xrdp unit must be masked by default (must not be enabled in multi-user.target.wants) ---
ENABLED="$(podman run --rm "${IMAGE}" ls /etc/systemd/system/multi-user.target.wants/ 2>/dev/null | grep -E '^xrdp' || true)"
if [ -n "${ENABLED}" ]; then
    echo "FAIL: xrdp enabled in multi-user.target.wants: ${ENABLED}"
    exit 1
fi
# After masking, /etc/systemd/system/xrdp.service is a symlink whose target should be /dev/null
if podman run --rm "${IMAGE}" readlink -f /etc/systemd/system/xrdp.service 2>/dev/null | grep -q '^/dev/null$'; then
    echo "INFO: xrdp.service mask 到 /dev/null (预期)"
fi

# --- /etc/os-release must contain VARIANT=headless (downstream T2 depends on it) ---
OSREL="$(podman run --rm "${IMAGE}" cat /etc/os-release 2>/dev/null || true)"
if ! printf '%s\n' "${OSREL}" | grep -qx 'VARIANT=headless'; then
    echo "FAIL: /etc/os-release 缺 VARIANT=headless (daedalus-host rescue 无法识别)"
    exit 1
fi

# --- image tag check (guard against passing the wrong IMAGE_REF in CI) ---
echo "${IMAGE}" | grep -q "headless" || { echo "FAIL: image tag '${IMAGE}' not contain 'headless'"; exit 1; }

echo "==> headless invariants OK"
