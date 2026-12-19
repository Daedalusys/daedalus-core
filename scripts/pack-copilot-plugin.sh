#!/usr/bin/env bash
# Daedalus Copilot plugin packing script.
#
# Responsibility: assemble the Deno copilot source in the source-tree plugin
# dir daedalus-core/plugin/copilot/ (5 .ts files; tests moved to the repo root
# tests/deno/, the source dir no longer holds .test.ts) and its manifest
# daedalus.plugin.json into a plugin source dir, then let daedalus-plugin-pack
# inject sha256 checksums, producing:
#   1) daedalus-core/bin/daedalus.copilot.plugin.zip          -- distributable
#      plugin package (bin/ is gitignored, same convention as the capability
#      plugins' <id>.plugin.zip)
#   2) daedalus-core/files/system/opt/daedalus/plugins/daedalus.copilot/  --
#      extracted installed state (not committed, see .gitignore):
#      sync-daedalus.sh (moved into scripts/) -> base_image -> Containerfile
#      COPY -> image /opt/daedalus/plugins/; both the daedalus-host daemon and
#      the wrapper consume it at that absolute path.
#   The staging dir is a mktemp temp dir cleaned up on exit: no build
#   intermediates stay in the repo.
#
# Hard rule: an unpacked manifest has no checksums field, so host verify/
#   run-plugin under the install root marks it degraded and refuses to produce
#   a launch command -> always Pack before installing, never hand-copy a
#   manifest.
#
# Layout: copilot source lives in daedalus-core/plugin/copilot/ (source and
# manifest share the dir; the authoritative installed state inside the image is
# plugins/daedalus.copilot/, produced by this script).
#
# Usage: ./scripts/pack-copilot-plugin.sh
#       ZIP_OUT=/tmp/x.zip ./scripts/pack-copilot-plugin.sh    # only change the
#       package output path; the installed-state target stays
set -euo pipefail

# Repo root: the script lives in the scripts/ subdir, so go one level up.
# Resolve the real path with $(cd ... && pwd) (tolerates symlinks and ./
# relative invocation).
ROOT=$(cd -- "$(dirname -- "$0")/.." && pwd -P)
# ROOT is the daedalus-core repo root; the `$ROOT/daedalus-core` nested layout
# this script assumed before the repo split no longer exists, and keeping it
# would make the cd fail in every layout.
CORE_DIR="$ROOT"
# Source tree = the plugin definition layer: manifest and the 5 .ts files
# share a dir; tests live in the repo root tests/deno/
COPILOT_SRC="$CORE_DIR/plugin/copilot"
MANIFEST_SRC="$CORE_DIR/plugin/copilot/daedalus.plugin.json"
PLUGIN_ID="daedalus.copilot"
# Installed state lands in the image tree (same convention as capability
# plugins)
INSTALL_DIR="$CORE_DIR/files/system/opt/daedalus/plugins"
PLUGIN_DEST="$INSTALL_DIR/$PLUGIN_ID"
ZIP_OUT=${ZIP_OUT:-"$CORE_DIR/bin/$PLUGIN_ID.plugin.zip"}

# Staging dir for the packing input (manifest + source copy + i18n/ locale
# translations), cleaned up on exit.
# STAGE_DEST (the installed-state staging dir) is only assigned in step 4, so
# the EXIT trap is a function cleaning both variables -- a later trap replaces
# an earlier one, and missing either dir leaves residue in the repo/TMPDIR.
STAGE_DIR=$(mktemp -d "${TMPDIR:-/tmp}/daedalus-plugin-stage.XXXXXX")
STAGE_DEST=""
cleanup() {
    find "$STAGE_DIR" -depth -delete
    if [ -n "$STAGE_DEST" ]; then
        find "$STAGE_DEST" -depth -delete 2>/dev/null || true
    fi
}
trap cleanup EXIT

# Static linking + local toolchain constraints, same as core/Makefile
# (GOTOOLCHAIN=local forbids silent downloads)
export CGO_ENABLED=0 GOTOOLCHAIN=local

# Multi-source go PATH fallback (same logic as the justfile's go_path_fallback):
# this script is called both by `just copilot-plugin` and directly by the CI
# drift gate and by humans; direct calls do not get just's interpolation, and a
# non-interactive shell (go installed by asdf/mise is often not on PATH) would
# fail here with 127.
if ! command -v go >/dev/null 2>&1; then
    for c in "$HOME/.asdf/shims/go" "$HOME/.local/bin/go" /usr/local/go/bin/go /usr/lib/go/bin/go; do
        if [ -x "$c" ]; then
            export PATH="$(dirname "$c"):$PATH"
            break
        fi
    done
fi
command -v go >/dev/null || { echo "ERROR: go not found in PATH or any fallback" >&2; exit 1; }

echo "==> 1/5 编译宿主侧工具(daedalus-plugin-pack / daedalus-host)"
# No make here (this host has none), run the equivalent go build directly
(cd "$CORE_DIR" && go build -trimpath -o bin/ ./cmd/daedalus-plugin-pack ./cmd/daedalus-host)
PACK_BIN="$CORE_DIR/bin/daedalus-plugin-pack"
HOST_BIN="$CORE_DIR/bin/daedalus-host"

echo "==> 2/5 组装插件源目录 $STAGE_DIR"
# Source copy: take all .ts (the source tree no longer has tests); the .test.ts
# exclusion branch stays as defense (tests must not enter the image)
for src in "$COPILOT_SRC"/*.ts; do
    case $(basename -- "$src") in
        *.test.ts) continue ;;
    esac
    install -m 0644 "$src" "$STAGE_DIR/"
done
install -m 0644 "$MANIFEST_SRC" "$STAGE_DIR/daedalus.plugin.json"
# The i18n/ dir goes into the zip: locale files are loaded by the deno runtime
# per $LANG.
# Note en_US is mandatory by the host's Validate constraint; pack only copies
# here and Validate checks it at load time; a missing i18n/ dir is allowed
# (older plugins may have no i18n).
if [ -d "$COPILOT_SRC/i18n" ]; then
    cp -r "$COPILOT_SRC/i18n" "$STAGE_DIR/i18n"
fi
# Pack requires the executable to carry the exec bit (checks mode&0o111), so
# the entry script is set to 0755
chmod 0755 "$STAGE_DIR/main.ts"

echo "==> 3/5 打包并注入 checksums → $ZIP_OUT"
mkdir -p "$(dirname -- "$ZIP_OUT")"
find "$ZIP_OUT" -maxdepth 0 -delete 2>/dev/null || true
"$PACK_BIN" -in "$STAGE_DIR" -out "$ZIP_OUT"

echo "==> 4/5 校验 zip 并解压到安装态 $PLUGIN_DEST"
# The extractor creates files exclusively with O_EXCL: the target must be an
# empty dir (rm is disallowed on this host's permission surface, cleanup uses
# find -delete).
# Extract into a staging empty dir on the same filesystem first and only
# rename into place after verify + extraction are fully green: clearing the
# installed state before extracting would throw away the previous good
# artifact on a verification failure, leaving an empty shell in the repo.
mkdir -p "$INSTALL_DIR"
# The installed-state dir tree enters the image with the rootfs and must be
# readable by ordinary users: the dir mode recorded in the image's first layer
# is the mode after the ostree deployment, and a later build-time chmod lands
# in a later layer that the deployment does not adopt.
chmod 0755 "$INSTALL_DIR"
STAGE_DEST=$(mktemp -d "$INSTALL_DIR/.${PLUGIN_ID}.install-stage.XXXXXX")
OLD_DEST="${STAGE_DEST}.old"
"$PACK_BIN" -verify "$ZIP_OUT" --keep "$STAGE_DEST"
# The staging dir created by mktemp -d is 0700; the extractor chmods files
# from the zip entries but not the extraction root, and mv preserves the source
# dir mode -- so 0700 would become the mode of the installed-state dir (and of
# that dir in the image's first layer). Normalise the extraction root and all
# subdirs to 0755, which also cancels the umask's effect on extractor-created
# dirs.
find "$STAGE_DEST" -type d -exec chmod 0755 {} +
if [ -d "$PLUGIN_DEST" ]; then
    mv "$PLUGIN_DEST" "$OLD_DEST"
    if ! mv "$STAGE_DEST" "$PLUGIN_DEST"; then
        mv "$OLD_DEST" "$PLUGIN_DEST" # rename failed -> restore the old artifact as-is, never leave an empty shell
        echo "ERROR: 安装态换址失败: $STAGE_DEST → $PLUGIN_DEST" >&2
        exit 1
    fi
    find "$OLD_DEST" -depth -delete
else
    mv "$STAGE_DEST" "$PLUGIN_DEST"
fi

echo "==> 5/5 宿主视角复检(list / verify / run-plugin)"
"$HOST_BIN" list -dir "$INSTALL_DIR"
"$HOST_BIN" verify "$PLUGIN_ID" -dir "$INSTALL_DIR"
# run-plugin prints the static command the wrapper will exec (ending with the
# plugin script path)
"$HOST_BIN" run-plugin "$PLUGIN_ID" -dir "$INSTALL_DIR"

echo "完成:插件安装态 $PLUGIN_DEST(镜像内对应 /opt/daedalus/plugins/$PLUGIN_ID)"
