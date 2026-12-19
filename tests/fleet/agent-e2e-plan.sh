#!/usr/bin/env bash
# shellcheck shell=bash
# Plan fixture rendering for tests/fleet/agent-e2e.sh. Sourced by the main
# script; moved verbatim from agent-e2e.sh.
# ------------------------------------------------------------ Plan 生成 ----

# render_machines <node_id:support_level>...:Plan 的 machines 数组。
#
# machine_id 必须等于注册表里的 node_id。agent 侧 Register 返回的 node_id 是
# "<agent_id>-<随机后缀>",不是 node add 时给的 agent_id,所以静态夹具里的
# machine_id 在真机上对不上 —— 必须按 node list 的实测值现场生成。注册形态恒为
# agent:本驱动只用 node add 注册 agent 形态。
render_machines() {
    local machines="[]" m
    for m in "$@"; do
        machines="$(printf '%s' "$machines" | "$JQ" --arg nid "${m%%:*}" --arg lv "${m##*:}" \
            '. + [{machine_id: $nid, kind: "agent", support_level: $lv}]')"
    done
    printf '%s' "$machines"
}

# render_low_plan <pkg> <node_id:support_level>...:低危腿的 Plan。
render_low_plan() {
    local pkg="$1"; shift
    render_plan "agent-e2e-low" low "$pkg" "$@"
}

# render_high_plan <node_id:support_level>...:高危腿的 Plan。
#
# intents 与 blast_radius 原样取夹具 fixtures/plan-high-container.json,只把
# machines 换成本轮 node list 的实测值。
#
# 为什么 kind 是 container:它既没有内建回滚点、agent 侧也没有它的执行器凭据,
# 所以控制面在**下发之前**就拒,目标机一个 RPC 都收不到。旧实现拼的是
# package + 内核包(自带执行器,高危会被真的执行),core#141 的真机日志
# 就是 agent 真去 apt 装内核包。
render_high_plan() {
    local fixture="$FIXTURES/plan-high-container.json" machines n
    machines="$(render_machines "$@")"
    n="$(printf '%s' "$machines" | "$JQ" 'length')"
    "$JQ" --argjson machines "$machines" --argjson n "$n" --arg id "agent-e2e-high" '
        .id = $id
        | .machines = $machines
        | .blast_radius.count = $n' "$fixture"
}

# render_plan <plan-id> <risk> <target> <node_id:support_level>...
render_plan() {
    local plan_id="$1" risk="$2" target="$3"; shift 3
    local machines n
    machines="$(render_machines "$@")"
    n="$(printf '%s' "$machines" | "$JQ" 'length')"
    "$JQ" -n --argjson machines "$machines" --arg id "$plan_id" \
        --arg risk "$risk" --arg target "$target" --argjson n "$n" '{
            id: $id,
            intents: [{
                kind: "package",
                target: $target,
                spec: {desired_state: "present"},
                expected_diff: ("+ " + $target + " (present)"),
                risk_class: $risk
            }],
            machines: $machines,
            batching: {strategy: "count", size: 1},
            blast_radius: {
                count: $n,
                kind_breakdown: {package: 1},
                max_downtime_ns: 30000000000,
                max_risk: $risk
            }
        }'
}
