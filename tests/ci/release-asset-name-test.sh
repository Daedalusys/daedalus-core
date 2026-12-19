#!/usr/bin/env bash
# Table-driven selftest for release_asset_name.
#
# Why a separate file: asset naming and the 2GiB limit guard are the release leg's first gate. If broken it only shows up
# on a full shipping run -- by then tens of minutes of image build and two KVM gates are already spent,
# and "the Release has assets" is an illusion (the upload was silently skipped as successful). The function under test has no side effects,
# so table-driven cases pin every branch, in the same style as st() in workflow-hygiene.sh.
#
# Usage: bash tests/ci/release-asset-name-test.sh
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$HERE/../../scripts/release-asset-name.sh"

PASS_N=0
FAIL_N=0
st() { # st <expected> <actual> <label>
    if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; PASS_N=$((PASS_N + 1))
    else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; FAIL_N=$((FAIL_N + 1)); fi
}

# Thin wrapper for the command under test: invoked via `bash`, so the script needs no executable bit.
release_asset_name() { bash "$SCRIPT" "$@"; }

# run <command...> -- execute and capture stdout into $out and exit code into $rc.
out=""
rc=0
run() { out="$("$@" 2>/dev/null)"; rc=$?; }

printf '== release-asset-name-test.sh ==\n'

if [ ! -f "$SCRIPT" ]; then
    printf '  FAIL  被测脚本不存在: %s\n' "$SCRIPT"
    printf 'RESULT: SELFTEST FAIL (1)\n'
    exit 1
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
: >"$TMP/disk.qcow2"
: >"$TMP/bootc-almalinux-10-generic-iso-x86_64.iso"
# Sparse file: stat reports 2.2GB while du reports 0, avoiding writing a real 2.2GB and filling the dev disk.
truncate -s 2200000000 "$TMP/big.qcow2"
# Exactly 2GiB (2147483648) does not count as "above"; this case pins the guard's boundary.
truncate -s 2147483648 "$TMP/exact.qcow2"

SHA40=0123456789abcdef0123456789abcdef01234567

# --- case 1: RELEASE_TAG non-empty -> use tag ---
RELEASE_TAG=v0.4.0 GITHUB_SHA="$SHA40" run release_asset_name qcow2 "$TMP/disk.qcow2"
st "qcow2-v0.4.0.qcow2" "$out" "tag 非空 → 用 tag 作版本"

# --- case 2: RELEASE_TAG empty -> use short commit sha (12 chars) ---
RELEASE_TAG= GITHUB_SHA="$SHA40" run release_asset_name qcow2 "$TMP/disk.qcow2"
st "qcow2-0123456789ab.qcow2" "$out" "tag 为空 → 用短 sha 前 12 位"

# --- case 3: ISO ext is decided by path suffix, independent of kind ---
RELEASE_TAG=v0.4.0 GITHUB_SHA="$SHA40" \
    run release_asset_name iso "$TMP/bootc-almalinux-10-generic-iso-x86_64.iso"
st "iso-v0.4.0.iso" "$out" "iso 的 ext 由后缀判定"

# --- case 3b: ISO promotion to Release uses the `iso-verify` kind (#191) ---
# The asset name must show at a glance "this is a CI verification fixture, not an installer"; hyphens in kind
# enter the name verbatim, and version/extension rules match other kinds.
RELEASE_TAG=v0.4.0 GITHUB_SHA="$SHA40" \
    run release_asset_name iso-verify "$TMP/bootc-almalinux-10-generic-iso-x86_64.iso"
st "iso-verify-v0.4.0.iso" "$out" "iso-verify kind → 资产名带 iso-verify 前缀"

# --- case 4: above 2GiB -> exit code 2 and no filename printed ---
RELEASE_TAG=v0.4.0 GITHUB_SHA="$SHA40" run release_asset_name qcow2 "$TMP/big.qcow2"
st 2 "$rc" "超 2GiB → 退出码 2"
st "" "$out" "超 2GiB → 不打印文件名(不得静默放行)"

# --- case 5: exactly 2GiB -> reject (GitHub's wording is "must be under 2 GiB",
#     i.e. the upper bound excludes 2147483648; the guard blocks before upload and prefers one byte stricter) ---
RELEASE_TAG=v0.4.0 GITHUB_SHA="$SHA40" run release_asset_name qcow2 "$TMP/exact.qcow2"
st 2 "$rc" "恰好 2GiB → 退出码 2(under 2GiB 不含边界)"
st "" "$out" "恰好 2GiB → 不打印文件名"

# --- case 6: missing arguments -> exit code 1 ---
run release_asset_name
st 1 "$rc" "两参数都缺 → 退出码 1"
run release_asset_name qcow2
st 1 "$rc" "缺 path → 退出码 1"

# --- case 7: both version sources missing -> exit code 1, never emit an unversioned asset name ---
out="$(env -u RELEASE_TAG -u GITHUB_SHA bash "$SCRIPT" qcow2 "$TMP/disk.qcow2" 2>/dev/null)"
st 1 "$?" "RELEASE_TAG 与 GITHUB_SHA 均缺 → 退出码 1"

if [ "$FAIL_N" -eq 0 ]; then
    printf 'RESULT: SELFTEST PASS\n'
    exit 0
fi
printf 'RESULT: SELFTEST FAIL (%d)\n' "$FAIL_N"
exit 1
