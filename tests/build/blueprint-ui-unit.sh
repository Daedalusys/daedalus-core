#!/usr/bin/env bash
# daedalus-blueprint-ui unit gate: pins "UI and MCP share one decision path and one sandbox".
#
# Three checks:
#  1) The unit exists, ExecStart uses the installed plugin binary with the `ui` subcommand,
#     and the listen address is loopback -- 0.0.0.0 would turn the local operations UI
#     into a LAN service, which cannot be left to eyeballing.
#  2) The sandbox drop-in [Service] directives equal daedalus-blueprint.service.d/landlock.conf.
#     Both entrypoints run the same applyOnce, write the same directories and spawn the same
#     post_check; a per-entrypoint sandbox drift fails silently and only becomes looser, so
#     the directive sets must be compared line by line.
#  3) Both CORE_UNITS tables (76 build script / plugin-inventory gate) contain blueprint-ui
#     and equal each other -- a missing entry breaks the build-time reverse set comparison
#     with an error far from the root cause.
#
# Usage:
#   blueprint-ui-unit.sh            check the repo as-is (exit 1 on any failed check)
#   blueprint-ui-unit.sh --selftest prove the gate is not blind (inject each defect)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
UNIT_DIR="$ROOT/files/system/usr/lib/systemd/system"
SCRIPT76="$ROOT/files/scripts/76-daedalus-plugin-gen.sh"
INVENTORY="$ROOT/tests/build/plugin-inventory.sh"

# section_directives <file> -- [Service] directive lines only (comments/blanks removed, sorted).
# Sorting makes the comparison about the effective directive set, not line order.
section_directives() {
    sed -n '/^\[Service\]/,$p' "$1" \
        | grep -v '^[[:space:]]*#' \
        | grep -v '^[[:space:]]*$' \
        | grep -v '^\[' \
        | sort
}

# core_units <script> -- read CORE_UNITS="..." from the script (single source, no second list).
core_units() {
    sed -n 's/^CORE_UNITS="\(.*\)"$/\1/p' "$1" | head -n 1 | tr ' ' '\n' | sed '/^$/d' | sort
}

# check <unit_dir> <script76> <inventory> -- run the three checks, print FAIL lines, return count.
check() {
    local unit_dir="$1" s76="$2" inv="$3"
    local unit="$unit_dir/daedalus-blueprint-ui.service"
    local ui_dropin="$unit_dir/daedalus-blueprint-ui.service.d/landlock.conf"
    local mcp_dropin="$unit_dir/daedalus-blueprint.service.d/landlock.conf"
    local fails=0

    # 1) unit + ExecStart + loopback listener
    if [ ! -f "$unit" ]; then
        echo "FAIL 单元缺失: $unit"; fails=$((fails+1))
    else
        local exec_line listen host
        exec_line="$(sed -n 's/^ExecStart=//p' "$unit" | head -n 1)"
        if [ -z "$exec_line" ]; then
            echo "FAIL 单元没有 ExecStart: $unit"; fails=$((fails+1))
        elif ! printf '%s' "$exec_line" | grep -q 'daedalus-blueprint ui --listen '; then
            echo "FAIL ExecStart 不是 'daedalus-blueprint ui --listen ...': $exec_line"; fails=$((fails+1))
        else
            listen="$(printf '%s' "$exec_line" | sed -n 's/.*--listen \([^ ]*\).*/\1/p')"
            host="${listen%%:*}"
            case "$host" in
                127.0.0.1|localhost|::1) ;;
                *) echo "FAIL --listen 不是回环地址(实际 host=$host):$exec_line"; fails=$((fails+1)) ;;
            esac
        fi
    fi

    # 2) sandbox drop-in equals the MCP one
    if [ ! -f "$ui_dropin" ]; then
        echo "FAIL 沙箱 drop-in 缺失: $ui_dropin"; fails=$((fails+1))
    elif [ ! -f "$mcp_dropin" ]; then
        echo "FAIL 参照 drop-in 缺失(无法比对): $mcp_dropin"; fails=$((fails+1))
    elif ! diff -u <(section_directives "$mcp_dropin") <(section_directives "$ui_dropin") >/dev/null; then
        echo "FAIL 沙箱 drop-in 与 daedalus-blueprint 那份不等(两入口沙箱漂移):"
        diff -u <(section_directives "$mcp_dropin") <(section_directives "$ui_dropin") | sed 's/^/     /' || true
        fails=$((fails+1))
    fi

    # 3) both CORE_UNITS tables
    local a b
    a="$(core_units "$s76")"
    b="$(core_units "$inv")"
    if [ -z "$a" ]; then
        echo "FAIL 读不到 $s76 的 CORE_UNITS"; fails=$((fails+1))
    elif ! printf '%s\n' "$a" | grep -qx 'blueprint-ui'; then
        echo "FAIL 76 脚本的 CORE_UNITS 缺 blueprint-ui(构建期反向集合比对会失败)"; fails=$((fails+1))
    fi
    if [ -z "$b" ]; then
        echo "FAIL 读不到 $inv 的 CORE_UNITS"; fails=$((fails+1))
    elif ! printf '%s\n' "$b" | grep -qx 'blueprint-ui'; then
        echo "FAIL plugin-inventory 的 CORE_UNITS 缺 blueprint-ui(该门禁会误报单元集合不等)"; fails=$((fails+1))
    fi
    if [ -n "$a" ] && [ -n "$b" ] && [ "$a" != "$b" ]; then
        echo "FAIL 两份 CORE_UNITS 不等:"; echo "     76=$a"; echo "     inv=$b"; fails=$((fails+1))
    fi

    return "$fails"
}

# --- selftest: inject each defect to prove every check can turn red ----------------
if [ "${1:-}" = "--selftest" ]; then
    # Deliberate failures: a non-zero check result is expected and must not trip set -e.
    set +e
    fail_n=0
    st() { # st <expected failures> <actual failures> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n+1)); fi
    }

    printf '== blueprint-ui-unit.sh --selftest ==\n'
    s="$(mktemp -d)"
    trap 'rm -rf "$s"' EXIT

    # Baseline fixture: one valid unit tree plus two scripts containing blueprint-ui.
    mkdir -p "$s/units/daedalus-blueprint.service.d" "$s/units/daedalus-blueprint-ui.service.d"
    cat > "$s/units/daedalus-blueprint.service.d/landlock.conf" <<'EOF'
[Service]
# 参照
CPUQuota=50%
SystemCallFilter=@system-service
MemoryDenyWriteExecute=yes
EOF
    cat > "$s/units/daedalus-blueprint-ui.service.d/landlock.conf" <<'EOF'
[Service]
# UI 侧
MemoryDenyWriteExecute=yes
CPUQuota=50%
SystemCallFilter=@system-service
EOF
    cat > "$s/units/daedalus-blueprint-ui.service" <<'EOF'
[Unit]
Description=x
[Service]
ExecStart=/opt/daedalus/plugins/daedalus.blueprint/bin/daedalus-blueprint ui --listen 127.0.0.1:8787
[Install]
WantedBy=multi-user.target
EOF
    printf 'CAPS="fs blueprint"\nCORE_UNITS="audit blueprint-ui"\n' > "$s/76.sh"
    printf 'CORE_UNITS="audit blueprint-ui"\n' > "$s/inv.sh"

    st 0 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" >/dev/null 2>&1; echo $?)" "基线夹具全绿(rc=0)"

    # 1-1 ExecStart listening on 0.0.0.0 must be caught
    cp "$s/units/daedalus-blueprint-ui.service" "$s/ui.bak"
    sed -i 's/127\.0\.0\.1:8787/0.0.0.0:8787/' "$s/units/daedalus-blueprint-ui.service"
    st 1 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" 2>&1 | grep -c '不是回环地址')" "监听 0.0.0.0 必须被抓"
    cp "$s/ui.bak" "$s/units/daedalus-blueprint-ui.service"

    # 1-2 ExecStart missing the ui subcommand (falls back to MCP stdio) must be caught
    sed -i 's/ ui --listen [^ ]*//' "$s/units/daedalus-blueprint-ui.service"
    st 1 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" 2>&1 | grep -c 'ExecStart 不是')" "缺 ui 子命令必须被抓"
    cp "$s/ui.bak" "$s/units/daedalus-blueprint-ui.service"

    # 2) drop-in missing one seccomp/hardening directive must be caught
    #    (order differences are not drift, as the baseline fixture proves)
    sed -i '/MemoryDenyWriteExecute/d' "$s/units/daedalus-blueprint-ui.service.d/landlock.conf"
    st 1 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" 2>&1 | grep -c '两入口沙箱漂移')" "drop-in 少一条指令必须被抓"
    cat > "$s/units/daedalus-blueprint-ui.service.d/landlock.conf" <<'EOF'
[Service]
MemoryDenyWriteExecute=yes
CPUQuota=50%
SystemCallFilter=@system-service
EOF

    # 3-1 76 script CORE_UNITS missing blueprint-ui must be caught
    printf 'CAPS="fs blueprint"\nCORE_UNITS="audit"\n' > "$s/76.sh"
    st 1 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" 2>&1 | grep -c '76 脚本的 CORE_UNITS 缺')" "76 的 CORE_UNITS 缺项必须被抓"

    # 3-2 plugin-inventory CORE_UNITS missing blueprint-ui must be caught
    printf 'CAPS="fs blueprint"\nCORE_UNITS="audit blueprint-ui"\n' > "$s/76.sh"
    printf 'CORE_UNITS="audit"\n' > "$s/inv.sh"
    st 1 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" 2>&1 | grep -c 'plugin-inventory 的 CORE_UNITS 缺')" "inventory 的 CORE_UNITS 缺项必须被抓"

    # 3-3 two tables differing from each other must be caught
    printf 'CORE_UNITS="audit env blueprint-ui"\n' > "$s/76.sh"
    printf 'CORE_UNITS="audit blueprint-ui"\n' > "$s/inv.sh"
    st 1 "$(check "$s/units" "$s/76.sh" "$s/inv.sh" 2>&1 | grep -c '两份 CORE_UNITS 不等')" "两份 CORE_UNITS 不等必须被抓"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# --- main flow ------------------------------------------------------------------
n=0
check "$UNIT_DIR" "$SCRIPT76" "$INVENTORY" || n=$?
if [ "$n" -ne 0 ]; then
    echo "blueprint-ui-unit: $n 项检查未通过" >&2
    exit 1
fi
echo "OK: blueprint-ui 单元与沙箱 drop-in 一致、监听回环、CORE_UNITS 双表齐备"
