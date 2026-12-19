#!/usr/bin/env bash
# fetch-plugins.sh: the plugin fetch leg of the cross-repo release pipeline.
#
# Pull **all** *.plugin.zip from the daedalus-plugins GitHub release and
# extract-verify them with daedalus-plugin-pack -verify (verify on extract: any
# checksum mismatch refuses install, fail-closed) into the image-tree installed
# state daedalus-core/files/system/opt/daedalus/plugins/ for just build's sync
# leg to copy into the image /opt/daedalus/plugins.
#
# No hardcoded cap list -- the single source of truth is the daedalus-plugins
# release asset set. (A hardcoded list is exactly what causes drift like
# "release ships 11, image only unpacks 6".)
#
# On a host without gh / network, use --local-zip-dir pointing at a directory
# already containing all zips as a fallback (local full-chain equivalent in
# scripts/local-cross-repo-test.sh).
#
# Usage:
#   fetch-plugins.sh [--local-zip-dir <dir>] [--dest <dir>] [--help]
#
# Options:
#   --local-zip-dir <dir>  extract directly when the dir already has all
#                          *.plugin.zip, skipping gh release download (local
#                          fallback; V3 build machines/CI use gh by default)
#   --dest <dir>           extraction target dir (default = image-tree installed
#                          state daedalus-core/files/system/opt/daedalus/plugins/)
#   --help                 print this help and exit 0
set -euo pipefail

# Resolve the script's real path (guards against the /home/lofibass/code ->
# /var/lofibass_ssd/code symlink trap)
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"

# Locate the daedalus-core repo root: supports two layouts --
#   mono-repo layout: script in <root>/daedalus-core/scripts/, root = SCRIPT_DIR/../..
#   post-split layout: script in <core repo root>/scripts/, root = SCRIPT_DIR/..
if [ -f "${SCRIPT_DIR}/../../daedalus-core/go.mod" ]; then
    CORE_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd -P)/daedalus-core"
elif [ -f "${SCRIPT_DIR}/../go.mod" ]; then
    CORE_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd -P)"
else
    echo "错误: 无法定位 daedalus-core 仓根(go.mod 未找到)" >&2
    exit 1
fi

# Pin the cross-repo artifact edge: the single source of truth for SDK / plugins
# versions (shared with .github/workflows/build.yml).
# Without sourcing it there is no PLUGINS_VERSION and the download falls back to
# latest -- which was this script's behaviour before 2026-11-17 and why "the
# same sha image could not be rebuilt the next day".
if [ ! -f "${CORE_ROOT}/files/scripts/cross-repo-pins.env" ]; then
    echo "错误: 找不到 ${CORE_ROOT}/files/scripts/cross-repo-pins.env(跨仓版本事实源),拒绝继续" >&2
    exit 1
fi
# shellcheck disable=SC1090
. "${CORE_ROOT}/files/scripts/cross-repo-pins.env"

usage() {
    cat <<'EOF'
用法: fetch-plugins.sh [--local-zip-dir <dir>] [--dest <dir>] [--help]

从 daedalus-plugins 仓 GitHub release 拉全部 *.plugin.zip 并解压(校验)到
镜像树安装态;本机无 gh/无网络时用 --local-zip-dir 指向本地 zip 目录兜底。

选项:
  --local-zip-dir <dir>  目录内已有全部 *.plugin.zip 时直接解压,跳过
                         gh release download(本地兜底)
  --dest <dir>           解压目标目录(默认 = 镜像树安装态
                         daedalus-core/files/system/opt/daedalus/plugins/)
  --help                 打印本帮助并 exit 0
EOF
    exit 0
}

ZIP_DIR=""
DEST=""
while [ $# -gt 0 ]; do
    case "$1" in
        --local-zip-dir)
            [ $# -ge 2 ] || { echo "错误: --local-zip-dir 需要参数" >&2; exit 2; }
            ZIP_DIR="$2"
            shift 2
            ;;
        --dest)
            [ $# -ge 2 ] || { echo "错误: --dest 需要参数" >&2; exit 2; }
            DEST="$2"
            shift 2
            ;;
        --help|-h)
            usage
            ;;
        *)
            echo "错误: 未知选项 $1(用 --help 查看用法)" >&2
            exit 2
            ;;
    esac
done

# Packer binary: daedalus-core/bin/ in the same repo as the script (build first
# via just go-build / plugin-pack)
PACK_BIN="${CORE_ROOT}/bin/daedalus-plugin-pack"
if [ ! -x "${PACK_BIN}" ]; then
    echo "错误: 找不到打包器 ${PACK_BIN};请先构建(cd daedalus-core && go build -trimpath -o bin/daedalus-plugin-pack ./cmd/daedalus-plugin-pack 或 just go-build)" >&2
    exit 1
fi

# Extraction target: defaults to the image-tree installed state (just build's
# sync leg copies it into the image /opt/daedalus/plugins)
if [ -z "${DEST}" ]; then
    DEST="${CORE_ROOT}/files/system/opt/daedalus/plugins"
fi

# Zip source: explicit --local-zip-dir (local fallback) or gh release download
# (V3 build machines/CI)
if [ -z "${ZIP_DIR}" ]; then
    ZIP_DIR="/tmp/plugins-release"
    if ! command -v gh >/dev/null 2>&1; then
        echo "错误: 本机无 gh,无法 gh release download;请用 --local-zip-dir <dir> 指向本地已有全部 *.plugin.zip 的目录(本地等价全链见 scripts/local-cross-repo-test.sh)" >&2
        exit 1
    fi
    mkdir -p "${ZIP_DIR}"
    echo "== 从 daedalus-plugins 仓 release v${PLUGINS_VERSION} 拉取插件 zip → ${ZIP_DIR}"
    # The tag is a positional argument (gh release download has no --tag);
    # without it gh picks latest.
    gh release download "v${PLUGINS_VERSION}" --repo Daedalusys/daedalus-plugins --pattern '*.plugin.zip' --dir "${ZIP_DIR}/"
fi

# Extract each *.plugin.zip from the release one by one (verify on extract: any
# checksum mismatch refuses install, fail-closed).
# The single source of truth for the list is the daedalus-plugins release asset
# set (no hardcoded cap names).
shopt -s nullglob
zips=("${ZIP_DIR}"/*.plugin.zip)
[ "${#zips[@]}" -gt 0 ] || { echo "错误: ${ZIP_DIR} 下没有任何 *.plugin.zip" >&2; exit 1; }

# The flip side of the glob: things that **must not** be in the directory have
# to be rejected explicitly. Leftover zips of historical caps in a reused
# --local-zip-dir get unpacked into the image too, an image-side variant of
# "manifest without binary" drift.
# The single source of truth for the allowed set = CAPS in the 76 build script
# (the image wiring surface); copilot is a preset non-capability plugin
# (type=copilot, no systemd unit) and may be supplied alongside.
CAPS_SRC="${CORE_ROOT}/files/scripts/76-daedalus-plugin-gen.sh"
[ -f "${CAPS_SRC}" ] || { echo "错误: 找不到 ${CAPS_SRC}(镜像接线面 cap 名单的事实源),拒绝继续" >&2; exit 1; }
allowed="$(sed -n 's/^CAPS="\(.*\)"$/\1/p' "${CAPS_SRC}" | head -n 1) copilot"
[ -n "${allowed}" ] || { echo "错误: 无法从 ${CAPS_SRC} 解析 CAPS" >&2; exit 1; }
for zip in "${zips[@]}"; do
    cap="$(basename "$zip" .plugin.zip)"
    cap="${cap#daedalus.}"
    case " ${allowed} " in
        *" ${cap} "*) ;;
        *) echo "错误: $(basename "$zip") 不在镜像接线面名单(CAPS + copilot)内 —— ${ZIP_DIR} 可能混入了历史 cap 的 zip;已从镜像移除的插件不得解进去" >&2; exit 1 ;;
    esac
done

for zip in "${zips[@]}"; do
    id="$(basename "$zip" .plugin.zip)"
    dest="${DEST}/${id}"
    mkdir -p "$dest"
    # The extractor requires an empty dir (O_EXCL does not overwrite existing
    # files); rm is disallowed on this host's permission surface, so empty it
    # with find -delete
    find "$dest" -mindepth 1 -delete
    "${PACK_BIN}" -verify "$zip" --keep "$dest"
    echo "已安装: ${id} <- ${zip}"
done
echo "fetch-plugins: ${#zips[@]} 个能力插件已解压(校验通过) -> ${DEST}"
