#!/usr/bin/env bash
# SSH hostfwd port resolution and occupancy probe for the KVM gate.
#
# A port conflict and "the artifact failed to boot" are different things: the former keeps qemu
# from starting and falls back to QEMU_EXITED, so the investigator first suspects a broken qcow2. Conflicts must be reported explicitly before qemu starts.

# ssh_port_resolve <default> -- resolve the final port; invalid values fail fast instead of silently falling back.
ssh_port_resolve() {
    local default="$1" raw="${VERIFY_SSH_PORT:-}"
    if [ -z "$raw" ]; then
        printf '%s\n' "$default"
        return 0
    fi
    if ! [[ "$raw" =~ ^[0-9]+$ ]] || [ "$raw" -lt 1 ] || [ "$raw" -gt 65535 ]; then
        echo "ERROR: VERIFY_SSH_PORT='$raw' 非法(须为 1..65535 的整数)" >&2
        return 2
    fi
    printf '%s\n' "$raw"
}

# ssh_port_guard <port> -- probe whether the port is already taken before starting qemu.
# Taken -> print the occupier (raw ss output) and return 3; probe capability missing -> WARN and return 0
# (degrade rather than silently skip: the log must record "no conflict check this time").
ssh_port_guard() {
    local port="$1" hit
    if ! command -v ss >/dev/null 2>&1; then
        echo "WARN: 找不到 ss,跳过 hostfwd 端口 $port 的占用探测(若 qemu 起不来请先看端口)" >&2
        return 0
    fi
    hit="$(ss -ltnp "sport = :$port" 2>/dev/null | sed -n '2,$p')"
    if [ -n "$hit" ]; then
        echo "ERROR: hostfwd 端口 $port 已被占用,本门禁未启动 qemu(这不是产物问题)" >&2
        echo "       占用者: $hit" >&2
        echo "       处置: 释放该端口,或设 VERIFY_SSH_PORT=<空闲端口> 重跑" >&2
        return 3
    fi
    return 0
}
