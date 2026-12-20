# Selftest for comment-language.sh -- falsifies the gate's own logic.
#
# Why a separate file: comment-language.sh sits at the 600-line shell ceiling
# that structure-hygiene.sh enforces, and the selftest is the part that grows
# fastest (one assertion per rule). It needs the gate's own functions
# (check_tree / scan_tree / list_files) and globals (REPOS / ONLY / WORK /
# SCANNER), so it is sourced into the gate's shell rather than executed
# standalone -- the assertions must run against the very code they test.
#
# Run it through the gate: bash tests/ci/comment-language.sh --selftest

# Sourced, not executed: executing it standalone would define the function and
# exit 0 -- a silent "pass" that proves nothing. Refuse to run directly.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
    echo "此文件由 comment-language.sh --selftest source 进来,不可直接执行" >&2
    exit 2
fi

selftest() {
    local fail_n=0 pass_n=0 tmp root out rc
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; pass_n=$((pass_n + 1))
        else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== comment-language.sh --selftest ==\n'
    tmp="$(mktemp -d)"
    root="$tmp/root"
    mk_root() { rm -rf "$root"; local r; for r in "${REPOS[@]}"; do mkdir -p "$root/$r"; done; }
    : > "$tmp/allow-empty.txt"

    # 1) Go comment with CJK -> violation, located by line.
    mk_root
    printf 'package main\n\n// 中文注释\nvar x = 1\n' > "$root/daedalus-core/a.go"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "① 注释含中文 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.go:3')" "① 逐行定位到 a.go:3"

    # 2) directive comments with CJK -> exempt.
    mk_root
    printf 'package main\n//go:embed 中文\n// +build 中文\n//nolint:errcheck 中文\n// Deprecated: 中文\n' > "$root/daedalus-core/a.go"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "② 指令性注释含中文 → 不报"

    # 3) YAML `run: |` block scalar body with CJK -> not a comment.
    mk_root
    printf 'name: t\non: push\njobs:\n  j:\n    steps:\n      - run: |\n' > "$root/daedalus-core/w.yml"
    printf '          echo "中文正文"\n          # 块内中文注释\n' >> "$root/daedalus-core/w.yml"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "③ YAML 块标量正文含中文 → 不报"

    # 4) trailing comment with CJK -> violation; string literal CJK -> not.
    mk_root
    printf 'package main\n\nvar s = "中文常量"\nvar x = 1 // 行尾中文注释\n' > "$root/daedalus-core/a.go"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "④ 行尾注释含中文 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.go:4')" "④ 行尾注释定位到 a.go:4"
    st 0 "$(printf '%s' "$out" | grep -c 'a\.go:3')" "④ 字符串字面量里的中文不报"

    # 5) stale entry (current < allowed) -> warning only, exit 0.
    mk_root
    printf 'package main\n// 中文注释\n' > "$root/daedalus-core/a.go"
    printf 'daedalus-core/a.go\t3\n' > "$tmp/allow-stale.txt"
    rc=0; out="$(check_tree "$root" "$tmp/allow-stale.txt" 3 2>&1)" || rc=$?
    st 0 "$rc" "⑤ 陈旧条目 → 退出码仍为 0"
    st 1 "$(printf '%s' "$out" | grep -c 'WARN 陈旧条目')" "⑤ 陈旧条目有警告"

    # 6) clean file (English comments + CJK string constant) -> pass.
    mk_root
    printf 'package main\n\nvar s = "中文常量"\n// English comment only.\n' > "$root/daedalus-core/a.go"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "⑥ 干净文件 → 放行"

    # 7) split: one file becomes two (entries +1, sum unchanged) -> pass.
    mk_root
    printf 'package main\n// 中文一\n' > "$root/daedalus-core/a.go"
    printf 'package main\n// 中文二\n' > "$root/daedalus-core/b.go"
    printf 'daedalus-core/a.go\t1\ndaedalus-core/b.go\t1\n' > "$tmp/allow-split.txt"
    rc=0; out="$(check_tree "$root" "$tmp/allow-split.txt" 2 2>&1)" || rc=$?
    st 0 "$rc" "⑦ 拆分后条目增多、总量不变 → 不报"

    # 8) sum of allowlist values exceeds BASELINE_MAX -> violation.
    rc=0; out="$(check_tree "$root" "$tmp/allow-split.txt" 1 2>&1)" || rc=$?
    st 1 "$rc" "⑧ 清单数值总和 > BASELINE_MAX → 报"
    st 1 "$(printf '%s' "$out" | grep -c '规则3')" "⑧ 命中规则3"

    # 9) listed file grew more CJK comment lines than allowed -> violation.
    mk_root
    printf 'package main\n// 中文一\n// 中文二\n' > "$root/daedalus-core/a.go"
    printf 'daedalus-core/a.go\t1\n' > "$tmp/allow-low.txt"
    rc=0; out="$(check_tree "$root" "$tmp/allow-low.txt" 1 2>&1)" || rc=$?
    st 1 "$rc" "⑨ 豁免文件新增中文注释 → 报"
    st 1 "$(printf '%s' "$out" | grep -c '规则2')" "⑨ 命中规则2"

    # 10) heredoc body line starting with # and CJK -> not a comment.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' "cat <<'EOF'" '# heredoc 正文里的中文' 'EOF' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "⑩ heredoc 体内以 # 开头的 CJK 行 → 不报"
    # 11) the line after a heredoc terminator is back in code context.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' "cat <<'EOF'" 'body' 'EOF' '# heredoc 结束后的中文注释' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "⑪ heredoc 结束后一行 CJK 注释 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.sh:5')" "⑪ 定位到结束符后一行 a.sh:5"
    # 12) <<- accepts a tab-indented terminator and then resumes normal code.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' 'cat <<-EOF' $'\tbody' $'\tEOF' '# 缩进 heredoc 后的中文注释' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "⑫ <<- 带 tab 缩进结束符正常结束，随后 CJK 注释 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.sh:5')" "⑫ 定位到 a.sh:5"
    # 13) multiline double-quoted string with a leading # CJK line -> not a comment.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' 'x="first line' '# 双引号跨行字符串内的中文' 'last line"' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "⑬ 跨行双引号字符串内以 # 开头的 CJK 行 → 不报"
    # 14) multiline single-quoted string with a leading # CJK line -> not a comment.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' "x='first line" '# 单引号跨行字符串内的中文' "last line'" > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 0 "$rc" "⑭ 跨行单引号字符串内以 # 开头的 CJK 行 → 不报"
    # 15) leading # in $( ) is a real comment even inside a dquote (bash reparses).
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' 'x="before $(echo' '# 命令替换内的中文' ') after"' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "⑮ 双引号内 \$(...) 命令位置的 CJK 行 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.sh:3')" "⑮ 定位到 a.sh:3"
    # 16) ordinary CJK comment in code context -> violation.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' 'echo hello' '# 普通代码上下文里的中文注释' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "⑯ 普通代码上下文 CJK 注释 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.sh:3')" "⑯ 定位到 a.sh:3"
    # 17) here-string <<< is not a heredoc.
    mk_root
    printf '%s\n' '#!/usr/bin/env bash' 'cat <<< "hello"' '# here-string 后的中文注释' > "$root/daedalus-core/a.sh"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    st 1 "$rc" "⑰ <<< here-string 不当作 heredoc，后续 CJK 注释 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'a\.sh:3')" "⑰ 定位到 a.sh:3"
    # 18) --only <repo>: only that repo is scanned; other repos' violations are ignored.
    mk_root
    printf 'package main\n// 中文注释\n' > "$root/daedalus-sdk/a.go"
    printf 'package main\n// 中文注释\n' > "$root/daedalus-core/b.go"
    ONLY="daedalus-sdk"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    ONLY=""
    st 1 "$rc" "⑱ --only <repo> 只扫该仓：该仓违规 → 报"
    st 1 "$(printf '%s' "$out" | grep -c 'daedalus-sdk/a\.go:2')" "⑱ 定位到 daedalus-sdk/a.go:2"
    st 0 "$(printf '%s' "$out" | grep -c 'daedalus-core/b\.go')" "⑱ --only 模式不扫其它仓"
    # 19) --only <repo>: a clean repo passes (the mode is not a no-op).
    mk_root
    printf 'package main\n// English only.\n' > "$root/daedalus-sdk/a.go"
    ONLY="daedalus-sdk"
    rc=0; out="$(check_tree "$root" "$tmp/allow-empty.txt" 0 2>&1)" || rc=$?
    ONLY=""
    st 0 "$rc" "⑲ --only <repo> 干净仓 → 放行"
    # 20) --only <repo>: allowlist entries of other repos are out of scope (not stale).
    mk_root
    printf 'package main\n// English only.\n' > "$root/daedalus-sdk/a.go"
    printf 'daedalus-core/ghost.go\t3\n' > "$tmp/allow-foreign.txt"
    ONLY="daedalus-sdk"
    rc=0; out="$(check_tree "$root" "$tmp/allow-foreign.txt" 3 2>&1)" || rc=$?
    ONLY=""
    st 0 "$rc" "⑳ --only 模式忽略其它仓的清单条目 → 放行"
    st 0 "$(printf '%s' "$out" | grep -c 'WARN 陈旧条目')" "⑳ --only 模式不把其它仓的条目报成陈旧"

    rm -rf "$tmp"
    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS ($pass_n 条)"; return 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n 条失败 / $pass_n 条通过)"; return 1
}
