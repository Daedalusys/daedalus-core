#!/usr/bin/env bash
# shellcheck shell=bash
# --selftest body for tests/ci/workflow-hygiene.sh: synthetic samples pin every
# rule (coverage, gofmt, mapping-based YAML scan) and fail-closed negatives.
# Sourced by the --selftest branch; exit and EXIT trap act on the caller.
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== workflow-hygiene.sh --selftest ==\n'

    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    wf="$tmp/daedalus-core/.github/workflows"
    mkdir -p "$wf"

    # probe <sample name> <yaml body> -- create a single-file repo skeleton and return scan_root output.
    probe() {
        local name="$1" body="$2"
        rm -f "$wf"/*.yml
        printf '%s\n' "$body" >"$wf/$name.yml"
        scan_root "$tmp" 2>&1 || true
    }

    HDR='name: t
on:
  push:
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:'
    SHA='3d3c42e5aac5ba805825da76410c181273ba90b1'
    SETUP_SHA='b7ad1dad31e06c5925ef5d2fc7ad053ef454303e'

    out="$(probe checkout-no-with "$HDR
      - uses: actions/checkout@$SHA")"
    st 1 "$(printf '%s' "$out" | grep -c '规则1')" "规则1:checkout 无 with: → 违规"

    out="$(probe comment-mention "$HDR
      # 这里提到 actions/checkout 与 setup-go 只是说明
      - uses: actions/checkout@$SHA
        with:
          persist-credentials: false
      - uses: actions/setup-go@$SETUP_SHA
        with:
          go-version: 1.26.x
          cache: false")"
    # RF4 negative case: mentions in comments do not count as steps, so this sample has zero violations except "setup-go missing".
    st 0 "$(printf '%s' "$out" | grep -c '规则')" "RF4 负例:注释里的字样不算步骤(全绿)"

    out="$(probe pr-with-cache-true "name: t
on:
  pull_request:
  push:
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/setup-go@$SETUP_SHA
        with:
          go-version: 1.26.x
          cache: true")"
    st 1 "$(printf '%s' "$out" | grep -c '规则3')" "规则3:pull_request 触发的文件里 cache: true → 违规"

    out="$(probe release-with-cache-true "$HDR
      - uses: actions/setup-go@$SETUP_SHA
        with:
          go-version: 1.26.x
          cache: true")"
    st 0 "$(printf '%s' "$out" | grep -c '规则')" "规则3 反例:无 pull_request 的发布腿 cache: true → 不违规"

    out="$(probe floating-tag "$HDR
      - uses: actions/setup-go@v7.0.0
        with:
          go-version: 1.26.x
          cache: false")"
    st 1 "$(printf '%s' "$out" | grep -c '规则5')" "规则5:浮动标签 @v7.0.0 → 违规"

    out="$(probe prt "name: t
on:
  pull_request_target:
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/checkout@$SHA
        with:
          persist-credentials: false")"
    st 1 "$(printf '%s' "$out" | grep -c '规则4')" "规则4:pull_request_target → 违规"

    out="$(probe cache-bad-value "$HDR
      - uses: actions/setup-go@$SETUP_SHA
        with:
          go-version: 1.26.x
          cache: yes")"
    st 1 "$(printf '%s' "$out" | grep -c '规则2')" "规则2:cache 取值非 true/false → 违规"

    # 8) flow-style `on:` (`on: [push, pull_request]`) must also count as PR-reachable --
    #    a parser that only recognizes a standalone `pull_request:` line would miss this as "not PR-reachable".
    out="$(probe on-flow-list "name: t
on: [push, pull_request]
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/setup-go@$SETUP_SHA
        with:
          go-version: 1.26.x
          cache: true")"
    st 1 "$(printf '%s' "$out" | grep -c '规则3')" "规则3:`on: [.., pull_request]` 流式写法 → 违规"

    # 9) `on:` written after `jobs:` (YAML mapping order is free) must also be recognized.
    out="$(probe on-after-jobs "name: t
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/setup-go@$SETUP_SHA
        with:
          go-version: 1.26.x
          cache: true
on:
  pull_request:")"
    st 1 "$(printf '%s' "$out" | grep -c '规则3')" "规则3:\`on:\` 写在 jobs 之后 → 违规"

    # 10) job-level reusable workflow uses: must also be subject to rule 5 (it must pin a SHA too).
    out="$(probe job-level-uses "name: t
on:
  push:
jobs:
  j:
    uses: org/repo/.github/workflows/other.yml@v1")"
    st 1 "$(printf '%s' "$out" | grep -c '规则5')" "规则5:job 级 reusable workflow 浮动 tag → 违规"

    # 11) explicit keys must be inside the `with:` block -- step-level `env:` does not count.
    out="$(probe pc-outside-with "$HDR
      - uses: actions/checkout@$SHA
        env:
          persist-credentials: false")"
    st 1 "$(printf '%s' "$out" | grep -c '规则1')" "规则1:persist-credentials 不在 with: 内 → 违规"

    # 12) content of a `run: |` block is not a step -- scripts generating workflow YAML must not be flagged.
    out="$(probe run-block-not-a-step "$HDR
      - name: gen
        run: |
          cat > wf.yml <<EOF
          - uses: actions/checkout@$SHA
          EOF")"
    st 0 "$(printf '%s' "$out" | grep -c '规则')" "块标量里的 \`- uses:\` 不是步骤(不误报)"

    # 13) `uses:` values may be quoted -- quoted checkout must still be recognized and never trigger rule 5.
    out="$(probe quoted-uses "$HDR
      - uses: \"actions/checkout@$SHA\"")"
    st 1 "$(printf '%s' "$out" | grep -c '规则1')" "带引号的 checkout → 规则1 仍触发"
    st 0 "$(printf '%s' "$out" | grep -c '规则5')" "带引号的 checkout → 规则5 不误报"

    # 14) `docker://` and local actions have no ref to pin -- must not report rule 5.
    out="$(probe docker-and-local "$HDR
      - uses: docker://alpine:3.20
      - uses: ./.github/actions/local-thing")"
    st 0 "$(printf '%s' "$out" | grep -c '规则')" "docker:// 与本地 action → 不报规则5"

    # 15) rule 3 is **file-level**: not limited to setup-go; `cache: true` on any action counts.
    out="$(probe other-action-cache-true "name: t
on:
  pull_request:
jobs:
  j:
    runs-on: ubuntu-24.04
    steps:
      - uses: actions/setup-node@$SHA
        with:
          node-version: 20
          cache: true")"
    st 1 "$(printf '%s' "$out" | grep -c '规则3')" "规则3:非 setup-go 的 action 也受约束 → 违规"

    # 16) rule 8: literal constant VERIFY_WORK (current main shape) -> violation
    out="$(probe rule8-fixed-verify-work "$HDR
      - name: iso
        env:
          VERIFY_WORK: \${{ github.workspace }}/iso-verify
        run: echo hi")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:固定 VERIFY_WORK → 违规"

    # 17) rule 8: VERIFY_WORK with run_id -> no violation
    out="$(probe rule8-runid-verify-work "$HDR
      - name: iso
        env:
          VERIFY_WORK: \${{ github.workspace }}/iso-verify-\${{ github.run_id }}
        run: echo hi")"
    st 0 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:按 run 隔离的 VERIFY_WORK → 不违规"

    # 18) rule 8: VERIFY_WORK inside a `run: |` block is not a key (the shape at :799-800 in this repo)
    out="$(probe rule8-run-block "$HDR
      - name: gen
        run: |
          sudo VERIFY_WORK=\"\${{ github.workspace }}/iso-verify\" bash x.sh")"
    st 0 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:块标量里的 VERIFY_WORK 不是键(不误报)"

    # 19) rule 8: literal constant VERIFY_WORK in other workflow files also turns red
    #     (rule 8 is not restricted by filename -- a new leg in another file must not escape)
    out="$(probe other-workflow-fixed-verify-work "$HDR
      - name: iso
        env:
          VERIFY_WORK: \${{ github.workspace }}/iso-verify
        run: echo hi")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:非 build.yml 的文件里的固定值 → 违规"

    # 20) rule 8: upload path is a literal constant -> violation (producer writes per run, uploader reads a fixed path)
    out="$(probe rule8-upload-fixed "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/iso-verify")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:上传路径是固定字面量 → 违规"

    # 21) rule 8: upload path isolated by run -> no violation
    out="$(probe rule8-upload-runid "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/iso-verify-\${{ github.run_id }}")"
    st 0 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:按 run 隔离的上传路径 → 不违规"

    # 22) rule 8: upload path points at **another** directory in the shared workspace (typo/wrong target) -> violation
    out="$(probe rule8-upload-outside "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/qcow2")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:上传路径指向产物目录之外 → 违规"

    # 22a) rule 10: upload path points at the run workspace root -> violation (uploads the whole disk as evidence)
    out="$(probe rule10-bare-rundir "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}
          retention-days: 30")"
    st 1 "$(printf '%s' "$out" | grep -c '规则10')" "规则10:上传路径是 run 工作目录根 → 违规"

    # 22b) rule 10: upload path falls under the evidence/ subdirectory -> no violation
    out="$(probe rule10-evidence "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}/evidence
          retention-days: 30")"
    st 0 "$(printf '%s' "$out" | grep -c '规则10')" "规则10:evidence/ 子目录 → 不违规"

    # 22c) rule 11: upload-artifact without retention-days -> violation (90-day default is a hidden trap)
    out="$(probe rule11-no-retention "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}/evidence")"
    st 1 "$(printf '%s' "$out" | grep -c '规则11')" "规则11:缺 retention-days → 违规"

    # 22d) rule 11: explicit retention-days -> no violation
    out="$(probe rule11-retention "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}/evidence
          retention-days: 3")"
    st 0 "$(printf '%s' "$out" | grep -c '规则11')" "规则11:显式 retention-days → 不违规"

    # 23) coverage floor: all four repo dirs exist but zero sites -> must not report OK
    #     (otherwise "workflow deleted/renamed" silently turns green -- the same false green as `|| true`).
    rm -f "$wf"/*.yml
    for r in daedalus-sdk daedalus-plugins daedalus-agent; do mkdir -p "$tmp/$r/.github/workflows"; done
    empty_counts="$(mktemp)"; : > "$empty_counts"
    rc=0; check_coverage "$tmp" "$empty_counts" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "覆盖度:站点数为 0 → 规则7 拒(不得静默变绿)"
    rm -f "$empty_counts"

    # 24) one repo's workflow dir missing -> rule 6 rejects (a gate that did not inspect that file cannot claim "all explicit").
    rm -rf "$tmp/daedalus-agent/.github/workflows"
    rc=0; check_coverage "$tmp" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "覆盖度:缺 daedalus-agent 的 workflow 目录 → 规则6 拒"

    # 25) rule 9: four-repo Go format gate. Same shape as rules 6/7 -- missing repo or missing tool always fails.
    #     The cases above delete/create repo dirs, so this group mkdirs all four repos first.
    for r in daedalus-core daedalus-sdk daedalus-plugins daedalus-agent; do mkdir -p "$tmp/$r"; done

    # 25a) existing non-gofmt-clean file -> reject with per-repo/file location.
    printf 'package x\nfunc  F(){}\n' >"$tmp/daedalus-sdk/bad.go"
    rc=0; out="$(check_gofmt "$tmp" 2>&1)" || rc=$?
    st 1 "$rc" "规则9:存在非 gofmt-clean 文件 → 拒"
    st 1 "$(printf '%s' "$out" | grep -c '规则9')" "规则9:违规时逐条定位"
    rm -f "$tmp/daedalus-sdk/bad.go"

    # 25b) all four repos clean -> pass.
    rc=0; out="$(check_gofmt "$tmp" 2>&1)" || rc=$?
    st 0 "$rc" "规则9:四仓干净 → 放行"

    # 25c) gofmt not in PATH -> must fail (a missing tool must never silently turn green).
    rc=0; GOFMT=/nonexistent/gofmt check_gofmt "$tmp" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "规则9:gofmt 缺失 → 拒(不得静默变绿)"

    # 25d) repo directory missing -> fail (a repo never scanned cannot count as green).
    rm -rf "$tmp/daedalus-plugins"
    rc=0; check_gofmt "$tmp" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "规则9:缺仓 → 拒"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
