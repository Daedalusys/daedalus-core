#!/usr/bin/env bash
# Comment-language gate (four Daedalus repos).
#
# Code comments must be written in English. This gate scans the four repos'
# .go / .sh / .ts / .yml files and reports comment lines that still carry CJK
# text. It parses comment structure per language instead of running a plain
# grep, so CJK inside string literals or YAML block scalars is never flagged
# (that text is behaviour, not prose).
#
# Comment-line rules:
#   Go     : `//` line comments (including trailing ones after code) and every
#            line inside `/* ... */`; string/rune/raw literals are skipped.
#   shell  : lines whose first non-blank character is `#` (the `#!/` shebang
#            is skipped; `#` after code, in heredoc bodies or multiline
#            quoted strings is not a comment line).
#   TS     : `//` and `/* ... */`; quotes, template literals and regex literals
#            are skipped.
#   YAML   : lines whose first non-blank character is `#`, except the bodies of
#            block scalars (`run: |`, `run: >`, ...) whose content is executed
#            script text, not YAML comments.
#
# Directive comments are exempt from the rule (they must stay verbatim, even
# if they happen to contain CJK): `//go:` (incl. `//go:build`), `// +build`,
# `//nolint`, `// Deprecated:`, `# shellcheck`, `// @ts-`, `// @ts-expect-error`
# and `/// <reference`.
#
# Ratchet allowlist (tests/ci/comment-language-allowlist.txt), one line per
# existing offender: `<four-repo-root-relative path>\t<max CJK comment lines>`
#   rule 1: a file NOT in the allowlist with >= 1 CJK comment line fails;
#   rule 2: a listed file with MORE CJK comment lines than recorded fails;
#   rule 3: the SUM of all recorded values must not exceed BASELINE_MAX
#           (the allowlist may only shrink; splitting a file keeps the sum);
#   stale entries (current count below the recorded value, or the file is
#   gone) only warn -- other repos' translation progress expires entries and
#   the coordinator prunes them.
#
# Modes:
#   comment-language.sh [--only <repo>] [--selftest] [<four-repo-root>]   scan
#       (default root: three levels above this script, the CI sibling-checkout layout)
#   comment-language.sh --write-allowlist [<four-repo-root>]
#       regenerate the allowlist from the live tree and rewrite BASELINE_MAX
# --only <repo> scans one repo's subtree (still <root>/<repo>, so allowlist
# keys keep the same <repo>/<path> shape): a sibling repo's own CI can run
# this gate over just itself without checking out the other three. Not
# combinable with --write-allowlist -- regenerating from one repo would wipe
# the other repos' entries.
set -euo pipefail

REPOS=(daedalus-core daedalus-sdk daedalus-plugins daedalus-agent)
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SELF="$SCRIPT_DIR/comment-language.sh"
ALLOWLIST="$SCRIPT_DIR/comment-language-allowlist.txt"

# --only <repo> narrows the scan to one repo; empty = all four.
ONLY=""

# Ratchet ceiling = sum of all allowlist values (total allowed CJK comment
# lines across the four repos). Only allowed to shrink; --write-allowlist
# rewrites this constant from the current tree.
BASELINE_MAX=0

WORK=""
SCANNER=""

cleanup() { if [ -n "$WORK" ]; then rm -rf "$WORK"; fi; }
trap cleanup EXIT

usage() {
    cat <<'EOF'
用法: comment-language.sh [--only <repo>] [--selftest] [--write-allowlist] [<四仓根>]
  <四仓根>          缺省 = 本脚本上溯三级(CI 布局下即四仓平级 checkout 的父目录)
  --only <repo>     只扫指定仓(daedalus-core|daedalus-sdk|daedalus-plugins|daedalus-agent)
  --selftest        合成样本证伪自身
  --write-allowlist 按当前树重新生成 allowlist 并回写 BASELINE_MAX
EOF
}

# Write the awk scanner to a file so scan and --selftest share one copy.
make_scanner() {
    WORK="$(mktemp -d)"
    SCANNER="$WORK/scan.awk"
    cat > "$SCANNER" <<'AWK'
BEGIN {
    # Byte-value lookup table: everything runs under LC_ALL=C and CJK is
    # detected on UTF-8 bytes, so the result is locale-independent and works
    # the same on gawk and mawk.
    for (i = 1; i < 256; i++) ORD[sprintf("%c", i)] = i
}

# CJK detection on bytes: 3-byte sequences with lead E3..EF cover
# U+3000..U+FFFF (CJK ideographs, punctuation, fullwidth, ext A); 4-byte
# sequences starting F0 A0..AF cover U+20000.. (ext B). Arrows/dashes (E2 xx)
# and emoji (F0 9F xx) are not matched.
function has_cjk(s,    i, n, b, b2) {
    n = length(s)
    for (i = 1; i <= n; i++) {
        b = ORD[substr(s, i, 1)]
        if (b >= 227 && b <= 239) {
            b2 = ORD[substr(s, i + 1, 1)]
            if (b2 >= 128 && b2 <= 191) return 1
        } else if (b == 240) {
            b2 = ORD[substr(s, i + 1, 1)]
            if (b2 >= 160 && b2 <= 175) return 1
        }
    }
    return 0
}

# Directive comments are exempt (//go: includes //go:build and //go:embed).
function is_directive(t,    s) {
    s = t
    sub(/^[ \t]+/, "", s)
    if (s ~ /^\/\/go:/) return 1
    if (s ~ /^\/\/ \+build/) return 1
    if (s ~ /^\/\/nolint/) return 1
    if (s ~ /^\/\/ Deprecated:/) return 1
    if (s ~ /^\/\/\/ <reference/) return 1
    if (s ~ /^\/\/ @ts-/) return 1
    if (s ~ /^# shellcheck/) return 1
    return 0
}

function lang_of(p) {
    if (p ~ /\.go$/) return "go"
    if (p ~ /\.ts$/) return "ts"
    if (p ~ /\.sh$/) return "sh"
    if (p ~ /\.yml$/) return "yml"
    return ""
}

function is_word(c) { return (c ~ /[A-Za-z0-9_$]/) }

# Parse and queue a shell heredoc at i (`<<` op); `<<<` consumes 3 chars.
function sh_read_hd(line, i,    n, p, c, q, d, strip) {
    if (substr(line, i + 2, 1) == "<") return i + 3
    n = length(line); p = i + 2; strip = 0
    if (substr(line, p, 1) == "-") { strip = 1; p++ }
    while (p <= n && (substr(line, p, 1) == " " || substr(line, p, 1) == "\t")) p++
    if (p > n) return p
    d = ""; c = substr(line, p, 1)
    if (c == "'" || c == "\"") {
        q = c; p++
        while (p <= n) {
            c = substr(line, p, 1)
            if (q == "\"" && c == "\\" && p < n) { d = d substr(line, p + 1, 1); p += 2; continue }
            if (c == q) { p++; break }
            d = d c; p++
        }
    } else {
        while (p <= n) {
            c = substr(line, p, 1)
            if (c == "\\" && p < n) { d = d substr(line, p + 1, 1); p += 2; continue }
            if (c == " " || c == "\t" || index(";|&()<>", c) > 0) break
            d = d c; p++
        }
    }
    if (d != "") { sh_hd_tail++; sh_hd_delim[sh_hd_tail] = d; sh_hd_strip[sh_hd_tail] = strip }
    return p
}

# Enter a `$( )` command substitution or a `$(( ))` arithmetic expansion.
function sh_dollar(line, i) {
    if (substr(line, i + 2, 1) == "(") { sh_sp++; sh_stype[sh_sp] = "a"; sh_sdepth[sh_sp] = 2; return i + 3 }
    sh_sp++; sh_stype[sh_sp] = "("; sh_sdepth[sh_sp] = 1; return i + 2
}

# In TS a `/` is a regex or a division sign; decide from the previous token.
# Go has no regex literals and never takes this branch.
function can_start_regex(prev_sig, prev_word) {
    if (prev_sig == "") return 1
    if (index("(=,:[!&|?{};~^+-*%<>", prev_sig) > 0) return 1
    if (prev_word ~ /^(return|typeof|instanceof|in|of|new|delete|void|throw|case|do|else|yield|await)$/) return 1
    return 0
}

FNR == 1 {
    in_block = 0; in_bt = 0; y_block = -1
    sh_sp = 0; sh_hd_head = 0; sh_hd_tail = 0
    prev_sig = ""; prev_word = ""; word = ""
    lang = lang_of(FILENAME)
    rel = FILENAME
    if (substr(rel, 1, length(root)) == root) rel = substr(rel, length(root) + 2)
}

{
    line = $0
    if (lang == "go" || lang == "ts") {
        ctext = ""; has = 0
        i = 1; n = length(line)
        if (in_block) has = 1
        while (i <= n) {
            c = substr(line, i, 1)
            if (in_block) {
                if (c == "*" && substr(line, i + 1, 1) == "/") { in_block = 0; i += 2; continue }
                ctext = ctext c; i++; continue
            }
            if (in_bt) {
                if (lang == "ts" && c == "\\") { i += 2; continue }
                if (c == "`") { in_bt = 0; i++; continue }
                i++; continue
            }
            if (c == " " || c == "\t") { i++; continue }
            if (is_word(c)) { word = word c; prev_sig = "w"; prev_word = word; i++; continue }
            if (c == "\"" || c == "'") {
                q = c; i++
                while (i <= n) {
                    c2 = substr(line, i, 1)
                    if (c2 == "\\") { i += 2; continue }
                    if (c2 == q) { i++; break }
                    i++
                }
                prev_sig = q; prev_word = ""; word = ""; continue
            }
            if (c == "`") { in_bt = 1; prev_sig = "`"; prev_word = ""; word = ""; i++; continue }
            if (c == "/" && substr(line, i + 1, 1) == "/") { ctext = ctext substr(line, i); has = 1; break }
            if (c == "/" && substr(line, i + 1, 1) == "*") { in_block = 1; has = 1; i += 2; continue }
            if (lang == "ts" && c == "/" && can_start_regex(prev_sig, prev_word)) {
                j = i + 1; in_cls = 0
                while (j <= n) {
                    c2 = substr(line, j, 1)
                    if (c2 == "\\") { j += 2; continue }
                    if (c2 == "[") in_cls = 1
                    else if (c2 == "]") in_cls = 0
                    else if (c2 == "/" && !in_cls) { j++; break }
                    j++
                }
                i = j
                prev_sig = "/"; prev_word = ""; word = ""
                continue
            }
            prev_sig = c; prev_word = ""; word = ""
            i++
        }
        if (has && !is_directive(ctext) && has_cjk(ctext)) printf "%s\t%d\t%s\n", rel, FNR, ctext
        next
    }
    if (lang == "sh") {
        # Heredoc body lines are data until their delimiter line.
        if (sh_hd_head < sh_hd_tail) {
            hd_i = sh_hd_head + 1
            cmp = line
            if (sh_hd_strip[hd_i]) sub(/^\t+/, "", cmp)
            if (cmp == sh_hd_delim[hd_i]) sh_hd_head++
            next
        }
        if (line ~ /^[ \t]*#!/) next
        # A leading # is a comment only in command position: at top level or
        # inside a $( ) command substitution. Quoted strings and arithmetic
        # expansions hold literal data.
        top0 = (sh_sp > 0) ? sh_stype[sh_sp] : ""
        report = (line ~ /^[ \t]*#/ && (top0 == "" || top0 == "(") && !is_directive(line) && has_cjk(line))
        # Track the shell context stack and queue heredocs opened on this line.
        i = 1; n = length(line)
        while (i <= n) {
            c = substr(line, i, 1)
            top = (sh_sp > 0) ? sh_stype[sh_sp] : ""
            if (top == "'") { if (c == "'") sh_sp--; i++; continue }
            if (top == "\"") {
                if (c == "\\") { i += 2; continue }
                if (c == "\"") { sh_sp--; i++; continue }
                if (c == "$" && substr(line, i + 1, 1) == "(") { i = sh_dollar(line, i); continue }
                i++; continue
            }
            if (top == "(") {
                if (c == "\\") { i += 2; continue }
                if (c == "'") { sh_sp++; sh_stype[sh_sp] = "'"; i++; continue }
                if (c == "\"") { sh_sp++; sh_stype[sh_sp] = "\""; i++; continue }
                if (c == "$" && substr(line, i + 1, 1) == "(") { i = sh_dollar(line, i); continue }
                if (c == "(") { sh_sdepth[sh_sp]++; i++; continue }
                if (c == ")") { sh_sdepth[sh_sp]--; if (sh_sdepth[sh_sp] <= 0) sh_sp--; i++; continue }
                if (c == "<" && substr(line, i + 1, 1) == "<") { i = sh_read_hd(line, i); continue }
                if (c == "#" && (i == 1 || index(" \t;|&()", substr(line, i - 1, 1)) > 0)) break
                i++; continue
            }
            if (top == "a") {
                # Arithmetic expansion: no comments, << is a shift operator.
                if (c == "(") { sh_sdepth[sh_sp]++; i++; continue }
                if (c == ")") { sh_sdepth[sh_sp]--; if (sh_sdepth[sh_sp] <= 0) sh_sp--; i++; continue }
                if (c == "<" && substr(line, i + 1, 1) == "<") { i += 2; continue }
                i++; continue
            }
            if (c == " " || c == "\t") { i++; continue }
            if (c == "\\") { i += 2; continue }
            if (c == "'") { sh_sp++; sh_stype[sh_sp] = "'"; i++; continue }
            if (c == "\"") { sh_sp++; sh_stype[sh_sp] = "\""; i++; continue }
            if (c == "$" && substr(line, i + 1, 1) == "(") { i = sh_dollar(line, i); continue }
            if (c == "#" && (i == 1 || index(" \t;|&()", substr(line, i - 1, 1)) > 0)) break
            if (c == "<" && substr(line, i + 1, 1) == "<") { i = sh_read_hd(line, i); continue }
            i++
        }
        if (report) printf "%s\t%d\t%s\n", rel, FNR, line
        next
    }
    if (lang == "yml") {
        if (line ~ /^[ \t]*$/) next
        ind = 0; tmp = line
        while (substr(tmp, 1, 1) == " " || substr(tmp, 1, 1) == "\t") { ind++; tmp = substr(tmp, 2) }
        # A block scalar body (more indented than its key) is executed script
        # text, not a YAML comment: skip it until indentation drops back.
        if (y_block >= 0) {
            if (ind >= y_block) next
            y_block = -1
        }
        if (line ~ /^[ \t]*(-[ \t]+)?[A-Za-z0-9_".-]+:[ \t]*[|>][-+0-9]*[ \t]*$/) { y_block = ind + 1; next }
        if (line ~ /^[ \t]*#/ && !is_directive(line) && has_cjk(line))
            printf "%s\t%d\t%s\n", rel, FNR, line
        next
    }
}
AWK
}

# list_files <four-repo-root> -- print absolute paths inside the scan surface.
# Surface: the four repos' .go/.sh/.ts/.yml; excluded: base_image/, vendor/,
# *.pb.go, docs/archive/, files/system/opt/, node_modules/, go.work*, and
# nested git worktrees (not part of the repo tree, absent in CI checkouts).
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

# scan_tree <four-repo-root> -- emit `<relpath><TAB><lineno><TAB><comment>`
# for every CJK comment line.
scan_tree() {
    local root="$1"
    local -a files=()
    local line
    if ! list_files "$root" > "$WORK/files.txt"; then
        return 1
    fi
    while IFS= read -r line; do
        if [ -n "$line" ]; then files+=("$line"); fi
    done < "$WORK/files.txt"
    if [ "${#files[@]}" -eq 0 ]; then
        echo "ERROR: 扫描面内 0 个文件——仓目录为空或被整体排除,守门不得静默变绿" >&2
        return 1
    fi
    LC_ALL=C awk -v root="$root" -f "$SCANNER" "${files[@]}"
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

    declare -A cur=() allowed=()
    local rel ln txt a_rel a_val line_no=0
    while IFS=$'\t' read -r rel ln txt || [ -n "${rel:-}" ]; do
        if [ -n "${rel:-}" ]; then cur["$rel"]=$(( ${cur["$rel"]:-0} + 1 )); fi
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
    if [ "${#cur[@]}" -gt 0 ]; then
        mapfile -t keys < <(printf '%s\n' "${!cur[@]}" | LC_ALL=C sort)
        for rel in "${keys[@]}"; do
            local n="${cur[$rel]}"
            if [ -n "${allowed[$rel]+x}" ]; then
                local a="${allowed[$rel]}"
                if [ "$n" -gt "$a" ]; then
                    echo "规则2 ${rel}: 当前 CJK 注释 ${n} 行 > 清单允许 ${a} 行"
                    fail=1
                elif [ "$n" -lt "$a" ]; then
                    echo "WARN 陈旧条目 ${rel}: 当前 ${n} 行 < 清单允许 ${a} 行(可裁剪)"
                fi
            else
                echo "规则1 ${rel}: 不在允许清单里且含 ${n} 行 CJK 注释"
                LC_ALL=C awk -F'\t' -v f="$rel" '$1 == f { printf "  %s:%s: %s\n", $1, $2, $3 }' "$scan"
                fail=1
            fi
        done
    fi

    if [ "${#allowed[@]}" -gt 0 ]; then
        mapfile -t keys < <(printf '%s\n' "${!allowed[@]}" | LC_ALL=C sort)
        for rel in "${keys[@]}"; do
            if [ -z "${cur[$rel]+x}" ]; then
                echo "WARN 陈旧条目 ${rel}: 文件当前无 CJK 注释(清单允许 ${allowed[$rel]} 行)"
            fi
        done
    fi

    local total=0 cur_total=0 v
    for v in "${allowed[@]+"${allowed[@]}"}"; do total=$((total + v)); done
    for v in "${cur[@]+"${cur[@]}"}"; do cur_total=$((cur_total + v)); done
    if [ "$total" -gt "$bmax" ]; then
        echo "规则3 允许清单各条目数值之和 ${total} > BASELINE_MAX ${bmax}(清单只许减不许增)"
        fail=1
    fi

    local scope="四仓"
    if [ -n "$ONLY" ]; then scope="单仓 ${ONLY}"; fi
    if [ "$fail" -eq 0 ]; then
        echo "OK: 注释语言门禁通过(${scope} 当前 CJK 注释 ${cur_total} 行 / 清单 ${#allowed[@]} 条、允许总量 ${total} / BASELINE_MAX ${bmax})"
    else
        echo "FAIL: 注释语言门禁未通过(见上方逐条定位)" >&2
    fi
    return "$fail"
}

# write_allowlist <four-repo-root> -- regenerate the list and rewrite the
# BASELINE_MAX constant in this script from the current tree.
write_allowlist() {
    local root="$1" total tmp
    tmp="$WORK/allowlist.new"
    if ! scan_tree "$root" > "$WORK/scan.tsv"; then
        return 2
    fi
    LC_ALL=C awk -F'\t' '{ c[$1]++ } END { for (f in c) printf "%s\t%d\n", f, c[f] }' \
        "$WORK/scan.tsv" | LC_ALL=C sort > "$tmp"
    cp "$tmp" "$ALLOWLIST"
    total="$(LC_ALL=C awk -F'\t' '{ s += $2 } END { print s + 0 }' "$ALLOWLIST")"
    sed -i -E "s/^BASELINE_MAX=[0-9]+$/BASELINE_MAX=${total}/" "$SELF"
    echo "WROTE: ${ALLOWLIST} ($(wc -l < "$ALLOWLIST" | tr -d ' ') 条, 允许总量 ${total}); BASELINE_MAX -> ${total}"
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

make_scanner
if [ "$SELFTEST" -eq 1 ]; then
    # Sourced, not executed: the assertions run against this shell's own
    # functions and globals (check_tree / scan_tree / REPOS / WORK / SCANNER).
    . "$SCRIPT_DIR/comment-language-selftest.sh"
    selftest
    exit $?
fi
ROOT="${ROOT:-$(cd "$SCRIPT_DIR/../../.." && pwd)}"
if [ "$WRITE_ALLOWLIST" -eq 1 ]; then
    write_allowlist "$ROOT"
    exit $?
fi
check_tree "$ROOT" "$ALLOWLIST" "$BASELINE_MAX"
