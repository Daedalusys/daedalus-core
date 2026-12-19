#!/usr/bin/env bash
# Thin "bounded + retry" wrapper around network calls: net_retry is the only public interface.
#
# Why: the real-machine leg's image pull and digest queries used to have no budget, so one hung
# request ate the whole leg's job timeout; cutting a slow-but-succeeding pull with a short timeout
# never finishes it (measured: one 2.25 GB pull took 42 minutes to succeed while 6 KVM guests
# competed for the host). So: bounded, yet with retry room -- wide per-attempt budget, few attempts, never "short timeout + infinite retries".
#
# Usage: net_retry <per-attempt-budget-seconds> <max-attempts> <command...>
#   Each attempt is wrapped by timeout <budget>; a failure (including timeout's 124) prints one
#   diagnostic to stderr and retries after 2 s; success returns 0 at once; exhausted attempts return the last exit code; bad args return 2.
#
# The retry loop is driven by rc, so this file deliberately omits set -e.
set -uo pipefail

# Plain decimal positive integer only (an empty string, units or signs are all invalid: they skew the arithmetic comparison silently).
_net_retry_uint() {
    case "${1:-}" in
        ''|*[!0-9]*) return 1 ;;
    esac
    return 0
}

# Default budgets per use case (overridable via env). Pull wide, save medium, inspect narrow.
# The pull ceiling must fit the slow-but-succeeding case: 2400s x 2 = at most 80 minutes,
# still far below the real-machine leg's 180-minute job budget.
NET_PULL_TIMEOUT="${DAEDALUS_NET_PULL_TIMEOUT:-2400}"
NET_PULL_ATTEMPTS="${DAEDALUS_NET_PULL_ATTEMPTS:-2}"
NET_SAVE_TIMEOUT="${DAEDALUS_NET_SAVE_TIMEOUT:-900}"
NET_SAVE_ATTEMPTS="${DAEDALUS_NET_SAVE_ATTEMPTS:-2}"
NET_INSPECT_TIMEOUT="${DAEDALUS_NET_INSPECT_TIMEOUT:-60}"
NET_INSPECT_ATTEMPTS="${DAEDALUS_NET_INSPECT_ATTEMPTS:-3}"

# Total ceiling for call sites that allow only one outer attempt (see artifact-fingerprint.sh: the
# existing self-test there pins podman pull to exactly 1 call): per-attempt budget x attempts,
# the same total time ceiling as "multiple attempts". A broken env value falls back to the default 2400 x 2.
if _net_retry_uint "$NET_PULL_TIMEOUT" && _net_retry_uint "$NET_PULL_ATTEMPTS"; then
    NET_PULL_TOTAL_TIMEOUT=$(( NET_PULL_TIMEOUT * NET_PULL_ATTEMPTS ))
else
    NET_PULL_TOTAL_TIMEOUT=4800
fi

# Single attempt. External commands go through timeout -- that is the real hard budget.
# A shell function cannot be exec'd by timeout (a function is not on PATH, so timeout would run a
# same-named binary instead, bypassing the stub and executing the real command); only the self-test
# stubs have this shape and they run in place. They hold no hanging call, so the budget is meaningless there.
_net_retry_once() {
    local budget="$1"
    shift
    case "$(type -t -- "${1:-}" 2>/dev/null)" in
        function|builtin) "$@" ;;
        *)                timeout "$budget" "$@" ;;
    esac
}

net_retry() {
    if [ "$#" -lt 3 ]; then
        printf 'net_retry: 用法: net_retry <单次预算秒> <最多尝试次数> <命令...>(收到 %d 个参数)\n' "$#" >&2
        return 2
    fi
    local budget="$1" attempts="$2"
    shift 2
    if ! _net_retry_uint "$budget" || [ "$budget" -lt 1 ]; then
        printf 'net_retry: 单次预算必须是正整数(收到 %s)\n' "$budget" >&2
        return 2
    fi
    if ! _net_retry_uint "$attempts" || [ "$attempts" -lt 1 ]; then
        printf 'net_retry: 尝试次数必须是正整数(收到 %s)\n' "$attempts" >&2
        return 2
    fi

    local n=1 rc=0
    while [ "$n" -le "$attempts" ]; do
        rc=0
        _net_retry_once "$budget" "$@" || rc=$?
        if [ "$rc" -eq 0 ]; then
            return 0
        fi
        if [ "$n" -ge "$attempts" ]; then
            printf 'net_retry: %s 连续失败 %d 次,放弃(最后 rc=%d)\n' "$*" "$attempts" "$rc" >&2
            return "$rc"
        fi
        printf 'net_retry: %s 第 %d 次失败(rc=%d),2 秒后重试\n' "$*" "$n" "$rc" >&2
        sleep 2
        n=$((n + 1))
    done
    return "$rc"
}
