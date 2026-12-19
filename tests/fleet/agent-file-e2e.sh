#!/usr/bin/env bash
#
# Agent-side real-machine acceptance driver for file intents (same shape as agent-e2e.sh, but only file kind).
#
# Why a separate driver: agent-e2e.sh only runs package. Spec §7 requires file intent
# on **ext4 and xfs** once each, and the file-specific criterion is "the file on the
# target really has byte-exact content and the right mode" -- completely unlike package's
# "the package manager says installed", so putting both in one script would dilute both.
#
# Same judgement discipline as agent-e2e.sh: **trust no control-plane / agent self-report**
# (plan submit status / result / tx_id do not count); trust only filesystem facts measured
# on the target (existence / sha256 / mode / raw content).
#
# Usage:
#   tests/fleet/agent-file-e2e.sh --hosts ubuntu=<ssh-alias>[@<dial-address>] [debian12=... rhel9=...]
#       Real matrix: node add per host -> build file Plan -> plan submit -> verify content /
#       mode independently. Three legs:
#         1. ext4 host: low-risk path /tmp/daedalus-e2e-file.conf
#         2. xfs  host: low-risk path /tmp/daedalus-e2e-file.conf
#         3. ext4 host: high-risk path /etc/daedalus-e2e.conf (declared low, judged high at
#            runtime by the table; file has a built-in single-file snapshot on agent nodes, so
#            it should be admitted)
#       Requires:
#         - control-plane mTLS client credentials: DAEDALUS_FLEET_CLIENT_CERT / _KEY / DAEDALUS_FLEET_CA
#         - target has daedalus-agent installed and the control plane can dial its forwarder
#         - target is ssh-reachable (for independent verification and agent_id read)
#
# Exit codes: 0 all assertions pass; non-zero means some assertion failed (printed per line).
#
# Evidence: after a real-machine run fill observations truthfully into tests/fleet/EVIDENCE/<date>-agent-file-e2e.md; hide nothing.

set -euo pipefail
# -E lets the ERR clue enter function bodies: without it an unexpected failure
# inside a function would **silently abort** the run (hit once on a real machine:
# probing a non-existent file, the log stopped mid-way with no clue).
set -E

# A real-machine driver fears "silent abort": under set -e any unexpected failure
# ends the run with a partial log. Leave an ERR clue naming the failing line.
trap 'echo "agent-file-e2e: 第 $LINENO 行意外失败(exit=$?)" >&2' ERR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
HOST_BIN="${DAEDALUS_HOST_BIN:-$ROOT/bin/daedalus-host}"
SSH="${DAEDALUS_SSH:-ssh}"
JQ="${DAEDALUS_JQ:-jq}"
AGENT_PORT="${DAEDALUS_AGENT_PORT:-9443}"
# Low-risk leg landing path (each of the two hosts writes its own, with different contents).
LOW_TARGET="/tmp/daedalus-e2e-file.conf"
# High-risk path leg: writes only this file and deletes it afterwards.
HIGH_TARGET="/etc/daedalus-e2e.conf"
# Expected mode for a newly created file (agent's file executor chmods explicitly, independent of umask).
WANT_MODE="644"
POLICY_FILE="$ROOT/files/system/opt/daedalus/shared/policy.toml"

# Judge risk with the repo's real policy.toml instead of built-in defaults -- the
# decision table is the single source of truth. Do not override an explicit DAEDALUS_POLICY_PATH.
if [ -z "${DAEDALUS_POLICY_PATH:-}" ] && [ -r "$POLICY_FILE" ]; then
    export DAEDALUS_POLICY_PATH="$POLICY_FILE"
fi

pass=0
fail=0

ok()   { echo "  ok   - $*"; pass=$((pass + 1)); }
bad()  { echo "  FAIL - $*" >&2; fail=$((fail + 1)); }
step() { echo; echo "== $*"; }

# ------------------------------------------------------------- target facts ----

# os_field <full os-release> <field>: read one field of /etc/os-release.
os_field() {
    printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -1 | tr -d '"'
}

# remote_os_release <ssh>: read the target's /etc/os-release (verbatim, into the evidence file).
remote_os_release() {
    "$SSH" -n "$1" 'cat /etc/os-release' 2>/dev/null
}

# remote_fs_type <ssh>: target root filesystem type (ext4 / xfs ...).
# Spec §7 requires file intent on both ext4 and xfs, so legs are split by
# filesystem, not by distro.
remote_fs_type() {
    "$SSH" -n "$1" "df -T / 2>/dev/null | awk 'NR==2 {print \$2}'" 2>/dev/null || true
}

# remote_agent_id <ssh>: agent identity comes from its own config (install.sh postinstall
# writes /etc/daedalus-agent/config.yaml); the control plane uses the same value when issuing Register.
remote_agent_id() {
    "$SSH" -n "$1" 'sudo sed -n "s/^agent_id:[[:space:]]*//p" /etc/daedalus-agent/config.yaml' 2>/dev/null
}

# remote_first_addr <ssh>: target's first non-loopback IPv4 (value when dial address is omitted).
remote_first_addr() {
    "$SSH" -n "$1" "hostname -I 2>/dev/null | awk '{print \$1}'" 2>/dev/null || true
}

# remote_file_stat <ssh> <path>: mode / size / type of a file on the target.
# Unreadable is unreadable (output carries the original error), never guessed --
# hence the trailing `|| true`: probing a "file absent" is a **normal** step of
# this driver and must not abort the round as an unexpected failure.
remote_file_stat() {
    "$SSH" -n "$1" "sudo stat -c '%a %s %F' '$2' 2>&1" 2>&1 || true
}

# remote_file_sha <ssh> <path>: sha256 of a file on the target (byte-level criterion).
remote_file_sha() {
    "$SSH" -n "$1" "sudo sha256sum '$2' 2>&1 | cut -d' ' -f1" 2>&1 || true
}

# remote_file_raw <ssh> <path>: raw content of a file on the target (cat -A shows
# line ends as $, so extra trailing newlines / tabs are visible).
remote_file_raw() {
    "$SSH" -n "$1" "sudo cat -A '$2' 2>&1" 2>&1 || true
}

# remote_remove <ssh> <path>: delete files this driver wrote (cleanup).
remote_remove() {
    "$SSH" -n "$1" "sudo rm -f '$2' 2>&1; echo rc=\$?" 2>&1 || true
}

# ------------------------------------------------------------- Plan render ----

# render_file_plan <plan-id> <node_id> <support_level> <target> <content>
#
# Same shape as tests/fleet/fixtures/plan-low-nginx.json, with the intent switched
# to file kind: spec holds only content (the agent's file executor validates with
# DisallowUnknownFields, one extra key rejects the whole intent). expected_diff is
# empty: file kind overwrites wholesale, no diff baseline to compare. risk_class
# always declares low -- the high-risk path leg's **actual** risk is computed by
# the control plane's table from the path prefix (the stricter of declared and
# judged), declaring low is not a bypass.
render_file_plan() {
    local plan_id="$1" node_id="$2" level="$3" target="$4" content="$5"
    "$JQ" -n --arg id "$plan_id" --arg nid "$node_id" --arg lv "$level" \
        --arg target "$target" --arg content "$content" '{
            id: $id,
            intents: [{
                kind: "file",
                target: $target,
                spec: {content: $content},
                expected_diff: "",
                risk_class: "low"
            }],
            machines: [{machine_id: $nid, kind: "agent", support_level: $lv}],
            batching: {strategy: "count", size: 1},
            blast_radius: {
                count: 1,
                kind_breakdown: {file: 1},
                max_downtime_ns: 30000000000,
                max_risk: "low"
            }
        }'
}

# expect_sha <content>: sha256 of the expected content (computed locally, same algorithm as sha256sum on the target).
expect_sha() {
    printf '%s' "$1" | sha256sum | cut -d' ' -f1
}

# ----------------------------------------------------- one leg's full check ----

# run_file_leg <key> <ssh-alias> <node_id> <support_level> <target> <content> <expected-mode|"-">
#
# All criteria are on the target side: exists / is a regular file / sha256 matches
# byte for byte / mode matches. plan submit's return is only printed as context,
# not used for judgement.
run_file_leg() {
    local key="$1" alias="$2" node_id="$3" level="$4" target="$5" content="$6" want_mode="$7"
    local planfile plan_json stat_out sha_out raw_out want_sha got_mode got_sha got_type rc=0

    echo "  [腿] ${key}: target=${target} content=$(printf '%s' "$content" | od -c | head -1 | sed 's/^0000000 //')"
    want_sha="$(expect_sha "$content")"

# Baseline: is this file present on the target right now (this driver only writes its own test path).
    stat_out="$(remote_file_stat "$alias" "$target")"
    echo "    [基线] \$ sudo stat -c '%a %s %F' ${target}"
    printf '%s\n' "$stat_out" | sed 's/^/      /'
    if [[ "$stat_out" =~ ^[0-7]+[[:space:]]+[0-9]+[[:space:]]+regular ]]; then
        echo "    [基线] 已存在(上一轮残留),本腿会整体覆盖"
    else
        echo "    [基线] 不存在"
    fi

    planfile="$(mktemp)"
    render_file_plan "agent-file-e2e-${key}" "$node_id" "$level" "$target" "$content" > "$planfile"
    echo "    [计划] $(cat "$planfile")"
    plan_json="$("$HOST_BIN" plan submit "$planfile" 2>&1)" || rc=$?
    echo "    [控制面自报(exit=${rc},不作判据)] ${plan_json}"
    rm -f "$planfile"

# ★ Independent verification: read the file back on the target, trust nothing from the status above.
    stat_out="$(remote_file_stat "$alias" "$target")"
    sha_out="$(remote_file_sha "$alias" "$target")"
    raw_out="$(remote_file_raw "$alias" "$target")"
    echo "    [独立核实] \$ sudo stat -c '%a %s %F' ${target}"
    printf '%s\n' "$stat_out" | sed 's/^/      /'
    echo "    [独立核实] \$ sudo sha256sum ${target}"
    printf '%s\n' "$sha_out" | sed 's/^/      /'
    echo "    [独立核实] \$ sudo cat -A ${target}"
    printf '%s\n' "$raw_out" | sed 's/^/      /'

    got_mode="$(printf '%s' "$stat_out" | awk '{print $1}')"
    got_sha="$(printf '%s' "$sha_out" | head -1 | awk '{print $1}')"

    if [[ ! "$stat_out" =~ ^[0-7]+[[:space:]]+[0-9]+[[:space:]]+regular ]]; then
        bad "${key}: 目标机上 ${target} 不是普通文件(stat: ${stat_out})"
        return
    fi
    ok "${key}: 目标机上 ${target} 存在且是普通文件"
    if [ "$got_sha" = "$want_sha" ]; then
        ok "${key}: 目标机上 ${target} 内容逐字节相符(sha256 ${got_sha})"
    else
        bad "${key}: 目标机上 ${target} 内容不符(期望 sha256 ${want_sha},实际 ${got_sha})"
    fi
    if [ "$want_mode" = "-" ]; then
        echo "  info - ${key}: ${target} mode=${got_mode}(本腿只判存在与内容)"
    elif [ "$got_mode" = "$want_mode" ]; then
        ok "${key}: 目标机上 ${target} mode=${got_mode}"
    else
        bad "${key}: 目标机上 ${target} mode 不符(期望 ${want_mode},实际 ${got_mode})"
    fi
}

# --------------------------------------------------------------- matrix ----

run_matrix() {
    local specs=("$@") n="${#specs[@]}"
    local -a keys=() sshs=() dials=() distros=() vers=() fs_types=() agent_ids=() node_ids=() levels=()
    local i spec key part alias addr osrel id ver
    local ext4_content xfs_content etc_content

    for ((i = 0; i < n; i++)); do
        spec="${specs[i]}"
        key="${spec%%=*}"
        part="${spec#*=}"
        if [ "$key" = "$spec" ] || [ -z "$part" ]; then
            echo "主机规格需为 <key>=<ssh别名>[@<可拨地址>]:$spec" >&2
            exit 2
        fi
        alias="${part%%@*}"
        addr=""
        if [[ "$part" == *@* ]]; then
            addr="${part##*@}"
        fi
        keys+=("$key"); sshs+=("$alias"); dials+=("$addr")
        distros+=(""); vers+=(""); fs_types+=(""); agent_ids+=(""); node_ids+=(""); levels+=("")
    done

    step "被控机基础信息(目标机自己的 /etc/os-release 与根文件系统类型)"
    for ((i = 0; i < n; i++)); do
        if ! osrel="$(remote_os_release "${sshs[i]}")"; then
            bad "${keys[i]}: ssh ${sshs[i]} 不可达或读不到 /etc/os-release"
            continue
        fi
        id="$(os_field "$osrel" ID)"
        ver="$(os_field "$osrel" VERSION_ID)"
        distros[i]="${id,,}"
        vers[i]="$ver"
        fs_types[i]="$(remote_fs_type "${sshs[i]}")"
        ok "${keys[i]}(${sshs[i]}): ID=${id} VERSION_ID=${ver} 根文件系统=${fs_types[i]:-<未知>}"
    done

    step "登记被控机(daedalus-host node add → 拿 node_id)"
    local json
    for ((i = 0; i < n; i++)); do
        addr="${dials[i]}"
        if [ -z "$addr" ]; then
            addr="$(remote_first_addr "${sshs[i]}")"
        fi
        if [[ "$addr" != *:* ]]; then
            addr="${addr}:${AGENT_PORT}"
        fi
        dials[i]="$addr"
        agent_ids[i]="$(remote_agent_id "${sshs[i]}")" || agent_ids[i]=""
        if [ -z "${agent_ids[i]}" ]; then
            bad "${keys[i]}: 取不到 agent_id(检查 /etc/daedalus-agent/config.yaml),跳过登记"
            continue
        fi
        json="$("$HOST_BIN" node add "$addr" --agent-id "${agent_ids[i]}" \
            --distro "${distros[i]}" --distro-version "${vers[i]}" --hostname "${sshs[i]}" 2>&1)" || {
            bad "${keys[i]}: node add ${addr} 失败: ${json}"
            continue
        }
        node_ids[i]="$(printf '%s' "$json" | "$JQ" -r '.node.node_id // empty')"
        levels[i]="$(printf '%s' "$json" | "$JQ" -r '.node.support_level // "supported"')"
        if [ -z "${node_ids[i]}" ]; then
            bad "${keys[i]}: node add 回了但取不到 node_id: ${json}"
            continue
        fi
        ok "${keys[i]}: node add ${addr}(agent_id=${agent_ids[i]}) → node_id=${node_ids[i]} support_level=${levels[i]}"
        echo "    node add: ${json}"
    done

    step "选腿:ext4 与 xfs 各一条低危腿"
    local -i ext4_i=-1 xfs_i=-1
    for ((i = 0; i < n; i++)); do
        [ -z "${node_ids[i]}" ] && continue
        if [ "${fs_types[i]}" = "ext4" ] && [ "$ext4_i" -lt 0 ]; then ext4_i="$i"; fi
        if [ "${fs_types[i]}" = "xfs" ] && [ "$xfs_i" -lt 0 ]; then xfs_i="$i"; fi
    done
    if [ "$ext4_i" -lt 0 ]; then
        bad "没有 ext4 宿主,低危腿(spec §7 要求 ext4 与 xfs 各跑一次)无法执行"
    fi
    if [ "$xfs_i" -lt 0 ]; then
        bad "没有 xfs 宿主,低危腿(spec §7 要求 ext4 与 xfs 各跑一次)无法执行"
    fi

    if [ "$ext4_i" -ge 0 ]; then
        # Content carries a trailing newline and it **must really land in the file**
        # -- command substitution eats trailing newlines, so assign with $'...'
        # concatenation, not $(printf ...).
        ext4_content=$'e2e-file-'"${sshs[$ext4_i]}"$'\n'
        run_file_leg "ext4-${keys[$ext4_i]}" "${sshs[$ext4_i]}" "${node_ids[$ext4_i]}" \
            "${levels[$ext4_i]}" "$LOW_TARGET" "$ext4_content" "$WANT_MODE"
    fi
    if [ "$xfs_i" -ge 0 ]; then
        xfs_content=$'e2e-file-'"${sshs[$xfs_i]}"$'\n'
        run_file_leg "xfs-${keys[$xfs_i]}" "${sshs[$xfs_i]}" "${node_ids[$xfs_i]}" \
            "${levels[$xfs_i]}" "$LOW_TARGET" "$xfs_content" "$WANT_MODE"
    fi

    step "高危路径腿:${HIGH_TARGET}(file 在 agent 节点上有内建单文件快照,应放行)"
    if [ "$ext4_i" -lt 0 ]; then
        bad "没有可用的 ext4 宿主,高危路径腿无法执行"
    else
        etc_content=$'e2e-file-etc\n'
        run_file_leg "etc-${keys[$ext4_i]}" "${sshs[$ext4_i]}" "${node_ids[$ext4_i]}" \
            "${levels[$ext4_i]}" "$HIGH_TARGET" "$etc_content" "-"
    fi

    step "收尾:删掉本驱动写下的文件(高危路径那条必须删)"
    for ((i = 0; i < n; i++)); do
        [ -z "${node_ids[i]}" ] && continue
        echo "  ${keys[i]}: \$ sudo rm -f ${HIGH_TARGET} → $(remote_remove "${sshs[i]}" "$HIGH_TARGET")"
        echo "  ${keys[i]}: \$ sudo rm -f ${LOW_TARGET} → $(remote_remove "${sshs[i]}" "$LOW_TARGET")"
    done
}

# ------------------------------------------------------------------ main ----

mode=""
hosts=()
while [ $# -gt 0 ]; do
    case "$1" in
        --hosts)
            mode="matrix"
            shift
            while [ $# -gt 0 ] && [[ "$1" != --* ]]; do hosts+=("$1"); shift; done
            continue
            ;;
        -h|--help) sed -n '2,30p' "${BASH_SOURCE[0]}"; exit 0 ;;
        *) echo "未知参数:$1" >&2; exit 2 ;;
    esac
    shift
done

case "$mode" in
    matrix)
        if [ "${#hosts[@]}" -eq 0 ]; then
            echo "用法:tests/fleet/agent-file-e2e.sh --hosts key=<ssh别名>[@<可拨地址>] ..." >&2
            exit 2
        fi
        if [ ! -x "$HOST_BIN" ]; then
            echo "找不到 daedalus-host 二进制($HOST_BIN);先 just go-build,或用 DAEDALUS_HOST_BIN 指定。" >&2
            exit 2
        fi
        for v in DAEDALUS_FLEET_CLIENT_CERT DAEDALUS_FLEET_CLIENT_KEY DAEDALUS_FLEET_CA; do
            if [ -z "${!v:-}" ]; then
                echo "缺少控制面 mTLS 客户端凭证:$v" >&2
                exit 2
            fi
        done
        # Fleet root: use the caller's if given (differs from agent-e2e.sh's "fresh
        # root per matrix" -- this driver appends nodes on demand and reusing one root
        # makes comparison easier); otherwise create a temporary one.
        if [ -z "${DAEDALUS_FLEET_DIR:-}" ]; then
            DAEDALUS_FLEET_DIR="$(mktemp -d)"
        fi
        export DAEDALUS_FLEET_DIR
        echo "fleet 根目录:$DAEDALUS_FLEET_DIR"
        run_matrix "${hosts[@]}"
        ;;
    *)
        sed -n '2,30p' "${BASH_SOURCE[0]}"
        exit 2
        ;;
esac

# After summarising, this is no longer an "unexpected failure": clear the ERR clue so a normal non-zero exit is not reported as an anomaly.
trap - ERR
echo
echo "agent-file-e2e: $pass 通过 / $fail 失败"
[ "$fail" -eq 0 ]
