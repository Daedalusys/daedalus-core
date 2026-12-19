#!/usr/bin/env bash
# =============================================================================
# probe-blueprint-ui.sh -- A13: real-machine evidence for the daedalus-blueprint-ui unit (local Web UI)
# =============================================================================
# What it falsifies
#   core#152 folded `daedalus.blueprint`'s second shape (a resident local Web UI) into the image,
#   but the repo side only had a **build-time** gate (tests/build/blueprint-ui-unit.sh compares unit text and
#   drop-in drift), with no real-machine evidence that: the unit is really installed in the image, really starts,
#   the four protections really hold, and the sandbox really applies to the unit. Build-time gate green != it listens on 8787 on a real machine.
#
# Assertion chain
#   A13-1 unit file is in the image, ExecStart is `daedalus-blueprint ui --listen <loopback>:8787`
#         -- listening on 0.0.0.0 would turn a local ops UI into a LAN service; not allowed;
#   A13-2 the plugin binary knows the `ui` subcommand (output contains -listen), which also proves the plugin release pulled into the image
#         is >= v0.5.0 (ui exists since v0.5.0);
#   A13-3 after systemctl start, is-active=active and http://127.0.0.1:8787/ = 200;
#   A13-4 two of the four protections hold on the **real unit**: Host: evil.example -> 403;
#         POST /api/apply without X-Daedalus-Ui -> 403;
#   A13-5 the sandbox really applies to the unit (DynamicUser / ProtectSystem / NoNewPrivileges /
#         SystemCallFilter four items).
#
# Boundaries
#   * This probe only starts/stops this one unit, **writes to no blueprint output dir** (the apply path is covered by A5);
#     always stops at the end -- the guest is a snapshot, but do not leave a running unit;
#   * HTTP client: use curl in the guest if present, else python3 urllib; both paths
#     must produce a status code -- "403" and "cannot connect" are completely different conclusions, never conflate them;
#   * A13-2's `--help` exit code is 2 (Go flag package behavior), **not** a failure criterion.
#
# Usage: sudo VERIFY_WORK=/tmp/probe-a13 bash tests/real-machine/probe-blueprint-ui.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-blueprint-ui.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"
DRIVER_QEMU_SNAPSHOT=1

UNIT="/usr/lib/systemd/system/daedalus-blueprint-ui.service"
UI_BIN="/opt/daedalus/plugins/daedalus.blueprint/bin/daedalus-blueprint"
UI_HOST="127.0.0.1"
UI_PORT="8787"
UI_URL="http://${UI_HOST}:${UI_PORT}"

driver_init
driver_boot

# gcmd -- run a command in the guest; strip CR (ssh sometimes sends \r, which makes every comparison fail).
gcmd() { gssh "$1" 2>&1 | tr -d '\r'; }

# ---------------------------------------------------------------- HTTP client
# curl is installed in the guest by 65-ai-safety, python3 is a base package; either one suffices.
HTTP_CLIENT="$(gcmd 'command -v curl >/dev/null 2>&1 && echo curl || { command -v python3 >/dev/null 2>&1 && echo python3; }')"
info "guest HTTP 客户端: ${HTTP_CLIENT:-<既无 curl 也无 python3>}"

if [ "$HTTP_CLIENT" = "python3" ]; then
    # python3 fallback: must separate "403" from "cannot connect" -- HTTPError carries a status code,
    # a connection-layer exception does not; the latter is honestly marked ERR, never invent a status code.
    cat > "$DRIVER_WORK/probe-a13-http.py" <<'PYEOF'
import sys
import urllib.error
import urllib.request

url = sys.argv[1]
method = (sys.argv[2] if len(sys.argv) > 2 else "GET").upper()
host = sys.argv[3] if len(sys.argv) > 3 else ""

headers = {}
if host:
    # http.client does not add its own Host when the request headers already carry one, so this override works.
    headers["Host"] = host
data = b"" if method == "POST" else None
req = urllib.request.Request(url, data=data, method=method, headers=headers)
try:
    with urllib.request.urlopen(req, timeout=5) as resp:
        print(resp.status)
except urllib.error.HTTPError as exc:
    print(exc.code)
except Exception as exc:
    print("ERR:%s" % exc)
PYEOF
    gssh_scp "$DRIVER_WORK/probe-a13-http.py" /tmp/probe-a13-http.py \
        || die "HTTP 兜底脚本送进 guest 失败"
fi

# http_code <url> [method] [host-header] -- fetch the HTTP status code; empty string when unreachable.
http_code() {
    local url="$1" method="${2:-GET}" hosthdr="${3:-}" out=""
    if [ "$HTTP_CLIENT" = "curl" ]; then
        local hdr=""
        [ -n "$hosthdr" ] && hdr="-H Host:${hosthdr}"
        out="$(gcmd "curl -s -o /dev/null -w '%{http_code}' --max-time 5 -X ${method} ${hdr} '${url}' 2>/dev/null")"
    elif [ "$HTTP_CLIENT" = "python3" ]; then
        out="$(gcmd "python3 /tmp/probe-a13-http.py '${url}' '${method}' '${hosthdr}' 2>/dev/null")"
    fi
    # When curl cannot connect, -w still prints 000: that is "no response", not a status code; turn it into an empty string so
    # the wait loop above keeps retrying instead of immediately failing like a 500.
    printf '%s' "$out" | grep -oE '[0-9]{3}' | head -1 | sed 's/^000$//'
}

# ---------------------------------------------------------------------- A13-1
say "A13-1 · 单元文件与 ExecStart(必须监听回环,不许 0.0.0.0)"
UNIT_PRESENT="$(gcmd "test -f $UNIT && echo yes || echo no")"
EXEC_LINE="$(gcmd "sed -n 's/^ExecStart=//p' $UNIT 2>/dev/null" | head -1)"
ENABLED_STATE="$(gcmd "systemctl is-enabled daedalus-blueprint-ui 2>&1")"
info "单元存在: ${UNIT_PRESENT:-?} · is-enabled: ${ENABLED_STATE:-?} · 单元路径: $UNIT"
info "ExecStart: ${EXEC_LINE:-<读不到>}"

LISTEN=""
printf '%s' "$EXEC_LINE" | grep -q 'daedalus-blueprint ui --listen ' \
    && LISTEN="$(printf '%s' "$EXEC_LINE" | sed -n 's/.*--listen \([^ ]*\).*/\1/p')"

A13_1_MISS=""
[ "$UNIT_PRESENT" = "yes" ] || A13_1_MISS="${A13_1_MISS} 单元文件缺失($UNIT)"
case "$LISTEN" in
    "${UI_HOST}:${UI_PORT}"|"localhost:${UI_PORT}") ;;
    *) A13_1_MISS="${A13_1_MISS} ExecStart 的 --listen 不是 ${UI_HOST}:${UI_PORT}(实为 '${LISTEN:-<未解析出>}')" ;;
esac
printf '%s' "$EXEC_LINE" | grep -q '0\.0\.0\.0' && A13_1_MISS="${A13_1_MISS} ExecStart 含 0.0.0.0(会把本机界面变成局域网服务)"
if [ -z "$A13_1_MISS" ]; then
    driver_verdict PASS "A13-1 单元装进镜像且 ExecStart 是 'daedalus-blueprint ui --listen ${LISTEN}'(回环:${UI_PORT})"
else
    driver_verdict FAIL "A13-1 单元/ExecStart 不符合预期:${A13_1_MISS}(ExecStart 原文: ${EXEC_LINE:-<读不到>})"
fi

# ---------------------------------------------------------------------- A13-2
say "A13-2 · 插件二进制认得 ui 子命令(v0.5.0 起才有)"
# timeout is required: an old plugin does not know ui and treats "ui" as stdio MCP mode and **hangs**;
# without a limit this probe would hang rather than reach a conclusion.
HELP_OUT="$(gcmd "timeout 15 $UI_BIN ui --help 2>&1; echo RC=\$?")"
HELP_RC="$(printf '%s' "$HELP_OUT" | sed -n 's/^RC=//p' | tail -1)"
HELP_BODY="$(printf '%s' "$HELP_OUT" | sed '/^RC=/d')"
info "ui --help rc=${HELP_RC:-?} 输出: $(printf '%s' "$HELP_BODY" | tr '\n' ' ' | head -c 300)"

if printf '%s' "$HELP_BODY" | grep -q -- '-listen'; then
    # --help rc=2 is Go flag package behavior (ErrHelp), not a failure criterion.
    driver_verdict PASS "A13-2 插件二进制认识 ui 子命令(输出含 -listen;--help rc=${HELP_RC:-?},Go flag 包的 ErrHelp 行为,不作失败判据)"
elif printf '%s' "$HELP_BODY" | grep -qiE 'unknown (command|subcommand)|未知(命令|子命令)'; then
    driver_verdict FAIL "A13-2 插件 release 不认识 ui 子命令 —— 镜像拉到的插件 release 是否 ≥ v0.5.0?: $(printf '%s' "$HELP_BODY" | tr '\n' ' ' | head -c 300)"
elif [ "${HELP_RC:-}" = "124" ]; then
    driver_verdict FAIL "A13-2 'ui --help' 挂住被 timeout 砍掉(rc=124):旧版插件会把 ui 当 MCP stdio 模式跑 —— 镜像拉到的插件 release 是否 ≥ v0.5.0?: $(printf '%s' "$HELP_BODY" | tr '\n' ' ' | head -c 300)"
else
    driver_verdict FAIL "A13-2 'ui --help' 输出里没有 -listen(rc=${HELP_RC:-?}): $(printf '%s' "$HELP_BODY" | tr '\n' ' ' | head -c 300)"
fi

# ---------------------------------------------------------------------- A13-3
say "A13-3 · 起单元并取 HTTP 状态码"
START_OUT="$(gcmd "sudo systemctl start daedalus-blueprint-ui 2>&1; echo RC=\$?")"
START_RC="$(printf '%s' "$START_OUT" | sed -n 's/^RC=//p' | tail -1)"
START_BODY="$(printf '%s' "$START_OUT" | sed '/^RC=/d')"
info "systemctl start rc=${START_RC:-?} 输出: $(printf '%s' "$START_BODY" | tr '\n' ' ' | head -c 300)"
ACTIVE="$(gcmd "systemctl is-active daedalus-blueprint-ui")"
info "is-active: ${ACTIVE:-<空>}"

# The listener is only established after exec: starting is not the same as immediately connectable; give it a few seconds.
CODE=""
WAITED=0
while [ "$WAITED" -lt 15 ]; do
    CODE="$(http_code "$UI_URL" GET)"
    [ -n "$CODE" ] && break
    WAITED=$((WAITED + 1))
    sleep 1
done
info "GET $UI_URL → ${CODE:-<无响应>}"

A13_3_MISS=""
[ "${ACTIVE:-}" = "active" ] || A13_3_MISS="${A13_3_MISS} is-active=${ACTIVE:-<空>}(期望 active)"
[ "${CODE:-}" = "200" ] || A13_3_MISS="${A13_3_MISS} GET / 返回 ${CODE:-<无响应>}(期望 200)"

if [ -z "$A13_3_MISS" ]; then
    driver_verdict PASS "A13-3 单元起得来且真的在服务:is-active=active,GET / = 200"
else
    driver_verdict FAIL "A13-3 单元没真正服务起来:${A13_3_MISS}(start rc=${START_RC:-?},输出: $(printf '%s' "$START_BODY" | tr '\n' ' ' | head -c 300))"
    # On failure pull the journal: the reason for "will not start" is only in the log (namespace path missing
    # / port taken / plugin binary fails to start -- completely different symptoms).
    say "A13-3 失败诊断 · systemctl status / journalctl"
    gcmd "sudo systemctl status daedalus-blueprint-ui --no-pager -l 2>&1 | head -25" | sed 's/^/      /'
    gcmd "sudo journalctl -u daedalus-blueprint-ui --no-pager -n 25 2>&1 | tail -25" | sed 's/^/      /'
fi

# Diagnostics (NOTE only, does not change A13-3's verdict): if the image lacks a ReadWritePaths
# dir declared by the unit, systemd's mount namespacing makes the unit fail to start directly -- that is different from
# "UI code is broken"; separate them to avoid attributing the cause wrongly.
if [ -n "${A13_3_MISS:-}" ]; then
    say "A13-3b · 诊断:补建单元声明的输出目录后再试一次(区分「镜像缺目录」与「UI 起不来」)"
    MISSING="$(gcmd 'for d in /etc/nginx/conf.d /etc/haproxy /etc/postgresql /etc/redis; do [ -d "$d" ] || echo "$d"; done')"
    if [ -n "$MISSING" ]; then
        info "镜像里缺这些目录: $(printf '%s' "$MISSING" | tr '\n' ' ')"
        RETRY="$(gcmd 'for d in /etc/nginx/conf.d /etc/haproxy /etc/postgresql /etc/redis; do sudo mkdir -p "$d"; done; sudo systemctl restart daedalus-blueprint-ui 2>&1; sleep 3; systemctl is-active daedalus-blueprint-ui')"
        RETRY_CODE=""
        i=0
        while [ "$i" -lt 10 ]; do
            RETRY_CODE="$(http_code "$UI_URL" GET)"
            [ -n "$RETRY_CODE" ] && break
            i=$((i + 1))
            sleep 1
        done
        info "补建目录后: is-active=${RETRY:-<空>} GET / → ${RETRY_CODE:-<无响应>}"
        if [ "${RETRY_CODE:-}" = "200" ]; then
            driver_verdict NOTE "A13-3b 诊断:镜像未创建 ReadWritePaths 目录(/etc/nginx/conf.d 等),补建后单元可起且 GET / = 200 —— A13-3 失败的根因是镜像缺目录,不是 UI 代码"
        else
            driver_verdict NOTE "A13-3b 诊断:补建目录后仍起不来(is-active=${RETRY:-<空>},GET / → ${RETRY_CODE:-<无响应>}) —— 根因不在缺失的输出目录上"
        fi
    else
        driver_verdict NOTE "A13-3b 诊断:单元声明的输出目录都在,失败根因另有其人(见上面的 systemctl status / journalctl)"
    fi
fi

# ---------------------------------------------------------------------- A13-4
say "A13-4 · 四道防护里的两条(Host 白名单 / 自定义头)"
EVIL_CODE="$(http_code "$UI_URL" GET "evil.example")"
APPLY_CODE="$(http_code "${UI_URL}/api/apply" POST)"
info "GET / (Host: evil.example) → ${EVIL_CODE:-<无响应>}(期望 403)"
info "POST /api/apply (不带 X-Daedalus-Ui) → ${APPLY_CODE:-<无响应>}(期望 403)"

A13_4_MISS=""
[ "${EVIL_CODE:-}" = "403" ] || A13_4_MISS="${A13_4_MISS} Host: evil.example 返回 ${EVIL_CODE:-<无响应>}(期望 403)"
[ "${APPLY_CODE:-}" = "403" ] || A13_4_MISS="${A13_4_MISS} POST /api/apply 缺自定义头返回 ${APPLY_CODE:-<无响应>}(期望 403)"
if [ -z "$A13_4_MISS" ]; then
    driver_verdict PASS "A13-4 四道防护在真单元上成立:Host: evil.example → 403,POST /api/apply 缺 X-Daedalus-Ui → 403"
else
    driver_verdict FAIL "A13-4 四道防护未生效:${A13_4_MISS}"
fi

# ---------------------------------------------------------------------- A13-5
say "A13-5 · 沙箱真的落在单元上"
SHOW="$(gcmd "systemctl show -p DynamicUser -p ProtectSystem -p NoNewPrivileges -p SystemCallFilter daedalus-blueprint-ui 2>&1")"
printf '%s\n' "$SHOW" | sed 's/^/      /'
log "      A13-5 systemctl show: $(printf '%s' "$SHOW" | tr '\n' '|')"

A13_5_MISS=""
printf '%s' "$SHOW" | grep -q '^DynamicUser=yes' || A13_5_MISS="${A13_5_MISS} DynamicUser≠yes"
printf '%s' "$SHOW" | grep -q '^ProtectSystem=strict' || A13_5_MISS="${A13_5_MISS} ProtectSystem≠strict"
printf '%s' "$SHOW" | grep -q '^NoNewPrivileges=yes' || A13_5_MISS="${A13_5_MISS} NoNewPrivileges≠yes"
# systemd **expands @system-service into a syscall list**; `systemctl show` has no
# literal "@system-service" -- asserting on the literal always turns red (hit on the first real run, while the sandbox
# was actually fine). Split into two checks: declared in the policy + really in effect at runtime.
CAT_UNIT="$(gcmd "systemctl cat daedalus-blueprint-ui 2>&1")"
FILTER="$(printf '%s' "$SHOW" | sed -n 's/^SystemCallFilter=//p')"
printf '%s' "$CAT_UNIT" | grep -q '@system-service' \
    || A13_5_MISS="${A13_5_MISS} 单元策略里没有 @system-service(检查 drop-in 是否落地)"
[ -n "$FILTER" ] \
    || A13_5_MISS="${A13_5_MISS} SystemCallFilter 为空(策略没落到单元上)"
case "$FILTER" in
    *write*|*read*) ;;
    *) A13_5_MISS="${A13_5_MISS} SystemCallFilter 展开后不含 write/read(白名单没生效)" ;;
esac
if [ -z "$A13_5_MISS" ]; then
    driver_verdict PASS "A13-5 沙箱落在单元上:DynamicUser=yes / ProtectSystem=strict / NoNewPrivileges=yes / SystemCallFilter 声明 @system-service 且已展开生效"
else
    driver_verdict FAIL "A13-5 沙箱项缺失:${A13_5_MISS}(原始输出见上)"
fi

# ---------------------------------------------------------------------- teardown
say "收尾 · 停掉单元(guest 是快照,但不留运行中单元)"
gcmd "sudo systemctl stop daedalus-blueprint-ui 2>&1; echo RC=\$?" | sed 's/^/      /'
info "停后 is-active: $(gcmd 'systemctl is-active daedalus-blueprint-ui')"

driver_exit
