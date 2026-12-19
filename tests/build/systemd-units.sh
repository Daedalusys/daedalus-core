#!/usr/bin/env bash
# systemd unit static gate: reject **parse-level** errors in units/drop-ins.
#
# Parse-level = systemd cannot understand a key name or value, e.g.:
#   - a SystemCallFilter negation prefix in the middle of a list -> "Failed to parse system call, ignoring"
#   - a key in the wrong section (e.g. ConditionPathExists in [Service]) -> "Unknown key name ... in section"
#   - an invalid enum value (e.g. ProtectProc=no; valid values are only noaccess/invisible/ptraceable/default)
#     -> "Failed to parse /proc/ protection mode, ignoring: no"
#
# "Command ... is not executable" is deliberately not checked: plugin binaries do not exist
# in the source tree, so in CI that warning is always true for every unit and carries zero
# signal. ExecStart path/flag correctness is covered separately by the build-time 76 script
# (render-unit self-check) and cmd/daedalus-host unit tests.
#
# Usage:
#   systemd-units.sh            check units in the repo (exit 1 on parse-level errors)
#   systemd-units.sh --selftest prove the gate is not blind (see below)
set -euo pipefail

# Complete unit-type set: new types must be added here or the gate is silently blind to them.
# (The repo currently has .service / .timer; the rest are types that may be introduced later.)
readonly UNIT_PATTERNS=(
    '*.service' '*.socket' '*.target' '*.timer' '*.path'
    '*.mount' '*.automount' '*.swap' '*.slice'
)

# collect_units <dir> -- list all unit files in the directory (absolute paths, sorted by name).
# Pass absolute paths to systemd-analyze so error lines carry the <dir> prefix for exact filtering.
collect_units() {
    local dir="$1"
    local expr=()
    local first=1
    local p
    for p in "${UNIT_PATTERNS[@]}"; do
        if [ "$first" -eq 1 ]; then first=0; else expr+=("-o"); fi
        expr+=("-name" "$p")
    done
    find "$dir" -maxdepth 1 -type f \( "${expr[@]}" \) | sort
}

# parse_errors <dir> <verify-output> -- keep only parse-level warnings belonging to <dir>.
# systemd-analyze verify also parses host units (dependency pulling), whose lines lack the
# <dir> prefix. Filter by path rather than guessing from file names -- the latter would be
# blind to units without a daedalus- prefix.
#
# Wording must match across systemd versions; the same error is phrased differently by version:
#   systemd 252: "Failed to parse system call, ignoring: ~@privileged"
#   systemd 255: "System call ~@privileged is not known, ignoring."
# Both mean "directive dropped" (ignoring) and both must count as errors. --selftest guards
# this match: if a future version changes wording again, selftest turns red first instead of
# the gate going silently blind.
#
# A correctly spelled key with an **invalid enum value** is the same kind of bug (systemd
# prints "Failed to parse <key>, ignoring: <value>" and silently drops the directive): a
# daedalus-proc unit once wrote ProtectProc=no, systemd ignored it, and this gate was green at
# the time. The "Failed to parse" match covers this family (and the seccomp case too).
parse_errors() {
    printf '%s\n' "$2" \
        | grep -E 'Failed to parse|is not known, ignoring|Unknown key name' \
        | grep -F "$1" || true
}

# verify_units <dir> -- run systemd-analyze verify on units in <dir> and print parse-level
# errors line by line to stdout (empty = no errors). <dir> must be a **snapshot directory**:
# the repo unit dir path ends in /usr/lib/systemd/system, so passing it directly makes systemd
# mistake them for host units under its search path and load the host versions.
verify_units() {
    local dir="$1"
    local units=()
    local f
    while IFS= read -r f; do units+=("$f"); done < <(collect_units "$dir")
    if [ "${#units[@]}" -eq 0 ]; then
        echo "systemd-units: $dir 下没有单元文件" >&2
        return 1
    fi
    local output
    output="$(systemd-analyze verify "${units[@]}" 2>&1 || true)"
    parse_errors "$dir" "$output"
}

# --- selftest: prove the gate is not blind -----------------------------------
if [ "${1:-}" = "--selftest" ]; then
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n+1)); fi
    }
    printf '== systemd-units.sh --selftest ==\n'

    command -v systemd-analyze >/dev/null || {
        echo "systemd-units: systemd-analyze 不可用,无法自检" >&2
        exit 1
    }

    s="$(mktemp -d)"
    trap 'rm -rf "$s"' EXIT

    # 1) clean unit -> no parse-level errors.
    printf '[Unit]\nDescription=x\n[Service]\nExecStart=/bin/true\n' > "$s/clean.service"
    st 0 "$(verify_units "$s" | wc -l)" "干净单元不产生解析级错误"

    # 2) non-daedalus- prefixed unit with a seccomp negation syntax error must be caught
    #    (filtering by filename prefix would miss this).
    printf '[Unit]\nDescription=x\n[Service]\nExecStart=/bin/true\nSystemCallFilter=@system-service ~@privileged\n' \
        > "$s/zz-notdaedalus.service"
    st 1 "$(verify_units "$s" | grep -c 'zz-notdaedalus')" "非 daedalus- 前缀单元的 seccomp 解析错必须被抓"

    # 3) condition key in the [Timer] section must be caught (wrong-section family).
    printf '[Unit]\nDescription=x\n[Timer]\nOnCalendar=daily\nConditionPathExists=/tmp/x\n' > "$s/zz-badsection.timer"
    st 1 "$(verify_units "$s" | grep -c 'zz-badsection')" "条件键放错节必须被抓"

    # 4) a new unit type (.target) must be included in the check surface.
    printf '[Unit]\nDescription=x\n[Install]\nWantedBy=multi-user.target\n' > "$s/zz-newtype.target"
    st 1 "$(collect_units "$s" | grep -c 'zz-newtype.target')" ".target 类型必须纳入检查范围"

    # 5) invalid values (bad enum key) must be caught: systemd prints "Failed to parse <key> ..., ignoring: <value>".
    #    Example: ProtectProc accepts only noaccess/invisible/ptraceable/default; `no` is
    #    silently ignored by systemd (the intended setting never applies). This is as serious
    #    as a misspelled key and the gate must not miss it.
    printf '[Unit]\nDescription=x\n[Service]\nExecStart=/bin/true\nProtectProc=no\n' \
        > "$s/zz-badvalue.service"
    st 1 "$(verify_units "$s" | grep -c 'zz-badvalue')" "非法枚举取值(ProtectProc=no)必须被抓"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# --- main flow: verify repo units --------------------------------------------
command -v systemd-analyze >/dev/null || {
    echo "systemd-units: systemd-analyze 不可用,无法执行门禁" >&2
    exit 1
}

unit_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../files/system/usr/lib/systemd/system" && pwd)"
# Copy to a temp directory before verifying: the repo unit dir ends in
# /usr/lib/systemd/system, so passing it directly makes systemd treat the units as host
# units under its search path and load the host versions.
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
cp -a "$unit_dir/." "$scratch/"

bad="$(verify_units "$scratch")"
if [ -n "$bad" ]; then
    echo "systemd-units: 发现单元解析级错误:" >&2
    printf '%s\n' "$bad" >&2
    exit 1
fi
echo "OK: systemd 单元无解析级错误"
