#!/usr/bin/env bash
# local-cross-repo-test.sh: local equivalent of the full chain, integration
# test (fallback for hosts without gh / network).
#
# Equivalent to the cross-repo release pipeline on V3 build machines / CI, in
# 4 steps:
#   1) build every capability plugin binary in the cap list locally and pack a
#      zip per cap with daedalus-plugin-pack;
#   2) extract (with verification) via fetch-plugins.sh --local-zip-dir into a
#      temp dir (does not touch the image tree's installed state);
#   3) daedalus-host -dir list must show the whole cap list as ok (including
#      checksum integrity);
#   4) daedalus-plugin-pack -verify passes for all zips + tamper detection (a
#      tampered zip must report a checksum mismatch; if detection stops working
#      -> exit 1).
#
# Dependencies: go (to build the binaries);
# daedalus-core/bin/{daedalus-host,daedalus-plugin-pack} (this script builds
# them when missing).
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
# The plugins repo is core's sibling (holds in both the mono-repo and the
# post-split layouts)
PLUGINS_ROOT="${CORE_ROOT}/../daedalus-plugins"
if [ ! -d "${PLUGINS_ROOT}/fs" ]; then
    echo "错误: 找不到插件仓 ${PLUGINS_ROOT}(期望各能力插件 sub-module 平级就位)" >&2
    exit 1
fi

# The single source of truth for the cap list = CAPS in the 76 build script (no
# second copy, so it cannot drift from fetch-plugins' glob leg).
CAPS_SRC="${CORE_ROOT}/files/scripts/76-daedalus-plugin-gen.sh"
CAPS="$(sed -n 's/^CAPS="\(.*\)"$/\1/p' "$CAPS_SRC" | head -n 1)"
[ -n "${CAPS}" ] || { echo "错误: 无法从 ${CAPS_SRC} 解析 CAPS" >&2; exit 1; }
EXPECTED_N="$(printf '%s\n' ${CAPS} | grep -c .)"

# Multi-source go fallback (a non-interactive shell over SSH does not source
# rc files, and asdf users' go is not on PATH)
if ! command -v go >/dev/null 2>&1; then
    for c in "$HOME/.asdf/shims/go" "$HOME/.local/bin/go" /usr/local/go/bin/go /usr/lib/go/bin/go; do
        if [ -x "$c" ]; then
            export PATH="$(dirname "$c"):$PATH"
            break
        fi
    done
fi
command -v go >/dev/null || { echo "错误: PATH 与兜底位置均找不到 go" >&2; exit 1; }

# Make sure the host and packer binaries are in place (build them if missing)
CORE_BIN="${CORE_ROOT}/bin"
mkdir -p "${CORE_BIN}"
for b in daedalus-host daedalus-plugin-pack; do
    if [ ! -x "${CORE_BIN}/${b}" ]; then
        echo "== 构建缺失二进制 ${b}"
        (cd "${CORE_ROOT}" && CGO_ENABLED=0 GOTOOLCHAIN=local go build -trimpath -o "bin/${b}" "./cmd/${b}")
    fi
done
export PATH="${CORE_BIN}:${PATH}"

# Temp dirs (do not pollute the image tree's installed state)
ZIP_DIR="/tmp/test-zips/bin"
DEST="/tmp/plugins-install"
mkdir -p "${ZIP_DIR}" "${DEST}"
find "${ZIP_DIR}" -mindepth 1 -delete
find "${DEST}" -mindepth 1 -delete

# 1) Generate a zip per cap locally: build the binary + pack. Packing with -in
#    . requires the plugin source dir's bin/ to hold a binary matching the
#    manifest executable; copying the freshly built binary in keeps the zip
#    content fresh and the script self-contained in a fresh clone (no bin/).
for cap in ${CAPS}; do
    echo "== 构建 + 打包 ${cap}"
    (cd "${PLUGINS_ROOT}/${cap}" && go build -trimpath -o "${ZIP_DIR}/daedalus-${cap}" "./cmd/daedalus-${cap}")
    cp -f "${ZIP_DIR}/daedalus-${cap}" "${PLUGINS_ROOT}/${cap}/bin/daedalus-${cap}"
    chmod 0755 "${PLUGINS_ROOT}/${cap}/bin/daedalus-${cap}"
    (cd "${PLUGINS_ROOT}/${cap}" && daedalus-plugin-pack -in . -out "${ZIP_DIR}/daedalus.${cap}.plugin.zip")
done

# 2) fetch-plugins.sh --local-zip-dir extracts (with verification) into a
# temp dir
echo "== fetch-plugins.sh --local-zip-dir ${ZIP_DIR} --dest ${DEST}"
bash "${SCRIPT_DIR}/fetch-plugins.sh" --local-zip-dir "${ZIP_DIR}" --dest "${DEST}"

# 3) daedalus-host -dir list: the whole cap list must be ok (including
# checksum integrity)
echo "== daedalus-host -dir ${DEST} list"
list_out="$("${CORE_BIN}/daedalus-host" -dir "${DEST}" list)"
echo "${list_out}"
ok_count="$(echo "${list_out}" | awk 'NR>1 {print $NF}' | grep -c '^ok$' || true)"
deg_count="$(echo "${list_out}" | awk 'NR>1 {print $NF}' | grep -c '^degraded$' || true)"
if [ "${ok_count}" -ne "${EXPECTED_N}" ] || [ "${deg_count}" -ne 0 ]; then
    echo "错误: 期望 ${EXPECTED_N} 插件全 ok,实际 ok=${ok_count} degraded=${deg_count}" >&2
    exit 1
fi

# 4a) Positive check: -verify must pass for every zip (any checksum mismatch
#     -> exit 1)
echo "== 正向校验:全部 zip 逐一 -verify"
for zip in "${ZIP_DIR}"/*.plugin.zip; do
    echo "verify: $(basename "${zip}")"
    "${CORE_BIN}/daedalus-plugin-pack" -verify "${zip}" >/dev/null
done

# 4b) Tamper detection: copy a zip, tamper with the packaged binary bytes and
#     repack; -verify must report a checksum mismatch (exit != 0); if the
#     verification passes, detection is broken -> exit 1
echo "== 篡改检测"
TAMPER_DIR="/tmp/test-zips/tampered"
mkdir -p "${TAMPER_DIR}"
find "${TAMPER_DIR}" -mindepth 1 -delete
tampered="${TAMPER_DIR}/daedalus.fs.tampered.plugin.zip"
python3 - "${ZIP_DIR}/daedalus.fs.plugin.zip" "${tampered}" <<'PYEOF'
import sys, zipfile
src, dst = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(src) as zin, zipfile.ZipFile(dst, "w") as zout:
    for item in zin.infolist():
        data = zin.read(item.filename)
        if item.filename == "bin/daedalus-fs":
            data += b"\x00"  # 篡改:给二进制追加一个字节,checksum 必然不匹配
        zout.writestr(item, data)
PYEOF
if "${CORE_BIN}/daedalus-plugin-pack" -verify "${tampered}" >/tmp/test-zips/tamper.out 2>&1; then
    echo "错误: 篡改后的 zip 校验竟然通过,checksum 检测失效" >&2
    exit 1
fi
if ! grep -q "checksum" /tmp/test-zips/tamper.out; then
    echo "错误: 篡改后的 zip 校验失败但未报 checksum 不匹配(输出: $(cat /tmp/test-zips/tamper.out))" >&2
    exit 1
fi
echo "篡改检测通过: $(cat /tmp/test-zips/tamper.out)"

echo ""
echo "PASS: 本地跨仓全链测试通过(${EXPECTED_N} zip 生成 + fetch 解压校验 + host list ${EXPECTED_N} ok + checksum 校验/篡改检测)"