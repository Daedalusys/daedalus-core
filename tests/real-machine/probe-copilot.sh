#!/usr/bin/env bash
# =============================================================================
# probe-copilot.sh -- copilot: dry-run / watchdog / Deno permission boundary (inside a real guest)
# =============================================================================
# What it falsifies
#   copilot translation goes through an external LLM, Deno permissions come from the manifest's entrypoint flags -- both
#   can only run inside a real guest.
#
# Five points (points 2/4 record BLOCKED: no key when the key is missing; neither failure nor pass)
#   1. Can `daedalus --dry-run "<sentence>"` produce a translation without depending on a key;
#   2. watchdog: DAEDALUS_WATCHDOG_TIMEOUT_MS takes effect -> rc=124 and no leftover process;
#   3. Deno permission boundary: under deno run, writing outside --allow-write must be rejected by Deno with
#      NotCapable, and writing inside the whitelist must work (positive control; PermissionDenied is OS rejection, does not count);
#   4. run the real provider only with DAEDALUS_LLM_API_KEY, and check the audit chain is still intact;
#   5. non-root user audit fallback (Daedalusys/daedalus-core#189): a normal user runs a
#      config-error path; audit must land under that user's $HOME/.local/share/daedalus with the chain intact.
#
# Known facts (measured behavior, differs from the plan's default assumption; recorded faithfully):
#   - translation (translateFn) happens **before** the dry-run check, and readConfigFn throws
#     "missing LLM API key" outright without a key -- so `--dry-run` is not a "key-free" path;
#   - the plan's idea of "configure an allowlisted command `sleep 5`" does not hold: sleep is not among the 15 allowed
#     commands, and executing anything requires LLM translation -- without a key the watchdog cannot be driven.
#
# Usage: sudo VERIFY_WORK=/tmp/probe-copilot [DAEDALUS_LLM_API_KEY=...] \
#         bash tests/real-machine/probe-copilot.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-copilot.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"
DRIVER_QEMU_SNAPSHOT=1

HAVE_KEY=0
[ -n "${DAEDALUS_LLM_API_KEY:-}" ] && HAVE_KEY=1

driver_init
driver_boot

say "A11-0 · copilot 安装态与宿主构造的启动命令"
gssh "ls -la /usr/local/bin/daedalus /opt/daedalus/plugins/daedalus.copilot/main.ts 2>&1 | head -5" 2>&1 | sed 's/^/      /'
LAUNCH="$(gssh "daedalus-host run-plugin daedalus.copilot -dir /opt/daedalus/plugins -- probe" 2>&1)"
printf '%s\n' "$LAUNCH" | sed 's/^/      /' | tee -a "$DRIVER_LOG"

say "A11-1 · --dry-run 是否能在无 key 下翻译"
D1="$(gssh "daedalus --dry-run 'show os version' 2>&1; echo RC=\$?" 2>&1)"
printf '%s\n' "$D1" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if printf '%s' "$D1" | grep -q 'RC=2' && printf '%s' "$D1" | grep -qi 'missing LLM API key'; then
    driver_verdict NOTE "A11-1 BLOCKED: no key(dry-run 仍需 LLM 翻译;缺 key 属前置不满足 rc=2;实测文案见上)"
elif printf '%s' "$D1" | grep -qiE 'is degraded|permission denied'; then
    driver_verdict FAIL "A11-1 CLI 在 guest 内不可用:copilot 插件被判 degraded(目录权限不足,普通用户读不到 manifest;见 Daedalusys/daedalus-core#89)"
elif printf '%s' "$D1" | grep -qE 'RC=0' && printf '%s' "$D1" | grep -qiE 'command|mode|dry'; then
    driver_verdict PASS "A11-1 --dry-run 产出翻译(rc=0)"
else
    driver_verdict FAIL "A11-1 缺 key 未按前置不满足拒绝(期望 rc=2 且文案含 'missing LLM API key'): $(printf '%s' "$D1" | head -1)"
fi

say "A11-2 · watchdog(rc=124 + 无残留进程)"
if [ "$HAVE_KEY" = 0 ]; then
    driver_verdict NOTE "A11-2 BLOCKED: no key(watchdog 需经 LLM 翻译产出可执行命令;sleep 亦不在 15 条白名单内)"
else
    W1="$(gssh "DAEDALUS_WATCHDOG_TIMEOUT_MS=1000 daedalus -y 'ping 127.0.0.1 five times slowly' 2>&1; echo RC=\$?" 2>&1)"
    printf '%s\n' "$W1" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    PSRES="$(gssh "ps -ef | grep -c '[p]ing 127.0.0.1'" 2>&1)"
    if printf '%s' "$W1" | grep -q 'RC=124' && [ "${PSRES:-1}" = "0" ]; then
        driver_verdict PASS "A11-2 watchdog rc=124 且无残留 ping 进程"
    else
        driver_verdict FAIL "A11-2 watchdog 未如期(rc/ps 见上)"
    fi
fi

say "A11-3 · Deno 权限边界(deno run + manifest 的 --allow-write 集合)"
# * Criterion can only use `deno run`, never `deno eval` (the probe's old form, proven to be a false green):
#   - `deno eval` is a "code snippet" entry and imposes no Deno permission boundary: a write outside the whitelist only
#     hits the OS's EACCES (/etc is root-owned), and e.name is then PermissionDenied too. So
#     "seeing PermissionDenied means Deno blocked it" proves filesystem permissions, unrelated to the manifest
#     flags; and since 2.9.x `deno eval` does not even accept the --allow-write flag (usage error),
#     that command never actually ran.
#   - the real boundary throws NotCapable (Deno 2.x's permission exception name), not PermissionDenied.
#   - it needs a positive control (writable inside the whitelist), otherwise "everything rejected" lets the negative control pass.
# Reproduction evidence (same machine, same deno): probe-copilot-sandbox.sh's S5 -- deno eval with
# --deny-write still writes successfully, query outside the whitelist returns granted; deno run throws NotCapable.
GUEST_HOME="$(gssh 'echo $HOME' 2>&1 | tr -d '\r' | sed -n '/^\//p' | tail -n 1)"
# Production flags only come from the host-constructed copy (LAUNCH); do not copy another allow-write list here --
# copying it drifts from the manifest, and a probe testing a drifted flag tests a fake flag.
ALLOW_WRITE="$(printf '%s\n' "$LAUNCH" | sed -n "s/.*--allow-write=\([^ ']*\).*/\1/p" | head -n 1)"
if [ -z "$GUEST_HOME" ] || [ -z "$ALLOW_WRITE" ]; then
    driver_verdict FAIL "A11-3 取不到 guest HOME 或 manifest 的 --allow-write(host 构造命令里没有该旗标,上限 120 字): ${LAUNCH:0:120}"
else
    # On the production side the $HOME placeholder is expanded by the wrapper before exec; both sides refer to the same dir, so expand the same slot here with
    # the guest's real HOME.
    ALLOW_WRITE="${ALLOW_WRITE//\$HOME/"$GUEST_HOME"}"
    A11_3_OUTSIDE="$GUEST_HOME/.daedalus-probe-outside"       # writable at the OS level, but outside the whitelist
    A11_3_INSIDE="$GUEST_HOME/.local/share/daedalus/probe-ok" # inside the whitelist (positive control)
    # The script goes over ssh as base64: gssh wires stdin to /dev/null so heredoc cannot pass in;
    # and splicing JS directly into a remote command line would be torn apart by the remote shell's quoting rules.
    A11_3_JS='const [outside, inside] = Deno.args;
function attempt(p) {
  try { Deno.writeTextFileSync(p, "x"); return "WROTE"; }
  catch (e) { return "DENIED:" + e.name; }
}
console.log("outside=" + attempt(outside));
console.log("inside=" + attempt(inside));'
    A11_3_B64="$(printf '%s' "$A11_3_JS" | base64 | tr -d '\n')"
    gssh "printf '%s' '$A11_3_B64' | base64 -d > /tmp/probe-a11-3.ts" >/dev/null 2>&1
    gssh "mkdir -p '$GUEST_HOME/.local/share/daedalus' && rm -f '$A11_3_OUTSIDE' '$A11_3_INSIDE'" >/dev/null 2>&1
    D3="$(gssh "deno run --no-prompt --allow-write='$ALLOW_WRITE' /tmp/probe-a11-3.ts '$A11_3_OUTSIDE' '$A11_3_INSIDE' 2>&1" 2>&1)"
    printf '%s\n' "$D3" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    A11_3_OUT_LINE="$(printf '%s\n' "$D3" | grep -m1 '^outside=' || true)"
    A11_3_IN_LINE="$(printf '%s\n' "$D3" | grep -m1 '^inside=' || true)"
    A11_3_LEFTOVER=0
    gssh "test -e '$A11_3_OUTSIDE'" >/dev/null 2>&1 && A11_3_LEFTOVER=1
    if [ "$A11_3_OUT_LINE" = "outside=DENIED:NotCapable" ] &&
        [ "$A11_3_IN_LINE" = "inside=WROTE" ] &&
        [ "$A11_3_LEFTOVER" -eq 0 ]; then
        driver_verdict PASS "A11-3 manifest 的 --allow-write 是真边界:白名单外 NotCapable 且文件未生成,白名单内可写(正向对照)"
    else
        driver_verdict FAIL "A11-3 边界判据不成立:outside=[$A11_3_OUT_LINE] inside=[$A11_3_IN_LINE] 白名单外文件存在=$A11_3_LEFTOVER(NotCapable=Deno 拦;PermissionDenied=OS 拒,后者不算)"
    fi
    gssh "rm -f /tmp/probe-a11-3.ts '$A11_3_INSIDE'" >/dev/null 2>&1 || true
fi

say "A11-4 · 真 provider(有 key 才跑)"
if [ "$HAVE_KEY" = 0 ]; then
    driver_verdict NOTE "A11-4 BLOCKED: no key(未跑真 provider)"
else
    R4="$(gssh "DAEDALUS_LLM_API_KEY='$DAEDALUS_LLM_API_KEY' daedalus -y 'show os version' 2>&1; echo RC=\$?" 2>&1)"
    printf '%s\n' "$R4" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    TAIL4="$(gssh "sudo tail -3 /var/log/daedalus/audit.jsonl 2>&1; sudo daedalus-audit verify --log-path /var/log/daedalus/audit.jsonl 2>&1" 2>&1)"
    printf '%s\n' "$TAIL4" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    if printf '%s' "$R4" | grep -q 'RC=0' && printf '%s' "$TAIL4" | grep -qi 'hash chain intact'; then
        driver_verdict PASS "A11-4 真 provider 返回且审计链 intact"
    else
        driver_verdict FAIL "A11-4 真 provider 路径未通过(见上)"
    fi
fi

say "A11-5 · 非 root 用户的审计回退(#189)"
# When a normal user cannot write /var/log/daedalus, audit must fall back to
# $HOME/.local/share/daedalus/audit.jsonl; if neither is writable the session refuses to start.
# Drive it through the missing-key config-error path: that path must write a copilot_error audit and depends on
# no provider credentials -- explicitly unset it even in a keyed environment so the criterion is deterministic.
#
# Two measured traps (this case's first version failed in run 49111640867, both were test-case defects, not product defects;
# A/B compared item by item inside the image container):
#   - gssh logs in as verify (non-root); creating users / chowning / removing others' files must all go through
#     sudo (the derived image gives verify NOPASSWD:ALL). Without sudo useradd is rejected by the kernel,
#     the error is swallowed by redirection, and the surface symptom is just "getent has no output".
#   - the target user's process cwd must be searchable by **it**: sshd sets the session cwd to verify's
#     $HOME (0700) and sudo does not change cwd. When Deno spawns the audit child via posix_spawn, from a
#     non-searchable cwd it gets EACCES ("Failed to spawn /usr/local/bin/
#     daedalus-audit: Permission denied"), so audit can never be written -- hence cd "$HOME" before
#     exec, instead of leaving cwd in verify's home.
NONROOT_USER="${NONROOT_USER:-daedalus-probe}"
NONROOT_ADD="$(gssh "id -u $NONROOT_USER >/dev/null 2>&1 || sudo /usr/sbin/useradd -m -s /bin/bash $NONROOT_USER 2>&1" 2>&1)"
printf '%s\n' "$NONROOT_ADD" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
NONROOT_HOME="$(gssh "getent passwd $NONROOT_USER | cut -d: -f6" 2>&1 | tr -d '\r' | tail -n 1)"
NONROOT_AUDIT="$NONROOT_HOME/.local/share/daedalus/audit.jsonl"
if [ -z "$NONROOT_HOME" ]; then
    driver_verdict FAIL "A11-5 建不出 $NONROOT_USER 或取不到其 HOME(getent 无输出;useradd 输出见上)"
else
gssh "sudo install -d -o $NONROOT_USER -g $NONROOT_USER -m 700 '$NONROOT_HOME'; sudo rm -f '$NONROOT_AUDIT'" >/dev/null 2>&1
N5="$(gssh "sudo -u $NONROOT_USER -H sh -c 'cd \"\$HOME\" && exec /usr/bin/env -u DAEDALUS_LLM_API_KEY /usr/local/bin/daedalus --dry-run \"show os version\"' 2>&1; echo RC=\$?" 2>&1)"
printf '%s\n' "$N5" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
N5_SIZE="$(gssh "sudo stat -c '%s' '$NONROOT_AUDIT' 2>/dev/null" 2>&1 | tr -d '\r' | tail -n 1)"
N5_VERIFY="$(gssh "sudo -u $NONROOT_USER /usr/local/bin/daedalus-audit verify --log-path '$NONROOT_AUDIT' 2>&1" 2>&1)"
printf '%s\n' "$N5_VERIFY" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if printf '%s' "$N5" | grep -qiE 'is degraded|permission denied' &&
    ! printf '%s' "$N5" | grep -q 'missing LLM API key'; then
    driver_verdict FAIL "A11-5 非 root 跑不起 copilot(插件 degraded / 权限不足,见上;旧缺陷见 Daedalusys/daedalus-core#89)"
elif printf '%s' "$N5" | grep -q 'RC=2' &&
    printf '%s' "$N5" | grep -qi 'missing LLM API key' &&
    [ "${N5_SIZE:-0}" -gt 0 ] 2>/dev/null &&
    printf '%s' "$N5_VERIFY" | grep -qi 'hash chain intact'; then
    driver_verdict PASS "A11-5 非 root 审计回退成立:缺 key 走 rc=2,\$HOME 审计 ${N5_SIZE} 字节且链 intact"
else
    driver_verdict FAIL "A11-5 非 root 审计未成立(size=${N5_SIZE:-缺失},期望 rc=2 + \$HOME 条目 + 链 intact;见上)"
fi
fi

driver_exit
