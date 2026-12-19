#!/usr/bin/env bash
# shellcheck shell=bash
# Target-machine helpers for tests/fleet/agent-e2e.sh: os-release and agent id
# probes, tarball resolution, install and independent package verification.
# Sourced by the main script; moved verbatim from agent-e2e.sh.
# ------------------------------------------------------------- target side ----

# os_field <full os-release> <field>: read one field of /etc/os-release.
os_field() {
    printf '%s\n' "$1" | sed -n "s/^$2=//p" | head -1 | tr -d '"'
}

# remote_os_release <ssh>: read the target's /etc/os-release (verbatim, into the evidence file).
remote_os_release() {
    "$SSH" -n "$1" 'cat /etc/os-release' 2>/dev/null
}

# remote_agent_id <ssh>: the agent identity comes from its own config (install.sh's
# postinstall writes /etc/daedalus-agent/config.yaml); the control plane sends
# the same value when it issues Register.
#
# Wrap the whole remote command in single quotes and use only double quotes
# inside, so the local shell cannot consume one quoting layer -- the earlier
# `tr -d ' "'` form left an unclosed single quote on the remote side, ssh exited
# 2, and set -e silently aborted the whole matrix.
remote_agent_id() {
    "$SSH" -n "$1" 'sudo sed -n "s/^agent_id:[[:space:]]*//p" /etc/daedalus-agent/config.yaml' 2>/dev/null
}

# remote_first_addr <ssh>: the target's first non-loopback IPv4 (value when no dial address is given).
remote_first_addr() {
    "$SSH" -n "$1" "hostname -I 2>/dev/null | awk '{print \$1}'" 2>/dev/null
}

# resolve_agent_tarball: decide where this run fetches the agent shipping
# tarball; on return 0, AGENT_TARBALL_RESOLVED holds the absolute path of a
# readable tarball.
#
# The two sources are **mutually exclusive**; missing both or giving both is a
# config error (exit 1): guessing a source is more dangerous than failing --
# guessing release pulls nothing, guessing the local package installs a bare
# build from the dev box as if it were a release, which is exactly the practice
# this change retires.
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

# install_agent_on <key> <ssh>: ship the **already resolved** tarball to the
# target, extract its bundled scripts/ and run install.sh (install.sh uses its
# own directory as SCRIPT_DIR to find sibling scripts). Source resolution happens
# only once in resolve_agent_tarball; no re-download here.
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

# assert_pkg_installed_on_target <key> <ssh> <distro> <pkg>: run the minimal
# probe on the target, judge by output, and print **the exact command and raw
# output** (the evidence file needs verbatim text).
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
