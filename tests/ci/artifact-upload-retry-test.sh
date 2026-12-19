#!/usr/bin/env bash
# artifact-upload-retry-test.sh -- evidence upload in the self-hosted leg must come in pairs:
# the first attempt is allowed to fail, the second retries with overwrite: true, and the
# second must not use continue-on-error itself.
#
# Why this is required (measured 2026-12-18, run 50308745724):
#   `Upload guest probe evidence` against blob.core.windows.net reported
#   `Failed to FinalizeArtifact: Unable to make request: ECONNRESET` -- one transport-layer
#   blip turned the whole leg red although the network was not really down (same root cause
#   as the slow mihomo proxy path from #261). actions/upload-artifact has no retry input, so
#   the only option is "try again"; but if "try again" also used continue-on-error, evidence
#   would be missing forever with nobody knowing. Hence both sides are pinned here: the first
#   attempt may fail, a failed retry must turn red.
#
# Detection is structural mapping parsing, not a full-text grep: mentions in comments or
# run blocks do not count as steps.
#
# Usage:
#   bash tests/ci/artifact-upload-retry-test.sh             # scan the real workflow
#   bash tests/ci/artifact-upload-retry-test.sh --selftest  # falsify the gate with synthetic samples
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WF="${WF:-$ROOT/.github/workflows/build.yml}"
# Coverage floor: the real workflow must contain at least this many evidence upload pairs
# (2 steps each). Below it, steps are assumed renamed/deleted -- the gate must not go green silently.
MIN_EVIDENCE_PAIRS=4

# parse_steps <wf> -- flatten workflow steps into one record per line (\x1f separated so
# empty fields survive): idx name id uses if continue-on-error with.name with.path
# with.retention-days with.overwrite line.
# Why \x1f instead of \t: bash read treats whitespace separators specially and collapses
# consecutive empty fields.
parse_steps() {
    awk -f - "$1" <<'AWK'
function trim(s) { sub(/^[ \t]+/, "", s); sub(/[ \t]+$/, "", s); return s }
function k_of(line,   k) {
    if (line !~ /^[ \t]*[A-Za-z0-9_".-]+:/) return ""
    k = line; sub(/^[ \t]*/, "", k); sub(/:.*$/, "", k); return k
}
function v_of(line,   v) {
    v = line
    sub(/^[ \t]*/, "", v)
    sub(/^[^:]*:[ \t]*/, "", v)
    return trim(v)
}
function emit() {
    if (!instep) return
    printf "%d\037%s\037%s\037%s\037%s\037%s\037%s\037%s\037%s\037%s\037%d\n", \
        idx, name, id, uses, cond, coe, w_name, w_path, w_ret, w_over, startline
    instep = 0
}
BEGIN {
    idx=0; instep=0; inwith=0; with_indent=-1; step_indent=-1; block_indent=-1
    name=""; id=""; uses=""; cond=""; coe=""; w_name=""; w_path=""; w_ret=""; w_over=""; startline=0
}
{
    code = $0
    sub(/[ \t]+#.*$/, "", code)
    if (code ~ /^[ \t]*#/) next

    ind = 0
    t = code
    while (substr(t, 1, 1) == " ") { ind++; t = substr(t, 2) }

    # Block scalar (run: | / run: >) content is not YAML structure -- skip the whole block.
    if (block_indent >= 0) {
        if (code ~ /^[ \t]*$/) next
        if (ind >= block_indent) next
        block_indent = -1
    }
    if (code ~ /^[ \t]*$/) next

    # Block scalar start (key: | form)
    if (code ~ /^[ \t]*[A-Za-z0-9_".-]+:[ \t]*[|>][-+0-9]*[ \t]*$/) {
        block_indent = ind + 1
        next
    }

    # Step start: list item starting with `- <step key>:` (same criterion as workflow-hygiene.sh)
    if (code ~ /^[ \t]*-[ \t]*(name|uses|id|shell|run|with|env|if|working-directory|continue-on-error|timeout-minutes)[ \t]*:/) {
        emit()
        instep = 1; idx++; startline = NR; step_indent = ind
        name=""; id=""; uses=""; cond=""; coe=""; w_name=""; w_path=""; w_ret=""; w_over=""
        inwith = 0; with_indent = -1
        inline = code
        sub(/^[ \t]*-[ \t]*/, "", inline)
        k = k_of(inline); v = v_of(inline)
        if (v ~ /^[|>][-+0-9]*$/) block_indent = ind + 1
        if (k == "name") name = v
        else if (k == "id") id = v
        else if (k == "uses") uses = v
        else if (k == "if") cond = v
        else if (k == "continue-on-error") coe = v
        else if (k == "with") { inwith = 1; with_indent = ind + 2 }
        next
    }

    if (!instep) next
    if (ind <= step_indent) { emit(); next }

    k = k_of(code); v = v_of(code)
    if (k == "with" && ind == step_indent + 2) { inwith = 1; with_indent = ind; next }
    if (inwith && ind <= with_indent) inwith = 0

    if (inwith) {
        if (k == "name") w_name = v
        else if (k == "path") w_path = v
        else if (k == "retention-days") w_ret = v
        else if (k == "overwrite") w_over = v
        next
    }
    if (k == "name") name = v
    else if (k == "id") id = v
    else if (k == "uses") uses = v
    else if (k == "if") cond = v
    else if (k == "continue-on-error") coe = v
}
END { emit() }
AWK
}

# check_file <wf> <evidence artifact pair floor> -- print each violation to stdout and return 1.
check_file() {
    local wf="$1" min_pairs="$2" recs viol=0
    recs="$(mktemp)"
    parse_steps "$wf" >"$recs"

    local -a u_idx=() u_name=() u_id=() u_cond=() u_coe=() u_wname=() u_wpath=() u_wret=() u_wover=() u_line=()
    local -a u_uses=()
    local idx name id uses cond coe w_name w_path w_ret w_over line
    while IFS=$'\x1f' read -r idx name id uses cond coe w_name w_path w_ret w_over line; do
        [ -n "$idx" ] || continue
        case "$uses" in
            actions/upload-artifact@*) ;;   # only upload steps participate
            *) continue ;;
        esac
        u_idx+=("$idx"); u_name+=("$name"); u_id+=("$id"); u_uses+=("$uses")
        u_cond+=("$cond"); u_coe+=("$coe"); u_wname+=("$w_name"); u_wpath+=("$w_path")
        u_wret+=("$w_ret"); u_wover+=("$w_over"); u_line+=("$line")
    done <"$recs"
    rm -f "$recs"

    local n=${#u_idx[@]} i j
    # Rule A: any upload-artifact with overwrite: true must have `outcome == 'failure'` in
    # its if -- adding overwrite to the first upload deletes an existing artifact before
    # every upload and wipes same-named evidence another run just uploaded under concurrency/rerun.
    for ((i = 0; i < n; i++)); do
        if [ "${u_wover[$i]}" = "true" ] && [ "${u_cond[$i]//outcome == \'failure\'/}" = "${u_cond[$i]}" ]; then
            printf '  规则A %s:%s upload-artifact 带 overwrite: true 但 if 不含 outcome == '\''failure'\'': %s\n' \
                "$wf" "${u_line[$i]}" "${u_name[$i]}"
            viol=$((viol + 1))
        fi
    done

    # Rule B: upload steps whose name ends in -evidence must come in pairs (first + retry).
    local pairs=0 checked_names=" "
    for ((i = 0; i < n; i++)); do
        case "${u_wname[$i]}" in
            *-evidence) ;;
            *) continue ;;
        esac
        # Process each artifact name once (at first appearance)
        case "$checked_names" in *" ${u_wname[$i]} "*) continue ;; esac
        checked_names="$checked_names${u_wname[$i]} "

        local first="" second="" count=0
        for ((j = 0; j < n; j++)); do
            [ "${u_wname[$j]}" = "${u_wname[$i]}" ] || continue
            count=$((count + 1))
            if [ -z "$first" ]; then first="$j"; else second="$j"; fi
        done
        local wnam="${u_wname[$i]}"
        if [ "$count" -ne 2 ]; then
            printf '  规则B %s:%s 证据上传 %s 必须恰好两步(当前 %d 步)\n' \
                "$wf" "${u_line[$i]}" "$wnam" "$count"
            viol=$((viol + 1))
            continue
        fi
        pairs=$((pairs + 1))

        # Step 1: let failure through (id + continue-on-error: true + if contains always())
        if [ -z "${u_id[$first]}" ]; then
            printf '  规则B %s:%s 证据上传 %s 第一步缺 id(重试步没法引用它的 outcome)\n' \
                "$wf" "${u_line[$first]}" "$wnam"
            viol=$((viol + 1))
        fi
        if [ "${u_coe[$first]}" != "true" ]; then
            printf '  规则B %s:%s 证据上传 %s 第一步必须 continue-on-error: true(否则第一次失败就把腿判红)\n' \
                "$wf" "${u_line[$first]}" "$wnam"
            viol=$((viol + 1))
        fi
        case "${u_cond[$first]}" in
            *always\(\)*) ;;
            *) printf '  规则B %s:%s 证据上传 %s 第一步 if 必须含 always()(失败时证据照样回传)\n' \
                   "$wf" "${u_line[$first]}" "$wnam"; viol=$((viol + 1)) ;;
        esac
        if [ -n "${u_wover[$first]}" ] && [ "${u_wover[$first]}" != "false" ]; then
            printf '  规则B %s:%s 证据上传 %s 第一步不得带 overwrite: true\n' \
                "$wf" "${u_line[$first]}" "$wnam"
            viol=$((viol + 1))
        fi

        # Step 2: run only when step 1 failed, overwrite: true replaces the partial artifact,
        # and it must **not** use continue-on-error (a real failure still turns red).
        local want="steps.${u_id[$first]}.outcome == 'failure'"
        [ -n "${u_id[$first]}" ] || want="steps.<空id>.outcome == 'failure'"
        case "${u_cond[$second]}" in
            *"$want"*) ;;
            *) printf '  规则B %s:%s 证据上传 %s 重试步 if 必须含 %s(当前: %s)\n' \
                   "$wf" "${u_line[$second]}" "$wnam" "$want" "${u_cond[$second]}"
               viol=$((viol + 1)) ;;
        esac
        case "${u_cond[$second]}" in
            *always\(\)*) ;;
            *) printf '  规则B %s:%s 证据上传 %s 重试步 if 必须含 always()(前面步骤失败也要补传)\n' \
                   "$wf" "${u_line[$second]}" "$wnam"; viol=$((viol + 1)) ;;
        esac
        if [ "${u_wover[$second]}" != "true" ]; then
            printf '  规则B %s:%s 证据上传 %s 重试步必须 overwrite: true(同名 artifact 先删再传)\n' \
                "$wf" "${u_line[$second]}" "$wnam"
            viol=$((viol + 1))
        fi
        if [ "${u_coe[$second]}" = "true" ]; then
            printf '  规则B %s:%s 证据上传 %s 重试步不得 continue-on-error(重试也失败就该判红)\n' \
                "$wf" "${u_line[$second]}" "$wnam"
            viol=$((viol + 1))
        fi
        if [ "${u_wpath[$second]}" != "${u_wpath[$first]}" ]; then
            printf '  规则B %s:%s 证据上传 %s 重试步的 path 与第一步不一致\n' \
                "$wf" "${u_line[$second]}" "$wnam"
            viol=$((viol + 1))
        fi
        if [ -z "${u_wret[$second]}" ] || [ -z "${u_wret[$first]}" ]; then
            printf '  规则B %s:%s 证据上传 %s 两步都必须显式 retention-days\n' \
                "$wf" "${u_line[$second]}" "$wnam"
            viol=$((viol + 1))
        fi
    done

    # Rule C: coverage -- fewer evidence pairs than the floor means steps were renamed/deleted, not "all green".
    if [ "$pairs" -lt "$min_pairs" ]; then
        printf '  规则C %s 证据上传对只有 %d 对(下限 %d)—— 步骤被改名/删了?不得报 OK\n' \
            "$wf" "$pairs" "$min_pairs"
        viol=$((viol + 1))
    fi

    [ "$viol" -eq 0 ] || return 1
    printf 'OK: %s 证据上传成对(%d 对:第一次 continue-on-error + 重试 overwrite: true 且不吞失败)\n' \
        "$wf" "$pairs"
    return 0
}

if [ "${1:-}" = "--selftest" ]; then
    fail_n=0
    st() {
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== artifact-upload-retry-test.sh --selftest ==\n'
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT

    S='actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9'
    HDR='name: t
on:
  push:
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:'

    # Correct two-step shape; $1 can rewrite "retry step if / overwrite / continue-on-error".
    good() {
        printf '%s\n' "$HDR
      - name: Upload e
        if: always()
        id: up
        continue-on-error: true
        uses: $S # v7.0.2
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          if-no-files-found: warn
          retention-days: 30
      - name: Upload e(retry)
        if: always() && steps.up.outcome == 'failure'
        uses: $S # v7.0.2
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          if-no-files-found: warn
          retention-days: 30
          overwrite: true" >"$tmp/w.yml"
        check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1
    }

    rc=0; good || rc=$?
    st 0 "$rc" "正确形态(两步 + overwrite: true + 重试不吞失败) → 放行"
    st 1 "$(grep -c '^OK: ' "$tmp/out")" "放行时打印 OK 与对数"

    # Missing retry step (falls back to a single upload)
    printf '%s\n' "$HDR
      - name: Upload e
        if: always()
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30" >"$tmp/w.yml"
    rc=0; check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "缺重试步(只剩一次上传) → 拒"
    st 1 "$(grep -c '规则B' "$tmp/out")" "缺重试步 → 逐条定位"

    # Retry step also uses continue-on-error (real failure swallowed -> evidence missing yet green)
    printf '%s\n' "$HDR
      - name: Upload e
        if: always()
        id: up
        continue-on-error: true
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30
      - name: Upload e(retry)
        if: always() && steps.up.outcome == 'failure'
        continue-on-error: true
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30
          overwrite: true" >"$tmp/w.yml"
    rc=0; check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "重试步也 continue-on-error(吞掉真失败) → 拒"

    # Retry step missing overwrite: true (same-named artifact exists -> retry always fails)
    printf '%s\n' "$HDR
      - name: Upload e
        if: always()
        id: up
        continue-on-error: true
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30
      - name: Upload e(retry)
        if: always() && steps.up.outcome == 'failure'
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30" >"$tmp/w.yml"
    rc=0; check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "重试步缺 overwrite: true → 拒"

    # First upload carries overwrite: true (wipes another run's same-named evidence)
    printf '%s\n' "$HDR
      - name: Upload e
        if: always()
        id: up
        continue-on-error: true
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30
          overwrite: true" >"$tmp/w.yml"
    rc=0; check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "第一次上传就 overwrite: true → 拒(规则A)"

    # Retry step if references a non-existent id (condition never true -> retry is useless)
    printf '%s\n' "$HDR
      - name: Upload e
        if: always()
        id: up
        continue-on-error: true
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30
      - name: Upload e(retry)
        if: always() && steps.nope.outcome == 'failure'
        uses: $S
        with:
          name: demo-evidence
          path: \${{ github.workspace }}/x-\${{ github.run_id }}/evidence
          retention-days: 30
          overwrite: true" >"$tmp/w.yml"
    rc=0; check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "重试步 if 引用了别的 id → 拒"

    # Coverage: 1 pair but floor 4 -> reject (must not go green silently)
    good >/dev/null 2>&1 || true
    rc=0; check_file "$tmp/w.yml" 4 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "证据对低于下限 → 拒(规则C,不得静默变绿)"

    # Mentions in comments and run blocks do not count as steps
    printf '%s\n' "$HDR
      # - uses: $S
      - name: gen
        run: |
          - uses: $S
            with:
              name: demo-evidence
              overwrite: true" >"$tmp/w.yml"
    rc=0; check_file "$tmp/w.yml" 1 >"$tmp/out" 2>&1 || rc=$?
    st 1 "$rc" "注释/run 块里的字样不算步骤(只有覆盖度不足那一条违规)"
    st 1 "$(grep -c '规则C' "$tmp/out")" "注释/run 块 → 只报覆盖度,不误报规则A/B"
    st 0 "$(grep -c '规则A\|规则B' "$tmp/out")" "注释/run 块 → 不误报规则A/B"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

if [ ! -f "$WF" ]; then
    printf 'FAIL: 找不到 %s\n' "$WF"
    exit 1
fi
if check_file "$WF" "$MIN_EVIDENCE_PAIRS"; then
    exit 0
fi
printf 'RESULT: ARTIFACT-UPLOAD-RETRY FAIL\n'
exit 1
