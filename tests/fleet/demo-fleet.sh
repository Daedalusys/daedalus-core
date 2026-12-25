#!/usr/bin/env bash
#
# demo-fleet.sh -- one-command cross-machine demo (daedalus-core#294):
# plan submit -> every machine executes -> a failure stops the whole batch and
# no later machine runs.
#
# Two legs, one summary format:
#   --selftest : local leg. No KVM, no network, unprivileged. The fixed 3-node
#                fixture (tests/fleet/fixtures/demo-fleet-low.json: one node
#                lands, one node is unreachable, one node must never run) is
#                driven through the in-process mutual-TLS harness
#                (tests/integration TestFleetDemo_SelfStop).
#   --hosts ... : real leg. Reuses the 4-host heterogeneous matrix helpers of
#                tests/fleet/plan-c-e2e-matrix.sh (the proven plan-c-e2e driver)
#                and submits the fixed "fails mid-way" fixture
#                (tests/fleet/fixtures/demo-fleet-fail.json, failing node in the
#                first batch).
#
# The summary is always taken from the run that just happened (per-machine state,
# the batch it stopped at, versions) -- never from a constant. A failed run prints
# no success summary and exits non-zero.
#
# Every run appends its summary to tests/fleet/EVIDENCE/<date>-demo-fleet.md
# (--evidence-dir <dir> moves it, --no-evidence skips it).
#
# Environment (real leg): DAEDALUS_FLEET_GUEST_ALIASES (fixture machine name ->
# ssh alias), DAEDALUS_FLEET_CLIENT_CERT / _KEY / _CA, DAEDALUS_POLICY_PATH,
# DAEDALUS_FLEET_DIR, DAEDALUS_HOST_BIN, DAEDALUS_DEMO_GIT_STATE (source
# revision recorded in the evidence on a host without a git checkout).
#
# Exit codes: 0 the demo ran and the criteria held; 1 the demo failed (no summary
# printed); 2 usage error.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
FIXTURES="$ROOT/tests/fleet/fixtures"
EVIDENCE_DIR="${DAEDALUS_DEMO_EVIDENCE_DIR:-$ROOT/tests/fleet/EVIDENCE}"
HOST_BIN="${DAEDALUS_HOST_BIN:-$ROOT/bin/daedalus-host}"

# The real leg drives the same four heterogeneous machines as the proven
# plan-c-e2e matrix; the fixture carries exactly these machine names.
FIXTURE_MACHINES=(ubuntu24-a legacy-no-snapshot debian12-a rhel9-a)
# Summary budget from the acceptance criteria (a pasteable one-pager).
SUMMARY_MAX_LINES=40

ok()   { echo "  ok   - $*"; }
bad()  { echo "  FAIL - $*" >&2; }
step() { echo; echo "== $*"; }

# fatal aborts without printing a success summary: a demo that half-ran must not
# look like a demo that passed.
fatal() {
    echo "demo-fleet: $*" >&2
    exit 1
}

assert_jq() {
    local desc="$1" expr="$2" json="$3"
    if echo "$json" | jq -e "$expr" >/dev/null 2>&1; then
        ok "$desc"
    else
        bad "$desc(jq: $expr)"
        echo "    实际输出: $json" >&2
        fatal "断言不成立,不出摘要"
    fi
}

# The matrix helpers (guest ssh probes, node registration, plan rendering) come
# from the proven plan-c-e2e driver: a second implementation of the same matrix
# would drift from the one the evidence was taken with.
# shellcheck source=tests/fleet/lib/agent-audit.sh
. "$ROOT/tests/fleet/lib/agent-audit.sh"
# shellcheck source=tests/fleet/plan-c-e2e-matrix.sh
. "$ROOT/tests/fleet/plan-c-e2e-matrix.sh"

usage() {
    sed -n '3,25p' "${BASH_SOURCE[0]}"
}

# sdk_version: the version constant of the source tree under test. The local
# leg runs the scheduler in-process, so this is the version that actually ran.
sdk_version() {
    local v=""
    if [ -f "$ROOT/../daedalus-sdk/version/version.go" ]; then
        v="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' "$ROOT/../daedalus-sdk/version/version.go" | head -n 1)"
    fi
    printf '%s' "${v:-unknown}"
}

# core_version: the version of the control plane binary that actually runs (the
# host prints it in its usage banner). The SDK constant is the fallback.
core_version() {
    local v=""
    if [ -x "$HOST_BIN" ]; then
        v="$("$HOST_BIN" --help 2>/dev/null |
            sed -n 's/.*(core \([0-9][0-9.]*\)).*/\1/p' | head -n 1)"
    fi
    [ -n "$v" ] || v="$(sdk_version)"
    printf '%s' "$v"
}

# git_state: short commit plus a dirty marker (the working tree may carry
# changes that are not committed yet). DAEDALUS_DEMO_GIT_STATE overrides it for
# a run on a host without a git checkout (the range host receives the binary
# built from this tree, so its evidence must name the same source).
git_state() {
    if [ -n "${DAEDALUS_DEMO_GIT_STATE:-}" ]; then
        printf '%s' "$DAEDALUS_DEMO_GIT_STATE"
        return
    fi
    if ! git -C "$ROOT" rev-parse --short HEAD >/dev/null 2>&1; then
        printf 'unknown'
        return
    fi
    local head dirty=""
    head="$(git -C "$ROOT" rev-parse --short HEAD)"
    if ! git -C "$ROOT" diff --quiet 2>/dev/null; then
        dirty="(dirty)"
    fi
    printf '%s%s' "$head" "$dirty"
}

# assert_summary: the criteria both legs must meet before any summary is
# printed. The demo is only green when the batch really stopped dirty and no
# machine ran after the failing one.
assert_summary() {
    local json="$1"
    assert_jq "status=dirty(整批停住)" '.status == "dirty"' "$json"
    assert_jq "恰好一台失败" \
        '([.matrix[] | select(.state == "failed")] | length) == 1' "$json"
    assert_jq "至少一台没跑(后面的机器一台都没执行)" \
        '([.matrix[] | select(.state == "not_run")] | length) >= 1' "$json"
    assert_jq "失败节点之后 0 次执行" '.after_failed_calls == 0' "$json"
    assert_jq "StoppedAt 指向没跑的那一批" '.stopped_at_batch != null' "$json"
    assert_jq "成功的那台带 tx_id(事务真的落了)" \
        'any(.matrix[]; .state == "success" and .tx_id != "")' "$json"
    assert_jq "没跑的机器一条结果都没有" \
        'all(.matrix[] | select(.state == "not_run"); .outcome == "" and .tx_id == "")' "$json"
}

# pad <text> <width>: pad with spaces to a display width where a CJK character
# counts as two columns (printf's %-Ns counts bytes and misaligns the table).
pad() {
    local s="$1" want="$2" chars bytes width
    chars=${#s}
    bytes="$(LC_ALL=C printf '%s' "$s" | wc -c | tr -d ' ')"
    width=$((chars + (bytes - chars) / 2))
    printf '%s' "$s"
    while [ "$width" -lt "$want" ]; do
        printf ' '
        width=$((width + 1))
    done
}

# render_summary: the one-page summary. Every number comes from the run JSON.
render_summary() {
    local json="$1" leg nmat stopped notrun failed
    leg="$(jq -r '.leg' <<<"$json")"
    nmat="$(jq -r '.matrix | length' <<<"$json")"
    stopped="$(jq -r 'if .stopped_at_batch == null then "无"
                   else "第 \(.stopped_at_batch + 1) 批(index=\(.stopped_at_batch),共 \(.batches | length) 批)" end' <<<"$json")"
    notrun="$(jq -r '[.matrix[] | select(.state == "not_run") | .machine] | join(", ")' <<<"$json")"
    failed="$(jq -r '.failed_node' <<<"$json")"
    local head
    case "$leg" in
        selftest) head="本机腿(进程内 mTLS + 假 agent:无 KVM / 无网络 / 非 root)" ;;
        *)        head="真机腿(${nmat} 台异构 guest)" ;;
    esac
    echo "== Daedalus 跨机 demo — ${head}"
    jq -r '"版本:      core \(.version)    夹具: \(.fixture)",
           "Plan:      id=\(.plan_id)  status=\(.status)  max_risk=\(.max_risk)  批次=\(.batch_plan)(共 \(.batches | length) 批)"' <<<"$json"
    echo "矩阵(${nmat} 台):  机器 | 形态 | OS | 状态 | 结果 | 独立核实"
    local i=0
    while IFS=$'\t' read -r machine kind os state note evidence detail; do
        i=$((i + 1))
        printf '  %d. %s %s %s %s %s %s\n' \
            "$i" "$(pad "$machine" 19)" "$(pad "$kind" 6)" "$(pad "$os" 18)" \
            "$(pad "$state" 6)" "$(pad "$note" 22)" "$evidence"
        if [ -n "$detail" ]; then
            printf '       原因: %s\n' "$detail"
        fi
    done < <(jq -r '.matrix[] |
        [.machine, .kind, .os,
         (if .state == "success" then "成功"
          elif .state == "failed" then "失败"
          else "未执行" end),
         (if .state == "success" then "tx_id=\(.tx_id)"
          elif .state == "failed" then "整批 dirty,停手"
          else .detail end),
         .evidence,
         (if .state == "failed" then .detail else "" end)
        ] | @tsv' <<<"$json")
    echo "失败节点:   ${failed}"
    echo "Plan.status: $(jq -r '.status' <<<"$json")"
    echo "StoppedAt:  ${stopped};该批起没跑的机器: ${notrun}"
    local landing
    landing="$(jq -r '.landing // ""' <<<"$json")"
    if [ -n "$landing" ]; then
        echo "落地核实:  ${landing}"
    fi
    echo "结论:      失败节点之后没有任何机器继续执行(0 台;独立核实见上表「独立核实」列)"
}

# write_evidence: append this run's page to the evidence file. The file is
# created on the first run and every later run appends its own section, so one
# day can hold both legs.
write_evidence() {
    local json="$1" summary="$2" cmdline="$3"
    local date file head
    date="$(date +%F)"
    file="$EVIDENCE_DIR/$date-demo-fleet.md"
    mkdir -p "$EVIDENCE_DIR"
    if [ ! -f "$file" ]; then
        {
            echo "# 跨机 5 分钟 demo 证据 — daedalus-core#294"
            echo
            echo "> **状态**:本文件由 \`tests/fleet/demo-fleet.sh\` 每次运行追加:摘要取自当次运行"
            echo "> (机器状态 / 停在第几批 / 版本),不是固定文案。跑失败的运行不写成功摘要。"
            echo
            echo "> **驱动**:\`tests/fleet/demo-fleet.sh\` @ \`daedalus-core\` \`$(git_state)\`"
            echo "> **控制面版本**:core $(jq -r '.version' <<<"$json")(\`$(jq -r '.leg' <<<"$json")\` 腿)"
        } > "$file"
    fi
    {
        echo
        echo "---"
        echo
        echo "## 运行: $(date +'%F %T %Z') — $(jq -r '.leg' <<<"$json")"
        echo
        echo "### 执行主机"
        echo
        echo "- 主机: $(hostname -f 2>/dev/null || hostname)"
        echo "- 驱动源码: \`tests/fleet/demo-fleet.sh\` @ \`daedalus-core\` \`$(git_state)\`"
        echo
        echo "### 命令原文"
        echo
        echo '```bash'
        echo "$cmdline"
        echo '```'
        echo
        echo "### 摘要(≤ ${SUMMARY_MAX_LINES} 行,当次运行取数)"
        echo
        echo '```'
        echo "$summary"
        echo '```'
        echo
        echo "### 矩阵(当次运行取数)"
        echo
        echo "| # | 夹具机器 | node_id | 形态 | OS | 状态 | 结果 | tx_id | 独立核实 |"
        echo "| --- | --- | --- | --- | --- | --- | --- | --- | --- |"
        jq -r '.matrix | to_entries[] |
            "| \(.key + 1) | \(.value.machine) | \(.value.node_id) | \(.value.kind) | \(.value.os) | \(.value.state) | \(.value.outcome // "-")/\(.value.result // "-") | \(if .value.tx_id == "" then "-" else .value.tx_id end) | \(.value.evidence) |"' <<<"$json"
        echo
        echo "### 诚实边界"
        echo
        case "$(jq -r '.leg' <<<"$json")" in
            selftest)
                echo "- 本机腿是**进程内假 agent**(loopback mTLS):证明的是控制面编排口径"
                echo "  (半路失败整批停 / 后续机器 0 次调用),**不含真机落地**。"
                echo "- 假 agent 不做包管理:tx_id 是 harness 造的,不代表真机装上了什么。"
                echo "- 真机腿见同日文件里的 \`真机腿\` 小节(或另一次运行)。"
                ;;
            *)
                echo "- 被控端版本以各机 \`node list\` 自报为准;摘要里的 OS 来自各机"
                echo "  \`/etc/os-release\` 原文。"
                echo "- 「失败节点之后没有任何机器继续执行」由**各机 agent 审计链行数**独立核实"
                echo "  (审计链零增长 = 没有 RPC 到达),不只信控制面自述。"
                echo "- 本次矩阵用的是已有 KVM 靶场;起机/装 agent 是前置步骤,不在本命令内。"
                ;;
        esac
    } >> "$file"
    echo "  证据已落盘: $file"
}

# ------------------------------------------------------------- selftest leg ----

run_selftest_leg() {
    step "本机腿:进程内 mTLS + 假 agent(固定 3 节点夹具)"
    local out raw
    if ! out="$(cd "$ROOT" && go test ./tests/integration/ -run TestFleetDemo -count=1 -v 2>&1)"; then
        printf '%s\n' "$out" >&2
        fatal "本机腿 go test 未通过(上面是原始输出)"
    fi
    raw="$(sed -n 's/.*DEMO_FLEET_SUMMARY=//p' <<<"$out" | tail -n 1)"
    if [ -z "$raw" ]; then
        printf '%s\n' "$out" >&2
        fatal "本机腿没有产出 DEMO_FLEET_SUMMARY"
    fi
    if ! jq -e . >/dev/null <<<"$raw"; then
        fatal "本机腿摘要不是合法 JSON"
    fi
    assert_summary "$raw"
    SUMMARY_JSON="$raw"
}

# -------------------------------------------------------------- machine leg ----

# os_of <fixture machine>: the guest's own OS name (os-release), used for the
# matrix. Not the name we registered with -- the machine's own words.
os_of() {
    local name="$1" out
    out="$(guest_exec "$name" '. /etc/os-release 2>/dev/null && echo "${PRETTY_NAME:-${NAME:-unknown}}"' 2>/dev/null || true)"
    printf '%s' "${out%%$'\n'*}"
}

# refresh_pkg_index <fixture machine>: make the target's package manager able
# to resolve the demo package. A freshly booted guest has no usable index, and
# the agent's package executor does not refresh it -- apt then fails with exit
# 100 and the demo would measure a broken target instead of the control plane.
refresh_pkg_index() {
    local name="$1" cmd
    case "$name" in
        ubuntu24*|debian12*) cmd='sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq' ;;
        rhel9*|centos*|legacy-no-snapshot) cmd='sudo dnf -y -q makecache' ;;
        *) echo "refresh_pkg_index: 未知发行版 $name" >&2; return 1 ;;
    esac
    guest_exec "$name" "$cmd" >/dev/null 2>&1
}

# landing_fact <fixture machine>: the package manager's own view of the demo
# package. The control plane saying "success" is not evidence -- the target's
# package manager is.
landing_fact() {
    local name="$1" out
    out="$(guest_exec "$name" \
        'dpkg-query -W -f="\${Version}" nginx 2>/dev/null || rpm -q nginx 2>/dev/null' 2>/dev/null || true)"
    printf '%s' "${out%%$'\n'*}"
}

run_machine_leg() {
    local -a hosts=("$@")
    step "真机腿:前置检查"
    if [ ! -x "$HOST_BIN" ]; then
        fatal "找不到 daedalus-host 二进制($HOST_BIN);先 just go-build,或用 DAEDALUS_HOST_BIN 指定。"
    fi
    if [ -z "${DAEDALUS_POLICY_PATH:-}" ] && [ "${DAEDALUS_POLICY_MODE:-}" != "development" ] &&
        [ ! -f /opt/daedalus/shared/policy.toml ]; then
        fatal "策略文件找不到(DAEDALUS_POLICY_PATH 未设,镜像里也没有 /opt/daedalus/shared/policy.toml);policy fail-closed 会直接拒启。"
    fi
    local name pair found
    for name in "${FIXTURE_MACHINES[@]}"; do
        found=0
        for pair in "${hosts[@]}"; do
            if [ "${pair%%=*}" = "$name" ]; then found=1; break; fi
        done
        [ "$found" = 1 ] || fatal "--hosts 少了 $name(真机腿要 4 台异构矩阵)"
        [ -n "$(guest_alias "$name")" ] ||
            fatal "$name 没有 ssh 别名(设 DAEDALUS_FLEET_GUEST_ALIASES);核实通道不通就不算绿"
    done

    step "登记 4 台被控机(node add → Register)"
    register_hosts "${hosts[@]}"
    for name in "${FIXTURE_MACHINES[@]}"; do
        [ -n "${NODE_IDS[$name]:-}" ] || fatal "登记 $name 失败(没有 node_id)"
    done

    step "失败节点登记成 atomic(高危 intent 无回滚点 → 下发前就拒,0 次 RPC)"
    register_atomic "legacy-no-snapshot" "${ADDRS[legacy-no-snapshot]}" ||
        fatal "把 legacy-no-snapshot 登记成 atomic 失败"

    step "基线:目标机包索引可用 + 清掉 ok 机上的 nginx(否则这次安装是空过,tx_id 不算数)"
    refresh_pkg_index "ubuntu24-a" || fatal "刷新 ubuntu24-a 的包索引失败(目标机没准备好)"
    reset_nginx_baseline "ubuntu24-a" || fatal "清理 ubuntu24-a 的 nginx 基线失败"

    step "基线:各机 agent 审计链行数(独立核实通道:没增长 = 没有 RPC 到达)"
    local -A audit_before=() audit_after=() os_map=()
    for name in "${FIXTURE_MACHINES[@]}"; do
        local n
        n="$(guest_audit_count "$name")"
        [ -n "$n" ] || fatal "读不到 $name 的 agent 审计链行数(核实通道不通)"
        audit_before["$name"]="$n"
        os_map["$name"]="$(os_of "$name")"
    done

    step "提交固定夹具(失败节点落在第一批)"
    local tmp
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' RETURN
    if ! render_plan "$FIXTURES/demo-fleet-fail.json" "$tmp/plan.json"; then
        fatal "渲染固定夹具失败"
    fi
    local plan_json
    if ! plan_json="$("$HOST_BIN" plan submit "$tmp/plan.json")"; then
        fatal "plan submit 失败(控制面报错)"
    fi
    ok "plan submit 已返回"

    step "收尾:各机 agent 审计链行数(与基线对比)"
    for name in "${FIXTURE_MACHINES[@]}"; do
        local n
        n="$(guest_audit_count "$name")"
        [ -n "$n" ] || fatal "读不到 $name 的 agent 审计链行数(核实通道不通)"
        audit_after["$name"]="$n"
    done

    step "独立核实:目标机包管理器实况(控制面说成功不算数)"
    local landing
    landing="$(landing_fact "ubuntu24-a")"
    if [ -z "$landing" ]; then
        fatal "控制面说成功,但 ubuntu24-a 的包管理器里没有 nginx —— 不算绿"
    fi
    ok "ubuntu24-a 上 nginx 实况 = $landing"

    step "装配摘要(取自当次运行结果)"
    local nodes_json
    nodes_json="$("$HOST_BIN" node list)" || fatal "node list 失败"
    local ab_json aa_json os_json
    ab_json="$(for k in "${!audit_before[@]}"; do jq -cn --arg k "$k" --argjson v "${audit_before[$k]}" '{($k):$v}'; done | jq -s 'add')"
    aa_json="$(for k in "${!audit_after[@]}"; do jq -cn --arg k "$k" --argjson v "${audit_after[$k]}" '{($k):$v}'; done | jq -s 'add')"
    os_json="$(for k in "${!os_map[@]}"; do jq -cn --arg k "$k" --arg v "${os_map[$k]}" '{($k):$v}'; done | jq -s 'add')"
    local batch_plan
    batch_plan="$(jq -r '"\(.batching.strategy)/size=\(.batching.size)"' "$tmp/plan.json")"

    SUMMARY_JSON="$(jq -n \
        --argjson plan "$plan_json" \
        --argjson nodes "$nodes_json" \
        --argjson map "$NODE_ID_MAP" \
        --argjson ab "$ab_json" \
        --argjson aa "$aa_json" \
        --argjson os "$os_json" \
        --arg version "$(core_version)" \
        --arg batch_plan "$batch_plan" \
        --arg landing "ubuntu24-a 上 nginx 实况 = $landing(包管理器 dpkg/rpm 实读)" '
        def byid: map({key: .node_id, value: .}) | from_entries;
        def inv: to_entries | map({key: .value, value: .key}) | from_entries;
        ($nodes | (.nodes // .) | byid) as $nmap
        | ($map | inv) as $inv
        | ($plan) as $p
        | ([ $p.batches[].node_ids[] ]) as $order
        | ([ $p.results[] ]) as $res
        | ( $order | map(
              . as $id
              | ( $res | map(select(.node_id == $id)) | .[0] ) as $r
              | ( $nmap[$id] // {} ) as $n
              | ( $inv[$id] // $id ) as $mach
              | {
                  machine: $mach,
                  node_id: $id,
                  kind: ($n.kind // ""),
                  os: ($os[$mach] // ""),
                  state: (if $r == null then "not_run"
                           elif $r.outcome == "success" and $r.tx_id != "" then "success"
                           else "failed" end),
                  outcome: ($r.outcome // ""),
                  result: ($r.result // ""),
                  tx_id: ($r.tx_id // ""),
                  detail: (if $r == null then "整批 dirty 停手(未下发)" else ($r.message // "") end),
                  evidence: ("审计链 \($ab[$mach] // "?")→\($aa[$mach] // "?")(+\((($aa[$mach] // "0") | tonumber) - (($ab[$mach] // "0") | tonumber)))")
                }
            ) ) as $rows
        | ( $rows | map(.state) | index("failed") ) as $fidx
        | {
            leg: "machine",
            version: $version,
            fixture: "tests/fleet/fixtures/demo-fleet-fail.json",
            plan_id: $p.plan_id,
            status: $p.status,
            max_risk: $p.max_risk,
            batch_plan: $batch_plan,
            batches: $p.batches,
            matrix: $rows,
            failed_node: ( if $fidx == null then "" else $rows[$fidx].machine end ),
            stopped_at_batch: ( [ $p.batches[] | . as $b
                                  | select(any($b.node_ids[]; . as $id
                                        | any($rows[]; .node_id == $id and .state == "not_run")))
                                  | .index ] | if length == 0 then null else min end ),
            not_run: ( [ $rows[] | select(.state == "not_run") | .machine ] ),
            landing: $landing,
            after_failed_calls: ( if $fidx == null then -1
                                  else ([ $rows[($fidx + 1):][] | select(.state != "not_run") ] | length) end )
          }
        ')"

    assert_summary "$SUMMARY_JSON"
}

# ------------------------------------------------------------------- main ----

mode=""
hosts=()
write_evidence_page=1
cmdline="tests/fleet/demo-fleet.sh $*"
while [ $# -gt 0 ]; do
    case "$1" in
        --selftest) mode=selftest ;;
        --hosts)
            mode=machine
            shift
            while [ $# -gt 0 ] && [[ "$1" != --* ]]; do hosts+=("$1"); shift; done
            continue
            ;;
        --evidence-dir)
            shift
            [ $# -gt 0 ] || { echo "--evidence-dir 需要目录参数" >&2; exit 2; }
            EVIDENCE_DIR="$1"
            ;;
        --no-evidence) write_evidence_page=0 ;;
        -h|--help) usage; exit 0 ;;
        *) echo "未知参数:$1" >&2; usage >&2; exit 2 ;;
    esac
    shift
done

case "$mode" in
    selftest) run_selftest_leg ;;
    machine)
        if [ "${#hosts[@]}" -eq 0 ]; then
            echo "用法:tests/fleet/demo-fleet.sh --hosts name=addr [name=addr ...]" >&2
            exit 2
        fi
        run_machine_leg "${hosts[@]}"
        ;;
    *)
        usage >&2
        exit 2
        ;;
esac

SUMMARY="$(render_summary "$SUMMARY_JSON")"
lines="$(printf '%s\n' "$SUMMARY" | wc -l)"
if [ "$lines" -gt "$SUMMARY_MAX_LINES" ]; then
    fatal "摘要 $lines 行,超过 $SUMMARY_MAX_LINES 行上限"
fi
printf '%s\n' "$SUMMARY"

if [ "$write_evidence_page" = 1 ]; then
    write_evidence "$SUMMARY_JSON" "$SUMMARY" "$cmdline"
fi

echo "FLEET_DEMO_EXIT=0"
