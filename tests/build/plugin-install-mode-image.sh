#!/usr/bin/env bash
# Image-layer plugin directory mode gate: every installed plugin directory must already be
# 0755 in the layer where it **first appears**.
#
# Why the criterion is "first-seen layer" rather than the merged view:
#   When ostree imports a container image it commits each OCI layer separately and overlays
#   them with a union checkout. Union checkout does not fchmod **existing** directories (mode
#   is only applied on creation), and the merged commit's directory metadata comes from the
#   disk stat of that checkout. So a directory's final mode is decided by the layer where it
#   first appears; chmod of the same directory in later layers never takes effect.
#   The merged image view (podman run / podman export) can disagree with the deployed
#   result -- the observed defect was 0755 in the merged view but 0700 when deployed, with
#   only copilot's directory wrong because it was the only one whose mode changed between layers.
#
# The gate therefore scans tar entries layer by layer, takes each plugin directory's
# **first-seen mode**, and requires 0755.
#
# Usage:
#   plugin-install-mode-image.sh [IMAGE_REF]             # needs podman + a built image
#   plugin-install-mode-image.sh --selftest              # checks decision logic only
set -euo pipefail

IMAGE="${1:-localhost/daedalus-os:latest}"
[ "${1:-}" = "--selftest" ] && IMAGE=""

# check_first_seen -- input is a `mode<TAB>entry name` list in ascending layer order;
# take each installed plugin directory's first-seen mode and fail if it is not 0755.
# Args: $1 = plugin parent dir (e.g. opt/daedalus/plugins), $2 = first-seen list.
# Returns 1 if any directory's first-seen mode is not 755.
check_first_seen() {
    local parent="$1" listing="$2" bad=0
    while IFS=$'\t' read -r mode path; do
        if [ "$mode" != "755" ]; then
            echo "FAIL: 目录首现 mode 不是 0755: $mode $path" >&2
            bad=1
        fi
    done < <(printf '%s\n' "$listing" | awk -F'\t' -v p="$parent" '
        $2 ~ ("^" p "/[^/]+/?$") {
            d = $2; sub(/\/$/, "", d)
            if (!(d in seen)) { seen[d] = 1; print $1 "\t" d }
        }')
    return "$bad"
}

# ---------------------------------------------------------------- selftest -----
if [ "${1:-}" = "--selftest" ]; then
    fail_n=0
    st() {
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== plugin-install-mode-image.sh --selftest ==\n'
    P=opt/daedalus/plugins

    # The observed defect shape: same directory in two layers, first 700, next 755 -> must
    # turn red (first-seen wins).
    L="$(printf '%s\n' \
        "700	$P/daedalus.copilot/" \
        "755	$P/daedalus.copilot/" \
        "755	$P/daedalus.fs/" \
        "755	$P/daedalus.fs/")"
    if check_first_seen "$P" "$L" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 1 "$rc" "首层 700、次层 755 → 失败(首层决定部署后的 mode)"

    # Fixed shape: first-seen is 755 and next is 755 -> must be green.
    L="$(printf '%s\n' \
        "755	$P/daedalus.copilot/" \
        "755	$P/daedalus.copilot/" \
        "755	$P/daedalus.i18n/")"
    if check_first_seen "$P" "$L" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 0 "$rc" "首层即 755 → 通过"

    # Deeper subdirectories (e.g. a plugin's i18n/) are outside this criterion: only direct
    # subdirectories are checked to avoid false positives.
    L="$(printf '%s\n' "700	$P/daedalus.copilot/i18n/" "755	$P/daedalus.copilot/")"
    if check_first_seen "$P" "$L" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 0 "$rc" "只判插件目录本身,不受插件内子目录影响"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# ---------------------------------------------------------------- main flow -----
command -v podman >/dev/null \
    || { echo "plugin-install-mode-image.sh: 缺 podman,无法在镜像内断言(fail-closed)" >&2; exit 1; }

printf '== 镜像层内插件目录位门禁:%s ==\n' "$IMAGE"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# OCI archive written by podman save: simple schema (index.json + blobs/sha256/*), no
# skopeo dependency. The archive can be several GB, so layers are scanned **streaming**
# and never extracted to disk.
podman save --format oci-archive -o "$work/img.tar" "$IMAGE" >/dev/null

# Extract each plugin directory's mode in layer order; when a directory appears in several
# layers check_first_seen keeps only the first entry. The archive itself is a seekable plain
# tar, so locate members by name, then feed layer blobs as streams to a nested tarfile
# parser -- no layer ever touches disk.
python3 - "$work/img.tar" >"$work/dirs.tsv" <<'PY'
import json, sys, tarfile

archive = sys.argv[1]
PLUGIN_PARENT = "opt/daedalus/plugins"

with tarfile.open(archive, "r:") as tf:
    # index.json → manifest digest;manifest → 层序与各层 digest。
    index = None
    for m in tf:
        if m.name.endswith("index.json") and m.isfile():
            index = json.load(tf.extractfile(m))
            break
    if index is None:
        sys.exit("归档里没有 index.json")

    manifest = None
    want = index["manifests"][0]["digest"].split(":")[-1]
    for m in tf:
        if m.isfile() and m.name.endswith(want):
            manifest = json.load(tf.extractfile(m))
            break
    if manifest is None:
        sys.exit("归档里找不到 manifest")

    # 层序即 manifest["layers"] 的顺序(这正是 ostree 依次 union 的顺序)。
    for layer in manifest["layers"]:
        h = layer["digest"].split(":")[-1]
        blob = None
        for m in tf:
            if m.isfile() and m.name.endswith(h):
                blob = m
                break
        if blob is None:
            sys.exit(f"归档里找不到层 blob {h}")
        # 层 blob 是 gzip 压缩的 tar;用流模式嵌套解析,避免落盘。
        f = tf.extractfile(blob)
        with tarfile.open(fileobj=f, mode="r|gz") as layer_tf:
            for entry in layer_tf:
                if not entry.isdir():
                    continue
                name = entry.name.rstrip("/")
                if name.startswith(PLUGIN_PARENT + "/") and name.count("/") == PLUGIN_PARENT.count("/") + 1:
                    print(f"{entry.mode & 0o7777:o}\t{name}")
PY

first_seen="$(awk -F'\t' '
    $2 ~ /^opt\/daedalus\/plugins\/[^/]+\/?$/ {
        d = $2; sub(/\/$/, "", d)
        if (!(d in seen)) { seen[d] = 1; print $1 "\t" d }
    }' "$work/dirs.tsv")"

if [ -z "$first_seen" ]; then
    echo "FAIL: 镜像里没找到任何插件安装态目录(层扫描瞎了?)" >&2
    exit 1
fi

echo "$first_seen" | awk -F'\t' '{ printf "  %s %s\n", $1, $2 }'
check_first_seen opt/daedalus/plugins "$first_seen" \
    || { echo "FAIL: 插件目录首现 mode 非 0755 —— 部署后普通用户读不到 manifest" >&2; exit 1; }
echo "OK: 全部插件目录首现 mode 均为 0755"
