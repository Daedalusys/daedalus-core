#!/usr/bin/env bash
# shellcheck shell=bash
# Plan fixture rendering for tests/fleet/agent-e2e.sh. Sourced by the main
# script; moved verbatim from agent-e2e.sh.
# ------------------------------------------------------------- Plan render ----

# render_machines <node_id:support_level>...: the Plan's machines array.
#
# machine_id must equal the node_id in the registry. The node_id returned by the
# agent's Register is "<agent_id>-<random suffix>", not the agent_id given at
# node add, so machine_id in static fixtures never matches a real host -- it must
# be generated on the spot from the measured node list. Registration kind is
# always agent: this driver only registers the agent kind via node add.
render_machines() {
    local machines="[]" m
    for m in "$@"; do
        machines="$(printf '%s' "$machines" | "$JQ" --arg nid "${m%%:*}" --arg lv "${m##*:}" \
            '. + [{machine_id: $nid, kind: "agent", support_level: $lv}]')"
    done
    printf '%s' "$machines"
}

# render_low_plan <pkg> <node_id:support_level>...: the low-risk leg's Plan.
render_low_plan() {
    local pkg="$1"; shift
    render_plan "agent-e2e-low" low "$pkg" "$@"
}

# render_high_plan <node_id:support_level>...: the high-risk leg's Plan.
#
# intents and blast_radius are taken verbatim from the fixture
# fixtures/plan-high-container.json; only machines are replaced with this run's
# measured node list.
#
# Why kind is container: it has no built-in rollback point and the agent has no
# executor credential for it, so the control plane rejects **before dispatch**
# and the target receives not a single RPC. The old implementation built
# package + a kernel package (which has an executor, so high risk was really
# executed); core#141's real-machine log shows the agent really running apt on
# the kernel package.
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
