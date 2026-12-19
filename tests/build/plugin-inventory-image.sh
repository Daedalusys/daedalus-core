#!/usr/bin/env bash
# In-image plugin inventory assertion: daedalus-host list inside the image must be **exactly**
# CAPS + copilot with zero degraded entries -- plugins that have a manifest but no binary
# surface here (the original core#53 shape).
#
# Why a separate script: parsing list output (tabwriter pads columns with **spaces**, and
# degraded detail lines are indented) is the only error-prone part of this assertion (a past
# -F'\t' made the degraded criterion always 0 and silently blinded the gate), so it must be
# offline-testable -- `--selftest` feeds synthetic output without podman or an image.
#
# The single source of truth for the expected set is CAPS in the 76 build script (no
# hardcoded count, no second list); copilot is the preset **non-capability** plugin
# (type=copilot, no systemd unit) that also lands in /opt/daedalus/plugins, so the expected
# set is CAPS + copilot.
#
# Usage:
#   plugin-inventory-image.sh              # needs podman + built localhost/daedalus-os:latest
#   plugin-inventory-image.sh --selftest   # checks parsing/comparison logic only, no podman
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CAPS_SRC="$ROOT/files/scripts/76-daedalus-plugin-gen.sh"

# expected_caps -- expected plugin caps (newline-separated, sorted).
expected_caps() {
    { sed -n 's/^CAPS="\(.*\)"$/\1/p' "$CAPS_SRC" | head -n 1 | tr ' ' '\n' | sed '/^$/d'; echo copilot; } | sort
}

# actual_caps <list output> -- extract the actual cap set from daedalus-host list output.
# Shape: header line + one line per plugin (line starts with id `daedalus.<cap>`, columns
# space-aligned, last column is status); degraded adds indented `  <id>: <reason>` detail
# lines after the table. Match plugin lines by **line start** -- detail lines start with a
# space and are not counted. Do not switch to -F'\t' (columns are space-aligned and the
# status column would never be found).
actual_caps() {
    printf '%s\n' "$1" | awk '$0 ~ /^daedalus\./ {print $1}' | sed 's/^daedalus\.//' | sort
}

# degraded_caps <list output> -- caps whose status column is degraded (last field is status, unpadded).
degraded_caps() {
    printf '%s\n' "$1" | awk '$0 ~ /^daedalus\./ && $NF == "degraded" {print $1}' \
        | sed 's/^daedalus\.//' | sort
}

# check_list <list output> -- set must equal CAPS + copilot with no degraded entries; print diffs and return 1 on mismatch.
check_list() {
    local out="$1" exp act deg rc=0
    exp="$(expected_caps)"
    act="$(actual_caps "$out")"
    deg="$(degraded_caps "$out")"
    if [ "$act" != "$exp" ]; then
        echo "plugin-inventory-image: 镜像内插件集合与期望(CAPS + copilot)不等" >&2
        echo "  仅在镜像: $(comm -23 <(printf '%s\n' "$act") <(printf '%s\n' "$exp") | tr '\n' ' ')" >&2
        echo "  仅在期望: $(comm -13 <(printf '%s\n' "$act") <(printf '%s\n' "$exp") | tr '\n' ' ')" >&2
        rc=1
    fi
    if [ -n "$deg" ]; then
        echo "plugin-inventory-image: 镜像内有 degraded 插件: $(printf '%s' "$deg" | tr '\n' ' ')" >&2
        rc=1
    fi
    return "$rc"
}

# --- selftest: prove parsing/comparison logic is not blind (no podman / image) ------
if [ "${1:-}" = "--selftest" ]; then
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    rc() { "$@" >/dev/null 2>&1 && echo 0 || echo 1; }

    # mk_list <cap>[:degraded] ... -- synthesize output isomorphic to daedalus-host list
    # (header + plugin lines + indented detail lines when degraded).
    mk_list() {
        printf 'ID  NAME  VERSION  TYPE  RUNTIME  I18N  STATUS\n'
        local item cap st
        for item in "$@"; do
            cap="${item%%:*}"
            st=ok
            case "$item" in *:degraded) st=degraded ;; esac
            printf 'daedalus.%s  Some Name  0.1.0  capability  native  -  %s\n' "$cap" "$st"
        done
        for item in "$@"; do
            case "$item" in *:degraded) printf '  daedalus.%s: 原因\n' "${item%%:*}" ;; esac
        done
    }

    printf '== plugin-inventory-image.sh --selftest ==\n'
    all="$(expected_caps)"
    st 0 "$(rc check_list "$(mk_list $(echo "$all"))")" "全 ok 的期望集合 → PASS"
    st 1 "$(rc check_list "$(mk_list $(echo "$all" | head -n -1))")" "少一个 cap → 判不等"
    st 1 "$(rc check_list "$(mk_list $(echo "$all") zzz)")" "多一个 cap(已移除的设备插件)→ 判不等"
    st 1 "$(rc check_list "$(mk_list "$(echo "$all" | sed 's/^fs$/fs:degraded/')")")" "某个 cap degraded → 判失败"
    # Indented detail lines must not pollute the set: a degraded item still leaves the set
    # equal to expected, and only the status column fails it.
    st 1 "$(rc check_list "$(mk_list "$(echo "$all" | sed 's/^copilot$/copilot:degraded/')")")" "copilot degraded → 判失败(且明细行不计入插件行)"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# --- main flow: run list inside the image and assert set and status ----------------
command -v podman >/dev/null \
    || { echo "plugin-inventory-image: 缺 podman,无法在镜像内断言(fail-closed)" >&2; exit 1; }
out="$(podman run --rm localhost/daedalus-os:latest /usr/local/bin/daedalus-host list)"
printf '%s\n' "$out"
check_list "$out" || { echo "ERROR: 镜像内插件清单断言失败"; exit 1; }
echo "OK: 镜像内插件清单 == CAPS + copilot($(printf '%s\n' "$(expected_caps)" | grep -c .) 个),0 degraded"
