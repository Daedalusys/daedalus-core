#!/usr/bin/env bash
# Pure function for release asset naming: release_asset_name <kind> <path> ->
# `<kind>-<version>.<ext>`
#
# The version identifier corresponds 1:1 to the asset name, which is what makes
# "fetch by this URL" fetch the right artifact; keeping it as a single function
# makes the naming rule live in one place -- names scattered across workflows
# eventually drift from the Release tag.
# Upstream CI shipping Release assets has three hard constraints, so they must
# become assertable behaviour here:
#   * version: use the tag when present (same name as the created Release tag),
#     otherwise the short sha of this commit;
#   * ext: decided from the artifact suffix, not trusting the caller's kind (a
#     mismatched name equals fetching the wrong file);
#   * 2GiB: GitHub Release per-file limit; over-limit exits 2 -- block before
#     upload, never silently skip.
#
# Exit codes: 0 success / 1 missing argument or environment / 2 artifact exceeds
# the 2GiB limit.
set -uo pipefail

kind="${1:-}"
path="${2:-}"
if [ -z "$kind" ] || [ -z "$path" ]; then
    echo "用法: release_asset_name <kind> <path>" >&2
    exit 1
fi
if [ ! -f "$path" ]; then
    echo "产物不存在: $path" >&2
    exit 1
fi

# stat rather than du: the true length of a sparse/placeholder artifact comes
# from bytes; block counts can miss the limit.
# Boundary is "under 2 GiB" (avoid -le letting exactly 2147483648 through) --
# the guard's job is to block before upload; being one byte strict costs
# nothing, letting one extra byte through turns the upload step red on the
# shipping tier.
size="$(stat -c %s "$path")"
if [ "$size" -ge 2147483648 ]; then
    echo "产物 ${size} 字节达到或超过 GitHub Release 单文件上限 2GiB(under 2147483648)" >&2
    exit 2
fi

case "$path" in
    *.qcow2) ext=qcow2 ;;
    *.iso) ext=iso ;;
    *) ext="${path##*.}" ;;
esac

sha="${GITHUB_SHA:-}"
version="${RELEASE_TAG:-}"
if [ -z "$version" ]; then
    version="${sha:0:12}"
fi
if [ -z "$version" ]; then
    echo "RELEASE_TAG 与 GITHUB_SHA 均缺,无法定版本" >&2
    exit 1
fi

printf '%s-%s.%s\n' "$kind" "$version" "$ext"
