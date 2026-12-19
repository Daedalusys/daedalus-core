#!/usr/bin/env bash
# Credential retention surface forensics: the three items from core#60 where "static workflow
# reading stops and the verdict needs a live run":
#   A whether release assets contain .git/ or token strings
#   B Actions cache entry shape -- whether setup-go entries written by refs/pull/* exist
#     (caches are branch-scoped: the base branch can read entries written by PR branches,
#     i.e. the read side of cache poisoning)
#   C whether provenance / SBOM assets contain token strings
#
# Read-only: only uses gh to read APIs / download release assets; writes no repo state and
# changes no files. Decision logic is pure functions (text in, verdict out) pinned by
# synthetic input in `--selftest` -- otherwise the forensics script itself becomes another
# silent blindness.
#
# Usage:
#   credential-surface-check.sh [--repo <owner/name>]...   # defaults to all four repos
#   credential-surface-check.sh --selftest
set -euo pipefail

# ---------------------------------------------------------------- pure predicates -
# git_entry_count <text> -- count lines matching a `.git/` path segment (0 is expected).
git_entry_count() {
    printf '%s\n' "$1" | grep -cE '(^|/)\.git/' || true
}

# cred_hits <text> -- matches of **credential carrier** shapes (real leak signal).
#   x-access-token : checkout writes the token into .git/config http.extraheader;
#                    the decoded value has this shape;
#   extraheader    : that key name itself in .git/config;
#   .git/config    : the file path where credentials land.
# Note: `GITHUB_TOKEN` is only a **variable name** -- source tarballs naturally contain this
# repo's .github/workflows/, where `GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}` is a variable
# reference, not a leak; it is therefore tracked separately (name_hits) and does not count as a credential.
cred_hits() {
    printf '%s\n' "$1" | grep -aoE 'x-access-token|extraheader|\.git/config' | sort -u | tr '\n' ' ' | sed 's/ $//' || true
}

# name_hits <text> -- matches of the variable name `GITHUB_TOKEN` (informational, not a leak verdict).
name_hits() {
    printf '%s\n' "$1" | grep -aoE 'GITHUB_TOKEN' | sort -u | tr '\n' ' ' | sed 's/ $//' || true
}

# pull_ref_count <cache TSV:key<TAB>ref<TAB>size> -- number of entries written by `refs/pull/*`.
pull_ref_count() {
    printf '%s\n' "$1" | awk -F'\t' '$2 ~ /^refs\/pull\// {n++} END {print n+0}'
}

# cache_verdict <cache TSV> -- POISONABLE if any entry was written by a PR-reachable job.
cache_verdict() {
    if [ "$(pull_ref_count "$1")" -gt 0 ]; then echo POISONABLE; else echo NO_PULL_WRITE; fi
}

# asset_kind <filename> -- classify assets. Archives enumerate zip/tar entries; `json` covers
# SBOM (`*.sbom.json`) and goreleaser SLSA provenance (`*.intoto.jsonl`) -- matching only
# `*.json` would skip the whole provenance class while the banner still claimed to scan it.
asset_kind() {
    case "$1" in
        *.zip|*.tar.gz|*.tgz)                  echo archive ;;
        *.json|*.jsonl|*.intoto.jsonl)         echo json ;;
        *)                                     echo other ;;
    esac
}

# ---------------------------------------------------------------- selftest -----
if [ "${1:-}" = "--selftest" ]; then
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== credential-surface-check.sh --selftest ==\n'
    clean_listing='daedalus.fs/daedalus.plugin.json
daedalus.fs/bin/daedalus-fs'
    dirty_listing='pkg/.git/HEAD
pkg/.git/config'
    st 0 "$(git_entry_count "$clean_listing")" ".git/ 条目数:干净的 zip 清单 → 0"
    st 2 "$(git_entry_count "$dirty_listing")" ".git/ 条目数:含 .git/HEAD 与 .git/config → 2"
    st "" "$(cred_hits 'plain manifest without secrets')" "凭据载体:干净文本 → 空"
    st "GITHUB_TOKEN" "$(name_hits 'a GITHUB_TOKEN b x-access-token c GITHUB_TOKEN')" "变量名:去重后的变量名列表"
    clean_cache='setup-go-Linux-x64-ubuntu24-go-1.26.10-abc	refs/heads/main	103577698'
    poison_cache='setup-go-Linux-x64-ubuntu24-go-1.25.14-abc	refs/pull/36/merge	67443011'
    st 0 "$(pull_ref_count "$clean_cache")" "cache: 只有 refs/heads → 0 个 PR 写入条目"
    st 1 "$(pull_ref_count "$poison_cache")" "cache: refs/pull/36/merge → 1 个 PR 写入条目"
    st NO_PULL_WRITE "$(cache_verdict "$clean_cache")" "cache 判定:无 PR 写入 → NO_PULL_WRITE"
    st POISONABLE "$(cache_verdict "$poison_cache")" "cache 判定:有 PR 写入 → POISONABLE"

    # Asset classification I2 -- goreleaser provenance is `*.intoto.jsonl` and SBOM is
    # `*.sbom.json`; matching only `*.json` misses the whole provenance class (while the banner claims it was scanned).
    st archive "$(asset_kind x.plugin.zip)" "资产分类:plugin.zip → 归档"
    st json "$(asset_kind x.intoto.jsonl)" "资产分类:intoto.jsonl(provenance)→ JSON"
    st json "$(asset_kind x.sbom.json)" "资产分类:sbom.json → JSON"
    st other "$(asset_kind checksums.txt)" "资产分类:其它 → other"

    # Credential carrier vs variable name: `GITHUB_TOKEN` in workflow files inside a source
    # tarball is **normal** (a variable reference), not a leak; the real signal is the
    # credential carrier shape checkout writes into .git/config (x-access-token / extraheader / .git/config itself).
    st "x-access-token" "$(cred_hits 'a x-access-token b x-access-token')" "凭据载体:x-access-token 去重命中"
    st "" "$(cred_hits 'GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}')" "凭据载体:变量名引用不算命中"
    st "GITHUB_TOKEN" "$(name_hits 'GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}')" "变量名:单列一栏(信息性)"

    # I1: failed release asset download must report GAP, never render as a clean "0 / expected 0" verdict.
    fakebin="$(mktemp -d)"
    cat >"$fakebin/gh" <<'EOG'
#!/usr/bin/env bash
case "$*" in
    *"release list"*)     echo "v9.9.9" ;;
    *"release download"*) exit 1 ;;
    *)                    exit 1 ;;
esac
EOG
    chmod +x "$fakebin/gh"
    out="$(PATH="$fakebin:$PATH" bash "$0" --repo Daedalusys/daedalus-plugins 2>&1 || true)"
    st 1 "$(printf '%s' "$out" | grep -c 'GAP')" "资产下载失败 → 报 GAP(不得当作干净结论)"
    st 0 "$(printf '%s' "$out" | grep -c '条目数')" "资产下载失败 → 不输出 A) 计数行(避免读成 PASS)"
    rm -rf "$fakebin"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

REPOS=()
while [ $# -gt 0 ]; do
    case "$1" in
        --repo) REPOS+=("${2:-}"); shift 2 ;;
        -h|--help) sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "未知参数: $1(用 --help)" >&2; exit 2 ;;
    esac
done
[ "${#REPOS[@]}" -gt 0 ] || REPOS=(
    Daedalusys/daedalus-core Daedalusys/daedalus-sdk
    Daedalusys/daedalus-plugins Daedalusys/daedalus-agent
)

command -v gh >/dev/null || { echo "credential-surface-check: 缺 gh(须已登录)" >&2; exit 1; }

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# list_entries <archive path> -- archive member listing (zip / tar.gz); empty for non-archives.
list_entries() {
    case "$1" in
        *.zip)          unzip -Z1 "$1" 2>/dev/null || true ;;
        *.tar.gz|*.tgz) tar -tzf "$1" 2>/dev/null || true ;;
    esac
}

# extract_to <archive path> <target dir> -- unpack into target dir (for content-level token scanning).
extract_to() {
    case "$1" in
        *.zip)          unzip -qq -o "$1" -d "$2" 2>/dev/null || true ;;
        *.tar.gz|*.tgz) tar -xzf "$1" -C "$2" 2>/dev/null || true ;;
    esac
}

# scan_dir_tokens <dir> -- print "relative path: credential carrier=[...] var name=[...]"; nothing if both empty.
# -a: also see matches inside Go binaries (binaries treated as text).
scan_dir_tokens() {
    local dir="$1" f rel c n
    while IFS= read -r f; do
        [ -n "$f" ] || continue
        rel="${f#"$dir"/}"
        c="$(cred_hits "$(grep -aEo 'x-access-token|extraheader|\.git/config' "$f" 2>/dev/null || true)")"
        n="$(name_hits "$(grep -aEo 'GITHUB_TOKEN' "$f" 2>/dev/null || true)")"
        [ -n "$c" ] || [ -n "$n" ] || continue
        printf '   %s: 凭据载体=[%s] 变量名=[%s]\n' "$rel" "$c" "$n"
    done < <(grep -ralE 'x-access-token|extraheader|GITHUB_TOKEN' "$dir" 2>/dev/null || true)
}

echo "################ A + C: 发布产物认证 ################"
for repo in "${REPOS[@]}"; do
    name="${repo##*/}"
    tag="$(gh release list --repo "$repo" --limit 1 --json tagName --jq '.[].tagName' 2>/dev/null || true)"
    if [ -z "$tag" ]; then
        echo "-- $repo: 无 release → 无可检发布资产(记为 GAP,不是 PASS)"
        continue
    fi
    dir="$tmp/$name"; mkdir -p "$dir"
    # A failed download must record GAP explicitly: otherwise zero assets render as
    # "A) .git/ entries = 0 (expected 0)", which reads like PASS -- disguising a network failure as "clean".
    if ! gh release download "$tag" --repo "$repo" --dir "$dir" --clobber >/dev/null 2>&1; then
        echo "-- $repo @ $tag: 资产下载失败 → GAP(凭据面不可判定,不得读成干净)"
        continue
    fi
    gitn=0; archives=0; jsons=0; creds=0; names=0
    echo "-- $repo @ $tag:"
    for f in "$dir"/*; do
        [ -f "$f" ] || continue
        case "$(asset_kind "$f")" in
            archive)
                archives=$((archives + 1))
                gitn=$((gitn + $(git_entry_count "$(list_entries "$f")")))
                xdir="$dir/x_$(basename "$f")"; mkdir -p "$xdir"
                extract_to "$f" "$xdir"
                sout="$(scan_dir_tokens "$xdir")"
                [ -z "$sout" ] || printf '%s\n' "$sout"
                creds=$((creds + $(printf '%s' "$sout" | grep -c '凭据载体=\[[^]]' || true)))
                names=$((names + $(printf '%s' "$sout" | grep -c 'GITHUB_TOKEN' || true)))
                ;;
            json)
                jsons=$((jsons + 1))
                c="$(cred_hits "$(grep -aEo 'x-access-token|extraheader|\.git/config' "$f" 2>/dev/null || true)")"
                n="$(name_hits "$(grep -aEo 'GITHUB_TOKEN' "$f" 2>/dev/null || true)")"
                if [ -n "$c" ] || [ -n "$n" ]; then
                    printf '   %s: 凭据载体=[%s] 变量名=[%s]\n' "$(basename "$f")" "$c" "$n"
                fi
                [ -z "$c" ] || creds=$((creds + 1))
                [ -z "$n" ] || names=$((names + 1))
                ;;
        esac
    done
    echo "   A) .git/ 条目数 = $gitn (期望 0);归档 $archives 个"
    echo "   C) 凭据载体命中文件数 = $creds (期望 0);JSON(含 provenance / SBOM)资产 $jsons 个;变量名 GITHUB_TOKEN 出现文件数 = $names (信息性,源码引用/变量的正常出现)"
done

echo
echo "################ B: Actions cache 条目形状 ################"
for repo in "${REPOS[@]}"; do
    tsv="$(gh api "repos/$repo/actions/caches" \
        --jq '.actions_caches[] | [.key,.ref,(.size_in_bytes|tostring)] | @tsv' 2>/dev/null || true)"
    printf -- '-- %s: %s 条缓存\n' "$repo" "$(printf '%s\n' "$tsv" | grep -c . || true)"
    printf '%s\n' "$tsv" | awk -F'\t' '$2 ~ /^refs\/pull\// {printf "   refs/pull 写入: %s @ %s\n", $1, $2}'
    echo "   判定: $(cache_verdict "$tsv")"
done
