#!/usr/bin/env bash
# Cross-repo workflow credential/cache invariant gate. Centralized in the core repo: only core's test job checks out all
# four sibling repos (same rationale as the policy.toml drift gate location), so this is the single execution point for
# static assertions over **all four repos'** workflow files.
#
# Invariants asserted (each maps to a regression back to a default drifting implicit):
#   Rule 1  every actions/checkout step must have explicit persist-credentials:
#   Rule 2  every actions/setup-go step must have explicit cache: with value in {true,false}
#   Rule 3  when a file's on: section contains pull_request:, that file's cache: must never be true
#        (cache is branch-scoped; the base branch can read entries written from a PR branch)
#   Rule 4  pull_request_target must never appear anywhere
#   Rule 5  every uses: ref must be a 40-hex SHA (reject floating tags like @v3)
#   Rule 8  VERIFY_WORK and evidence upload paths must include github.run_id (per-run isolation; a fixed path
#         leaks across runs and old directories are never cleaned up)
#   Rule 9  Go source in all four repos must be gofmt-clean (`gofmt -l` empty); same shape as rules 6/7 --
#         a missing repo directory or gofmt not in PATH always fails ("green" from scanning 0 files is not green)
#   Rule 10 the evidence upload path must not point at the run workspace root (>8MiB disk payloads would be uploaded as evidence);
#          it must point at the .../evidence subdirectory produced by stage-evidence.sh
#   Rule 11 every actions/upload-artifact must explicitly set retention-days (the 90-day default is a hidden trap)
#
# Detection must be **mapping parsing**, not full-text grep: `actions/checkout` in comments/docs is not a step.
# `--selftest` pins this negative case with synthetic samples.
#
# Usage:
#   workflow-hygiene.sh [four-repo root]      # default = three levels above this script
#   workflow-hygiene.sh --selftest
set -euo pipefail

REPOS="daedalus-core daedalus-sdk daedalus-plugins daedalus-agent"

# Coverage floor: below this total site count, workflows are assumed deleted/renamed and the gate must not go green silently.
# Measured baseline 2026-11-05: 17 checkout sites / 8 setup-go sites (four repos).
COVERAGE_MIN_CHECKOUT=15
COVERAGE_MIN_SETUPGO=7

# check_coverage <four-repo root> [<site count file>] -- coverage self-proof of the gate.
#   Rule 6  workflow dirs of all four repos must exist (missing one = that file was not inspected; cannot say "all explicit")
#   Rule 7  total site count must not fall below the baseline floor
# Why needed: scan_root silently skips non-existent directories -- a gate that scanned 0 files and still
# printed OK is the same false green as the `|| true` it exists to kill.
check_coverage() {
    local root="$1" counts="${2:-}" repo d tc=0 ts=0 missing=0 c s
    for repo in $REPOS; do
        d="$root/$repo/.github/workflows"
        if [ ! -d "$d" ]; then
            echo "规则6 $repo: 缺 $d —— 守门未检视该仓 workflow,不得报 OK" >&2
            missing=1
        fi
    done
    [ "$missing" -eq 0 ] || return 1
    if [ -n "$counts" ] && [ -s "$counts" ]; then
        read -r tc ts < <(awk '{a+=$1; b+=$2} END {print a+0, b+0}' "$counts")
    fi
    if [ "$tc" -lt "$COVERAGE_MIN_CHECKOUT" ] || [ "$ts" -lt "$COVERAGE_MIN_SETUPGO" ]; then
        echo "规则7 覆盖不足:checkout $tc 处 / setup-go $ts 处(下限 $COVERAGE_MIN_CHECKOUT/$COVERAGE_MIN_SETUPGO)—— workflow 被删或改名?" >&2
        return 1
    fi
    printf 'checkout %d 处 / setup-go %d 处' "$tc" "$ts"
}

# check_gofmt <four-repo root> -- rule 9: Go source in all four repos must be gofmt-clean.
#   Missing repo / missing tool both **fail**, for the same reason as rules 6/7: a gate with
#   "0 files scanned yet OK" is the same false green as the `|| true` it exists to kill.
# Output convention: on success stdout contains only the total .go file count (main flow wraps it in an OK line via command substitution);
#   failure locations always go to stderr -- otherwise command substitution swallows the per-file locations and red has no info.
# GOFMT can be overridden (default gofmt) so selftest can build the "tool missing" negative case.
check_gofmt() {
    local root="$1" gfmt out repo rel n=0 total=0 fail=0
    gfmt="${GOFMT:-gofmt}"
    if ! command -v "$gfmt" >/dev/null 2>&1; then
        echo "规则9 gofmt 不在 PATH(格式守门不得静默变绿)" >&2
        return 1
    fi
    for repo in $REPOS; do
        if [ ! -d "$root/$repo" ]; then
            echo "规则9 $repo: 目录不存在,守门未检视该仓" >&2
            fail=1
            continue
        fi
        if ! out="$(cd "$root/$repo" && "$gfmt" -l .)"; then
            echo "规则9 $repo: gofmt 执行失败(无法判定该仓格式)" >&2
            fail=1
            continue
        fi
        n=0
        while IFS= read -r rel; do
            [ -n "$rel" ] || continue
            echo "规则9 $repo/${rel#./}" >&2
            n=$((n + 1))
        done <<< "$out"
        if [ "$n" -gt 0 ]; then fail=1; fi
        total=$((total + $(cd "$root/$repo" && find . -type f -name '*.go' | wc -l)))
    done
    [ "$fail" -eq 0 ] || return 1
    printf '%d' "$total"
}

# scan_root <four-repo root> [<site count file>] -- assert per repo per workflow; print locations and return 1 on violation.
#
# Parsing: walk YAML mapping structure -- a "step" is a list item starting with `- <step key>:`;
# inside a step only the `uses:` / `persist-credentials:` / `cache:` keys count; comment lines (after dropping `#`)
# do not participate. This is the RF4 requirement: `actions/checkout` inside a comment is not a step.
scan_root() {
    local root="$1" counts="${2:-}" repo wf fail=0
    for repo in $REPOS; do
        for wf in "$root/$repo/.github/workflows/"*.yml "$root/$repo/.github/workflows/"*.yaml; do
            [ -f "$wf" ] || continue
            # Single-file parsing: the awk program reads from stdin; the input file is $wf.
            # Violations -> stdout (with locations); stats -> stderr; site counts -> $counts.
            awk -v counts="$counts" -f - "$wf" <<'AWK' || fail=1
function report_at(l, msg) {
    printf "%s:%d %s\n", FILENAME, l, msg
    violations++
}

function strip_quotes(s,   n, q1, q2, q) {
    n = length(s)
    if (n < 2) return s
    q = sprintf("%c", 39)
    q1 = substr(s, 1, 1); q2 = substr(s, n, 1)
    if ((q1 == "\"" && q2 == "\"") || (q1 == q && q2 == q)) return substr(s, 2, n - 2)
    return s
}

# key_of -- is this line a plain mapping key (starts with `key:`)? Return the key name, else empty.
function key_of(line,   k) {
    if (line !~ /^[ \t]*[A-Za-z0-9_".-]+:/) return ""
    k = line
    sub(/^[ \t]*/, "", k)
    sub(/:.*$/, "", k)
    return k
}

# val -- take the value of `key: <value>` (strips comments and surrounding whitespace).
function val(line,   v) {
    v = line
    sub(/^[ \t]*/, "", v)
    sub(/^[^:]*:[ \t]*/, "", v)
    sub(/[ \t]+$/, "", v)
    return v
}

# check_ref -- rule 5: the `uses:` ref must be a 40-hex SHA.
# `docker://` pins by digest/tag and local actions (`./`) have no ref to pin -- neither is subject to this rule.
function check_ref(v, l,   at, ref) {
    if (v ~ /^docker:\/\// || v ~ /^\.\.?\//) return
    at = index(v, "@")
    if (at == 0) { report_at(l, "规则5 uses 未钉 SHA(无 @ref): " v); return }
    ref = substr(v, at + 1)
    sub(/[ \t].*$/, "", ref)
    if (length(ref) != 40 || ref ~ /[^0-9a-f]/)
        report_at(l, "规则5 uses ref 非 40 位 SHA: " ref)
}

function flush_step() {
    if (!in_step || cur_uses == "") { in_step = 0; return }
    if (cur_uses ~ /^actions\/checkout@/) {
        n_checkout++
        if (!has_pc)
            report_at(cur_line, "规则1 checkout 步骤缺显式 persist-credentials(with: 块内)")
        else if (cur_pc != "true" && cur_pc != "false")
            report_at(pc_line, "规则1 persist-credentials 取值非 true/false: " cur_pc)
    }
    if (cur_uses ~ /^actions\/setup-go@/) {
        n_setupgo++
        if (!has_cache)
            report_at(cur_line, "规则2 setup-go 步骤缺显式 cache")
        else if (cur_cache != "true" && cur_cache != "false")
            report_at(cache_line, "规则2 cache 取值非 true/false: " cur_cache)
    }
    # Rule 3 is **file-level**: any action's `cache: true` must be checked against has_pr in END,
    # because `on:` may appear anywhere in the file (YAML mapping order is free).
    if (has_cache && cur_cache == "true") cache_true_line[++n_cache_true] = cache_line
    check_ref(cur_uses, uses_line)
    # Other half of rule 8: when evidence is uploaded from the shared workspace, the path must also be per-run isolated --
    # "producer writes per run, uploader reads a fixed path" is the easiest shape to regress to.
    if (cur_uses ~ /^actions\/upload-artifact@/ && cur_path ~ /github\.workspace/ \
        && cur_path !~ /github\.run_id/)
        report_at(path_line, "规则8 上传路径指向共享工作区却未按 run 隔离: " cur_path)
    if (cur_uses ~ /^actions\/upload-artifact@/) {
        # Rule 10: the upload path must not point at the run workspace **root** -- that directory holds disks
        # (switch-target.tar 1.3GB / target-disk.qcow2 2.3GB), and uploading the whole directory means
        # uploading the disk as evidence (measured 2026-11-16: 371 GB / 187 artifacts accumulated on GitHub).
        # Legal shape: point at the .../evidence subdirectory produced by stage-evidence.sh.
        v = cur_path
        sub(/[ \t]+$/, "", v)
        sub(/[ \t]*\}\}[ \t]*$/, "", v)   # 去掉 ${{ … }} 的收尾
        sub(/\/+$/, "", v)
        if (v ~ /github\.run_id$/)
            report_at(path_line, "规则10 上传路径指向 run 工作目录根(会把磁盘镜像当证据上传): " cur_path)
        # Rule 11: every upload must explicitly declare retention-days -- the 90-day default is a hidden trap,
        # and artifacts like qcow2 consumed only by downstream legs within this run should not stay for 90 days.
        if (!has_ret)
            report_at(uses_line, "规则11 upload-artifact 未显式声明 retention-days: " cur_uses)
    }
    in_step = 0
}

BEGIN {
    in_step = 0; in_with = 0; with_indent = -1; block_indent = -1
    has_pr = 0; violations = 0; n_checkout = 0; n_setupgo = 0; n_cache_true = 0
    cur_uses = ""; uses_line = 0; cur_line = 0
    has_pc = 0; cur_pc = ""; pc_line = 0
    has_cache = 0; cur_cache = ""; cache_line = 0
    has_ret = 0; cur_ret = ""
    cur_path = ""; path_line = 0
    step_indent = -1
}

{
    code = $0
    sub(/#.*$/, "", code)

    ind = 0
    tmp = code
    while (substr(tmp, 1, 1) == " ") { ind++; tmp = substr(tmp, 2) }

    # Content of a block scalar (`run: |` / `>`) is not YAML structure -- skip the whole block,
    # otherwise workflow text generated inside scripts would be misread as steps (same RF4 false positive).
    if (block_indent >= 0) {
        if (code ~ /^[ \t]*$/) next
        if (ind >= block_indent) next
        block_indent = -1
    }
    if (code ~ /^[ \t]*$/) next

    # Rule 8: VERIFY_WORK must be per-run isolated -- checked as a key in every form (step env / job env alike).
    # A value without github.run_id is a fixed path: the self-hosted runner workspace persists across runs,
    # so a previous run's artifact impersonates this one's. `VERIFY_WORK=...` inside `run: |` is not a key
    # (the block scalar is skipped above), and mentions in comments are removed at the strip stage, so no false positives.
    # Cannot `next` here: job-level KEY: is also a step boundary, skipping would break flush_step().
    if (key_of(code) == "VERIFY_WORK") {
        v = strip_quotes(val(code))
        if (v !~ /github\.run_id/)
            report_at(NR, "规则8 VERIFY_WORK 未按 run 隔离(缺 github.run_id): " v)
    }

    # File-level precondition for rule 3: on: section contains pull_request. Three legal spellings are recognized --
    # block key / flow style (`on: [push, pull_request]`) / scalar / block list item.
    if (code ~ /^[ \t]*pull_request:/)            has_pr = 1
    if (code ~ /^[ \t]*on:[ \t]*.*pull_request/)  has_pr = 1
    if (code ~ /^[ \t]*-[ \t]*pull_request[ \t]*$/) has_pr = 1

    # Rule 4: pull_request_target is always forbidden (reported on its own line).
    if (code ~ /pull_request_target/) report_at(NR, "规则4 出现 pull_request_target")

    # Block scalar start: key: | or key: > (with optional chomping indicator).
    if (code ~ /^[ \t]*[A-Za-z0-9_".-]+:[ \t]*[|>][-+0-9]*[ \t]*$/) {
        block_indent = ind + 1
        next
    }

    # Step start: list item starting with `- <step key>:`.
    if (code ~ /^[ \t]*-[ \t]*(name|uses|id|shell|run|with|env|if|working-directory|continue-on-error|timeout-minutes)[ \t]*:/) {
        flush_step()
        in_step = 1
        step_indent = ind
        cur_line = NR; uses_line = NR
        cur_uses = ""
        has_pc = 0; cur_pc = ""; pc_line = 0
        has_cache = 0; cur_cache = ""; cache_line = 0
        has_ret = 0; cur_ret = ""
        cur_path = ""; path_line = 0
        in_with = 0; with_indent = -1
        inline = code
        sub(/^[ \t]*-[ \t]*/, "", inline)
        if (inline ~ /^uses:[ \t]*/) {
            cur_uses = strip_quotes(val(inline))
        } else if (inline ~ /^with:[ \t]*$/) {
            in_with = 1; with_indent = ind + 2
        }
        next
    }

    k = key_of(code)

    # job / top-level boundary: end the step context (by relative indentation, no 2-space style assumed).
    # job-level reusable workflow `uses:` is also subject to rule 5.
    if (k != "" && (in_step == 0 || ind <= step_indent)) {
        flush_step()
        in_step = 0
        if (k == "uses") check_ref(strip_quotes(val(code)), NR)
        next
    }

    if (!in_step) next

    # `with:` scope: only keys below it count as "explicitly declared" -- step-level env: does not count.
    if (k == "with" && ind == step_indent + 2) { in_with = 1; with_indent = ind; next }
    if (in_with && ind <= with_indent) in_with = 0

    if (in_with) {
        if (k == "persist-credentials") { cur_pc = val(code); has_pc = 1; pc_line = NR }
        else if (k == "cache")         { cur_cache = val(code); has_cache = 1; cache_line = NR }
        else if (k == "path")          { cur_path = strip_quotes(val(code)); path_line = NR }
        else if (k == "retention-days") { cur_ret = val(code); has_ret = 1 }
        next
    }

    if (k == "uses" && cur_uses == "") cur_uses = strip_quotes(val(code))
}

END {
    flush_step()
    if (has_pr)
        for (i = 1; i <= n_cache_true; i++)
            report_at(cache_true_line[i], "规则3 pull_request 触发的文件里 cache: true")
    printf "[scan] %s: checkout %d 处 / setup-go %d 处\n", FILENAME, n_checkout, n_setupgo > "/dev/stderr"
    if (counts != "") printf "%d %d\n", n_checkout, n_setupgo >> counts
    if (violations > 0) exit 1
}
AWK
        done
    done
    return "$fail"
}

# ---------------------------------------------------------------- selftest -----
if [ "${1:-}" = "--selftest" ]; then
    . "$(dirname "${BASH_SOURCE[0]}")/workflow-hygiene-selftest.sh"
fi

# ---------------------------------------------------------------- main flow -----
ROOT="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)}"
COUNTS="$(mktemp)"
trap 'rm -f "$COUNTS"' EXIT
ok=1
scan_root "$ROOT" "$COUNTS" || ok=0
cov="$(check_coverage "$ROOT" "$COUNTS")" || ok=0
gofmt_out="$(check_gofmt "$ROOT")" || ok=0
if [ "$ok" -eq 1 ]; then
    echo "OK: 四仓 workflow 的 persist-credentials / cache / 钉 SHA / VERIFY_WORK 按 run 隔离 / 证据路径 / retention-days 全部显式(仓 4 个 / $cov);四仓 gofmt 干净（$gofmt_out 个 .go 文件）"
else
    echo "ERROR: workflow 凭据/缓存不变式或四仓 Go 格式守门失败,或守门覆盖不全(见上方逐条定位)" >&2
    exit 1
fi
