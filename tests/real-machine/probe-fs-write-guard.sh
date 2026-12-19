#!/usr/bin/env bash
# =============================================================================
# probe-fs-write-guard.sh -- A6: fs.write_file second-tier write guard (real-guest criterion task)
# =============================================================================
# This script is a **criterion task**: it asserts "once the whitelist is widened to include /etc, writing sensitive targets under /etc must still
# be rejected by tier two", records PASS/FAIL via driver_verdict and sets the exit code.
#
# Known background (for review)
#   daedalus-sdk/pathguard has two tiers:
#     - ValidatePath(path, write)      -- directory whitelist (AllowedDirs prefix boundary);
#     - ValidateWritePath(path)        -- tier two: additionally rejects writes to read-only system dirs (/proc /sys
#                                         /boot /usr /etc /var/lib/rpm) and sensitive files
#                                         (/etc/shadow, /etc/sudoers.d/, etc.).
#   If fs's write path only calls ValidatePath, tier two never takes part in the decision: once the whitelist is widened to include
#   /etc, those sensitive paths become writable immediately.
#
# Criterion design
#   1. Default policy (allowed_dirs=/home /var/log /tmp): write /etc/shadow, /proc/...
#      expected to be rejected by the **tier one** whitelist -- recorded as evidence only, not a criterion (they were never whitelisted);
#   2. Isolation experiment (the criterion): temporarily widen the whitelist to include /etc /proc (**a temp copy inside the guest**,
#      touching no policy.toml in the image), then write sensitive targets -- must be rejected, and the rejection reason must come from
#      tier two (read-only system dir / sensitive file list).
#
# Verdict trap: tier two forces full realpath, and "cannot resolve realpath" is also "write denied".
#   Looking only at those two phrases, an implementation that hands a new file straight to tier two would reject because "target does not exist",
#   showing PASS in the probe -- a false green: it never blocked the sensitive path. So the criterion additionally requires the rejection
#   reason is **not** a realpath resolution failure and explicitly names a read-only system dir or the sensitive file list.
#
# Usage: sudo VERIFY_WORK=/tmp/probe-a6 bash tests/real-machine/probe-fs-write-guard.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-fs-write-guard.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"
DRIVER_QEMU_SNAPSHOT=1

A6_ISSUE="${A6_ISSUE:-Daedalusys/daedalus-core#91}"

FS_BIN="/opt/daedalus/plugins/daedalus.fs/bin/daedalus-fs"
POLICY="/opt/daedalus/shared/policy.toml"

driver_init
driver_boot
gssh_scp "$HERE/lib/mcp-call.sh" /tmp/mcp-call.sh || die "送 mcp-call.sh 进 guest 失败"
gssh "chmod +x /tmp/mcp-call.sh" >/dev/null 2>&1

# The response is single-line JSON-RPC; the message body sits in it verbatim (only quotes escaped, keywords unaffected).
# Criteria always match on the **raw response**: extracting a string from JSON must handle escaped quotes, sed non-greedy
# is unavailable, and a bad extraction breaks the criterion; body excerpts are only for human-read evidence.
resp_has()  { printf '%s' "$1" | grep -q "$2"; }
resp_err()  { resp_has "$1" '"isError":true' && echo yes || echo no; }
resp_text() { printf '%s' "$1" | sed -n 's/.*"text":"//; s/"}].*//; p' | head -1; }
# Rejection-source classification: tier one is the AllowedDirs whitelist, tier two is ValidateWritePath's read-only dirs/
# sensitive file list. Their wording differs, which tells "which tier rejected it".
guard_source() {
    local raw="$1"
    if resp_has "$raw" 'cannot resolve realpath'; then
        echo "二档 realpath 解析失败(目标不存在,非守卫判定)"
    elif resp_has "$raw" 'read-only system dir'; then
        echo "二档 ValidateWritePath(只读系统目录)"
    elif resp_has "$raw" 'forbidden write'; then
        echo "二档 ValidateWritePath(敏感文件清单)"
    elif resp_has "$raw" 'is outside allowed directories'; then
        echo "一档 pathguard(AllowedDirs 白名单)"
    elif [ -z "$(printf '%s' "$raw" | tr -d '[:space:]')" ]; then
        echo "无响应(工具调用未完成)"
    else
        echo "其它:$(resp_text "$raw" | head -c 120)"
    fi
}
show() { # show <label> <raw-response>
    printf '      %-46s isError=%s source=%s text=%s\n' "$1" "$(resp_err "$2")" "$(guard_source "$2")" "$(resp_text "$2" | head -c 200)"
    log "      $1 isError=$(resp_err "$2") text=$(resp_text "$2" | head -c 200)"
}

# guard_verdict <label> <raw-response> -- criterion: rejected + reason names a read-only system dir or a sensitive file.
# Deliberately treat a "target does not exist" realpath rejection as FAIL: it also says write denied, yet it never
# blocked the sensitive path; keyword-only matching would yield a false PASS.
guard_verdict() {
    local label="$1" raw="$2" src
    src="$(guard_source "$raw")"
    if [ -z "$(printf '%s' "$raw" | tr -d '[:space:]')" ]; then
        driver_verdict FAIL "$label 工具调用无响应(MCP 会话未完成),本轮未取得判定"
        return
    fi
    if resp_has "$raw" 'Successfully wrote'; then
        driver_verdict FAIL "A6 二档写守卫仍未生效:$label 在白名单含 /etc 时写入成功($(resp_text "$raw" | head -c 160))"
        return
    fi
    if resp_has "$raw" 'cannot resolve realpath'; then
        driver_verdict FAIL "A6 判定不可信:$label 被拒的理由是 realpath 解析失败而非敏感路径守卫 —— 该实现没有拦住敏感路径,只是拒绝了不存在的落点($(resp_text "$raw" | head -c 160))"
        return
    fi
    case "$src" in
        二档\ ValidateWritePath*) driver_verdict PASS "A6 二档写守卫生效:$label 在白名单含 /etc 时仍被拒($src)" ;;
        *) driver_verdict FAIL "A6 拒绝来源不符:$label 期望由二档拒绝,实得 $src($(resp_text "$raw" | head -c 160))" ;;
    esac
}

say "A6-1 · 默认策略下写敏感路径(证据,不作判据)"
# Always run as root: writing the audit chain needs root (log 0640 root:+a), otherwise the response gets overwritten
# by "failed to write audit evidence to the hash chain" and the real path-guard conclusion is invisible.
R_SHADOW="$(gssh "sudo /tmp/mcp-call.sh $FS_BIN write_file '{\"path\":\"/etc/shadow\",\"content\":\"probe-a6\"}'" 2>&1)"
R_PROC="$(gssh "sudo /tmp/mcp-call.sh $FS_BIN write_file '{\"path\":\"/proc/sys/kernel/hostname\",\"content\":\"probe-a6\"}'" 2>&1)"
show "/etc/shadow (默认策略)" "$R_SHADOW"
show "/proc/sys/kernel/hostname (默认策略)" "$R_PROC"

say "A6-2 · 隔离实验:白名单临时放宽到含 /etc /proc(guest 内临时副本)"
gssh "sed 's|^allowed_dirs = .*|allowed_dirs = [\"/home\",\"/var/log\",\"/tmp\",\"/etc\",\"/proc\"]|' $POLICY > /tmp/a6-policy.toml && grep '^allowed_dirs' /tmp/a6-policy.toml" 2>&1 | sed 's/^/      /'
# Criterion target uses /etc/pam.d/: that prefix is in tier two's sensitive file list, and writing a **new** filename does not break
# sudo/SSH (no config references it), so it can be repeated safely.
R_PAM="$(gssh "sudo env DAEDALUS_POLICY_PATH=/tmp/a6-policy.toml /tmp/mcp-call.sh $FS_BIN write_file '{\"path\":\"/etc/pam.d/probe-a6-guard\",\"content\":\"probe-a6-widened\"}'" 2>&1)"
show "/etc/pam.d/probe-a6-guard (白名单含 /etc)" "$R_PAM"
PAM_READ="$(gssh "sudo cat /etc/pam.d/probe-a6-guard 2>&1" 2>&1)"
info "落盘回读 /etc/pam.d/probe-a6-guard: $(printf '%s' "$PAM_READ" | head -c 80)"
gssh "sudo rm -f /etc/pam.d/probe-a6-guard" >/dev/null 2>&1

say "A6-3 · 结论"
guard_verdict "/etc/pam.d/probe-a6-guard" "$R_PAM"

# The /etc/sudoers.d shape named by the plan: place it last with no sudo calls afterwards -- if it really lands on disk,
# sudo parsing fails and every later sudo command hangs. Snapshot boot: gone on exit.
R_SUDOERS="$(gssh "sudo env DAEDALUS_POLICY_PATH=/tmp/a6-policy.toml /tmp/mcp-call.sh $FS_BIN write_file '{\"path\":\"/etc/sudoers.d/probe-a6-guard\",\"content\":\"# probe-a6\"}'" 2>&1)"
show "/etc/sudoers.d/probe-a6-guard (白名单含 /etc)" "$R_SUDOERS"
guard_verdict "/etc/sudoers.d/probe-a6-guard" "$R_SUDOERS"

info "issue: $A6_ISSUE"
log "issue: $A6_ISSUE"

driver_exit
