#!/usr/bin/env bash
# kvm-qcow2-source-test.sh -- shape gate for the KVM boot leg's qcow2 fetch "primary path + fallback".
#
# Why this must exist (measured 2026-12-15, run 49444937175):
#   This leg fetched a 1.27 GB qcow2 with actions/download-artifact over the Azure blob CDN.
#   On the self-hosted runner (through the mihomo proxy) that path measured only ~60 KB/s, and one hung connection
#   burned the 180-minute job budget -> the whole leg timed out as cancelled. The same bytes as a Release
#   asset (release-assets.githubusercontent.com) measured ~1.1 MB/s.
#   The primary path therefore became "Release asset + SHA256SUMS verification", with artifact demoted to fallback.
#   This gate pins the shape: primary path still present (with checksum and commit identity), fallback still present,
#   primary path has a bounded timeout, fallback runs only when the primary fails, and fallback itself is bounded (otherwise a
#   primary failure returns to the old burn) -- any regression to "artifact only", "unverified use", or "unbounded fallback"
#   must turn red here.
#
# Usage: bash tests/ci/kvm-qcow2-source-test.sh    # all green prints RESULT: SELFTEST PASS
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WF="$ROOT/.github/workflows/build.yml"

PASS_N=0
FAIL_N=0
st() { # st <expected> <actual> <label>
    if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; PASS_N=$((PASS_N + 1))
    else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; FAIL_N=$((FAIL_N + 1)); fi
}

[ -f "$WF" ] || { printf '  FAIL  找不到 %s\n' "$WF"; printf 'RESULT: SELFTEST FAIL (1)\n'; exit 1; }

# Extract the whole deploy-verify-kvm job block: from `  deploy-verify-kvm:` to the next sibling job line
# (a two-space-indented `key:`). Whole-line match, no regex escaping.
BLOCK="$(awk -v job="deploy-verify-kvm" '
    !f && $0 == "  " job ":" { f = 1; print; next }
    f && /^  [a-z0-9_-]+:$/ { exit }
    f { print }
' "$WF")"

printf '== kvm-qcow2-source-test.sh ==\n'
st 1 "$([ -n "$BLOCK" ] && echo 1 || echo 0)" "抽得出 deploy-verify-kvm job 块"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'Fetch qcow2 from Release asset')" "有 Release 资产主路径步骤"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'Clean stale qcow2 in runner workspace')" "取件前清空 runner 工作目录里的旧 qcow2"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'rm -rf "\${{ github.workspace }}/qcow2"')" "清空步骤删的就是取件目录"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'id: qcow2_release')" "主路径带 id(qcow2_release)"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'gh release download')" "主路径用 gh release download"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'sha256sum -c')" "下载后按 SHA256SUMS 校验"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'commits/\$tag')" "下载前确认 Release 指向本 run 的 commit"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'timeout-minutes: 45')" "主路径有界超时(timeout-minutes)"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'Download qcow2 artifact (fallback)')" "保留 artifact 兜底步骤"
st 1 "$(printf '%s' "$BLOCK" | grep -c "steps\.qcow2_release\.outcome != 'success'")" "兜底只在主路径失败时跑"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'name: daedalus-os-qcow2-headless')" "兜底取的是同一个 artifact"

# The fallback step must itself be bounded: artifact goes over blob CDN (measured ~62 KB/s) and one hung connection
# burned the 180-minute job budget (run 49444937175). A bounded primary does not mean a bounded leg --
# if the primary fails we fall to the fallback, and without a step-level cap the fallback returns to the old burn.
FB_BLOCK="$(printf '%s' "$BLOCK" | awk '
    /- name: Download qcow2 artifact \(fallback\)/ { f = 1; print; next }
    f && /^      - name:/ { exit }
    f { print }')"
st 1 "$(printf '%s' "$FB_BLOCK" | grep -c 'timeout-minutes:')" "兜底步有步级超时"
st 1 "$(printf '%s' "$FB_BLOCK" | grep -c 'continue-on-error: true')" "兜底步超时不当场判红(交给 boot 步报两条路都失败)"
FB_TO="$(printf '%s' "$FB_BLOCK" | sed -n 's/.*timeout-minutes: *\([0-9]\{1,\}\).*/\1/p' | head -1)"
st 1 "$([ -n "$FB_TO" ] && [ "$FB_TO" -le 60 ] && echo 1 || echo 0)" "兜底步超时 ≤ 60 分钟(实测 ${FB_TO:-无})"
st 0 "$(printf '%s' "$FB_BLOCK" | grep -c 'timeout-minutes: 1[0-9][0-9]')" "兜底步超时小于 job 级 180 分钟预算"
# Fetch must pick the newest by mtime, not by find's enumeration order (`find ... | head -1`):
# measured 2026-12-15, a 255 MB leftover from a historical run sorted first in enumeration order and booted into
# emergency mode -- the static shape check blocks that.
st 1 "$(printf '%s' "$BLOCK" | grep -c "%T@")" "引导步骤按 mtime 取最新的 qcow2"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'sort -rn')" "引导步骤对候选按时间排序"
st 0 "$(printf '%s' "$BLOCK" | grep -c "find.*qcow2.*'\\*.qcow2'.*| head -1")" "不再按 find 枚举顺序取 qcow2"

printf 'RESULT: %s (%d 项)\n' "$([ "$FAIL_N" -eq 0 ] && echo 'SELFTEST PASS' || echo 'SELFTEST FAIL')" "$((PASS_N + FAIL_N))"
[ "$FAIL_N" -eq 0 ]
