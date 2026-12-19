#!/usr/bin/env bash
# shellcheck shell=bash
# --selftest body for tests/ci/workflow-hygiene.sh: synthetic samples pin every
# rule (coverage, gofmt, mapping-based YAML scan) and fail-closed negatives.
# Sourced by the --selftest branch; exit and EXIT trap act on the caller.
    fail_n=0
    st() { # st <期望> <实际> <说明>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    printf '== workflow-hygiene.sh --selftest ==\n'

    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    wf="$tmp/daedalus-core/.github/workflows"
    mkdir -p "$wf"

    # probe <样本名> <yaml 正文> —— 造一个单文件仓骨架,返回 scan_root 的输出。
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
    # RF4 负例:注释里的字样不得被当成步骤,故本样本除"无 setup-go 缺失"外零违规。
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

    # 8) on: 的流式写法(`on: [push, pull_request]`)也必须被认成 PR 可达 ——
    #    只认「`pull_request:` 独占一行」的解析会把这种文件漏成「非 PR 可达」。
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

    # 9) `on:` 写在 `jobs:` 之后(YAML 映射序自由)同样必须被认出来。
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

    # 10) job 级 reusable workflow 的 uses: 也要受规则5 约束(它同样要钉 SHA)。
    out="$(probe job-level-uses "name: t
on:
  push:
jobs:
  j:
    uses: org/repo/.github/workflows/other.yml@v1")"
    st 1 "$(printf '%s' "$out" | grep -c '规则5')" "规则5:job 级 reusable workflow 浮动 tag → 违规"

    # 11) 显式键必须在 `with:` 块内 —— 放在 step 级 `env:` 里不算数。
    out="$(probe pc-outside-with "$HDR
      - uses: actions/checkout@$SHA
        env:
          persist-credentials: false")"
    st 1 "$(printf '%s' "$out" | grep -c '规则1')" "规则1:persist-credentials 不在 with: 内 → 违规"

    # 12) `run: |` 块里的内容不是步骤 —— 脚本里生成 workflow 不该被判违规。
    out="$(probe run-block-not-a-step "$HDR
      - name: gen
        run: |
          cat > wf.yml <<EOF
          - uses: actions/checkout@$SHA
          EOF")"
    st 0 "$(printf '%s' "$out" | grep -c '规则')" "块标量里的 \`- uses:\` 不是步骤(不误报)"

    # 13) `uses:` 的值可以带引号 —— 带引号时仍要认出 checkout,且不得误报规则5。
    out="$(probe quoted-uses "$HDR
      - uses: \"actions/checkout@$SHA\"")"
    st 1 "$(printf '%s' "$out" | grep -c '规则1')" "带引号的 checkout → 规则1 仍触发"
    st 0 "$(printf '%s' "$out" | grep -c '规则5')" "带引号的 checkout → 规则5 不误报"

    # 14) `docker://` 与本地 action 没有可钉的 ref —— 不得报规则5。
    out="$(probe docker-and-local "$HDR
      - uses: docker://alpine:3.20
      - uses: ./.github/actions/local-thing")"
    st 0 "$(printf '%s' "$out" | grep -c '规则')" "docker:// 与本地 action → 不报规则5"

    # 15) 规则3 是**文件级**的:不限于 setup-go,任何 action 的 `cache: true` 都算。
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

    # 16) 规则8:VERIFY_WORK 是固定字面量(当前 main 的真实形状)→ 违规
    out="$(probe rule8-fixed-verify-work "$HDR
      - name: iso
        env:
          VERIFY_WORK: \${{ github.workspace }}/iso-verify
        run: echo hi")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:固定 VERIFY_WORK → 违规"

    # 17) 规则8:带 run_id 的 VERIFY_WORK → 不违规
    out="$(probe rule8-runid-verify-work "$HDR
      - name: iso
        env:
          VERIFY_WORK: \${{ github.workspace }}/iso-verify-\${{ github.run_id }}
        run: echo hi")"
    st 0 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:按 run 隔离的 VERIFY_WORK → 不违规"

    # 18) 规则8:`run: |` 块里的 VERIFY_WORK 不是键(本仓 :799-800 就是这个形状)
    out="$(probe rule8-run-block "$HDR
      - name: gen
        run: |
          sudo VERIFY_WORK=\"\${{ github.workspace }}/iso-verify\" bash x.sh")"
    st 0 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:块标量里的 VERIFY_WORK 不是键(不误报)"

    # 19) 规则8:别的 workflow 文件里的固定 VERIFY_WORK 同样判红
    #     (规则8 不做文件名限定 —— 新腿加在别的文件里也不许逃)
    out="$(probe other-workflow-fixed-verify-work "$HDR
      - name: iso
        env:
          VERIFY_WORK: \${{ github.workspace }}/iso-verify
        run: echo hi")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:非 build.yml 的文件里的固定值 → 违规"

    # 20) 规则8:上传路径是固定字面量 → 违规(生产方按 run 写、上传方读固定路径)
    out="$(probe rule8-upload-fixed "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/iso-verify")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:上传路径是固定字面量 → 违规"

    # 21) 规则8:上传路径按 run 隔离 → 不违规
    out="$(probe rule8-upload-runid "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/iso-verify-\${{ github.run_id }}")"
    st 0 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:按 run 隔离的上传路径 → 不违规"

    # 22) 规则8:上传路径指向共享工作区里的**别的**目录(拼错/指错) → 违规
    out="$(probe rule8-upload-outside "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/qcow2")"
    st 1 "$(printf '%s' "$out" | grep -c '规则8')" "规则8:上传路径指向产物目录之外 → 违规"

    # 22a) 规则10:上传路径指向 run 工作目录根 → 违规(把整块磁盘当证据传)
    out="$(probe rule10-bare-rundir "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}
          retention-days: 30")"
    st 1 "$(printf '%s' "$out" | grep -c '规则10')" "规则10:上传路径是 run 工作目录根 → 违规"

    # 22b) 规则10:上传路径落到 evidence/ 子目录 → 不违规
    out="$(probe rule10-evidence "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}/evidence
          retention-days: 30")"
    st 0 "$(printf '%s' "$out" | grep -c '规则10')" "规则10:evidence/ 子目录 → 不违规"

    # 22c) 规则11:upload-artifact 没写 retention-days → 违规(默认 90 天是隐形陷阱)
    out="$(probe rule11-no-retention "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}/evidence")"
    st 1 "$(printf '%s' "$out" | grep -c '规则11')" "规则11:缺 retention-days → 违规"

    # 22d) 规则11:写了 retention-days → 不违规
    out="$(probe rule11-retention "$HDR
      - uses: actions/upload-artifact@$SHA
        with:
          name: e
          path: \${{ github.workspace }}/switch-verify-\${{ github.run_id }}/evidence
          retention-days: 3")"
    st 0 "$(printf '%s' "$out" | grep -c '规则11')" "规则11:显式 retention-days → 不违规"

    # 23) 覆盖度下限:四仓目录都在、但一个站点都没有 → 不得报 OK
    #     (否则「workflow 被删/改名」会静默变绿 —— 与 `|| true` 同一种假绿)。
    rm -f "$wf"/*.yml
    for r in daedalus-sdk daedalus-plugins daedalus-agent; do mkdir -p "$tmp/$r/.github/workflows"; done
    empty_counts="$(mktemp)"; : > "$empty_counts"
    rc=0; check_coverage "$tmp" "$empty_counts" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "覆盖度:站点数为 0 → 规则7 拒(不得静默变绿)"
    rm -f "$empty_counts"

    # 24) 缺一个仓的 workflow 目录 → 规则6 拒(守门没看那份文件就不能说"全部显式")。
    rm -rf "$tmp/daedalus-agent/.github/workflows"
    rc=0; check_coverage "$tmp" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "覆盖度:缺 daedalus-agent 的 workflow 目录 → 规则6 拒"

    # 25) 规则9:四仓 Go 格式守门。与规则6/7 同型 —— 缺仓、缺工具一律判红。
    #     上面的用例会删/建仓目录,故本组自己先把四个仓 mkdir 齐。
    for r in daedalus-core daedalus-sdk daedalus-plugins daedalus-agent; do mkdir -p "$tmp/$r"; done

    # 25a) 存在非 gofmt-clean 文件 → 拒,且逐条定位到仓/文件。
    printf 'package x\nfunc  F(){}\n' >"$tmp/daedalus-sdk/bad.go"
    rc=0; out="$(check_gofmt "$tmp" 2>&1)" || rc=$?
    st 1 "$rc" "规则9:存在非 gofmt-clean 文件 → 拒"
    st 1 "$(printf '%s' "$out" | grep -c '规则9')" "规则9:违规时逐条定位"
    rm -f "$tmp/daedalus-sdk/bad.go"

    # 25b) 四仓干净 → 放行。
    rc=0; out="$(check_gofmt "$tmp" 2>&1)" || rc=$?
    st 0 "$rc" "规则9:四仓干净 → 放行"

    # 25c) gofmt 不在 PATH → 必须判红(工具缺失不得静默变绿)。
    rc=0; GOFMT=/nonexistent/gofmt check_gofmt "$tmp" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "规则9:gofmt 缺失 → 拒(不得静默变绿)"

    # 25d) 仓目录缺失 → 判红(扫没扫过的仓不能算绿)。
    rm -rf "$tmp/daedalus-plugins"
    rc=0; check_gofmt "$tmp" >/dev/null 2>&1 || rc=$?
    st 1 "$rc" "规则9:缺仓 → 拒"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
