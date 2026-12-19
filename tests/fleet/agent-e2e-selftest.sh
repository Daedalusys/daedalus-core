#!/usr/bin/env bash
# shellcheck shell=bash
# --selftest leg for tests/fleet/agent-e2e.sh: judgement primitives, a lying
# agent negative control and the in-process integration test. Sourced by the
# main script; moved verbatim from agent-e2e.sh.
# ---------------------------------------------------------------- selftest ----

# check_probe <desc> <distro> <pkg> <expected installed|absent> <probe-output>
check_probe() {
    local desc="$1" distro="$2" pkg="$3" want="$4" out="$5" got=absent
    if pkg_installed_from_output "$distro" "$pkg" "$out"; then
        got=installed
    fi
    if [ "$got" = "$want" ]; then
        ok "$desc"
    else
        bad "$desc(期望 $want,实际 $got)"
    fi
}

# build_host_bin: ensure a daedalus-host binary exists (build a temporary one if missing).
build_host_bin() {
    if [ -x "$HOST_BIN" ]; then
        echo "$HOST_BIN"
        return 0
    fi
    local tmp
    tmp="$(mktemp -d)/daedalus-host"
    if ! (cd "$ROOT" && go build -o "$tmp" ./cmd/daedalus-host); then
        return 1
    fi
    echo "$tmp"
}

run_selftest() {
    step "控制面判定(复用 core 既有本地 fake agent 判据,不重复实现控制面半)"
    if (cd "$ROOT" && go test ./tests/integration/ -run TestFleetE2E -count=1 -v 2>&1 | sed 's/^/  /'); then
        ok "低危 Plan 全量落地 + 高危遇无回滚点节点当场 dirty(真 mTLS + 真 Scheduler)"
    else
        bad "TestFleetE2E 未通过(见上方输出)"
    fi

    step "目标机独立核实:包管理器输出判定(不采信任何自我汇报)"
    check_probe "dpkg 报告 install ok installed → 判已装" \
        ubuntu "$WANT_PKG" installed "$(printf 'install ok installed\n1.24.0-2ubuntu7\n')"
    check_probe "dpkg 单行格式 install ok installed <版本> → 判已装" \
        ubuntu "$WANT_PKG" installed "$(printf 'install ok installed 1.24.0-2ubuntu7.18')"
    check_probe "dpkg 字段占位符没被展开(写成 rpm 的 %{Status})→ 判没装上" \
        ubuntu "$WANT_PKG" absent "$(printf '%%{Status}\n%%{Version}\n')"
    check_probe "dpkg 报告 no packages found → 判没装上" \
        ubuntu "$WANT_PKG" absent "$(printf 'dpkg-query: no packages found matching nginx\n')"
    check_probe "rpm 报告 nginx-1.24.0-2.el9.x86_64 → 判已装" \
        rhel "$WANT_PKG" installed "$(printf 'nginx-1.24.0-2.el9.x86_64\n')"
    check_probe "rpm 报告 package nginx is not installed → 判没装上" \
        rhel "$WANT_PKG" absent "$(printf 'package nginx is not installed\n')"
    check_probe "rpm 报本地化提示(zh_CN 的\"未安装软件包\")→ 仍判没装上" \
        rhel "$WANT_PKG" absent "$(printf '未安装软件包 nginx \n')"
    check_probe "探测命令失败(空输出)→ 判没装上(fail-closed,不猜)" \
        ubuntu "$WANT_PKG" absent ""
    check_probe "rpm 输出形状不认识 → 判没装上" \
        rhel "$WANT_PKG" absent "$(printf 'nginx-devel is not a package\n')"

    step "高危腿选点口径:夹具 kind 必须是 container(既无内建回滚点也无执行器凭据)"
    # Choosing package is a relapse of core#141: the agent has its executor, so
    # the high-risk intent would really be dispatched (measured: apt/dnf ran).
    # The single decision source is the SDK's objectmodel.AdmitsHighRisk; the
    # driver holds no second table -- this only pins the fixture's kind.
    if grep -qE '"kind"[[:space:]]*:[[:space:]]*"container"' "$FIXTURES/plan-high-container.json"; then
        ok "高危夹具 kind=container(无内建回滚点/无执行器凭据)"
    else
        bad "高危夹具不是 container —— 高危腿会真的下发(见 core#141)"
    fi
    # Sentinel: the driver itself must never again contain a real-package
    # fixture (the kernel package really exists in RHEL repos and would really be
    # installed; it is not a safe "guaranteed failure" choice). The pattern is
    # split into two pieces -- writing the whole string here would make the
    # sentinel match its own line and stay red forever.
    local banned_pkg="kernel""-core"
    if grep -qF "$banned_pkg" "$HERE/agent-e2e.sh"; then
        bad "驱动里不得再出现内核包高危夹具(会真装内核包)"
    else
        ok "驱动里没有内核包高危夹具"
    fi
    # The fixture is right but the render path reverts to package: neither check above catches it, so render once for real and verify.
    local hi_rendered
    hi_rendered="$(render_high_plan "selftest-node-a:supported")"
    assert_jq "渲染出的高危 Plan:intent kind=container、单台目标机、高危" \
        '.intents[0].kind == "container" and .blast_radius.max_risk == "high" and (.machines | length) == 1 and .blast_radius.count == 1' \
        "$hi_rendered"

    step "负对照:说谎的 agent(控制面报 complete,目标机上并没有装上)"
    local lying='{"plan_id":"selftest","status":"complete","results":[{"node_id":"n1","outcome":"success","result":"success","tx_id":"tx-n1","message":""}]}'
    if low_risk_verdict "$lying" ubuntu "$WANT_PKG" \
        "$(printf 'dpkg-query: no packages found matching nginx\n')"; then
        bad "Plan complete + 目标机无此包,判定却通过 —— 独立核实形同虚设"
    else
        ok "Plan complete 但目标机无此包 → 判定不通过(applyStub 的教训已钉住)"
    fi
    if low_risk_verdict "$lying" ubuntu "$WANT_PKG" \
        "$(printf 'install ok installed\n1.24.0-2\n')"; then
        ok "正对照:Plan complete + 目标机确证已装 → 判定通过"
    else
        bad "正对照失败:目标机确证已装却判不通过"
    fi

    step "生成的 Plan 过真校验器(空注册表 ⇒ 只应在\"节点未注册\"处停)"
    local host_bin tmp plan rc err
    if ! host_bin="$(build_host_bin)"; then
        bad "构建 daedalus-host 失败(先 just go-build)"
        return
    fi
    tmp="$(mktemp -d)"
    plan="$(render_low_plan "$WANT_PKG" "selftest-node-a:supported" "selftest-node-b:experimental")"
    printf '%s' "$plan" > "$tmp/low.json"
    rc=0
    err="$(DAEDALUS_FLEET_DIR="$tmp/fleet" "$host_bin" plan submit "$tmp/low.json" 2>&1 >/dev/null)" || rc=$?
    if [ "$rc" -ne 0 ] && [[ "$err" == *"未注册"* ]]; then
        ok "生成的低危 Plan 通过 Plan 校验(在\"节点未注册\"处才停,说明结构合法)"
    else
        bad "生成的低危 Plan 未按预期被拒(rc=$rc, stderr=$err)"
    fi
    # Counter-proof: corrupt the blast radius and the validator must reject -- otherwise the previous check only passed by accident.
    "$JQ" '.blast_radius.count = 99' "$tmp/low.json" > "$tmp/bad.json"
    rc=0
    err="$(DAEDALUS_FLEET_DIR="$tmp/fleet" "$host_bin" plan submit "$tmp/bad.json" 2>&1 >/dev/null)" || rc=$?
    if [[ "$err" == *"校验失败"* ]]; then
        ok "反证:改坏 blast_radius.count 后校验器确实拒(说明上一条不是空过)"
    else
        bad "反证失败:坏 Plan 未被校验器拒(rc=$rc, stderr=$err)"
    fi
    # The high-risk leg's Plan now comes whole from the fixture (intent without
    # spec, kind_breakdown container, a different shape from the low-risk one), so
    # run it through the validator separately: a corrupted fixture should turn
    # red here, not surface an unintelligible error at real-machine submit.
    render_high_plan "selftest-node-a:supported" > "$tmp/high.json"
    rc=0
    err="$(DAEDALUS_FLEET_DIR="$tmp/fleet" "$host_bin" plan submit "$tmp/high.json" 2>&1 >/dev/null)" || rc=$?
    if [ "$rc" -ne 0 ] && [[ "$err" == *"未注册"* ]]; then
        ok "高危腿渲染出的 Plan 通过 Plan 校验(同样只在\"节点未注册\"处停)"
    else
        bad "高危腿渲染出的 Plan 未按预期被拒(rc=$rc, stderr=$err)"
    fi
    rm -rf "$tmp"
}
