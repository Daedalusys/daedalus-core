#!/usr/bin/env bash
set -xeuo pipefail

# Support DRY_RUN environment variable: when "${DRY_RUN:-0}" = "1", pass --dry-run to rsync
DRY_RUN_FLAG=""
if [ "${DRY_RUN:-0}" = "1" ]; then
    DRY_RUN_FLAG="--dry-run"
fi

# Defense in depth for zero image residue: test/cache files never enter the
# vendor tree (the build context), even if *.test.ts / test_*.py land back in
# the source tree. All four rules are currently pure defensive no-ops.
EXCLUDES=(
    --exclude='__pycache__'
    --exclude='*.pyc'
    --exclude='*.test.ts'
    --exclude='test_*.py'
)

echo "=== Syncing Daedalusfiles into base_image ==="

# Bootstrap base_image/: the sync target directory must really exist or rsync
# fails with rc=11; skip cloning when it already exists locally so the dev
# working copy is not rewritten.
DAEDALUS_BASE_IMAGE_UPSTREAM="${DAEDALUS_BASE_IMAGE_UPSTREAM:-https://github.com/AlmaLinux/atomic-desktop.git}"
DAEDALUS_BASE_IMAGE_BRANCH="${DAEDALUS_BASE_IMAGE_BRANCH:-main}"
if [ ! -d base_image ] && [ "${DAEDALUS_SKIP_BASE_IMAGE_BOOTSTRAP:-0}" != "1" ]; then
    if [ -n "${DRY_RUN_FLAG}" ]; then
        echo "=== [DRY-RUN] Would bootstrap base_image from ${DAEDALUS_BASE_IMAGE_UPSTREAM}@${DAEDALUS_BASE_IMAGE_BRANCH} (shallow) ==="
    else
        echo "=== Bootstrapping base_image from ${DAEDALUS_BASE_IMAGE_UPSTREAM}@${DAEDALUS_BASE_IMAGE_BRANCH} (shallow) ==="
        git clone --depth 1 --branch "${DAEDALUS_BASE_IMAGE_BRANCH}" "${DAEDALUS_BASE_IMAGE_UPSTREAM}" base_image
    fi
fi

# On EL10 upstream 20-desktop.sh's kde branch cannot enable sddm: the KDE
# group does not install sddm, and sddm-wayland-plasma may already own the
# display-manager.service symlink (systemd refuses to overwrite a symlink).
# Use an exact-anchor sed replacement + self-check: if the anchor drifts
# (upstream fixed it), do not blind-patch, fail directly.
KDE_PATCH_TARGET="base_image/files/scripts/20-desktop.sh"
if [ -f "${KDE_PATCH_TARGET}" ] && grep -q 'systemctl enable sddm' "${KDE_PATCH_TARGET}"; then
    if ! grep -q 'dnf install -y sddm' "${KDE_PATCH_TARGET}"; then
        echo "=== Patching upstream 20-desktop.sh: kde 分支显式安装 sddm ==="
        sed -i 's|^    systemctl enable sddm$|    # Daedalus 补丁: EL10 的 KDE 组未随组装出 sddm, 显式安装\n    dnf install -y sddm\n    # Daedalus 补丁 2: sddm-wayland-plasma 已配好 display-manager.service\n    # (软链 plasmalogin.service); 已存在则跳过 enable, 避免 systemd 拒绝覆盖软链\n    if [ ! -e /etc/systemd/system/display-manager.service ]; then\n        systemctl enable sddm\n    fi|' "${KDE_PATCH_TARGET}"
        grep -q 'dnf install -y sddm' "${KDE_PATCH_TARGET}" || { echo "ERROR: kde sddm 补丁替换失败(锚点漂移?)" >&2; exit 1; }
    fi
fi

# The headless fork base's bootc 1.16.13 added the runtime-deps lint (not in
# 1.16.4): inside the cap-std sandbox root it runs
# try_exists("usr/local/bin/<bin>") for each $PATH entry. Upstream cleanup.sh's
# /usr/local -> /var/usrlocal has an absolute target, which cap-std treats as
# escaping and reports "a path led outside of the filesystem", making the lint
# exit 1 as a runtime error (regardless of whether deps are complete). Make it
# the relative ../var/usrlocal -- the contained form used by bootc's own tests.
CLEANUP_PATCH_TARGET="base_image/files/scripts/cleanup.sh"
if [ -f "${CLEANUP_PATCH_TARGET}" ] && grep -q '^    ln -s /var/usrlocal /usr/local$' "${CLEANUP_PATCH_TARGET}"; then
    echo "=== Patching upstream cleanup.sh: /usr/local 软链改相对目标 ==="
    sed -i 's|^    ln -s /var/usrlocal /usr/local$|    ln -s ../var/usrlocal /usr/local|' "${CLEANUP_PATCH_TARGET}"
    grep -q '^    ln -s ../var/usrlocal /usr/local$' "${CLEANUP_PATCH_TARGET}" \
        || { echo "ERROR: cleanup.sh /usr/local 软链补丁替换失败(锚点漂移?)" >&2; exit 1; }
fi

# Daedalus headless variant: skip KDE/sddm/plasma/xrdp install entirely.
# upstream 20-desktop.sh comes from AlmaLinux/atomic-desktop (the KDE
# upstream) and installs KDE unconditionally.
# The build.sh orchestrator matches scripts by prefix, so VARIANT env cannot
# intercept it.
# Solution: in headless, rename 20-desktop.sh to .disabled; find cannot match
# it and skips it.
# The image then has no plasma/kwin/sddm; the 77-xrdp.sh guard is redundant in
# headless (no sddm installed anyway) but kept as defense.
#
# Default is still the kde image (local KVM dev depends on it); only explicit
# DAEDALUS_VARIANT=headless short-circuits.
DAEDALUS_VARIANT="${DAEDALUS_VARIANT:-kde}"
if [ "${DAEDALUS_VARIANT}" = "headless" ]; then
    if [ -f "${KDE_PATCH_TARGET}" ]; then
        echo "=== Headless variant: disabling 20-desktop.sh (KDE install) ==="
        mv "${KDE_PATCH_TARGET}" "${KDE_PATCH_TARGET}.headless-disabled"
        echo "  renamed: 20-desktop.sh -> 20-desktop.sh.headless-disabled"
        echo "  build.sh 20 will not find it, KDE/plasma/kwin/sddm/xrdp will NOT install"
    else
        echo "  20-desktop.sh not present (already disabled or atomic-desktop lacks it)"
    fi
else
    echo "  variant=${DAEDALUS_VARIANT}: 20-desktop.sh active (kde branch will run)"
fi

# rsync sources are always repo-root relative: the calling contract is cwd =
# daedalus-core repo root (justfile `sync:`).
rsync -a ${DRY_RUN_FLAG} "${EXCLUDES[@]}" files/system/ base_image/files/system/
rsync -a ${DRY_RUN_FLAG} "${EXCLUDES[@]}" files/scripts/ base_image/files/scripts/

rsync -a --delete ${DRY_RUN_FLAG} "${EXCLUDES[@]}" files/system/opt/daedalus/ base_image/files/system/opt/daedalus/

# The systemd leg uses PREFIX-SCOPED stale-delete: --delete's blast radius is
# clamped to the daedalus-* prefix by include/exclude; upstream units not
# matching include fall under --exclude='*' -> rsync does not delete excluded
# files by default -> upstream assets are zero-risk; stale daedalus-* units
# deleted from the source match include and get removed.
rsync -a --delete ${DRY_RUN_FLAG} "${EXCLUDES[@]}" \
    --include='daedalus-*' --include='daedalus-*/**' --exclude='*' \
    files/system/usr/lib/systemd/system/ base_image/files/system/usr/lib/systemd/system/

# Plugin source is synced to base_image/plugin/ only as a build-context archive:
# Containerfile only COPYs base_image/files/{system,scripts}, so it never enters
# the image; the installed state inside the image is produced by Pack->Verify.
# If the source repo is missing, skip this leg (the CI image job does not check
# out the plugins repo); it only affects the archive and has zero image
# semantics.
# --delete is safe: base_image/plugin/ is Daedalus-exclusive and has no
# upstream assets mixed in.
# --delete-excluded cancels EXCLUDES' delete exemption so "exclude from image"
# and "clear vendor leftovers" share one pattern set.
PLUGIN_SRC="../daedalus-plugins"
if [ -d "${PLUGIN_SRC}" ]; then
    rsync -a --delete --delete-excluded ${DRY_RUN_FLAG} "${EXCLUDES[@]}" "${PLUGIN_SRC}/" base_image/plugin/
else
    echo "note: ${PLUGIN_SRC} 源仓不存在(CI 镜像 job 不检出插件仓 / 非三仓平级布局),跳过 plugin 源存档同步腿"
fi

# Verify sync did not harm upstream assets.
if [ ! -f base_image/files/system/usr/lib/systemd/system/system-flatpak-setup.service ]; then
    echo "ERROR: base_image upstream file system-flatpak-setup.service was unexpectedly removed or missing!" >&2
    exit 1
fi

echo "=== Daedalusfiles sync completed successfully ==="
