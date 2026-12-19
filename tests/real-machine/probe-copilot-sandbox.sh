#!/usr/bin/env bash
# =============================================================================
# probe-copilot-sandbox.sh -- technical probe for putting copilot into an OS-level sandbox (core#117, S1-S5)
# =============================================================================
# Answers only "can it work", changes no product code: writes nothing to /etc, no unit changes, installs no packages; writes land only in $WORK,
# /var/tmp and $HOME/.local/share/daedalus (deleted after), and root mode additionally drops a deno relay copy in /usr/local/bin
# (only that dir is SELinux bin_t; also deleted on exit). Criteria accept only measured evidence (Seccomp:
# field / fd tty attribute / syscall return / process alive), not systemd-run's exit code -- when a property is
# silently ignored the exit code is still 0, and that is the false green to catch.
#
# S1 JIT vs MemoryDenyWriteExecute + seccomp | S2 can --scope carry Protect*/SystemCallFilter
# S3 TTY and Ctrl-C under candidate shapes       | S4 does IPAddressAllow/Deny really block
# S5 e.name when Deno rejects a write (trustworthiness of the old probe's D3 criterion)
#
# Both manager shapes must run, with separate verdicts: root uses system manager, DynamicUser / Protect* /
# IPAddressDeny are applied by pid1; a normal user uses user manager, where the same properties may be silently ignored.
# As non-root the system manager shape records NOTE BLOCKED and evidence comes from the equivalent user manager shape;
# BLOCKED is never converted to PASS.
# Usage: bash tests/real-machine/probe-copilot-sandbox.sh   # output is evidence, redirect to archive it
#        sudo bash tests/real-machine/probe-copilot-sandbox.sh  # system manager shape
# Exit code: 0 = no FAIL (BLOCKED is not failure), 1 = has FAIL.
# =============================================================================
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
WORK="${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/probe-copilot-sandbox.XXXXXX")}"
# The negative path must be "writable by the current user but not in the allow set": pick /var/tmp (not under /tmp, not under $HOME).
OUTSIDE="/var/tmp/probe-copilot-sandbox-outside"
mkdir -p "$WORK"
IS_ROOT=0; [ "$(id -u)" -eq 0 ] && IS_ROOT=1
STAGED_DENO=""   # in root mode, the path of the bin_t relay copy; cleanup removes it
pass_n=0 fail_n=0 blocked_n=0

say()     { printf '\n== %s ==\n' "$*"; }
ev()      { sed 's/^/      /'; }
pass()    { pass_n=$((pass_n+1));       printf 'PASS %s\n' "$*"; }
fail()    { fail_n=$((fail_n+1));       printf 'FAIL %s\n' "$*"; }
blocked() { blocked_n=$((blocked_n+1)); printf 'NOTE BLOCKED %s\n' "$*"; }

cleanup() {
  systemctl --user reset-failed 'probe117-*' >/dev/null 2>&1 || true
  # The root-mode transient unit lives in the system manager; user manager cannot clean it up.
  [ "$IS_ROOT" = 1 ] && systemctl reset-failed 'probe117-*' 'probe-*' >/dev/null 2>&1 || true
  for f in "$WORK"/sig-*.innerpid; do [ -r "$f" ] && kill "$(cat "$f")" 2>/dev/null; done
  # The relay copy was installed by the probe itself and must be removed -- otherwise an orphan deno stays in /usr/local/bin.
  [ -n "${STAGED_DENO:-}" ] && rm -f "$STAGED_DENO"
  rm -rf "$OUTSIDE"
  return 0
}
trap cleanup EXIT

# ------------------------------------------------------------ environment triple ------
say "环境三元组(结论绑定版本,否则不可复现)"
printf 'euid=%s root=%s work=%s\n' "$(id -u)" "$IS_ROOT" "$WORK" | ev

# DENO_BIN can be named by env: the lab root's PATH has no asdf shim, and the probe must be able to name
# the same deno explicitly, otherwise the "root shape" is entirely BLOCKED because no interpreter is found.
DENO_BIN="${DENO_BIN:-$(command -v deno 2>/dev/null || true)}"
if [ -z "$DENO_BIN" ]; then
  DENO_BIN="$(ls -d /home/*/.asdf/installs/deno/*/bin/deno /usr/local/bin/deno /usr/bin/deno 2>/dev/null | sort -V | tail -1)"
fi
if [ -z "$DENO_BIN" ]; then
  blocked "S0 无 deno —— S1/S3/S5 全部无法取证"
  printf -- '---------------- %d PASS / %d FAIL / %d BLOCKED ----------------\n' "$pass_n" "$fail_n" "$blocked_n"
  printf 'RESULT: SELFTEST FAIL (1)\n'
  exit 1
fi
# The asdf shim only resolves the real version via $HOME/.asdf: root has $HOME=/root and the same shim fails to resolve
# deno, making the probe criteria drift with the executing user. Always pin the real binary, so everyone runs the same deno.
resolve_deno() {
  local p="${1:-}" cand
  case "$p" in
    */shims/*)
      cand="$(asdf where deno 2>/dev/null || true)"; cand="${cand%/}/bin/deno"
      if [ ! -x "$cand" ]; then
        cand="$(ls -d /home/*/.asdf/installs/deno/*/bin/deno 2>/dev/null | sort -V | tail -1)"
      fi
      [ -x "${cand:-}" ] && { printf '%s' "$cand"; return; }
      ;;
  esac
  printf '%s' "$p"
}
DENO_BIN="$(resolve_deno "$DENO_BIN")"
printf 'deno 真二进制: %s\n' "$DENO_BIN" | ev
# The verdict must be bound to versions, or it is not reproducible -- print the triple here to capture the actual deno version.
printf '环境三元组: systemd=%s | deno=%s | kernel=%s\n' \
  "$(systemctl --version | head -1 | awk '{print $2}')" \
  "$("$DENO_BIN" --version 2>/dev/null | head -1)" "$(uname -r)" | ev

# Processes in a DynamicUser unit cannot read a normal user's home (0700), and deno lives there -> run it as-is
# and the failure becomes "cannot read interpreter" rather than the property under test. Copy it to a 0755 temp dir and use that.
WORK_EXEC="$WORK/exec"; mkdir -p "$WORK_EXEC/deno-cache"; chmod 0755 "$WORK" "$WORK_EXEC"; chmod 0777 "$WORK_EXEC/deno-cache"
DENO_EXEC="$DENO_BIN"
if cp -f "$DENO_BIN" "$WORK_EXEC/deno" 2>/dev/null; then
  chmod 0755 "$WORK_EXEC/deno"
  DENO_EXEC="$WORK_EXEC/deno"
  printf 'DynamicUser 用副本: %s\n' "$DENO_EXEC" | ev
fi
# A DynamicUser unit has no HOME, so Deno's compilation cache has nowhere to go -> explicitly give a writable DENO_DIR.
# Note: must use --setenv, not -p "Environment=A=1 B=2" -- systemd-run splits on whitespace and turns
# "B=2" into another property, then treats it as the command to exec (measured "Failed to find executable B=2").
DENO_SETENV=(--setenv="HOME=$WORK_EXEC" --setenv="DENO_DIR=$WORK_EXEC/deno-cache")

# Manager shape: euid 0 uses system manager (pid1 applies DynamicUser / Protect* / BPF),
# otherwise user manager. The two have different capabilities, so the same case is judged separately per shape.
if [ "$IS_ROOT" = 1 ]; then
  MGR=(systemd-run);                 MGR_LABEL="system manager(root)"
else
  MGR=(systemd-run --user);          MGR_LABEL="user manager(uid $(id -u))"
fi
printf 'manager: %s\n' "$MGR_LABEL" | ev

# System manager units run in the SELinux unconfined_service_t domain: it can **read** user_home_t /
# user_tmp_t but cannot **execute** them (measured 203/EXEC, log "Unable to locate executable:
# Permission denied"; SELinux policy does not stop unconfined_t from executing home files). Only files in a bin_t dir
# can be executed by the unit -- so root mode copies deno into /usr/local/bin and uses that, deleting it on exit.
DENO_UNIT="$DENO_EXEC"
if [ "$IS_ROOT" = 1 ]; then
  for cand in /usr/local/bin/deno-probe117 /usr/libexec/deno-probe117; do
    [ -d "$(dirname "$cand")" ] || continue
    if install -m 0755 "$DENO_BIN" "$cand" 2>/dev/null; then
      STAGED_DENO="$cand"; DENO_UNIT="$cand"; break
    fi
  done
  if [ -n "${STAGED_DENO:-}" ]; then
    printf 'SELinux bin_t 中转副本(单元可执行): %s\n' "$STAGED_DENO" | ev
  else
    printf '!! 没有 bin_t 目录可放中转副本 → 单元内很可能 203/EXEC,结论以 S0 为准\n' | ev
  fi
fi

# WorkingDirectory pinned to the repo root: the asdf shim's version resolution drifts with cwd; pinning keeps it the same deno inside the unit.
urun()  { timeout 40 "${MGR[@]}" --quiet --wait --collect --pipe -p WorkingDirectory="$REPO" "$@"; }
# Variant without --quiet: reading the unit exit state (code=dumped/status=SYS appears only in non-quiet output).
urunv() { timeout 40 "${MGR[@]}" --wait --collect --pipe -p WorkingDirectory="$REPO" "$@"; }
INUNIT_VER="$(urun "$DENO_UNIT" --version 2>&1 | head -1)"
printf 'unit 内 deno: %s\n' "${INUNIT_VER:-<空>}" | ev
# The precondition holds only when a real version number is printed. When it cannot run in the unit, head -1 grabs systemd's error
# ("Failed to find executable ..." / "Failed to start transient service unit ..."),
# which is non-empty but not a version number -- judging only "non-empty" would make every later case emit a pile of FAILs, while the right behavior is
# one NOTE BLOCKED (missing precondition is never converted to PASS, nor disguised as "proposal does not hold").
if ! printf '%s' "${INUNIT_VER:-}" | grep -qE '^deno [0-9]'; then
  blocked "S0 $MGR_LABEL 起不来单元,或单元里跑不起 deno($DENO_UNIT):${INUNIT_VER:-<无输出>}"
  printf -- '---------------- %d PASS / %d FAIL / %d BLOCKED ----------------\n' "$pass_n" "$fail_n" "$blocked_n"
  printf 'RESULT: SELFTEST FAIL (1)\n'
  exit 1
fi

JIT='const f = new Function("a","b","return a+b"); let s=0; for (let i=0;i<2e5;i++) s=f(s,i); console.log("JIT_OK", s>0)'

# ======================================================== S1: JIT vs W^X ======
say "S1 · V8 JIT 与 MemoryDenyWriteExecute / seccomp 的兼容性(最可能否掉提议的一条)"

# The plan's literal shape (system manager + DynamicUser + seccomp + W^X). Deliberately no --quiet here:
# when killed by seccomp stdout is empty, and reading only stdout would misreport "killed by SIGSYS" as "no output".
S1_PLAN="$(timeout 40 systemd-run --wait --collect --pipe \
  -p DynamicUser=yes -p ProtectSystem=strict -p NoNewPrivileges=yes \
  -p SystemCallFilter=@system-service -p 'SystemCallFilter=~@privileged @resources @obsolete' \
  -p MemoryDenyWriteExecute=yes "${DENO_SETENV[@]}" \
  "$DENO_UNIT" eval "$JIT" 2>&1)"
printf 'S1-plan 计划原文(系统 manager + DynamicUser + seccomp + W^X)关键行:\n' | ev
printf '%s\n' "${S1_PLAN:-<无输出>}" \
  | grep -E 'JIT_OK|Fatal error|Check failed|Main processes terminated|Finished with result|Failed to' | ev
# Drop only seccomp (keep DynamicUser/ProtectSystem/W^X): attribute "who killed it" separately.
S1_PLAN_WX="$(timeout 40 systemd-run --quiet --wait --collect --pipe \
  -p DynamicUser=yes -p ProtectSystem=strict -p NoNewPrivileges=yes \
  -p MemoryDenyWriteExecute=yes "${DENO_SETENV[@]}" "$DENO_UNIT" eval "$JIT" 2>&1)"
printf 'S1-plan 去掉 seccomp(只剩 DynamicUser+ProtectSystem+W^X): %s\n' \
  "$(printf '%s' "${S1_PLAN_WX:-<无输出>}" | grep -E '^JIT_OK true|Check failed|Fatal error' | grep -v 'Args:' | head -1)" | ev
if printf '%s' "$S1_PLAN" | grep -q 'JIT_OK true'; then
  pass "S1-plan 计划原文形态跑通(系统 manager + DynamicUser 下 V8 存活)"
elif printf '%s' "$S1_PLAN" | grep -Eq 'status=[0-9]+/SYS|Bad system call'; then
  fail "S1-plan 计划原文形态被 seccomp 打死(SIGSYS $(printf '%s' "$S1_PLAN" | grep -Eo 'status=[0-9]+/SYS' | head -1));同一形态摘掉 seccomp 后 → $(printf '%s' "${S1_PLAN_WX:-<无输出>}" | grep -E '^JIT_OK true|Check failed|Fatal error' | grep -v 'Args:' | head -1)"
elif [ "$IS_ROOT" = 1 ]; then
  fail "S1-plan 以 root 跑计划原文形态失败:$(printf '%s' "$S1_PLAN" | grep -E 'Check failed|Fatal error|Failed to' | head -1)"
else
  blocked "S1-plan 计划原文形态需 root(实测: $(printf '%s' "$S1_PLAN" | head -1))—— 下面的 user manager 等效形态才是本机真证据"
fi

# Only W^X on (no seccomp): prove "V8 needs writable+executable pages" on its own.
S1_WX="$(urun -p MemoryDenyWriteExecute=yes "$DENO_UNIT" eval "$JIT" 2>&1)"
printf 'S1-W^X(只 MemoryDenyWriteExecute=yes)关键行:\n' | ev
printf '%s\n' "${S1_WX:-<无输出>}" | grep -E 'Fatal error|Check failed|JIT_OK|panicked|Version:' | ev
if printf '%s' "$S1_WX" | grep -q 'JIT_OK true'; then
  pass "S1 W^X 下 V8 JIT 存活"
else
  fail "S1 MemoryDenyWriteExecute=yes 直接杀死 V8:$(printf '%s' "$S1_WX" | grep -E 'Fatal error|Check failed' | head -1)"
fi

# Only seccomp on (no W^X): default action is SIGSYS, so failure does not show in strings; read the unit exit state.
S1_SEC_OUT="$(urunv -p SystemCallFilter=@system-service "$DENO_UNIT" eval "$JIT" 2>&1)"
printf 'S1-seccomp(只 SystemCallFilter=@system-service,不 --quiet 以取退出态):\n' | ev
printf '%s\n' "$S1_SEC_OUT" | grep -E 'Main processes terminated|Finished with result|JIT_OK' | ev
printf 'unprivileged 形参提示:改 SystemCallErrorNumber=EPERM 后同一 filter → %s\n' \
  "$(urun -p SystemCallFilter=@system-service -p SystemCallErrorNumber=EPERM "$DENO_UNIT" eval "$JIT" 2>&1 | head -1)" | ev
printf 'W^X + seccomp + SystemCallErrorNumber=EPERM(把 seccomp 致死因素摘掉后只剩 W^X):\n' | ev
urun -p MemoryDenyWriteExecute=yes -p SystemCallFilter=@system-service -p SystemCallErrorNumber=EPERM \
  "$DENO_UNIT" eval "$JIT" 2>&1 | grep -E 'Fatal error|Check failed|JIT_OK' | ev
# Criterion: "killed by SIGSYS" shows in systemd output as status=31/SYS (the old form code=dumped/status=SYS
# only matched one layout). Positive evidence must be JIT_OK, otherwise never PASS -- the previous version,
# when string matching failed, fell into else and reported "no extra kill", which measured a SIGSYS crash as PASS (false green).
if printf '%s' "$S1_SEC_OUT" | grep -Eq 'status=[0-9]+/SYS|code=dumped[^ ]*.*SYS|Bad system call'; then
  fail "S1 纯 seccomp(@system-service)也会杀 deno:单元退出态 $(printf '%s' "$S1_SEC_OUT" | grep -Eo 'code=dumped, status=[0-9]+/SYS|Main processes terminated[^$]*' | head -1);换 SystemCallErrorNumber=EPERM 即恢复 → 死因是 syscall 白名单差集,不是 W^X 单独一条"
elif printf '%s' "$S1_SEC_OUT" | grep -q 'JIT_OK true'; then
  pass "S1 纯 seccomp(@system-service)下 deno 存活且 JIT 跑通(退出态见上)"
else
  fail "S1 纯 seccomp 结果不可判定(既未见 SIGSYS 退出态,也无 JIT_OK 正向证据):$(printf '%s' "$S1_SEC_OUT" | tail -1)"
fi
# Pin "where the gap is" to a concrete syscall: deno startup calls pkey_alloc (V8's pkey reservation). @system-service
# does not contain it in its atomic set (recursive expansion checked by hand with systemd-analyze syscall-filter, see issue comment),
# which explains why it survives once mapped to EPERM but dies on default SIGSYS.
if command -v strace >/dev/null 2>&1; then
  strace -f -qq -e trace=all -o "$WORK/deno.strace" "$DENO_BIN" eval 'console.log(1)' >/dev/null 2>&1
  PKEY_SEEN="$(grep -c pkey_alloc "$WORK/deno.strace" 2>/dev/null || true)"; PKEY_SEEN="${PKEY_SEEN:-0}"
  printf 'deno 启动期 pkey_alloc 调用次数: %s(@system-service 不含该 syscall)\n' "$PKEY_SEEN" | ev
fi

S1_JL="$(urun -p MemoryDenyWriteExecute=yes -p SystemCallFilter=@system-service -p SystemCallErrorNumber=EPERM \
  "$DENO_UNIT" eval --v8-flags=--jitless "$JIT" 2>&1)"
printf 'S1-逃生门(W^X + seccomp + --v8-flags=--jitless): %s\n' "$(printf '%s' "${S1_JL:-<无输出>}" | tr '\n' ' ' | cut -c1-120)" | ev
if printf '%s' "$S1_JL" | grep -q 'JIT_OK true'; then
  pass "S1 逃生门成立:--v8-flags=--jitless 下 W^X + seccomp 全开仍存活(代价 = 放弃 V8 优化 JIT)"
else
  blocked "S1 逃生门未成立(--jitless 亦失败),S1 只剩「沙箱内跑不了 copilot」这一结论"
fi

# ==================================================== S2: can scope carry properties ==
say "S2 · systemd-run --scope 是否真能施加 Protect*/SystemCallFilter(看证据不看返回码)"
SCOPE_REJ=0
for prop in "ProtectSystem=strict" "SystemCallFilter=@system-service" "MemoryDenyWriteExecute=yes" \
            "NoNewPrivileges=yes" "RestrictAddressFamilies=AF_UNIX" "RestrictNetworkInterfaces=lo"; do
  out="$(timeout 20 "${MGR[@]}" --quiet --scope -p "$prop" true 2>&1)"
  printf 'scope -p %-38s → %s\n' "$prop" "${out:-<接受>}" | ev
  printf '%s' "$out" | grep -qi 'Unknown assignment' && SCOPE_REJ=$((SCOPE_REJ+1))
done
if [ "$SCOPE_REJ" -gt 0 ]; then
  fail "S2 --scope 拒收沙箱属性:$SCOPE_REJ/6 条被 systemd-run 直接判「Unknown assignment」→ scope 形态不可用,只能走 service 形态"
else
  pass "S2 --scope 接受了全部六条属性(是否生效另看证据)"
fi

SVC_OUT="$(urun -p ProtectSystem=strict -p SystemCallFilter=@system-service -p SystemCallErrorNumber=EPERM \
  bash -c 'grep -E "^Seccomp:" /proc/self/status; findmnt -no OPTIONS / 2>/dev/null || awk "\$2==\"/\"{print \$4}" /proc/self/mounts' 2>&1)"
printf 'S2-service(ProtectSystem=strict + seccomp)逐字:\n%s\n' "$SVC_OUT" | ev
SECCOMP_MODE="$(printf '%s' "$SVC_OUT" | awk '/^Seccomp:/{print $2; exit}')"
ROOT_OPTS="$(printf '%s' "$SVC_OUT" | tail -1)"
case "${SECCOMP_MODE:-}" in
  2) pass "S2 service 形态 seccomp 真生效(Seccomp: 2)" ;;
  *) fail "S2 service 形态 seccomp 未生效(Seccomp: ${SECCOMP_MODE:-缺失})" ;;
esac
if printf '%s' "$ROOT_OPTS" | grep -q '^ro'; then
  pass "S2 service 形态 ProtectSystem=strict 真生效(/ 为 ro)"
elif [ "$IS_ROOT" = 1 ]; then
  fail "S2 系统 manager 下 ProtectSystem=strict 也没把 / 置 ro → 该属性对本单元无效"
else
  blocked "S2 ProtectSystem=strict 在 user manager 下被接受但不生效(/ 仍 rw,journal 无警告),系统 manager 形态需 root → 生产单元由 pid1 执行,本机无法取证"
fi

# ========================================================= S3: TTY and signals ====
say "S3 · TTY(isTerminal)与 Ctrl-C 在候选形态下是否保住"
TTYPROBE='console.log("ISATTY", Deno.stdin.isTerminal(), Deno.stdout.isTerminal(), Deno.stderr.isTerminal())'
# Build a real pty: prefer util-linux's `script`; the lab may not have script (measured: Fedora lacks util-linux's
# script binary), then fall back to python3's pty.fork(). Both give a real tty -- pipes cannot fake it,
# under a pipe isTerminal is always false, which would misjudge a candidate shape as losing TTY.
PTY_HOW=""
if command -v script >/dev/null 2>&1; then
  PTY_HOW="script(util-linux)"
  pty_sh() { script -qec "$1" /dev/null 2>&1; }
elif command -v python3 >/dev/null 2>&1; then
  PTY_HOW="python3 pty.fork"
  pty_sh() {
    python3 -c '
import os, pty, select, sys
pid, fd = pty.fork()
if pid == 0:
    os.execv("/bin/sh", ["/bin/sh", "-c", sys.argv[1]])
buf = b""
while True:
    try:
        r, _, _ = select.select([fd], [], [], 30)
        if not r:
            break
        chunk = os.read(fd, 4096)
    except OSError:
        break
    if not chunk:
        break
    buf += chunk
os.waitpid(pid, 0)
sys.stdout.write(buf.decode("utf-8", "replace"))
' "$1"
  }
fi

if [ -n "$PTY_HOW" ]; then
  printf 'pty 装置: %s\n' "$PTY_HOW" | ev
  MGR_STR="${MGR[*]}"
  tty_row() { local label="$1"; shift
    local o; o="$(pty_sh "$*" | tr -d '\r' | grep -o 'ISATTY.*' | head -1)"
    printf '%-16s %s\n' "$label" "${o:-<无输出>}" | ev; printf '%s' "${o:-}"; }
  T_BARE="$(tty_row  "裸执行"     "$DENO_BIN eval '$TTYPROBE'")"
  T_SCOPE="$(tty_row "--scope"    "timeout 20 $MGR_STR --quiet --scope $DENO_UNIT eval '$TTYPROBE'")"
  T_PIPE="$(tty_row  "unit --pipe" "timeout 20 $MGR_STR --quiet --wait --collect --pipe $DENO_UNIT eval '$TTYPROBE'")"
  T_PTY="$(tty_row   "unit --pty"  "timeout 20 $MGR_STR --quiet --wait --collect --pty $DENO_UNIT eval '$TTYPROBE'")"
  T_NOPTY="$("$DENO_BIN" eval "$TTYPROBE" 2>&1 | grep -o 'ISATTY.*' | head -1)"
  printf '%-16s %s\n' "无 pty(自检)" "${T_NOPTY:-<无输出>}" | ev
  if printf '%s' "$T_NOPTY" | grep -q 'ISATTY false false false'; then
    pass "S3 测法自检:无 pty 时 isTerminal=false(读数可信)"
  else
    fail "S3 测法不可信:无 pty 时仍报 tty(${T_NOPTY:-<无输出>})"
  fi
  if printf '%s' "$T_PIPE" | grep -q 'ISATTY.*true.*true'; then
    pass "S3 候选形态(unit --pipe)在调用方为 TTY 时 stdin/stdout isTerminal=true"
  else
    fail "S3 候选形态丢了 TTY(${T_PIPE:-<无输出>})→ #117 的「wrapper 经 unit 进沙箱」不成立"
  fi
else
  blocked "S3 既无 script(util-linux) 也无 python3,无法造 pty"
fi

cat > "$WORK/sig-inner.sh" <<'INNER'
#!/usr/bin/env bash
# Fake daedalus-shell: prints pid/pgid/sid, starts a long-lived child, waits for SIGINT.
echo "SIGPROBE pid=$$ pgid=$(ps -o pgid= -p $$ | tr -d ' ') sid=$(ps -o sid= -p $$ | tr -d ' ')"
echo "$$" > "$1"
sleep 120 & CH=$!
trap 'echo "RECEIVED_INT"; kill "$CH" 2>/dev/null; exit 130' INT
wait "$CH"
INNER
chmod +x "$WORK/sig-inner.sh"

# Faithful Ctrl-C simulation: the frontend must get "real controlling terminal + foreground process group".
#   - A frontend started with `&` in a non-interactive shell inherits SIGINT as SIG_IGN (measured SigIgn=0x6),
#     so processes inside the unit never receive SIGINT -- that would misjudge "shell backgrounded" as systemd not forwarding
#     signals (the previous version of this probe fell into this trap and turned a false green into a FAIL);
#   - The right way is a pty: fork a session leader holding the controlling terminal, then send SIGINT to its process group,
#     which is exactly what the terminal line discipline does on Ctrl-C.
cat > "$WORK/sig-pty.py" <<'PYEOF'
import os, pty, select, signal, sys, time
delay = float(os.environ.get("SIG_DELAY", "1.5"))
cmd = sys.argv[1:]
pid, fd = pty.fork()
if pid == 0:                      # child: new session + this pty as controlling terminal
    os.execvp(cmd[0], cmd)
buf, start, sent, status = b"", time.time(), False, None
while True:
    if not sent and time.time() - start > delay:
        try:
            os.killpg(pid, signal.SIGINT)   # same as the terminal sending Ctrl-C to the foreground process group
        except ProcessLookupError:
            pass
        sent = True
    try:
        r, _, _ = select.select([fd], [], [], 0.2)
    except OSError:
        break
    if r:
        try:
            chunk = os.read(fd, 4096)
        except OSError:
            chunk = b""
        if not chunk:
            break
        buf += chunk
    wpid, st = os.waitpid(pid, os.WNOHANG)
    if wpid:
        status = st
        break
if status is None:
    try:
        os.killpg(pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    _, status = os.waitpid(pid, 0)
sys.stdout.write(buf.decode("utf-8", "replace"))
if os.WIFSIGNALED(status):
    sys.stdout.write("\nPTY_EXIT=signal:%d\n" % os.WTERMSIG(status))
else:
    sys.stdout.write("\nPTY_EXIT=code:%d\n" % os.WEXITSTATUS(status))
PYEOF

sig_case() { # sig_case <label> <pipe|scope>
  local label="$1" mode="$2"
  local logf="$WORK/sig-$label.log" pidf="$WORK/sig-$label.innerpid" resf="$WORK/sig-$label.result"
  : > "$logf"; rm -f "$pidf"
  local -a front_cmd
  case "$mode" in
    pipe)  front_cmd=("${MGR[@]}" --quiet --wait --collect --pipe bash "$WORK/sig-inner.sh" "$pidf") ;;
    scope) front_cmd=("${MGR[@]}" --quiet --scope             bash "$WORK/sig-inner.sh" "$pidf") ;;
  esac
  # SIG_DELAY gives the unit 1.5s to come up and write its pid file before Ctrl-C is sent.
  SIG_DELAY=1.5 python3 "$WORK/sig-pty.py" "${front_cmd[@]}" >"$logf" 2>&1
  local front_rc; front_rc="$(sed -n 's/^PTY_EXIT=//p' "$logf" | tail -1)"
  sleep 1
  local alive=no
  [ -s "$pidf" ] && kill -0 "$(cat "$pidf")" 2>/dev/null && alive=yes
  local got; got="$(awk '/RECEIVED_INT/{n++} END{print n+0}' "$logf" 2>/dev/null)"
  printf '%-8s 前端退出=%s 单元内进程存活=%s SIGINT 送达单元=%s 单元内 pid=%s\n' \
    "$mode" "${front_rc:-?}" "$alive" "${got:-0}" "$(cat "$pidf" 2>/dev/null || echo '?')" | ev
  printf '%s %s %s\n' "${front_rc:-?}" "$alive" "${got:-0}" > "$resf"
  [ -s "$pidf" ] && kill "$(cat "$pidf")" 2>/dev/null
  return 0
}

sig_case pipe pipe
read -r SIG_PIPE_RC SIG_PIPE_ALIVE SIG_PIPE_GOT < "$WORK/sig-pipe.result"
case "${SIG_PIPE_RC:-}" in
  signal:2) FRONT_KILL="前端被 SIGINT 杀死" ;;
  code:130) FRONT_KILL="前端以 130 退出" ;;
  *)        FRONT_KILL="前端退出=${SIG_PIPE_RC:-?}" ;;
esac
if [ "$SIG_PIPE_ALIVE" = yes ]; then
  fail "S3 Ctrl-C 停不住沙箱内进程:--pipe 形态 $FRONT_KILL,但单元内进程仍存活且从未收到 SIGINT(送达=${SIG_PIPE_GOT:-0})→ 前端与单元脱钩,退出会留孤儿"
elif [ "${SIG_PIPE_GOT:-0}" -ge 1 ]; then
  pass "S3 --pipe 形态 Ctrl-C 能停住单元内进程($FRONT_KILL 送达=${SIG_PIPE_GOT} 存活=$SIG_PIPE_ALIVE)"
else
  fail "S3 --pipe 形态 SIGINT 未送达单元($FRONT_KILL 送达=${SIG_PIPE_GOT:-0} 存活=$SIG_PIPE_ALIVE)→ 前端退了,单元内进程没收到信号"
fi

sig_case scope scope
read -r SIG_SCOPE_RC SIG_SCOPE_ALIVE SIG_SCOPE_GOT < "$WORK/sig-scope.result"
blocked "S3 --scope 形态的 Ctrl-C 传播不单独判定(rc=${SIG_SCOPE_RC:-?} 存活=${SIG_SCOPE_ALIVE:-?} 送达=${SIG_SCOPE_GOT:-0}):该形态本身带不了沙箱属性(S2 已证),候选形态只剩 service 形态"

# ========================================================= S4: network whitelist ====
say "S4 · IPAddressAllow/Deny 网络白名单是否真拦得住"
if command -v curl >/dev/null 2>&1; then
  AH=example.com; DH=github.com
  AH4="$(getent ahostsv4 "$AH" | awk '{print $1}' | head -1)"
  DH4="$(getent ahostsv4 "$DH" | awk '{print $1}' | head -1)"
  # curl --resolve pins name resolution locally: no DNS query inside the unit, the connection goes straight to that IP.
  # This is the only way to separate "DNS blocked (port 53)" from "target IP blocked" -- testing a bare domain name,
  # IPAddressDeny=any blocks DNS first, and the failure degrades to "cannot resolve", causes indistinguishable.
  RES_AH=(--resolve "$AH:443:${AH4:-127.0.0.1}")
  RES_DH=(--resolve "$DH:443:${DH4:-127.0.0.1}")
  a_plain="$(curl -sS -m 6 "${RES_AH[@]}" -o /dev/null -w '%{http_code}' "https://$AH" 2>/dev/null)"
  d_plain="$(curl -sS -m 6 "${RES_DH[@]}" -o /dev/null -w '%{http_code}' "https://$DH" 2>/dev/null)"
  printf '无沙箱(名字解析钉到确定 IP): %s(%s)=%s  %s(%s)=%s\n' \
    "$AH" "${AH4:-?}" "${a_plain:-ERR}" "$DH" "${DH4:-?}" "${d_plain:-ERR}" | ev
  if [ "${d_plain:-000}" = "000" ]; then
    printf '(对照: %s 本来就不可达 → 不能拿它「连不上」当拒绝证据,那是假绿;故只用可达的 %s 判)\n' "$DH" "$AH" | ev
  else
    printf '(对照: %s 无沙箱可通 → 若白名单下它不通才可能算拒绝证据)\n' "$DH" | ev
  fi
  # Side evidence: bare domain name (with DNS) under IPAddressDeny=any.
  OUT_DENY="$(urun -p IPAddressDeny=any bash -c "curl -sS -m 6 -o /dev/null -w 'code=%{http_code}' https://$AH" 2>&1)"
  printf 'IPAddressDeny=any 下访问裸域名 %s(含 DNS 环节)→ %s\n' "$AH" \
    "$(printf '%s' "${OUT_DENY:-<无输出>}" | tr '\n' ' ' | cut -c1-120)" | ev
  # Positive proof: whether IPAddressDeny=any really blocks once the IP is pinned.
  DENY_PINNED="$(urun -p IPAddressDeny=any bash -c "curl -sS -m 6 ${RES_AH[*]} -o /dev/null -w 'deny_any=%{http_code}' https://$AH" 2>&1)"
  printf 'IPAddressDeny=any 下访问钉住的 %s(%s)→ %s\n' "$AH" "${AH4:-?}" \
    "$(printf '%s' "${DENY_PINNED:-<无输出>}" | tr '\n' ' ' | cut -c1-140)" | ev
  # Positive/negative control: whitelisted IP must be reachable, non-whitelisted IP must be unreachable.
  PAIR="$(urun -p IPAddressDeny=any -p "IPAddressAllow=${AH4:-127.0.0.1}" \
    bash -c "curl -sS -m 6 ${RES_AH[*]} -o /dev/null -w 'allow=%{http_code} ' https://$AH; curl -sS -m 6 ${RES_DH[*]} -o /dev/null -w 'deny=%{http_code}' https://$DH" 2>&1)"
  printf 'IPAddressDeny=any + IPAddressAllow=%s(正:%s / 反:%s)→ %s\n' "${AH4:-?}" "$AH" "$DH" \
    "$(printf '%s' "${PAIR:-<无输出>}" | tr '\n' ' ' | cut -c1-160)" | ev
  printf 'unprivileged_bpf_disabled=%s(copilot 以普通用户跑时,BPF 过滤器装载不了)\n' \
    "$(cat /proc/sys/kernel/unprivileged_bpf_disabled 2>/dev/null || echo '?')" | ev
  printf 'manifest 现状(--allow-net 无白名单):\n' | ev
  grep -n 'allow-net' "$REPO/plugin/copilot/daedalus.plugin.json" | ev
  # Three-part criterion, order must not change:
  #   1 precondition: the IP must be reachable without a sandbox (otherwise "rejected" may just be no network);
  #   2 is the same IP still 200 with only deny on -- still 200 means the filter did not take effect, and then **any**
  #     "deny=000" can only be transient noise (measured: user manager deny_any=200 while the control
  #     host happened to be transiently unreachable, and deny=000 almost got judged as "whitelist works");
  #   3 positive/negative control: reachable after allow + non-whitelisted unreachable.
  BPF_STATE="$(cat /proc/sys/kernel/unprivileged_bpf_disabled 2>/dev/null || echo '?')"
  if [ "${a_plain:-000}" != "200" ]; then
    blocked "S4 前提不成立:无沙箱下 $AH(${AH4:-?}) 都不可达(code=${a_plain:-ERR}),本机无法区分「被拦」与「本来不通」→ 网络白名单用例不予判定"
  elif printf '%s' "$DENY_PINNED" | grep -q 'deny_any=200'; then
    if [ "$IS_ROOT" = 1 ]; then
      fail "S4 system manager 下 IPAddressDeny=any 未生效:同一个可达 IP 仍 200(deny_any=200)→ 该内核+systemd 组合上 BPF 白名单思路不成立"
    else
      fail "S4 user manager 下 IPAddressDeny=any 未生效:同一个可达 IP 仍 200(deny_any=200),unprivileged_bpf_disabled=$BPF_STATE → copilot 以用户身份跑时部署不了 BPF 网络白名单"
    fi
  elif printf '%s' "$PAIR" | grep -q 'allow=200' && ! printf '%s' "$PAIR" | grep -q 'deny=200'; then
    # The strongest link of the criterion is the "on/off flip of the same IP": no sandbox 200 -> 000 with only deny
    # -> 200 after adding IPAddressAllow. Only that property can cause the flip.
    pass "S4 IP 层白名单真生效:同一 IP($AH=${AH4:-?})无沙箱 200 → IPAddressDeny=any 下不可达(deny_any=000)→ 加入 IPAddressAllow 后 200(allowed=200),非白名单 $DH 仍不可达($MGR_LABEL)"
  else
    fail "S4 正反对照不成立:白名单 IP 在沙箱内也不可达(allow≠200),无法证明「非白名单不可达」"
  fi
  if [ "$IS_ROOT" = 0 ]; then
    blocked "S4 系统 manager 形态(BPF 由 pid1 装载,需 root)本机无法取证 —— 只有把 copilot 改成系统单元才有这条路"
  fi
else
  blocked "S4 无 curl,无法验网络"
fi

# ========================================================= S5: Deno rejection semantics =
# Key difference: production copilot runs `deno run main.ts`, while the old probe used `deno eval`. Their
# permission semantics differ -- measure each first, then judge whether the old criterion is trustworthy.
say 'S5 · Deno 拒绝写入时抛的 e.name(deno run vs deno eval,旧探针 D3 判据可信度)'
cat > "$WORK/s5-write.ts" <<'TS'
const p = Deno.args[0];
try {
  Deno.writeTextFileSync(p, "x");
  console.log("WROTE " + p);
} catch (e) {
  console.log("DENIED " + p + " → " + e.name);
}
const q = await Deno.permissions.query({ name: "write", path: p });
console.log("query " + p + " = " + q.state);
TS
rm -rf "$OUTSIDE"; mkdir -p "$OUTSIDE"

# (a) The old criterion's shape: deno eval + --allow-write=/tmp writing /etc
S5_A="$("$DENO_BIN" eval --allow-write=/tmp \
  'try{Deno.writeTextFileSync("/etc/probe-copilot-denied","x");console.log("WROTE")}catch(e){console.log("DENIED:"+e.name)}' 2>&1)"
printf -- '(a) deno eval --allow-write=/tmp 写 /etc: %s\n' "$(printf '%s' "$S5_A" | tr '\n' ' ')" | ev
# Does eval actually enforce permission checks: use --deny-write as negative control + ask the permission system directly
S5_EVALDENY="$("$DENO_BIN" eval --deny-write \
  'try{Deno.writeTextFileSync("/tmp/probe117-evaldeny","x");Deno.removeSync("/tmp/probe117-evaldeny");console.log("WROTE")}catch(e){console.log("DENIED:"+e.name)}' 2>&1)"
S5_EVALQ="$("$DENO_BIN" eval --allow-write=/tmp \
  'const q=await Deno.permissions.query({name:"write",path:"/usr/x"});console.log(q.state)' 2>&1)"
printf -- '(a) deno eval --deny-write 写 /tmp: %s\n' "$(printf '%s' "$S5_EVALDENY" | tr '\n' ' ')" | ev
printf '(a) deno eval --allow-write=/tmp 问 /usr 的写权限: %s\n' "$(printf '%s' "$S5_EVALQ" | tr '\n' ' ')" | ev

# (b) Production shape: deno run + --allow-write=/tmp writing /var/tmp (user-writable, outside the allow set)
S5_B="$("$DENO_BIN" run --allow-write=/tmp "$WORK/s5-write.ts" "$OUTSIDE/x" 2>&1)"
printf '(b) deno run --allow-write=/tmp 写 %s(当前用户可写): %s\n' "$OUTSIDE" "$(printf '%s' "$S5_B" | tr '\n' ' ')" | ev
S5_C="$("$DENO_BIN" run --allow-write=/ "$WORK/s5-write.ts" "$OUTSIDE/y" 2>&1)"
printf '(b) deno run --allow-write=/ 写同一路径: %s\n' "$(printf '%s' "$S5_C" | tr '\n' ' ')" | ev
# (c) The old probe D3b's '$HOME' literal: single-quoted and passed to Deno verbatim -- does it expand under run?
mkdir -p "$HOME/.local/share/daedalus"
S5_D="$("$DENO_BIN" run --allow-write='/tmp,$HOME/.local/share/daedalus' "$WORK/s5-write.ts" \
  "$HOME/.local/share/daedalus/.probe117" 2>&1)"
printf -- "(c) deno run --allow-write='/tmp,\$HOME/.local/share/daedalus'(字面量)写 \$HOME 下: %s\n" \
  "$(printf '%s' "$S5_D" | tr '\n' ' ')" | ev
S5_E="$("$DENO_BIN" run --allow-write="/tmp,$HOME/.local/share/daedalus" "$WORK/s5-write.ts" \
  "$HOME/.local/share/daedalus/.probe117" 2>&1)"
printf '(c) 同一条但路径写死展开: %s\n' "$(printf '%s' "$S5_E" | tr '\n' ' ')" | ev
rm -f "$HOME/.local/share/daedalus/.probe117"

# deno eval's permission semantics fork across two versions: 2.9.5 does not accept permission flags at all (usage error), 2.9.8
# accepts them but imposes no boundary. Both mean the old D3 (deno eval + expecting PermissionDenied) cannot test Deno's
# boundary -- must record separately. Never fall to PASS just because "the expected string was not seen":
# the previous version's else branch reported "the command never ran" as "old D3 shape usable" (false green).
S5_A_CLEAN="$(printf '%s' "$S5_A" | sed 's/\x1b\[[0-9;]*m//g')"
if printf '%s' "$S5_A_CLEAN" | grep -qE 'unexpected argument|Usage: deno eval'; then
  fail "S5 旧 D3 判据不可用:本机 deno eval 不接受权限旗标(逐字:$(printf '%s' "$S5_A_CLEAN" | grep -oE "unexpected argument '[^']*' found" | head -1)),旧 D3 那条命令从未真正跑起来"
elif printf '%s' "$S5_A" | grep -q 'DENIED:PermissionDenied' \
     && printf '%s' "$S5_EVALDENY" | grep -q 'WROTE' \
     && printf '%s' "$S5_EVALQ" | grep -q 'granted'; then
  fail "S5 旧 D3 判据失效:deno eval 不做权限检查(--deny-write 仍 WROTE、query /usr = granted),所以 eval 下的 PermissionDenied 是 OS 的 EACCES,不是 Deno 拦的 —— 它测不到 Deno 边界"
elif printf '%s' "$S5_EVALDENY" | grep -q 'DENIED'; then
  pass "S5 deno eval 施加了权限检查(--deny-write 真被拒),但 e.name 需与断言一致才算可复用"
else
  fail "S5 deno eval 语义不可判定:$(printf '%s' "$S5_A_CLEAN" | head -1) / $(printf '%s' "$S5_EVALDENY" | head -1)"
fi
if printf '%s' "$S5_B" | grep -q 'NotCapable' && printf '%s' "$S5_B" | grep -q '= denied' \
   && printf '%s' "$S5_C" | grep -q 'WROTE'; then
  pass "S5 生产形态(deno run)实测 e.name=NotCapable:用户可写路径被拒、--allow-write=/ 即成功 → 正确的判据是 run + NotCapable"
else
  fail "S5 deno run 下未复现 NotCapable 拒绝:$(printf '%s' "$S5_B" | head -1) / $(printf '%s' "$S5_C" | head -1)"
fi
if printf '%s' "$S5_D" | grep -q 'NotCapable' && printf '%s' "$S5_E" | grep -q 'WROTE'; then
  pass "S5 旧探针 D3b 的 '\$HOME' 字面量在 deno run 下不展开(NotCapable),写死绝对路径才有效 → 旧写法是假绿"
elif printf '%s' "$S5_D" | grep -q 'WROTE'; then
  pass "S5 '\$HOME' 字面量在 deno run 下被展开,旧写法无害(仍建议写死绝对路径)"
else
  fail "S5 '\$HOME' 字面量判据不明:$(printf '%s' "$S5_D" | head -1)"
fi

# ---------------------------------------------------------------- summary ------
say "汇总"
printf -- '---------------- %d PASS / %d FAIL / %d BLOCKED ----------------\n' "$pass_n" "$fail_n" "$blocked_n"
printf '提示:本探针的 FAIL = 被检验的提议不成立(不是探针故障);探针自身不可信会表现为 BLOCKED 或缺失输出。\n'
if [ "$fail_n" -eq 0 ]; then
  printf 'RESULT: SELFTEST PASS\n'
  exit 0
fi
printf 'RESULT: SELFTEST FAIL (%d)\n' "$fail_n"
exit 1
