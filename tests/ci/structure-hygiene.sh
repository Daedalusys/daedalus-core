#!/usr/bin/env bash
# Structure-hygiene gate (four Daedalus repos): file length ceilings.
#
# Line ceilings (wc -l semantics; a final line without newline is not counted):
#   Go, non-test        :  600
#   Go, `*_test.go`     : 1000
#   shell `.sh`         :  600
#   TypeScript `.ts`    : 1000
#   YAML `.yml`         : no ceiling (same scan surface, no limit applies)
#
# Scan surface and exclusions match tests/ci/comment-language.sh: the four
# repos' .go/.sh/.ts/.yml, excluding base_image/, vendor/, *.pb.go,
# docs/archive/, files/system/opt/, node_modules/, go.work* and nested git
# worktrees.
#
# Ratchet allowlist (tests/ci/structure-hygiene-allowlist.txt), one line per
# currently over-limit file: `<four-repo-root-relative path>\t<max lines>`
#   rule 1: a file NOT in the allowlist that exceeds its ceiling fails;
#   rule 2: a listed file that now has MORE lines than recorded fails;
#   rule 3: the number of allowlist entries must not exceed BASELINE_MAX
#           (splitting files only reduces the list, so entries only shrink);
#   stale entries (current line count below the recorded value, or the file
#   is gone) only warn -- the coordinator prunes them.
#
# Modes:
#   structure-hygiene.sh [--only <repo>] [--selftest] [<four-repo-root>]   scan
#       (default root: three levels above this script, the CI sibling-checkout layout)
#   structure-hygiene.sh --write-allowlist [<four-repo-root>]
#       regenerate the allowlist from the live tree and rewrite BASELINE_MAX
# --only <repo> scans one repo's subtree (still <root>/<repo>, so allowlist
# keys keep the same <repo>/<path> shape): a sibling repo's own CI can run
# this gate over just itself without checking out the other three. Not
# combinable with --write-allowlist -- regenerating from one repo would wipe
# the other repos' entries.
set -euo pipefail

REPOS=(daedalus-core daedalus-sdk daedalus-plugins daedalus-agent)
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SELF="$SCRIPT_DIR/structure-hygiene.sh"
ALLOWLIST="$SCRIPT_DIR/structure-hygiene-allowlist.txt"

# --only <repo> narrows the scan to one repo; empty = all four.
ONLY=""

LIMIT_GO=600
LIMIT_GO_TEST=1000
LIMIT_SH=600
LIMIT_TS=1000

# Ratchet ceiling = number of allowlist entries. Only allowed to shrink;
# --write-allowlist rewrites this constant from the current tree.
BASELINE_MAX=3

WORK=""

cleanup() { if [ -n "$WORK" ]; then rm -rf "$WORK"; fi; }
trap cleanup EXIT

usage() {
    cat <<'EOF'
用法: structure-hygiene.sh [--only <repo>] [--selftest] [--write-allowlist] [<四仓根>]
  <四仓根>          缺省 = 本脚本上溯三级(CI 布局下即四仓平级 checkout 的父目录)
  --only <repo>     只扫指定仓(daedalus-core|daedalus-sdk|daedalus-plugins|daedalus-agent)
  --selftest        合成样本证伪自身
  --write-allowlist 按当前树重新生成 allowlist 并回写 BASELINE_MAX
EOF
}

# list_files <four-repo-root> -- print absolute paths inside the scan surface.
# Mirrors list_files in comment-language.sh (same surface and exclusions).
# The repo dir is passed to find with a trailing slash so a symlinked repo
# works for local verification.
list_files() {
    local root="$1" repo repo_dir f g b n skip
    local -a repos=("${REPOS[@]}")
    if [ -n "$ONLY" ]; then repos=("$ONLY"); fi
    for repo in "${repos[@]}"; do
        repo_dir="$root/$repo"
        if [ ! -d "$repo_dir" ]; then
            echo "ERROR: 缺仓目录 $repo_dir" >&2
            return 1
        fi
        local -a nested=()
        while IFS= read -r g; do
            if [ -n "$g" ]; then nested+=("${g%/.git}"); fi
        done < <(find "$repo_dir/" -mindepth 2 -name .git -print 2>/dev/null)
        while IFS= read -r f; do
            b="${f##*/}"
            skip=0
            case "$b" in *.pb.go|go.work*) skip=1 ;; esac
            for n in "${nested[@]+"${nested[@]}"}"; do
                case "$f" in "$n"/*) skip=1 ;; esac
            done
            if [ "$skip" -eq 0 ]; then printf '%s\n' "$f"; fi
        done < <(find "$repo_dir/" \
            \( -name .git -o -name base_image -o -name vendor -o -name node_modules \) -prune -o \
            \( -type d \( -path "$repo_dir/docs/archive" -o -path "$repo_dir/files/system/opt" \) -prune \) -o \
            -type f \( -name '*.go' -o -name '*.sh' -o -name '*.ts' -o -name '*.yml' \) -print 2>/dev/null)
    done
}

# limit_of <relpath> -- print the line ceiling, or empty when none applies.
limit_of() {
    case "$1" in
        *.go) case "${1##*/}" in *_test.go) echo "$LIMIT_GO_TEST" ;; *) echo "$LIMIT_GO" ;; esac ;;
        *.sh) echo "$LIMIT_SH" ;;
        *.ts) echo "$LIMIT_TS" ;;
        *)    echo "" ;;
    esac
}

# line_count <abs path> -- wc -l (a final unterminated line does not count).
line_count() {
    local n
    n="$(wc -l < "$1" 2>/dev/null || true)"
    n="${n//[^0-9]/}"
    echo "${n:-0}"
}

# scan_tree <four-repo-root> -- emit `<relpath><TAB><lines>` for files that
# have a ceiling, one per line.
scan_tree() {
    local root="$1"
    local -a files=()
    local f rel pfx
    if ! list_files "$root" > "$WORK/files.txt"; then
        return 1
    fi
    while IFS= read -r f; do
        if [ -n "$f" ]; then files+=("$f"); fi
    done < "$WORK/files.txt"
    if [ "${#files[@]}" -eq 0 ]; then
        echo "ERROR: 扫描面内 0 个文件——仓目录为空或被整体排除,守门不得静默变绿" >&2
        return 1
    fi
    pfx="$root/"
    for f in "${files[@]}"; do
        rel="${f#"$pfx"}"
        if [ -z "$(limit_of "$rel")" ]; then continue; fi
        printf '%s\t%s\n' "$rel" "$(line_count "$f")"
    done
}

# check_tree <four-repo-root> <allowlist> <baseline_max> -- pure judgement.
# 0 = pass (warnings allowed), 1 = violation(s), 2 = scan/list unusable.
check_tree() {
    local root="$1" allow="$2" bmax="$3"
    local fail=0
    local scan="$WORK/scan.tsv"
    if [ ! -f "$allow" ]; then
        echo "ERROR: 缺允许清单 $allow" >&2
        return 2
    fi
    if ! scan_tree "$root" > "$scan"; then
        return 2
    fi

    declare -A lines=() allowed=()
    local rel n a_rel a_val line_no=0
    while IFS=$'\t' read -r rel n || [ -n "${rel:-}" ]; do
        if [ -n "${rel:-}" ]; then lines["$rel"]="${n:-0}"; fi
    done < "$scan"
    while IFS=$'\t' read -r a_rel a_val || [ -n "${a_rel:-}" ]; do
        line_no=$((line_no + 1))
        case "${a_rel:-}" in ''|\#*) continue ;; esac
        if ! [[ "${a_val:-}" =~ ^[0-9]+$ ]]; then
            echo "ERROR: 允许清单第 ${line_no} 行格式非法(应为 <路径><TAB><非负整数>): $a_rel" >&2
            return 2
        fi
        # --only <repo>: entries of other repos are out of scope, not stale.
        if [ -n "$ONLY" ]; then
            case "$a_rel" in "$ONLY"/*) ;; *) continue ;; esac
        fi
        allowed["$a_rel"]="$a_val"
    done < "$allow"

    local -a keys=()
    if [ "${#lines[@]}" -gt 0 ]; then
        mapfile -t keys < <(printf '%s\n' "${!lines[@]}" | LC_ALL=C sort)
        for rel in "${keys[@]}"; do
            local cur="${lines[$rel]}" lim
            lim="$(limit_of "$rel")"
            if [ -n "${allowed[$rel]+x}" ]; then
                local a="${allowed[$rel]}"
                if [ "$cur" -gt "$a" ]; then
                    echo "规则2 ${rel}: 当前 ${cur} 行 > 清单记的值 ${a} 行"
                    fail=1
                elif [ "$cur" -lt "$a" ]; then
                    echo "WARN 陈旧条目 ${rel}: 当前 ${cur} 行 < 清单记的值 ${a} 行(可裁剪)"
                fi
            elif [ "$cur" -gt "$lim" ]; then
                echo "规则1 ${rel}: 当前 ${cur} 行 > 上限 ${lim} 行(且不在允许清单里)"
                fail=1
            fi
        done
    fi

    if [ "${#allowed[@]}" -gt 0 ]; then
        mapfile -t keys < <(printf '%s\n' "${!allowed[@]}" | LC_ALL=C sort)
        for rel in "${keys[@]}"; do
            if [ -z "${lines[$rel]+x}" ]; then
                echo "WARN 陈旧条目 ${rel}: 文件已不存在或无行数(清单记的值 ${allowed[$rel]} 行)"
            fi
        done
    fi

    if [ "${#allowed[@]}" -gt "$bmax" ]; then
        echo "规则3 允许清单条目数 ${#allowed[@]} > BASELINE_MAX ${bmax}(清单只许减不许增)"
        fail=1
    fi

    local scope="四仓"
    if [ -n "$ONLY" ]; then scope="单仓 ${ONLY}"; fi
    if [ "$fail" -eq 0 ]; then
        echo "OK: 结构门禁通过(${scope}受检文件 ${#lines[@]} 个 / 清单 ${#allowed[@]} 条 / BASELINE_MAX ${bmax};上限 Go ${LIMIT_GO} / Go 测试 ${LIMIT_GO_TEST} / sh ${LIMIT_SH} / ts ${LIMIT_TS})"
    else
        echo "FAIL: 结构门禁未通过(见上方逐条定位)" >&2
    fi
    return "$fail"
}

# write_allowlist <four-repo-root> -- regenerate the list from the current
# tree and rewrite the BASELINE_MAX constant in this script.
write_allowlist() {
    local root="$1" count tmp
    tmp="$WORK/allowlist.new"
    if ! scan_tree "$root" > "$WORK/scan.tsv"; then
        return 2
    fi
    LC_ALL=C awk -F'\t' -v g="$LIMIT_GO" -v gt="$LIMIT_GO_TEST" -v sh="$LIMIT_SH" -v ts="$LIMIT_TS" \
        '{ lim = 0; if ($1 ~ /\.go$/) lim = ($1 ~ /_test\.go$/) ? gt : g; else if ($1 ~ /\.sh$/) lim = sh; else if ($1 ~ /\.ts$/) lim = ts; if (lim > 0 && $2 > lim) printf "%s\t%d\n", $1, $2 }' \
        "$WORK/scan.tsv" | LC_ALL=C sort > "$tmp"
    cp "$tmp" "$ALLOWLIST"
    count="$(wc -l < "$ALLOWLIST" | tr -d ' ')"
    sed -i -E "s/^BASELINE_MAX=[0-9]+$/BASELINE_MAX=${count}/" "$SELF"
    echo "WROTE: ${ALLOWLIST} (${count} 条); BASELINE_MAX -> ${count}"
}

# ------------------------------------------------------------------ selftest --
selftest() {
    local fail_n=0 pass_n=0 tmp root out rc
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; pass_n=$((pass_n + 1))
        else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== structure-hygiene.sh --selftest ==\n'
    tmp="$(mktemp -d)"
    root="$tmp/root"
    mk_root() { rm -rf "$root"; local r; for r in "${REPOS[@]}"; do mkdir -p "$root/$r"; done; }
    mk_lines() { LC_ALL=C awk -v n="$2" 'BEGIN { for (i = 1; i <= n; i++) print "x" }' > "$1"; }
    : > "$tmp/allow-empty.txt"

    # 1) over-limit file not in the allowlist -> violation.
    mk_root
    mk_lines "$root/daedalus-core/big.sh" 601
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "① 超限文件不在清单 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'big\.sh')" "① 报出文件定位"

    # 2) files at or under their ceiling -> pass (600 .go / 1000 _test.go).
    mk_root
    mk_lines "$root/daedalus-core/a.go" 600
    mk_lines "$root/daedalus-core/a_test.go" 1000
    mk_lines "$root/daedalus-core/b.ts" 1000
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "② 恰好在上限(600/1000)→ 放行"

    # 3) over the Go test ceiling (1001) -> violation.
    mk_lines "$root/daedalus-core/over_test.go" 1001
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "③ Go 测试文件超 1000 行 → 报"

    # 4) stale entry (current below recorded) -> warning only, exit 0.
    mk_root
    mk_lines "$root/daedalus-core/a.go" 700
    printf 'daedalus-core/a.go\t750\n' > "$tmp/allow-stale.txt"
    rc=0; out="$(check_tree "$root" "$tmp/allow-stale.txt" 1 2>&1)" || rc=$?
    st 0 "$rc" "④ 陈旧条目(当前 < 记的值)→ 只警告"
    st 1 "$(printf '%s' "$out" | grep -c 'WARN 陈旧条目')" "④ 陈旧条目有警告"

    # 5) list only shrinks: entries > BASELINE_MAX -> violation.
    rc=0; out="$(check_tree "$root" "$tmp/allow-stale.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "⑤ 清单条目数 > BASELINE_MAX → 报"
    st 1 "$(printf '%s' "$out" | grep -c '规则3')" "⑤ 命中规则3"

    # 6) listed file grew past its recorded value -> violation.
    mk_root
    mk_lines "$root/daedalus-core/a.go" 760
    printf 'daedalus-core/a.go\t700\n' > "$tmp/allow-grow.txt"
    rc=0; out="$(check_tree "$root" "$tmp/allow-grow.txt" 1 2>&1)" || rc=$?
    st 1 "$rc" "⑥ 清单内文件超过记的值 → 报"
    st 1 "$(printf '%s' "$out" | grep -c '规则2')" "⑥ 命中规则2"

    # 7) listed file equal to its recorded value -> pass.
    mk_root
    mk_lines "$root/daedalus-core/a.go" 700
    printf 'daedalus-core/a.go\t700\n' > "$tmp/allow-exact.txt"
    rc=0; out="$(check_tree "$root" "$tmp/allow-exact.txt" 1 2>&1)" || rc=$?
    st 0 "$rc" "⑦ 清单内文件恰好等于记的值 → 放行"

    # 8) --only <repo>: only that repo is size-checked.
    mk_root
    mk_lines "$root/daedalus-sdk/ok.go" 10
    mk_lines "$root/daedalus-core/big.go" 601
    ONLY="daedalus-sdk"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    ONLY=""
    st 0 "$rc" "⑧ --only <repo> 只扫该仓：其它仓的超限文件不报"
    st 0 "$(printf '%s' "$out" | grep -c 'big\.go')" "⑧ --only 模式输出不含其它仓文件"
    # 9) --only <repo>: an over-limit file in that repo still fails.
    mk_root
    mk_lines "$root/daedalus-sdk/big.go" 601
    ONLY="daedalus-sdk"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    ONLY=""
    st 1 "$rc" "⑨ --only <repo> 该仓超限 → 报"
    # 10) --only <repo>: allowlist entries of other repos are out of scope (not stale).
    mk_root
    mk_lines "$root/daedalus-sdk/ok.go" 10
    printf 'daedalus-core/ghost.go\t3\n' > "$tmp/allow-foreign.txt"
    ONLY="daedalus-sdk"
    rc=0; out="$(check_tree "$root" "$tmp/allow-foreign.txt" 3 2>&1)" || rc=$?
    ONLY=""
    st 0 "$rc" "⑩ --only 模式忽略其它仓的清单条目 → 放行"
    st 0 "$(printf '%s' "$out" | grep -c 'WARN 陈旧条目')" "⑩ --only 模式不把其它仓的条目报成陈旧"

    rm -rf "$tmp"
    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS ($pass_n 条)"; return 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n 条失败 / $pass_n 条通过)"; return 1
}

# ------------------------------------------------------------------- entry ----
SELFTEST=0
WRITE_ALLOWLIST=0
ROOT=""
while [ $# -gt 0 ]; do
    case "$1" in
        --selftest)        SELFTEST=1; shift ;;
        --write-allowlist) WRITE_ALLOWLIST=1; shift ;;
        --only)
            if [ $# -lt 2 ]; then echo "--only 缺少仓名参数" >&2; usage; exit 2; fi
            ONLY="$2"; shift 2 ;;
        -h|--help)         usage; exit 0 ;;
        -*)                echo "未知参数: $1" >&2; usage; exit 2 ;;
        *)                 if [ -n "$ROOT" ]; then echo "多余的位置参数: $1" >&2; exit 2; fi
                           ROOT="$1"; shift ;;
    esac
done
if [ -n "$ONLY" ]; then
    known=0
    for r in "${REPOS[@]}"; do if [ "$r" = "$ONLY" ]; then known=1; fi; done
    if [ "$known" -eq 0 ]; then
        echo "未知仓名: $ONLY(可选: ${REPOS[*]})" >&2
        exit 2
    fi
    if [ "$WRITE_ALLOWLIST" -eq 1 ]; then
        echo "--only 与 --write-allowlist 不能同时用:单仓重建会抹掉其它仓的条目" >&2
        exit 2
    fi
fi

WORK="$(mktemp -d)"
if [ "$SELFTEST" -eq 1 ]; then
    selftest
    exit $?
fi
ROOT="${ROOT:-$(cd "$SCRIPT_DIR/../../.." && pwd)}"
if [ "$WRITE_ALLOWLIST" -eq 1 ]; then
    write_allowlist "$ROOT"
    exit $?
fi
check_tree "$ROOT" "$ALLOWLIST" "$BASELINE_MAX"
