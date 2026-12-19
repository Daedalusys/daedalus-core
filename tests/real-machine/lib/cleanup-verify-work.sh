#!/usr/bin/env bash
# Clean up the old per-run work directories left on the self-hosted runner.
#
# Why: the real-machine leg's VERIFY_WORK carries a run_id (runs do not share state) but
# leaves a directory with a qcow2 behind after every run. The runner persists, so once
# historical artifacts fill the disk, qemu cannot create a disk and podman cannot store an
# image -- the gate fails looking like a broken image while the disk is the real cause.
#
# Usage:
#   cleanup-verify-work.sh [--keep N] [--dry-run] <root-dir> [<prefix> ...]
#   keep defaults to 2, dry-run is off by default; without a prefix it removes every dir matching <prefix>* except the newest N.
set -uo pipefail

KEEP=2
DRY_RUN=0
while [ $# -gt 0 ]; do
    case "$1" in
        --keep)
            # A missing value must fail fast: "shift 2" fails and spins in place when $#=1,
            # and this script runs in a continue-on-error step where a spin loop burns the job timeout.
            [ -n "${2:-}" ] || { echo "--keep 需要整数" >&2; exit 2; }
            KEEP="$2"; shift 2 ;;
        --keep=*)    KEEP="${1#*=}"; shift ;;
        --dry-run)   DRY_RUN=1; shift ;;
        -h|--help)   sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *)           break ;;
    esac
done

case "$KEEP" in ''|*[!0-9]*) echo "--keep 必须是整数" >&2; exit 2 ;; esac
# keep=0 would delete the current run's own directory (cleanup runs inside always(), and the current run still uploads evidence from it).
[ "$KEEP" -ge 1 ] || { echo "--keep 必须 ≥ 1(0 会删掉当前 run 自己的目录)" >&2; exit 2; }
ROOT="${1:-}"; shift || true
[ -n "$ROOT" ] || { echo "用法: cleanup-verify-work.sh [--keep N] [--dry-run] <根目录> [<前缀> ...]" >&2; exit 2; }
[ -d "$ROOT" ] || { echo "根目录不存在: $ROOT" >&2; exit 2; }
[ $# -gt 0 ] || { echo "至少要给一个前缀(否则会删到不该删的目录)" >&2; exit 2; }

# The prefix is a caller-supplied directory-name fragment, so its bounds must be pinned: an
# empty string becomes -name '*' and matches every directory under the root; a wildcard would match past the prefix. Both are refused.
for prefix in "$@"; do
    case "$prefix" in
        '')    echo "空前缀:会匹配根目录下所有目录,拒跑" >&2; exit 2 ;;
        *[*?[]*) echo "前缀含通配符($prefix):会越过前缀边界,拒跑" >&2; exit 2 ;;
    esac
done

removed=0
kept=0
failed=0
for prefix in "$@"; do
    # Newest to oldest by mtime: directory names carry run_id, but run_id is not monotonic (re-runs, backfills), so use mtime.
    mapfile -t dirs < <(
        find "$ROOT" -mindepth 1 -maxdepth 1 -type d -name "${prefix}*" \
             -printf '%T@\t%p\n' 2>/dev/null | sort -rn | cut -f2-
    )
    i=0
    for d in "${dirs[@]}"; do
        i=$((i + 1))
        if [ "$i" -le "$KEEP" ]; then
            kept=$((kept + 1))
            continue
        fi
        if [ "$DRY_RUN" = 1 ]; then
            printf 'would remove %s\n' "$d"
            removed=$((removed + 1))
        elif rm -rf -- "$d"; then
            printf 'removed %s\n' "$d"
            removed=$((removed + 1))
        else
            # Not removed means not removed: this is the case that matters most when the disk is full; never print success and let people think it is clean.
            printf 'FAILED to remove %s\n' "$d" >&2
            failed=$((failed + 1))
        fi
    done
done

printf 'cleanup: removed=%d kept=%d failed=%d keep=%d root=%s\n' \
    "$removed" "$kept" "$failed" "$KEEP" "$ROOT"
[ "$failed" -eq 0 ]
