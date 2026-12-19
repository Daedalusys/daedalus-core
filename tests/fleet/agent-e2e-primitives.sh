#!/usr/bin/env bash
# shellcheck shell=bash
# Pure judgement primitives for tests/fleet/agent-e2e.sh (plan complete check,
# package probe command and output parsing, low-risk verdict). Sourced by the
# main script; moved verbatim from agent-e2e.sh.
# ------------------------------------------------------------- 判定原语 ----
#
# 全部是纯函数:不 ssh、不打印、不计数。真机矩阵与 --selftest 走同一份判定
# 代码 —— 自测过的判定就是真跑时用的判定,不存在两套逻辑漂移。

# plan_is_complete <plan-status-json>:控制面回报的 Plan 是否收尾为 complete。
plan_is_complete() {
    printf '%s' "$1" | "$JQ" -e '.status == "complete"' >/dev/null 2>&1
}

# pkg_probe_cmd <distro> <pkg>:目标机上用于**独立**观测包状态的最小命令。
# 按发行版选宿主原生包管理器(Ubuntu/Debian 走 dpkg,其余走 rpm),且只查不装,
# 与 agent 侧声称做了什么完全解耦。
#
# 两处易踩的坑,都在真机上撞过:
#   - dpkg-query 的字段语法是 `${Status}`,不是 rpm 的 `%{Status}`。写错时未装
#     的包会报 "no packages found"(看不出问题),装了之后才原样吐出 `%{Status}`
#     —— 判定因此 fail-closed 地判"没装上",把真装好的机器误报成没装。
#   - rpm/dpkg 的提示语是 gettext 本地化的,zh_CN 宿主上 "package nginx is not
#     installed" 会变成"未安装软件包 nginx"。判定虽对两种文本都 fail-closed,
#     但把输出钉成英文能去掉一整类"换个 locale 就变脸"的不确定性,也让证据文件
#     里的输出可跨宿主比对。
pkg_probe_cmd() {
    local distro="$1" pkg="$2"
    case "$distro" in
        ubuntu|debian)
            printf "LC_ALL=C dpkg-query -W -f='\${Status} \${Version}' %s 2>&1 || true" "$pkg"
            ;;
        *)
            printf 'LC_ALL=C rpm -q %s 2>&1 || true' "$pkg"
            ;;
    esac
}

# pkg_installed_from_output <distro> <pkg> <probe-output>:把观测输出判成
# "确证已装"。dpkg 认 "install ok installed" 这一行;rpm 认首行是
# "<pkg>-<数字>"(rpm -q 命中时的输出形状)。任何缺证(空输出、探测报错、
# 形状不认识)一律判**没装上** —— 与 fail-closed 同向:证不出来就是没装上。
pkg_installed_from_output() {
    local distro="$1" pkg="$2" out="$3"
    case "$distro" in
        ubuntu|debian)
            [[ "$out" == *"install ok installed"* ]]
            return
            ;;
    esac
    local first="${out%%$'\n'*}"
    [[ "$first" == "$pkg"-* ]] || return 1
    local rest="${first#"$pkg"-}"
    [[ "${rest:0:1}" == [0-9] ]]
}

# low_risk_verdict <plan-json> <distro> <pkg> <probe-output>:低危腿的**合取**
# 判定 —— 控制面说 complete **且** 目标机上确证已装。目标机那一侧证不出来
# 时,不论控制面怎么报,判定就是不通过(applyStub 教训的钉子)。
low_risk_verdict() {
    plan_is_complete "$1" || return 1
    pkg_installed_from_output "$2" "$3" "$4"
}

# 高危腿的选点**不再**由本驱动回答"哪个 kind 在这个节点上没有回滚点":那张
# 本地表曾经把 package 判成无回滚点(与控制面相反),于是高危 intent 被真的
# 下发(内核包真被装上过,core#141)。判定唯一事实源在 SDK 的
# objectmodel.AdmitsHighRisk(控制面 internal/fleet 调它),驱动只负责选一台
# 按夹具口径能确证"拒在下发之前"的机器 —— 口径见 run_matrix 的高危腿段。
