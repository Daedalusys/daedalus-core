#!/usr/bin/env bash
# shellcheck shell=bash
# --selftest leg for tests/fleet/plan-c-e2e.sh: fixture shape assertions and
# the in-process mTLS/Scheduler integration test. Sourced by the main script;
# moved verbatim from plan-c-e2e.sh.
# ---------------------------------------------------------------- selftest ----

run_selftest() {
    step "夹具结构(每份 Plan 必须能被 objectmodel.Plan 解进并通过校验)"
    for f in plan-low-nginx.json plan-high-kernel.json plan-high-container.json \
             plan-version-mismatch.json plan-mixed-atomic-agent.json \
             plan-landing-critical.json; do
        if [ -f "$FIXTURES/$f" ]; then
            ok "夹具存在:$f"
        else
            bad "夹具缺失:$f"
        fi
    done
    # Shape assertions: low-risk fixture 3 machines / low; high-risk fixture includes 1 experimental target / high.
    assert_jq "低危夹具:machines 3 台且 max_risk=low" \
        '.blast_radius.max_risk == "low" and (.machines | length) == 3 and (.intents | length) == 1 and .batching.strategy == "count"' \
        "$(cat "$FIXTURES/plan-low-nginx.json")"
    # Plan intents are global (one intent set for all machines), declaring a
    # version "all three satisfy" is impossible -- Ubuntu 24.04 is 1.24.0, Debian
    # 12 is 1.22.1, RHEL 9 is 1.20.1. The low-risk leg therefore carries no
    # version demand (after criterion C a declared version must really match).
    assert_jq "低危夹具不带版本诉求(否则必有一台如实失败)" \
        '(.intents[0] | has("spec") | not) and (.intents[0].expected_diff | contains("1.24.0") | not)' \
        "$(cat "$FIXTURES/plan-low-nginx.json")"
    assert_jq "口径 C 夹具:单台、低危、声明必然不满足的版本 9.9.9" \
        '(.machines | length) == 1 and .intents[0].kind == "package" and .intents[0].target == "nginx" and .intents[0].spec.version == "9.9.9" and .intents[0].risk_class == "low" and .blast_radius.count == 1 and .blast_radius.max_risk == "low" and .blast_radius.kind_breakdown.package == 1' \
        "$(cat "$FIXTURES/plan-version-mismatch.json")"
    assert_jq "混合夹具:agent 在前 atomic 在后、size=1、高危 package 且不带版本" \
        '.intents[0].kind == "package" and (.intents[0] | has("spec") | not) and .intents[0].risk_class == "high" and (.machines | length) == 2 and .machines[0].kind == "agent" and .machines[1].kind == "atomic" and .batching.strategy == "count" and .batching.size == 1 and .blast_radius.count == 2 and .blast_radius.max_risk == "high" and .blast_radius.kind_breakdown.package == 1' \
        "$(cat "$FIXTURES/plan-mixed-atomic-agent.json")"
    assert_jq "高危夹具:max_risk=high 且含 legacy-no-snapshot 目标机" \
        '.blast_radius.max_risk == "high" and ([.machines[].machine_id] | index("legacy-no-snapshot")) != null and (.intents[0].target == "kernel-core")' \
        "$(cat "$FIXTURES/plan-high-kernel.json")"
    assert_jq "container 高危夹具:既无内建回滚点也无执行器凭据,是 RF1 的落点" \
        '.intents[0].kind == "container" and .blast_radius.max_risk == "high" and .blast_radius.kind_breakdown.container == 1' \
        "$(cat "$FIXTURES/plan-high-container.json")"
    # The landing-check leg wants "control plane judges low, agent rejects": the
    # fixture itself must declare low and carry no version demand (a version would
    # mix the failure cause into criterion C); desired_state=latest ensures an
    # installed package still reaches upgrade (otherwise present+installed is a
    # no-op and the agent never runs the landing check).
    assert_jq "落点体检夹具:单台、低危、desired_state=latest(已装也会走到 upgrade)" \
        '(.machines | length) == 1 and .intents[0].kind == "package" and .intents[0].spec.desired_state == "latest" and (.intents[0].spec | has("version") | not) and .intents[0].risk_class == "low" and .blast_radius.count == 1 and .blast_radius.max_risk == "low"' \
        "$(cat "$FIXTURES/plan-landing-critical.json")"

    step "端到端判据(真 mTLS + 真 Scheduler + 真夹具;loopback,不需要真机)"
    export GOMODCACHE="${GOMODCACHE:-/tmp/opencode/go-modcache}"
    export TMPDIR="${TMPDIR:-/tmp/opencode}"
    if (cd "$ROOT" && go test ./tests/integration/ -run TestFleetE2E -count=1 -v 2>&1 | sed 's/^/  /'); then
        ok "TestFleetE2E_*:低危跑完(complete + 每台有 tx_id)+ 高危遇无回滚点当场 dirty 且文案点名 snapshot"
    else
        bad "TestFleetE2E_* 未通过"
    fi

    step "运行期渲染:夹具按 agent 自报的 node_id 提交(不等机器名)"
    local tmp
    tmp="$(mktemp -d)"
    export NODE_ID_MAP='{"ubuntu24-a":"n-u24","debian12-a":"n-d12","rhel9-a":"n-r9","legacy-no-snapshot":"n-nosnap"}'
    if render_plan "$FIXTURES/plan-low-nginx.json" "$tmp/low.json"; then
        assert_jq "低危夹具三台都换成 node_id" \
            '([.machines[].machine_id] == ["n-u24","n-d12","n-r9"])' "$(cat "$tmp/low.json")"
    else
        bad "render_plan 低危夹具失败"
    fi
    if render_plan "$FIXTURES/plan-high-kernel.json" "$tmp/high.json" n-nosnap; then
        assert_jq "高危夹具把无回滚点排第一批,台数不变" \
            '.machines[0].machine_id == "n-nosnap" and (.machines|length) == 2' "$(cat "$tmp/high.json")"
    else
        bad "render_plan 高危夹具失败"
    fi
    if render_plan "$FIXTURES/plan-version-mismatch.json" "$tmp/version.json"; then
        assert_jq "口径 C 夹具换成 node_id 且版本诉求原样保留" \
            '.machines[0].machine_id == "n-u24" and .intents[0].spec.version == "9.9.9"' \
            "$(cat "$tmp/version.json")"
    else
        bad "render_plan 口径 C 夹具失败"
    fi
    if render_plan "$FIXTURES/plan-mixed-atomic-agent.json" "$tmp/mixed.json"; then
        # Order is the premise of this leg: first the agent host really lands, then
        # the atomic host stops; rendering only changes machine_id and must not
        # reorder -- reordering invalidates the assertions.
        assert_jq "混合夹具渲染后仍是 agent 在前、atomic 在后" \
            '.machines[0].machine_id == "n-u24" and .machines[1].machine_id == "n-nosnap" and (.machines|length) == 2' \
            "$(cat "$tmp/mixed.json")"
    else
        bad "render_plan 混合夹具失败"
    fi
    export NODE_ID_MAP='{"ubuntu24-a":"n-u24"}'
    if render_plan "$FIXTURES/plan-low-nginx.json" "$tmp/bad.json" 2>/dev/null; then
        bad "反证:映射不全时 render_plan 必须拒"
    else
        ok "反证:映射不全时 render_plan 拒绝提交"
    fi

    export NODE_ID_MAP='{"ubuntu24-a":"n-u24","legacy-no-snapshot":"n-nosnap"}'
    if render_plan "$FIXTURES/plan-high-kernel.json" "$tmp/nope.json" n-absent 2>/dev/null; then
        bad "反证:首批机器不在夹具里时必须拒(否则批次顺序守卫静默失效)"
    else
        ok "反证:首批机器不在夹具里时 render_plan 拒绝"
    fi

    step "目标机别名:夹具机器名 → ssh 主机别名(独立核实用)"
    export DAEDALUS_FLEET_GUEST_ALIASES='ubuntu24-a=vmu legacy-no-snapshot=vmc'
    if [ "$(guest_alias ubuntu24-a)" = "vmu" ] && [ "$(guest_alias legacy-no-snapshot)" = "vmc" ]; then
        ok "别名映射按空白分隔解析(ubuntu24-a→vmu / legacy-no-snapshot→vmc)"
    else
        bad "别名映射解析不对:got $(guest_alias ubuntu24-a) / $(guest_alias legacy-no-snapshot)"
    fi
    if [ -z "$(guest_alias debian12-a)" ]; then
        ok "未登记的机器名解析为空(调用方据此判 FAIL,不静默跳过核实)"
    else
        bad "未登记的机器名不该解析出别名:got $(guest_alias debian12-a)"
    fi
    unset DAEDALUS_FLEET_GUEST_ALIASES

    step "失败路径:控制面报错时逐条记 FAIL,不整轮中断"
    local stub before
    stub="$tmp/stub-host"
    cat > "$stub" <<'STUB'
#!/usr/bin/env bash
# Stub control plane: only used to test the driver's own failure paths, connects to no real host
sub="$1"; shift
case "$sub" in
  node)
    case "$1" in
      add)
        shift; id=""
        while [ $# -gt 0 ]; do [ "$1" = "--agent-id" ] && id="$2"; shift; done
        printf '{"node":{"node_id":"n-%s"}}\n' "$id"
        ;;
      list) echo '{"nodes":[]}' ;;
    esac
    ;;
  plan)
    case "$1" in
      submit)
        if [ "${STUB_SUBMIT_FAIL:-}" = 1 ]; then
            echo "plan submit: 桩故意失败" >&2
            exit 1
        fi
        echo '{"plan_id":"p1","status":"complete","results":[{"node_id":"n-u24","tx_id":"tx-1"}]}'
        ;;
      advance) echo "${STUB_ADVANCE_JSON:-{\}}" ;;
    esac
    ;;
esac
STUB
    chmod +x "$stub"

    out="$( ( export STUB_SUBMIT_FAIL=1; HOST_BIN="$stub"
            submit_and_check "$tmp/plan.json" complete 'true'
          ) 2>&1)"
    case "$out" in
        *"plan submit 失败"*) ok "plan submit 失败 → 记 1 条 FAIL 并继续(不整轮中断)" ;;
        *) bad "plan submit 失败未按预期记 FAIL: $out" ;;
    esac

    out="$( ( LAST_PLAN_JSON=""
            HOST_BIN="$stub" run_recovery_skip n-nosnap "$tmp/adv.json"
          ) 2>&1)"
    case "$out" in
        *"高危腿未提交"*) ok "高危腿未提交时,人审恢复步直接记 FAIL 而不是拿旧 Plan 演练" ;;
        *) bad "高危腿未提交时未按预期 FAIL: $out" ;;
    esac

    out="$( ( LAST_PLAN_JSON='{"plan_id":"p1","status":"dirty"}'
            export HOST_BIN="$stub"
            export STUB_ADVANCE_JSON='{"batches":[{"index":0,"node_ids":["n-u24"]}],"results":[{"node_id":"n-nosnap","message":"skipped-by-human: x"}]}'
            run_recovery_skip n-nosnap "$tmp/adv.json"
          ) 2>&1)"
    if [ "$(grep -c '^  bad' <<<"$out")" -eq 0 ] && [ "$(grep -c '^  ok' <<<"$out")" -eq 4 ]; then
        ok "高危腿已提交时,--skip 三条断言全过(含剩余批次只剩另一台)"
    else
        bad "safe path 断言不全绿: $out"
    fi
    rm -rf "$tmp"
}
