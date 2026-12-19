#!/usr/bin/env bash
# Installed plugin directory mode gate: the installed tree must be 0755, independent of the caller's umask.
#
# Why this gate must exist
#   Installed directories enter the image with the rootfs, and when ostree imports a container image a directory's mode is
#   taken from the layer where it **first appears**; chmod on the same directory in later layers is ignored. The defect seen:
#   the pack script used `mktemp -d` (0700) as a staging directory, then `mv`'d it to the installed path (mv keeps the source mode),
#   so a 0700 directory landed in the image's first layer and a build-time chmod could only land in a later layer -- deployed it was
#   still 0700, ordinary users could not read the manifest, the host marked copilot degraded, and the whole copilot CLI was unusable.
#   The criterion therefore has to be the mode of the **packed artifact itself**, not a post-hoc build-time chmod.
#
# Two modes of running
#   plugin-install-mode.sh --selftest    check decision logic only (fake install dirs, no packing, no go)
#   plugin-install-mode.sh               really run ./scripts/pack-copilot-plugin.sh and check its output
#
# The real run also verifies umask immunity: under umask 077 it must still be 0755. umask 077 is the
# strictest common value (extractors create dirs via os.Mkdir(0o755), whose bits are subject to umask).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PACK_SH="$ROOT/scripts/pack-copilot-plugin.sh"
INSTALL_DIR="$ROOT/files/system/opt/daedalus/plugins/daedalus.copilot"
# The layer first-seen mode criterion comes from the image/archive, not this script: tests/build/plugin-install-mode-image.sh
# owns it (needs podman). This script pins only the build artifact. Real packing needs the go toolchain; if missing it degrades to
# static assertions and prints a NOTE (the CI test job has go, so it is always a hard check there).

# check_mode <dir> -- the directory itself and **every subdirectory** below it must be exactly 0755.
# Directories only, not files: file modes come from zip entries (pack guarantees executable bits) and are unrelated to this defect.
check_mode() {
    local dir="$1" bad=0 rel mode
    if [ ! -d "$dir" ]; then
        echo "FAIL: 安装态目录不存在: $dir" >&2
        return 1
    fi
    # -printf is faster than a stat loop and needs no extra processes; relative path is only for readable reports.
    while IFS= read -r line; do
        mode="${line%% *}"
        rel="${line#* }"
        if [ "$mode" != "755" ]; then
            echo "FAIL: 目录 mode 不是 0755: $mode ${rel:-<根>}" >&2
            bad=1
        fi
    done < <(find "$dir" -type d -printf '%m %P\n')
    return "$bad"
}

# assert_normalizes_before_mv -- static assertion: the extraction staging dir (the source of 0700) must be normalized **before** moving.
# Only chmod-ing the target directory is not a fix (mv keeps the source mode), so the anchor must sit before the mv.
assert_normalizes_before_mv() {
    local body chmod_line mv_line
    body="$(cat "$PACK_SH")"
    # Take the last mv that renames the staging dir into the installed path (the success path) and the chmod normalization before it.
    chmod_line="$(printf '%s\n' "$body" | grep -n 'find "$STAGE_DEST" -type d -exec chmod 0755' | head -n 1 | cut -d: -f1)"
    mv_line="$(printf '%s\n' "$body" | grep -n 'mv "$STAGE_DEST" "$PLUGIN_DEST"' | head -n 1 | cut -d: -f1)"
    if [ -z "$chmod_line" ]; then
        echo "FAIL: $PACK_SH 缺少对解压暂存目录的目录位归一化(0700 会经 mv 漏进安装态)" >&2
        return 1
    fi
    if [ -z "$mv_line" ]; then
        echo "FAIL: $PACK_SH 里找不到 mv \"\$STAGE_DEST\" \"\$PLUGIN_DEST\"(锚点漂移?)" >&2
        return 1
    fi
    if [ "$chmod_line" -ge "$mv_line" ]; then
        echo "FAIL: 目录位归一化在第 ${chmod_line} 行,mv 在第 ${mv_line} 行 —— 必须归一化在换址之前(mv 保留源 mode)" >&2
        return 1
    fi
    return 0
}

# ---------------------------------------------------------------- selftest -----
if [ "${1:-}" = "--selftest" ]; then
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== plugin-install-mode.sh --selftest ==\n'

    # Positive case: root and subdirectories are all 0755.
    mkdir -p "$tmp/good/i18n" && chmod 0755 "$tmp/good" "$tmp/good/i18n"
    if check_mode "$tmp/good" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 0 "$rc" "目录树全 0755 → 通过"

    # Negative case: root is 0700 (this defect's shape) -> must turn red.
    mkdir -p "$tmp/badroot/i18n" && chmod 0700 "$tmp/badroot" "$tmp/badroot/i18n"
    if check_mode "$tmp/badroot" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 1 "$rc" "根目录 0700 → 失败"

    # Negative case: only a subdirectory is 0700 (root 0755) -> must turn red (subdirs also block ordinary users).
    mkdir -p "$tmp/badsub/i18n" && chmod 0755 "$tmp/badsub" && chmod 0700 "$tmp/badsub/i18n"
    if check_mode "$tmp/badsub" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 1 "$rc" "子目录 0700 → 失败"

    # Negative case: directory missing -> must turn red (never silently skip).
    if check_mode "$tmp/nope" >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 1 "$rc" "目录缺失 → 失败"

    # Static assertions must hold for the real script.
    if assert_normalizes_before_mv >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 0 "$rc" "打包脚本在 mv 之前归一化解压暂存目录"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# ---------------------------------------------------------------- main flow -----
printf '== 插件安装态目录位门禁 ==\n'
assert_normalizes_before_mv || exit 1
echo "  OK   打包脚本静态断言(归一化在换址之前)"

# Real pack run: the criterion must be on the installed tree **produced by the script**, not any leftover in the repo (that dir is untracked).
if command -v go >/dev/null 2>&1; then
    # umask immunity: under the strictest common umask the output must still be 0755, or installed readability depends on the caller's environment.
    # This run goes **before** the default-umask run: it writes output with 077, which the subsequent
    # default-umask rerun restores to normal, so later steps do not inherit tighter permissions.
    (cd "$ROOT" && umask 077 && ./scripts/pack-copilot-plugin.sh >/dev/null)
    check_mode "$INSTALL_DIR" || exit 1
    echo "  OK   umask 077 下产物目录树全 0755"

    (cd "$ROOT" && ./scripts/pack-copilot-plugin.sh >/dev/null)
    check_mode "$INSTALL_DIR" || exit 1
    echo "  OK   安装态目录树(默认 umask)全 0755"
else
    # Do not silently skip: static assertions passed; the mode criterion is left to the CI go environment.
    echo "  NOTE 无 go,跳过打包产物 mode 断言(静态断言已通过;CI test job 有 go,恒为硬核对)"
fi

echo "OK: 插件安装态目录位门禁通过"
