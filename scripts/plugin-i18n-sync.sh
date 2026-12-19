#!/usr/bin/env bash
# Two-way sync tool for plugin i18n "manifest declaration <-> physical files"
# (wrapped by just i18n-sync / i18n-sync-autofix).
#
# Compare the plugin's daedalus.plugin.json "i18n" array with the locale files
# really present in i18n/ (i18n/en_US.json -> locale "en_US"):
#   - declared but missing on disk, or on disk but not declared -> list, exit 1
#   - en_US missing -> mandatory fallback error, exit 1 (hard constraint,
#     independent of --autofix); fully consistent -> print OK
#
# Modes:
#   default (no --autofix): strict check, changes no file, exits 1 on drift
#     (the CI gate uses this); --autofix rewrites the manifest's i18n field
#     from the i18n/ dir contents (other fields as-is, 2-space indent), never
#     touching i18n/ -- lets developers sync the manifest after a new locale
#
# Dependency: jq (this repo's JSON tool); no deno/node, decoupled from runtime.
#
# Usage: ./scripts/plugin-i18n-sync.sh [--autofix] [--no-cross-check] [plugin-dir]
#   default (no --autofix): strict check, exits 1 on any mismatch
#   --autofix:         rewrite the manifest's i18n field from the i18n/ dir
#   --no-cross-check:  disable the Go-side i18n key check (default on: scan
#                      daedalus-core/ for i18n.T("...") keys, check the locale)
#   plugin-dir:       plugin root dir (default: cwd; holds daedalus.plugin.json)
set -euo pipefail

# Repo root: the script lives in the scripts/ subdir, so go one level up.
ROOT=$(cd -- "$(dirname -- "$0")/.." && pwd -P)

autofix=0
cross_check=1
plugin_dir="."
# Argument parsing: the --autofix / --no-cross-check switches plus an optional
# positional arg (plugin dir, default: cwd)
for arg in "$@"; do
    case $arg in
        -h|--help) sed -n '2,24p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        --autofix) autofix=1 ;;
        --no-cross-check) cross_check=0 ;;
        -*) echo "错误:未知选项 $arg(用法见 --help)" >&2; exit 1 ;;
        *) plugin_dir=$arg ;;
    esac
done

# Resolve plugin_dir: relative paths are based on ROOT (the script's parent
# dir = repo root), absolute paths are taken as-is.
# This makes the script cwd-independent -- when just runs a recipe body on the
# CI runner the cwd is not necessarily the repo root, and MANIFEST built from
# a relative path drifted to a non-root dir -> false "manifest missing".
case "$plugin_dir" in
    /*) ;;
    *)  plugin_dir="$ROOT/$plugin_dir" ;;
esac

MANIFEST="$plugin_dir/daedalus.plugin.json"
I18N_DIR="$plugin_dir/i18n"
[ -f "$MANIFEST" ] || { echo "错误:清单不存在: $MANIFEST" >&2; exit 1; }
command -v jq >/dev/null || { echo "错误:需要 jq(仓库处理 JSON 的约定工具)" >&2; exit 1; }

# Go-side i18n key check (--check-cross, on by default; folded into this
# script instead of a separate tool)
# Scans daedalus-core/ for i18n.T("...") string literal first-arg keys (grep
# extraction, no go/ast: the toolchain call is too heavy, escalate only on a
# false positive) and verifies each one has an entry in both en_US.json and
# zh_CN.json under daedalus-sdk/i18n/locales/; any missing entry is a set
# difference error and exit 1. Excludes *_test.go.
# A missing locales/ dir (the SDK's i18n package not built yet) is skipped
# without failing -- a backward-compatibility window.
check_go_i18n_keys() {
    local locales_dir="$ROOT/daedalus-sdk/i18n/locales"
    [ -d "$locales_dir" ] || { echo "⊘ Go i18n 包未就位,跳过 cross-check"; return 0; }

    # Extract all Go-side keys: only the i18n.T("key" form (string literal first
    # arg; variable passing is not matched); --include excludes *_test.go (T()
    # calls in tests do not take part in production validation).
    local keys
    keys=$(grep -rhoE 'i18n\.T\("([a-z0-9_.]+)"' "$ROOT/daedalus-core/" \
        --include='*.go' --exclude='*_test.go' \
        | sed 's/.*"\(.*\)"/\1/' | sort -u || true)
    [ -n "$keys" ] || return 0   # no Go-side keys exist yet

    # Check each key against both locale json files and collect the missing
    # details
    local missing=0 detail=""
    while IFS= read -r key; do
        local lacks=""
        for f in en_US zh_CN; do
            if jq -e --arg k "$key" 'has($k)' "$locales_dir/$f.json" >/dev/null; then
                continue
            fi
            if [ -z "$lacks" ]; then lacks="$f.json"; else lacks+=", $f.json"; fi
        done
        if [ -n "$lacks" ]; then
            missing=$((missing + 1))
            detail+="  - $key (缺于$lacks)"$'\n'
        fi
    done <<< "$keys"

    if [ "$missing" -gt 0 ]; then
        echo "✗ Go i18n key 漂移(Go 源码有但 locale 文件缺):" >&2
        printf '%s' "$detail" >&2
        exit 1
    fi
    echo "✓ 跨语言 Go i18n key 校验通过($(wc -l <<< "$keys") 个 key)"
}

# --- Physical scan: ls i18n/*.json -> basename minus suffix; POSIX locale
#     naming check ---
# locale grammar: ^[a-z]{2,3}(_[A-Z][A-Za-z0-9]+)?$ (en_US / zh_CN / zh_TW / ja
# all pass); wild names (e.g. foo.json) error out with exit 1 so they cannot
# drift into the manifest.
physical=()
if [ -d "$I18N_DIR" ]; then
    for f in "$I18N_DIR"/*.json; do
        [ -e "$f" ] || continue   # 无匹配时 glob 保持字面量,跳过
        loc=$(basename -- "$f" .json)
        if ! [[ $loc =~ ^[a-z]{2,3}(_[A-Z][A-Za-z0-9]+)?$ ]]; then
            echo "错误:locale 文件名不合法: $f(需 POSIX locale 形式,如 en_US.json / zh_CN.json / ja.json)" >&2
            exit 1
        fi
        physical+=("$loc")
    done
fi

# --- Declaration read: the manifest's i18n array (jq -r '.i18n[]'; a missing
#     field counts as an empty array) ---
declared=()
while IFS= read -r loc; do
    declared+=("$loc")
done < <(jq -r '.i18n[]? // empty' "$MANIFEST")

# --- Set difference (awk associative arrays, avoiding O(n^2) subprocesses) ---
# Semantics: the first file fills the dictionary, entries of the second file
# missing from the dictionary are printed.
# declared_only = declared - physical; physical_only = physical - declared
declared_only=$(printf '%s\n' "${physical[@]:-}" | awk 'NR==FNR{d[$1];next}!($1 in d)&&NF{print $1}' - <(printf '%s\n' "${declared[@]:-}"))
physical_only=$(printf '%s\n' "${declared[@]:-}" | awk 'NR==FNR{d[$1];next}!($1 in d)&&NF{print $1}' - <(printf '%s\n' "${physical[@]:-}"))

# --- en_US mandatory fallback (hard constraint: existing on either side counts
#     as present; missing from both is an error) ---
has_en_us=0
[ ${#physical[@]} -gt 0 ] && printf '%s\n' "${physical[@]}" | grep -qx en_US && has_en_us=1
[ ${#declared[@]} -gt 0 ] && printf '%s\n' "${declared[@]}" | grep -qx en_US && has_en_us=1
if [ "$has_en_us" -eq 0 ]; then
    echo "错误:en_US 必定位兜底:任何插件都不能省(en_US.json 或 manifest i18n 数组至少含其一)" >&2
    exit 1
fi

# --- No drift -> OK; drift -> strict mode lists the items and exits 1 /
#     --autofix mode rewrites the manifest ---
if [ -z "$declared_only" ] && [ -z "$physical_only" ]; then
    echo "OK:manifest 声明与 i18n/ 实物一致(${physical[*]:-无})"
    [ "$cross_check" -eq 1 ] && check_go_i18n_keys
    exit 0
fi

if [ "$autofix" -eq 0 ]; then
    echo "错误:i18n 声明与实物漂移(严格模式,不修改任何文件):" >&2
    if [ -n "$declared_only" ]; then
        echo "  声明里但实物没有:" >&2
        printf '%s\n' "$declared_only" | sed 's/^/    - /' >&2
    fi
    if [ -n "$physical_only" ]; then
        echo "  实物有但声明里没有:" >&2
        printf '%s\n' "$physical_only" | sed 's/^/    - /' >&2
    fi
    echo "提示:开发者加新 locale 后用 --autofix 一键改写 manifest" >&2
    exit 1
fi

# --autofix: the physical files are authoritative (i.e. the union: physical U
# declared); after dedup and sorting, rewrite the manifest's i18n field: jq
# reads it -> only i18n changes -> written back with 2 space indent, other
# fields stay as-is.
merged=$({ printf '%s\n' "${physical[@]:-}"; printf '%s\n' "$declared_only"; } \
    | awk '!seen[$0]++ && NF' | sort)
merged_json=$(printf '%s\n' "$merged" | jq -R . | jq -s 'map(select(length>0))')
tmp=$(mktemp "${TMPDIR:-/tmp}/daedalus-manifest.XXXXXX")
trap 'rm -f "$tmp"' EXIT
jq --argjson i18n "$merged_json" '.i18n = $i18n' "$MANIFEST" > "$tmp"
mv "$tmp" "$MANIFEST"
echo "已改写 $MANIFEST 的 i18n 字段为: $(echo "$merged_json" | jq -c .)"
[ "$cross_check" -eq 1 ] && check_go_i18n_keys
