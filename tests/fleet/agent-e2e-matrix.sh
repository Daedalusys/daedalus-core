#!/usr/bin/env bash
# shellcheck shell=bash
# Real-machine matrix driver for tests/fleet/agent-e2e.sh: install agents,
# register hosts, run low-risk and high-risk legs and verify on target. Sourced
# by the main script; moved verbatim from agent-e2e.sh.
# --------------------------------------------------------- real matrix ----

run_matrix() {
    local specs=("$@")
    local n="${#specs[@]}"
    local -a keys=() sshs=() dials=() distros=() vers=() agent_ids=()
    local i spec key part alias addr osrel id ver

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
        distros+=(""); vers+=(""); agent_ids+=("")
    done

    step "被控机基础信息(目标机自己的 /etc/os-release;不采信 agent 自报)"
    for ((i = 0; i < n; i++)); do
        if ! osrel="$(remote_os_release "${sshs[i]}")"; then
            bad "${keys[i]}: ssh ${sshs[i]} 不可达或读不到 /etc/os-release"
            continue
        fi
        id="$(os_field "$osrel" ID)"
        ver="$(os_field "$osrel" VERSION_ID)"
        distros[i]="${id,,}"
        vers[i]="$ver"
        ok "${keys[i]}(${sshs[i]}): ID=${id} VERSION_ID=${ver} PRETTY_NAME=\"$(os_field "$osrel" PRETTY_NAME)\""
        echo "    uname -r: $("$SSH" -n "${sshs[i]}" 'uname -r' 2>/dev/null)"
    done

    step "逐台安装 daedalus-agent(出货 install.sh)"
    echo "  agent 包:${AGENT_TARBALL_RESOLVED}"
    # Indices that installed successfully: the version assertion only runs on
    # them -- "install failed" and "wrong version" are two distinct defects and
    # should not collapse into one.
    local -a installed=()
    for ((i = 0; i < n; i++)); do
        installed[i]=0
        if install_agent_on "${keys[i]}" "${sshs[i]}"; then
            installed[i]=1
            ok "${keys[i]}: install.sh 退出 0"
            # Failing to read agent_id on one host must not abort the whole matrix
            # (under set -e a failed command substitution exits outright): record a
            # failure and continue so later hosts still run.
            agent_ids[i]="$(remote_agent_id "${sshs[i]}")" || agent_ids[i]=""
            if [ -z "${agent_ids[i]}" ]; then
                bad "${keys[i]}: install.sh 成功但取不到 agent_id(检查 /etc/daedalus-agent/config.yaml)"
            fi
        else
            bad "${keys[i]}: install.sh 失败"
        fi
    done

    # Version assertion: after install the host must prove the running binary is
    # this tag's release artifact. The criterion is the version the binary prints
    # itself (not the package name, not install.sh's echo): a bare build only
    # reports `0.1.0-dev` and cannot produce `commit=`, so this pins both "right
    # version" and "release artifact". A single host failure records bad instead
    # of aborting: the value of the run is which hosts are wrong, not stopping
    # at the first.
    step "被控端版本断言(release 模式:须自报 <版本> commit=)"
    if [ -z "${DAEDALUS_AGENT_RELEASE:-}" ]; then
        echo "  跳过:本轮走 DAEDALUS_AGENT_TARBALL 开发态旁路,没有可断言的发布版本"
    else
        local expect="${DAEDALUS_AGENT_RELEASE#v}" checked=0
        for ((i = 0; i < n; i++)); do
            if [ "${installed[i]}" -ne 1 ]; then
                echo "  ${keys[i]}: 安装没成功,版本断言无从谈起(已在上一步记 FAIL)"
                continue
            fi
            checked=$((checked + 1))
            if assert_agent_version "${sshs[i]}" "$expect"; then
                ok "${keys[i]}: 自报版本含 ${expect} commit=(确是 release ${DAEDALUS_AGENT_RELEASE} 的产物)"
            else
                bad "${keys[i]}: 自报版本不是 ${expect} 的发布构建(装错包,或装成了裸构建)"
            fi
        done
        if [ "$checked" -eq 0 ]; then
            bad "没有任何一台装成功,版本断言一台也没跑成"
        fi
    fi

    step "登记被控机(daedalus-host node add)"
    for ((i = 0; i < n; i++)); do
        local addr
        addr="${dials[i]}"
        if [ -z "$addr" ]; then
            addr="$(remote_first_addr "${sshs[i]}")"
        fi
        # An explicitly given <dial-address> may carry a port (localhost:9471), in
        # which case use it as is; only a bare address without a port (including
        # one from hostname -I) gets the default port appended.
        if [[ "$addr" != *:* ]]; then
            addr="${addr}:${AGENT_PORT}"
        fi
        dials[i]="$addr"
        if [ -z "${agent_ids[i]}" ]; then
            bad "${keys[i]}: 取不到 agent_id,跳过登记"
            continue
        fi
        if "$HOST_BIN" node add "${dials[i]}" --agent-id "${agent_ids[i]}" \
            --distro "${distros[i]}" --distro-version "${vers[i]}" --hostname "${sshs[i]}"; then
            ok "${keys[i]}: node add ${dials[i]}(agent_id=${agent_ids[i]})"
        else
            bad "${keys[i]}: node add ${dials[i]} 失败"
        fi
    done

    step "node list 契约"
    local json
    json="$("$HOST_BIN" node list)"
    assert_jq "节点数 = $n" ".nodes | length == $n" "$json"
    assert_jq "每行 support_level ∈ {supported, experimental}" \
        'all(.nodes[]; .support_level == "supported" or .support_level == "experimental")' "$json"
    echo "  node list: $json"

    # Node kinds align back to host index via node.addr: kind is only used to
    # pick the high-risk leg target (below), and snapshot capability only goes
    # into evidence output -- admission is decided in the control plane
    # (objectmodel.AdmitsHighRisk), the driver does not copy that table.
    local -a caps=() node_kinds=()
    for ((i = 0; i < n; i++)); do
        local row
        row="$("$JQ" -r --arg a "${dials[i]}" \
            '[.nodes[] | select(.addr == $a) | "\(.kind) \(.snapshot_capability)"] | first // ""' <<<"$json")"
        node_kinds[i]="${row%% *}"
        caps[i]="${row##* }"
        echo "  node ${keys[i]}: addr=${dials[i]} kind=${node_kinds[i]:-<无此节点>} snapshot_capability=${caps[i]:-<无>}"
    done

    step "低危腿:package.set ${WANT_PKG}(low)→ 目标机独立核实"
    # **All** nodes from node list enter the low-risk leg: a low-risk intent is
    # not rejected for a missing rollback point, and whether a rollback point
    # exists by intent kind is an agent-internal matter, not a selection rule for
    # this leg.
    local -a low_pairs=() low_keys=() low_sshs=() low_distros=()
    local low_json
    for ((i = 0; i < n; i++)); do
        local pair
        pair="$("$JQ" -r --arg a "${dials[i]}" \
            '[.nodes[] | select(.addr == $a) | "\(.node_id):\(.support_level)"] | first // ""' <<<"$json")"
        if [ -z "$pair" ]; then
            bad "${keys[i]}: 不在 node list 里(登记失败?),低危腿跳过该节点"
            continue
        fi
        low_pairs+=("$pair")
        low_keys+=("${keys[i]}"); low_sshs+=("${sshs[i]}"); low_distros+=("${distros[i]}")
    done

    # Baseline gate: this run must prove "installed", so before executing it must
    # confirm **not installed**. A package left by a previous run turns "verified
    # installed independently" into a vacuous pass -- hit on real machines: nginx
    # came from the previous run, this run was dirty with all tx_id empty, yet the
    # independent verification still reported ok. Nodes with an unclean baseline
    # are not dispatched: record FAIL and suggest changing --package.
    local -a base_pairs=() base_keys=() base_sshs=() base_distros=()
    for ((i = 0; i < ${#low_pairs[@]}; i++)); do
        local pre
        pre="$("$SSH" -n "${low_sshs[i]}" "$(pkg_probe_cmd "${low_distros[i]}" "$WANT_PKG")" 2>/dev/null || true)"
        if pkg_installed_from_output "${low_distros[i]}" "$WANT_PKG" "$pre"; then
            bad "${low_keys[i]}: ${WANT_PKG} 执行前就装着(基线不干净),本轮无法证明落地 —— 用 --package 换个未装包"
            continue
        fi
        base_pairs+=("${low_pairs[i]}"); base_keys+=("${low_keys[i]}")
        base_sshs+=("${low_sshs[i]}"); base_distros+=("${low_distros[i]}")
    done
    if [ "${#base_pairs[@]}" -gt 0 ]; then
        low_pairs=("${base_pairs[@]}"); low_keys=("${base_keys[@]}")
        low_sshs=("${base_sshs[@]}"); low_distros=("${base_distros[@]}")
    else
        low_pairs=(); low_keys=(); low_sshs=(); low_distros=()
    fi

    if [ "${#low_pairs[@]}" -eq 0 ]; then
        bad "低危腿没有可执行的节点(未登记,或被基线闸门拦下)"
    else
        local planfile
        planfile="$(mktemp)"
        render_low_plan "$WANT_PKG" ${low_pairs[@]+"${low_pairs[@]}"} > "$planfile"
        low_json="$("$HOST_BIN" plan submit "$planfile")"
        assert_jq "低危 Plan status=complete" '.status == "complete"' "$low_json"
        # A "zero-target Plan" also reports complete, so asserting status alone is
        # vacuous: must assert every target has a landing record with a non-empty
        # tx_id.
        assert_jq "低危 Plan 每条目标机都有落地记录" ".results | length == ${#low_pairs[@]}" "$low_json"
        assert_jq "每条落地记录都有非空 tx_id(事务 id,不等于\"有回滚点\")" \
            'all(.results[]; .tx_id != "")' "$low_json"
        echo "  plan submit(package.set ${WANT_PKG}): $low_json"
        # ★ Do not trust the complete above: go back to each target and verify independently with the package manager.
        for ((i = 0; i < ${#low_pairs[@]}; i++)); do
            assert_pkg_installed_on_target "${low_keys[i]}" "${low_sshs[i]}" "${low_distros[i]}" "$WANT_PKG"
        done
        rm -f "$planfile"
    fi

    step "高危腿:container(既无内建回滚点也无执行器凭据)→ 期望当场 dirty 且一个 RPC 都不发"
    # Selection rule (not a "rollback point table"): pick the **first**
    # registered target from --hosts whose registration kind is agent. This
    # driver only registers agent kind via node add (render_plan's
    # machines[].kind is always "agent"), and on an agent node container has
    # neither a built-in rollback point nor an executor credential -- admission is
    # decided by the control plane via objectmodel.AdmitsHighRisk. Only one target
    # is hit (fixture batching.size=1), avoiding "first failure masks the rest".
    #
    # If none is found, record a deviation and stop (fail-closed): better to skip
    # the high-risk leg than guess a machine that "will probably be rejected" --
    # a wrong guess really dispatches the dangerous action (core#141).
    local hi_i="" hi_pair=""
    for ((i = 0; i < n; i++)); do
        if [ -z "${node_kinds[i]}" ]; then
            continue # nodes absent from node list already failed at the low-risk leg
        fi
        if [ "${node_kinds[i]}" != "agent" ]; then
            echo "  ${keys[i]}: 注册形态是 ${node_kinds[i]}(非 agent),无法确证 container 高危会被拒,跳过"
            continue
        fi
        hi_pair="$("$JQ" -r --arg a "${dials[i]}" \
            '[.nodes[] | select(.addr == $a) | "\(.node_id):\(.support_level)"] | first // ""' <<<"$json")"
        if [ -z "$hi_pair" ]; then
            continue
        fi
        hi_i="$i"
        break
    done
    if [ -z "$hi_pair" ]; then
        bad "没有符合 container 高危夹具口径的节点(需已登记且注册形态为 agent);记为偏差,不下发高危变更"
    else
        local hfile high_json audit_before audit_after
        # Hard criterion for zero RPC is that the target agent's audit chain
        # **line count does not grow** (same evidence path as plan-c's mixed leg):
        # on failure the control plane also gives no tx_id, so an empty tx_id does
        # not prove "not dispatched".
        audit_before="$(agent_audit_count "${sshs[hi_i]}" "$SSH" -n)" || audit_before=""
        if [ -z "$audit_before" ]; then
            # Do not submit when the evidence channel is down: without a baseline, "zero growth" cannot be proven, and a vacuous pass is worse than FAIL.
            bad "高危腿:读不到 ${keys[hi_i]} 的 agent 审计链行数(零 RPC 无从证明),本轮不下发"
        else
            hfile="$(mktemp)"
            render_high_plan "$hi_pair" > "$hfile"
            high_json="$("$HOST_BIN" plan submit "$hfile")"
            assert_jq "高危腿:plan 当场 dirty" '.status == "dirty"' "$high_json"
            # Wording follows the control plane's actual output: it interpolates
            # kind into its "no rollback point ..." message. The English "no
            # rollback point for kind=..." is the agent-side message **after**
            # dispatch, exactly what this leg exists to prevent, so it must not be
            # the assertion.
            assert_jq "高危腿:文案点名无回滚点(container)" \
                'any(.results[]; (.message | contains("无回滚点")) and (.message | contains("container")))' "$high_json"
            audit_after="$(agent_audit_count "${sshs[hi_i]}" "$SSH" -n)" || audit_after=""
            if [ -z "$audit_after" ]; then
                bad "高危腿:提交后读不到 ${keys[hi_i]} 的 agent 审计链行数(零增长无从证明)"
            elif [ "$audit_after" = "$audit_before" ]; then
                ok "高危腿:${keys[hi_i]} 的 agent 审计链 $audit_before → $audit_after 行(零增长 ⇒ 一个 RPC 都没发)"
            else
                bad "高危腿:${keys[hi_i]} 的 agent 审计链从 $audit_before 增到 $audit_after 行 —— 高危 intent 被真下发了"
            fi
            echo "  plan submit(container,high): $high_json"
            rm -f "$hfile"
        fi
    fi
}
