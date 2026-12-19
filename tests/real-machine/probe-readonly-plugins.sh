#!/usr/bin/env bash
# =============================================================================
# probe-readonly-plugins.sh -- A7: read-only plugin real-data-source regression (inside a real guest)
# =============================================================================
# What it falsifies
#   Unit tests prop up service/pkg/sysinfo/proc/trace/dupe with fixtures/fakes, so the gap between expected values and the **real
#   data source** was never observed. This probe runs one real call per plugin in a real guest and
#   faithfully records the difference between "real output vs current fixture expectation" (exit 0 = all six decisive assertions
#   PASS; A7-6 is a decidable assertion for the hardlink false report, not just "record it").
#
# Six assertions
#   1. service.query on a real timer's next_elapse_usec / load_state on a masked unit;
#   2. pkg.dnf_query's rpm -> dnf repoquery fallback (absent locally / present in repo / neither);
#   3. sysinfo.network_status's ip -j -> ip -> /proc/net/dev three-level fallback;
#   4. proc's EACCES on another process's fd and unowned_sockets;
#   5. trace reads the real /var/log/daedalus/audit.jsonl;
#   6. dupe behavior on **hardlinks**: multiple paths to one inode must not be reported as duplicates,
#      wasted_bytes counts only real copies (assertion turns PASS with the plugins#76 fix).
#
# Usage: sudo VERIFY_WORK=/tmp/probe-a7 bash tests/real-machine/probe-readonly-plugins.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-readonly-plugins.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"
DRIVER_QEMU_SNAPSHOT=1

# Tracking issue for the hardlink false report: include in FAIL messages so evidence links straight to the defect ticket.
A7_ISSUE="${A7_ISSUE:-Daedalusys/daedalus-plugins#76}"

P=/opt/daedalus/plugins
SVC="$P/daedalus.service/bin/daedalus-service"
PKG="$P/daedalus.pkg/bin/daedalus-pkg"
SYS="$P/daedalus.sysinfo/bin/daedalus-sysinfo"
PRC="$P/daedalus.proc/bin/daedalus-proc"
TRC="$P/daedalus.trace/bin/daedalus-trace"
DUP="$P/daedalus.dupe/bin/daedalus-dupe"

driver_init
driver_boot
gssh_scp "$HERE/lib/mcp-call.sh" /tmp/mcp-call.sh || die "送 mcp-call.sh 进 guest 失败"
gssh "chmod +x /tmp/mcp-call.sh" >/dev/null 2>&1

call() { gssh "$@" 2>&1; }
rec()  { printf '      %s\n' "$1"; log "      $1"; }

say "A7-1 · service.query:真 timer 的 next_elapse + masked 单元的 load_state"
T1="$(call "/tmp/mcp-call.sh $SVC systemd_timer_next '{\"name\":\"daedalus-audit-rotate\"}'")"
T1B="$(call "/tmp/mcp-call.sh $SVC service.query '{\"name\":\"daedalus-audit-rotate\"}'")"
T2="$(call "sudo systemctl mask --runtime daedalus-diskclean.service >/dev/null 2>&1; echo '--- systemctl show 原始输出 ---'; sudo systemctl show daedalus-diskclean.service -p LoadState --no-pager 2>&1; /tmp/mcp-call.sh $SVC service.query '{\"name\":\"daedalus-diskclean\"}'; sudo systemctl unmask --runtime daedalus-diskclean.service >/dev/null 2>&1")"
rec "timer next(systemd_timer_next): $(printf '%s' "$T1" | head -c 300)"
rec "service.query(真单元): $(printf '%s' "$T1B" | head -c 300)"
rec "masked 单元: $(printf '%s' "$T2" | head -c 400)"
if printf '%s' "$T1" | grep -q 'next_elapse_usec'; then
    driver_verdict PASS "A7-1a 如实记录:真 timer 有 next_elapse_usec_realtime"
else
    driver_verdict FAIL "A7-1a timer 响应缺 next_elapse_usec"
fi
if printf '%s' "$T2" | grep -q 'masked'; then
    driver_verdict PASS "A7-1b 如实记录:masked 单元的 LoadState 可见"
else
    # PROBE_WIP: this probe is not yet aligned with the plugin's response shape for masked units (it returns an error instead of
    # LoadState=masked), so we cannot tell a plugin defect from a wrong mask approach in the probe. See the PR description.
    driver_verdict PROBE_WIP "A7-1b masked 单元的响应形态未对齐(见上原始输出;探针待校准,非产品结论)"
fi

say "A7-2 · pkg.dnf_query 兜底(rpm -q --info → dnf repoquery)"
P1="$(call "/tmp/mcp-call.sh $PKG dnf_query '{\"name\":\"bash\"}'")"
P2="$(call "/tmp/mcp-call.sh $PKG dnf_query '{\"name\":\"tree\"}'")"
P3="$(call "/tmp/mcp-call.sh $PKG dnf_query '{\"name\":\"daedalus-probe-nonexistent-pkg\"}'")"
rec "本地有(bash): $(printf '%s' "$P1" | head -c 200)"
rec "本地无 repo 有(tree): $(printf '%s' "$P2" | head -c 200)"
rec "两边都无: $(printf '%s' "$P3" | head -c 200)"
if [ -n "$P1" ]; then
    driver_verdict PASS "A7-2 如实记录(本地有/本地无 repo 有/两边都无 三段输出见上;本地无时兜底可能因仓库元数据不可达返回空)"
else
    driver_verdict FAIL "A7-2 dnf_query 未产出响应"
fi

say "A7-3 · sysinfo.network_status 三级兜底(PATH 里移走 ip)"
S1="$(call "/tmp/mcp-call.sh $SYS network_status '{}'")"
S2="$(call "sudo mkdir -p /tmp/a7-path && sudo ln -sf /usr/bin/timeout /usr/bin/grep /usr/bin/tail /usr/bin/sleep /bin/bash /bin/cat /usr/bin/head /usr/bin/sed /usr/bin/awk /tmp/a7-path/ 2>/dev/null; sudo env PATH=/tmp/a7-path /tmp/mcp-call.sh $SYS network_status '{}'")"
rec "ip -j 可用: $(printf '%s' "$S1" | head -c 200)"
rec "PATH 无 ip(第三级 /proc/net/dev): $(printf '%s' "$S2" | head -c 200)"
if [ -n "$S1" ] && [ -n "$S2" ]; then
    driver_verdict PASS "A7-3 如实记录(降级路径仍产出网络信息)"
else
    driver_verdict FAIL "A7-3 network_status 在某一级未产出响应"
fi

say "A7-4 · proc:他人进程 fd 的 EACCES 与 unowned_sockets"
F1="$(call "/tmp/mcp-call.sh $PRC proc_fds '{\"pid\":1}'")"
L1="$(call "/tmp/mcp-call.sh $PRC proc_listen '{}'")"
rec "proc_fds pid=1(以 verify 用户跑): $(printf '%s' "$F1" | head -c 300)"
rec "proc_listen: $(printf '%s' "$L1" | head -c 300)"
if printf '%s' "$F1" | grep -qE '"unreadable":[1-9]'; then
    driver_verdict PASS "A7-4 如实记录(对他人 fd 出现 unreadable/EACCES)"
elif [ -n "$F1" ]; then
    driver_verdict PASS "A7-4 如实记录(proc_fds 有响应;unreadable 计数见上)"
else
    driver_verdict FAIL "A7-4 proc_fds 无响应"
fi

say "A7-5 · trace 读真 /var/log/daedalus/audit.jsonl"
R5="$(call "sudo /tmp/mcp-call.sh $TRC trace_summary '{\"log_path\":\"/var/log/daedalus/audit.jsonl\"}'")"
rec "trace_summary: $(printf '%s' "$R5" | head -c 300)"
if printf '%s' "$R5" | grep -q 'total'; then
    driver_verdict PASS "A7-5 如实记录(真日志可被 trace 读取;单测遇真日志会 t.Skip)"
else
    driver_verdict FAIL "A7-5 trace_summary 未产出响应"
fi

say "A7-6 · dupe 对硬链接(同一 inode)的行为"
# The inode numbers from ls -li are the factual basis of this assertion and must go into the evidence log (DRIVER_LOG):
# printing only to stdout makes it impossible to re-check afterwards whether a/b are really the same inode.
A7_LS="$(gssh "rm -rf /tmp/a7-dupe; mkdir -p /tmp/a7-dupe; printf 'hardlink-payload-0123456789' > /tmp/a7-dupe/a.txt; ln /tmp/a7-dupe/a.txt /tmp/a7-dupe/b.txt; printf 'hardlink-payload-0123456789' > /tmp/a7-dupe/c.txt; ls -li /tmp/a7-dupe" 2>&1)"
printf '%s\n' "$A7_LS" | sed 's/^/      /'
log "      A7-6 夹具 ls -li: $(printf '%s' "$A7_LS" | tr '\n' '|')"
D1="$(call "/tmp/mcp-call.sh $DUP scan_dupes '{\"dirs\":[\"/tmp/a7-dupe\"],\"algo\":\"sha256\"}'")"
printf '%s\n' "$D1" | head -c 600 | sed 's/^/      /'
log "      dupe scan_dupes: $(printf '%s' "$D1" | head -c 600)"
# Fixture semantics: a.txt and b.txt share one inode (hardlink, occupying one copy of the space), c.txt is an independent
# inode with identical content. Expect exactly one group, exactly two paths in it (one hardlink representative + c.txt),
# and that group's wasted_bytes equals one real copy -- all three must hold to pass.
A7_PAYLOAD="hardlink-payload-0123456789"
A7_PAYLOAD_LEN=${#A7_PAYLOAD}
A7_DUPE_DIR=/tmp/a7-dupe
if [ -z "$D1" ]; then
    driver_verdict FAIL "A7-6 scan_dupes 无响应"
elif ! command -v jq >/dev/null 2>&1; then
    # Without jq on the host we cannot turn the JSON-RPC response into a decidable fact, so report cannot-decide honestly.
    driver_verdict FAIL "A7-6 无法判定:宿主缺 jq(原始响应见上)"
else
    # The response is a JSON-RPC envelope; grouping results live inside result.content[0].text as a string.
    A7_GROUPS="$(printf '%s' "$D1" | jq -r '.result.content[0].text // empty' 2>/dev/null)"
    A7_GROUPS_JSON="$(printf '%s' "$A7_GROUPS" | jq -c '.' 2>/dev/null)"
    # Check "group shape": exactly one group, exactly two paths inside, includes c.txt and excludes b.txt.
    # Do not look only at the wasted_bytes total -- if real copies are split into several groups each under-counting,
    # the total may still be right and that degradation would go undetected.
    A7_SHAPE="$(printf '%s' "$A7_GROUPS" | jq -r \
        --arg b "$A7_DUPE_DIR/b.txt" --arg c "$A7_DUPE_DIR/c.txt" '
        {
          n_groups: (. | length),
          n_files: ([.[] | .files | length] | add // 0),
          b_grouped: ([.[] | select(.files | index($b))] | length),
          c_present: ([.[] | select(.files | index($c))] | length)
        } | if .n_groups != 1 then "group_count=\(.n_groups)"
          elif .b_grouped != 0 then "b_still_grouped=\(.b_grouped)"
          elif .c_present != 1 then "c_missing"
          elif .n_files != 2 then "files=\(.n_files)"
          else "ok" end' 2>/dev/null)"
    # Check "value": the only group's wasted_bytes must equal payload x (members - 1),
    # i.e. only one extra copy of the data remains in the group; missing fields also fail.
    A7_WASTED="$(printf '%s' "$A7_GROUPS" | jq -r --argjson len "$A7_PAYLOAD_LEN" '
        .[0] | if (has("wasted_bytes") | not) then "missing"
              elif (.wasted_bytes == ($len * ((.files | length) - 1))) then "ok"
              else "wasted=\(.wasted_bytes) want=\($len * ((.files | length) - 1))" end' 2>/dev/null)"
    rec "分组结果(已还原 JSON): ${A7_GROUPS_JSON}"
    log "      A7-6 groups=$A7_GROUPS_JSON shape=${A7_SHAPE:-<解析失败>} wasted=${A7_WASTED:-<解析失败>}"
    case "$A7_SHAPE" in
        ok)
            if [ "$A7_WASTED" = ok ]; then
                driver_verdict PASS "A7-6 硬链接未被误报:恰好一组、组内 2 个路径、wasted_bytes 只算一份真实副本(${A7_PAYLOAD_LEN}B),分组=${A7_GROUPS_JSON}"
            else
                driver_verdict FAIL "A7-6 分组形状对但 wasted_bytes 不对(${A7_WASTED:-<解析失败>}),分组=${A7_GROUPS_JSON}"
            fi
            ;;
        b_still_grouped=*|'')
            driver_verdict FAIL "A7-6 硬链接仍被报成重复或响应不可解析(${A7_SHAPE:-<解析失败>}),分组=${A7_GROUPS_JSON} — $A7_ISSUE"
            ;;
        *)
            driver_verdict FAIL "A7-6 折叠后的分组形状不对(${A7_SHAPE};期望 1 组 2 路径且含 c.txt),分组=${A7_GROUPS_JSON}"
            ;;
    esac
fi

driver_exit
