#!/usr/bin/env bash
# shellcheck shell=bash
# Target-machine helpers for tests/fleet/agent-e2e.sh: os-release and agent id
# probes, tarball resolution, install and independent package verification.
# Sourced by the main script; moved verbatim from agent-e2e.sh.
# ------------------------------------------------------------- 目标机侧 ----

# os_field <os-release 全文> <字段名>:取 /etc/os-release 的某个字段。
os_field() {
    printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -1 | tr -d '"'
}

# remote_os_release <ssh>:读目标机的 /etc/os-release(原文,进证据文件)。
remote_os_release() {
    "$SSH" -n "$1" 'cat /etc/os-release' 2>/dev/null
}

# remote_agent_id <ssh>:agent 的身份来自它自己的配置(install.sh 的 postinstall
# 写 /etc/daedalus-agent/config.yaml);控制面发起 Register 时用同一个值。
#
# 远端命令整体单引号包住、内部只用双引号,避免嵌套引号被本地 shell 先吃掉一层
# —— 早先那种 `tr -d ' "'` 写法在远端留下一个未闭合的单引号,ssh 直接以 2 退出,
# 又撞上 set -e 把整个矩阵静默打断。
remote_agent_id() {
    "$SSH" -n "$1" 'sudo sed -n "s/^agent_id:[[:space:]]*//p" /etc/daedalus-agent/config.yaml' 2>/dev/null
}

# remote_first_addr <ssh>:目标机第一个非回环 IPv4(可拨地址缺省时的取值)。
remote_first_addr() {
    "$SSH" -n "$1" "hostname -I 2>/dev/null | awk '{print \$1}'" 2>/dev/null
}

# resolve_agent_tarball:决定本轮从哪儿取 agent 出货包,返回 0 则
# AGENT_TARBALL_RESOLVED 是一个可读 tarball 的绝对路径。
#
# 两种来源**二选一**,都缺或都给都算配置错误(退出 1):猜一个来源比直接报错更
# 危险 —— 猜成 release 会拉不出东西,猜成本地包会把开发机上的裸构建当成发布版
# 装上机器,而那正是本改造要退役的做法。
resolve_agent_tarball() {
    local rel="${DAEDALUS_AGENT_RELEASE:-}" tb="${DAEDALUS_AGENT_TARBALL:-}"
    if [ -n "$rel" ] && [ -n "$tb" ]; then
        echo "DAEDALUS_AGENT_RELEASE 与 DAEDALUS_AGENT_TARBALL 只能给一个(两个来源并存无法判断该信谁)" >&2
        return 1
    fi
    if [ -n "$rel" ]; then
        local dir
        dir="$(mktemp -d)"
        if ! AGENT_TARBALL_RESOLVED="$(fetch_agent_release "$rel" "$dir")"; then
            echo "从 release ${rel} 取件失败(见上一条);本地自造包可改走 DAEDALUS_AGENT_TARBALL" >&2
            return 1
        fi
        echo "  取件来源:release ${rel} → ${AGENT_TARBALL_RESOLVED}"
        return 0
    fi
    if [ -n "$tb" ]; then
        if [ ! -r "$tb" ]; then
            echo "DAEDALUS_AGENT_TARBALL 指定的包不可读:${tb}" >&2
            return 1
        fi
        AGENT_TARBALL_RESOLVED="$(cd "$(dirname "$tb")" && pwd)/$(basename "$tb")"
        echo "  取件来源:本地 tarball(开发态旁路,不校验来源、不断言版本)→ ${AGENT_TARBALL_RESOLVED}"
        return 0
    fi
    echo "缺少 agent 取件来源,二选一:" >&2
    echo "  DAEDALUS_AGENT_RELEASE=vX.Y.Z  从 GitHub Release 取件并核对 SHA256SUMS(发布态正路)" >&2
    echo "  DAEDALUS_AGENT_TARBALL=<path>  用本地 tarball(开发态旁路,内含 bin/ 与 scripts/)" >&2
    return 1
}

# install_agent_on <key> <ssh>:把**已解析好的**出货 tarball 送到目标机,解出它
# 自带的 scripts/ 后跑 install.sh(install.sh 以自身所在目录为 SCRIPT_DIR 找同级
# 脚本)。取件来源的解析只在 resolve_agent_tarball 做一次,这里不重复下载。
install_agent_on() {
    local key="$1" alias="$2" tarball="${AGENT_TARBALL_RESOLVED:-}"
    if [ -z "$tarball" ] || [ ! -r "$tarball" ]; then
        echo "  ${key}: 没有可读的 agent 出货 tarball(先跑 resolve_agent_tarball)" >&2
        return 1
    fi
    local work base
    work="/tmp/daedalus-agent-e2e-$$"
    base="$(basename "$tarball")"
    "$SSH" "$alias" "mkdir -p '$work'" || return 1
    "$SSH" "$alias" "cat > '$work/$base'" < "$tarball" || return 1
    "$SSH" "$alias" bash -s -- "$work" "$base" <<'EOS'
set -euo pipefail
work="$1"; base="$2"
mkdir -p "$work"
tar -xzf "$work/$base" -C "$work"
inst="$(find "$work" -maxdepth 3 -type f -name install.sh -path '*/scripts/*' | head -1)"
[ -n "$inst" ] || { echo "tarball 内找不到 scripts/install.sh" >&2; exit 1; }
sudo bash "$inst" "$work/$base"
EOS
}

# assert_pkg_installed_on_target <key> <ssh> <distro> <pkg>:在目标机上跑最小
# 探测,按输出判定,并把**命令原文与原始输出**都打出来(证据文件要原文)。
assert_pkg_installed_on_target() {
    local key="$1" alias="$2" distro="$3" pkg="$4"
    local cmd out rc=0
    cmd="$(pkg_probe_cmd "$distro" "$pkg")"
    out="$("$SSH" -n "$alias" "$cmd" 2>&1)" || rc=$?
    echo "  [独立核实] ${key}: \$ ${cmd}"
    printf '%s\n' "$out" | sed 's/^/    /'
    if pkg_installed_from_output "$distro" "$pkg" "$out"; then
        ok "${key}: 目标机上确证 ${pkg} 已装(独立于控制面/agent 的自我汇报)"
    else
        bad "${key}: 目标机上并未确证 ${pkg} 已装 —— 控制面报 complete 也不能算数"
    fi
}
