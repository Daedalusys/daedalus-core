#!/usr/bin/env bash
# kvm-qcow2-source-test.sh —— KVM 引导腿取 qcow2 的「主路径 + 兜底」形状门禁。
#
# 为什么必须有(2026-12-15 实测,run 49444937175):
#   这条腿用 actions/download-artifact 取 1.27 GB 的 qcow2,走的是 Azure blob CDN。
#   在自托管 runner(经 mihomo 代理)上那条路实测只有 ~60 KB/s,一条挂死的连接
#   把 180 分钟的 job 预算烧光 → 整条腿被超时判 cancelled。同一份字节作为 Release
#   资产(release-assets.githubusercontent.com)实测 ~1.1 MB/s。
#   于是主路径改成「Release 资产 + SHA256SUMS 校验」,artifact 降级为兜底。
#   这条门禁钉住形状:主路径还在(且校验和/commit 身份都在)、兜底还在、主路径有
#   有界超时、兜底只在主路径失败时跑、兜底自己也有界(否则主路径一失败就回到
#   原来的烧法) —— 任何一条退化回「只剩 artifact」「不校验就用」或「兜底无上限」,
#   都该在这里红。
#
# 用法: bash tests/ci/kvm-qcow2-source-test.sh    # 全绿打印 RESULT: SELFTEST PASS
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WF="$ROOT/.github/workflows/build.yml"

PASS_N=0
FAIL_N=0
st() { # st <期望> <实际> <说明>
    if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; PASS_N=$((PASS_N + 1))
    else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; FAIL_N=$((FAIL_N + 1)); fi
}

[ -f "$WF" ] || { printf '  FAIL  找不到 %s\n' "$WF"; printf 'RESULT: SELFTEST FAIL (1)\n'; exit 1; }

# 抽 deploy-verify-kvm 整个 job 块:从 `  deploy-verify-kvm:` 到下一个同级 job 行
# (两空格缩进的 `key:`)。按整行匹配,不做正则转义。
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

# 兜底步自己也得有界:artifact 走 blob CDN(实测 ~62 KB/s),一条挂死的连接曾把
# 180 分钟的 job 预算烧光(run 49444937175)。主路径有界不等于整条腿有界 ——
# 主路径一失败就落到兜底,兜底没有步级上限就回到原来的烧法。
FB_BLOCK="$(printf '%s' "$BLOCK" | awk '
    /- name: Download qcow2 artifact \(fallback\)/ { f = 1; print; next }
    f && /^      - name:/ { exit }
    f { print }')"
st 1 "$(printf '%s' "$FB_BLOCK" | grep -c 'timeout-minutes:')" "兜底步有步级超时"
st 1 "$(printf '%s' "$FB_BLOCK" | grep -c 'continue-on-error: true')" "兜底步超时不当场判红(交给 boot 步报两条路都失败)"
FB_TO="$(printf '%s' "$FB_BLOCK" | sed -n 's/.*timeout-minutes: *\([0-9]\{1,\}\).*/\1/p' | head -1)"
st 1 "$([ -n "$FB_TO" ] && [ "$FB_TO" -le 60 ] && echo 1 || echo 0)" "兜底步超时 ≤ 60 分钟(实测 ${FB_TO:-无})"
st 0 "$(printf '%s' "$FB_BLOCK" | grep -c 'timeout-minutes: 1[0-9][0-9]')" "兜底步超时小于 job 级 180 分钟预算"
# 取件必须按 mtime 取最新,不能按 find 的枚举顺序(`find ... | head -1`):
# 2026-12-15 实测,历史 run 留下的 255 MB 残file 在枚举顺序下排在前面,引导进
# emergency mode —— 静态形状里挡住它。
st 1 "$(printf '%s' "$BLOCK" | grep -c "%T@")" "引导步骤按 mtime 取最新的 qcow2"
st 1 "$(printf '%s' "$BLOCK" | grep -c 'sort -rn')" "引导步骤对候选按时间排序"
st 0 "$(printf '%s' "$BLOCK" | grep -c "find.*qcow2.*'\\*.qcow2'.*| head -1")" "不再按 find 枚举顺序取 qcow2"

printf 'RESULT: %s (%d 项)\n' "$([ "$FAIL_N" -eq 0 ] && echo 'SELFTEST PASS' || echo 'SELFTEST FAIL')" "$((PASS_N + FAIL_N))"
[ "$FAIL_N" -eq 0 ]
