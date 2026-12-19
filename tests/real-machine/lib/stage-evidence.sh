#!/usr/bin/env bash
# Pick the "evidence" (small text) out of a run's work dir, leaving disk images behind.
#
# Why: the real-machine leg's evidence upload once uploaded the **whole run work dir** --
# switch-target.tar 1.3GB / target-disk.qcow2 2.3GB / a2-source.tar 1.3GB,
# each kept 30 days -> measured 2026-11-16: GitHub had accumulated 371 GB across 187 artifacts
# (whole core, every page checked). The evidence itself is only 1.5KB-102KB of logs.
#
# The selection criterion is a **size ceiling** (default 8 MiB), not an extension allowlist: log
# names differ per leg (probe-*.log / serial-*.log / bootc-switch-verify.log), so filtering by name
# necessarily misses some, while disks are always above the ceiling. Every skipped file is recorded
# line by line in MANIFEST.txt, so "what was not uploaded and why" stays auditable instead of silently dropped.
#
# Usage:
#   stage-evidence.sh <src-dir> <dst-dir> [--max-bytes N]
# Exit codes:
#   0  at least one file selected
#   1  src does not exist, or nothing was selected
#   2  bad arguments
set -uo pipefail

MAX_BYTES=8388608
SRC=""
DST=""
while [ $# -gt 0 ]; do
    case "$1" in
        --max-bytes)
            # A missing value must refuse to run right away: the following shift 2 spins in place when $#=1
            [ -n "${2:-}" ] || { echo "--max-bytes 需要整数" >&2; exit 2; }
            MAX_BYTES="$2"; shift 2 ;;
        --max-bytes=*) MAX_BYTES="${1#*=}"; shift ;;
        -h|--help) sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *)
            if [ -z "$SRC" ]; then SRC="$1"
            elif [ -z "$DST" ]; then DST="$1"
            else echo "多余的参数: $1" >&2; exit 2
            fi
            shift ;;
    esac
done
case "$MAX_BYTES" in ''|*[!0-9]*) echo "--max-bytes 必须是整数" >&2; exit 2 ;; esac
[ -n "$SRC" ] && [ -n "$DST" ] || {
    echo "用法: stage-evidence.sh <src-dir> <dst-dir> [--max-bytes N]" >&2; exit 2; }
[ -d "$SRC" ] || { echo "stage-evidence: src 不存在: $SRC" >&2; exit 1; }

SRC_ABS="$(cd "$SRC" && pwd)"
mkdir -p "$DST" || { echo "stage-evidence: 建不出 dst: $DST" >&2; exit 1; }
DST_ABS="$(cd "$DST" && pwd)"
MANIFEST="$DST_ABS/MANIFEST.txt"

copied=0; copied_bytes=0; skipped=0; skipped_bytes=0
{
    printf '# stage-evidence manifest\n'
    printf '# src: %s\n' "$SRC_ABS"
    printf '# max_bytes: %s\n' "$MAX_BYTES"
    printf '# 格式: <动作>\t<字节>\t<相对路径>\n'
} >"$MANIFEST"

# -type f excludes symlinks by itself; no -L, so symlinked dirs are not followed.
# When dst is inside src (the real workflow shape) skip the dst subtree, otherwise our own MANIFEST gets collected again.
while IFS= read -r -d '' f; do
    case "$f" in "$DST_ABS"/*) continue ;; esac
    rel="${f#"$SRC_ABS"/}"
    size="$(stat -c %s "$f" 2>/dev/null)" || continue
    if [ "$size" -le "$MAX_BYTES" ]; then
        mkdir -p "$DST_ABS/$(dirname "$rel")" || continue
        if cp -p "$f" "$DST_ABS/$rel"; then
            printf 'COPIED\t%s\t%s\n' "$size" "$rel" >>"$MANIFEST"
            copied=$((copied + 1)); copied_bytes=$((copied_bytes + size))
        fi
    else
        printf 'SKIPPED\t%s\t%s\n' "$size" "$rel" >>"$MANIFEST"
        skipped=$((skipped + 1)); skipped_bytes=$((skipped_bytes + size))
    fi
done < <(find "$SRC_ABS" -maxdepth 4 -type f -print0 2>/dev/null)

printf 'stage-evidence: 收 %d 个文件 %d 字节,跳过 %d 个 %d 字节(上限 %d)\n' \
    "$copied" "$copied_bytes" "$skipped" "$skipped_bytes" "$MAX_BYTES"
[ "$copied" -gt 0 ] || { echo "stage-evidence: 一个文件都没收到(证据缺失)" >&2; exit 1; }
exit 0
