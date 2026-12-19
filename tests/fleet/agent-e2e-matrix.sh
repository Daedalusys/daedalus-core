#!/usr/bin/env bash
# shellcheck shell=bash
# Real-machine matrix driver for tests/fleet/agent-e2e.sh: install agents,
# register hosts, run low-risk and high-risk legs and verify on target. Sourced
# by the main script; moved verbatim from agent-e2e.sh.
# -------------------------------------------------------------- 真机矩阵 ----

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
    # 装成功的下标集合:版本断言只对装成功的台子跑,"装失败"与"版本不对"是两种
    # 缺陷,不该混成一条。
    local -a installed=()
    for ((i = 0; i < n; i++)); do
        installed[i]=0
        if install_agent_on "${keys[i]}" "${sshs[i]}"; then
            installed[i]=1
            ok "${keys[i]}: install.sh 退出 0"
            # 单台取不到 agent_id 不该把整个矩阵打断(set -e 下命令替换失败会直接
            # 退出):记成失败继续,让后面的台子照样跑到。
            agent_ids[i]="$(remote_agent_id "${sshs[i]}")" || agent_ids[i]=""
            if [ -z "${agent_ids[i]}" ]; then
                bad "${keys[i]}: install.sh 成功但取不到 agent_id(检查 /etc/daedalus-agent/config.yaml)"
            fi
        else
            bad "${keys[i]}: install.sh 失败"
        fi
    done

    # 版本断言:装完必须能自证"机器上跑的就是这个 tag 的发布产物"。判据是二进制
    # 自己吐的 version(不采信包名、不采信 install.sh 的回显):裸构建只会自报
    # `0.1.0-dev`,拼不出 `commit=`,所以这一条同时钉住"版本对"与"是发布产物"。
    # 单台失败记 bad 而不中断:整轮的价值在于"哪几台不对",不是第一台不对就收工。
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
        # 显式给的 <可拨地址> 可能自带端口(localhost:9471),那就原样用;只有没带
        # 端口的裸地址(含 hostname -I 取回的那类)才补默认端口。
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

    # 节点形态按 node.addr 对齐回主机下标:kind 只用于高危腿选点(见下),快照
    # 能力只进证据输出 —— 准入判定在控制面(objectmodel.AdmitsHighRisk),驱动
    # 不复制那张表。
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
    # node list 里的节点**全部**进低危腿:低危 intent 不因缺回滚点被拒,回滚点
    # 按 intent kind 判是 agent 内部的事,不是低危腿的选点条件。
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

    # 基线闸门:本轮要证明"装上了",所以执行前必须确证**没装**。上一轮留下的包
    # 会让"独立核实已装"变成空过 —— 真机上撞过:nginx 是上一轮装的,本轮明明
    # dirty、tx_id 全空,独立核实照样报 ok。基线不干净的节点不下发,记 FAIL 并
    # 提示换 --package。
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
        # "零目标机的 Plan" 也会报 complete,所以只断 status 是空过:必须断言真的
        # 每台目标机都有一条落地记录,且带非空 tx_id。
        assert_jq "低危 Plan 每条目标机都有落地记录" ".results | length == ${#low_pairs[@]}" "$low_json"
        assert_jq "每条落地记录都有非空 tx_id(事务 id,不等于\"有回滚点\")" \
            'all(.results[]; .tx_id != "")' "$low_json"
        echo "  plan submit(package.set ${WANT_PKG}): $low_json"
        # ★ 不采信上面的 complete:回到每台目标机上,用包管理器独立核实。
        for ((i = 0; i < ${#low_pairs[@]}; i++)); do
            assert_pkg_installed_on_target "${low_keys[i]}" "${low_sshs[i]}" "${low_distros[i]}" "$WANT_PKG"
        done
        rm -f "$planfile"
    fi

    step "高危腿:container(既无内建回滚点也无执行器凭据)→ 期望当场 dirty 且一个 RPC 都不发"
    # 选点口径(不是"回滚点判定表"):从 --hosts 里挑**第一台**已登记、且注册
    # 形态是 agent 的目标机。本驱动只用 node add 注册 agent 形态(render_plan 的
    # machines[].kind 恒为 "agent"),而 agent 节点上 container 既无内建回滚点、
    # 也没有它的执行器凭据 —— 准入由控制面按 objectmodel.AdmitsHighRisk 判。
    # 只命中 1 台(夹具 batching.size=1),避免"第一台失败掩盖后面"。
    #
    # 挑不到就记偏差并停(fail-closed):宁可不打高危,也不猜一台"大概会被拒"的
    # 机器 —— 猜错的代价是把危险动作真的下发出去(core#141)。
    local hi_i="" hi_pair=""
    for ((i = 0; i < n; i++)); do
        if [ -z "${node_kinds[i]}" ]; then
            continue # 不在 node list 里的节点已在低危腿处记为失败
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
        # 零 RPC 的硬判据是目标机 agent 审计链**行数不增长**(与 plan-c 混合腿
        # 同一条取证路径):失败时控制面同样不给 tx_id,所以 tx_id 为空证明不了
        # "没下发"。
        audit_before="$(agent_audit_count "${sshs[hi_i]}" "$SSH" -n)" || audit_before=""
        if [ -z "$audit_before" ]; then
            # 取证通道不通就不提交:没有基线,"零增长"无从证明,空过比记 FAIL 更糟。
            bad "高危腿:读不到 ${keys[hi_i]} 的 agent 审计链行数(零 RPC 无从证明),本轮不下发"
        else
            hfile="$(mktemp)"
            render_high_plan "$hi_pair" > "$hfile"
            high_json="$("$HOST_BIN" plan submit "$hfile")"
            assert_jq "高危腿:plan 当场 dirty" '.status == "dirty"' "$high_json"
            # 文案以控制面实际输出为准:它把 kind 原样插进"…无回滚点…"那句里。
            # 英文 "no rollback point for kind=..." 是 agent 侧**下发之后**的回滚
            # 失败文案,正是这条腿要杜绝的事,不能拿来当断言。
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
