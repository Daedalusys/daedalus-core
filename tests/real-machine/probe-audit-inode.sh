#!/usr/bin/env bash
# =============================================================================
# probe-audit-inode.sh -- A4: audit real inode's chattr +a and rotation (inside a real guest)
# =============================================================================
# What it falsifies
#   Integration tests abstract chattr +a into injected noopAttrs{}, so FS_IOC_SETFLAGS never touches a real
#   inode. The claim "tamper-evident evidence layer" was therefore all on paper. This probe observes a real
#   inode in a real guest: attribute bit, kernel rejection code, hash chain verification.
#
# Assertion chain
#   1. /var/log/daedalus/audit.jsonl exists and lsattr contains `a`;
#   2. after writing an entry, `truncate -s 0` must fail (EPERM, Operation not permitted);
#   3. `daedalus-audit verify` output contains hash chain intact;
#   4. after rotation /var/log/daedalus/archive/ has a .gz and verify still passes.
#
# One deviation from the plan (recorded faithfully): `daedalus-audit-rotate.service` has no --force,
# and the threshold comes from policy's 256MB -- on a fresh guest the log is far below it, so the service correctly no-ops.
# Hence this probe runs the service once (recording its real output), and also uses `rotate --force` to force the rotation path
# and verify the mechanism "rename->gzip->chain still intact" itself. Both are recorded faithfully.
#
# Usage: sudo VERIFY_WORK=/tmp/probe-a4 bash tests/real-machine/probe-audit-inode.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-audit-inode.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"
DRIVER_QEMU_SNAPSHOT=1

LOG_PATH="/var/log/daedalus/audit.jsonl"
ARCHIVE_DIR="/var/log/daedalus/archive"

driver_init
driver_boot

# 1) File exists + append-only attribute bit
# The audit log is in the root domain (0640 root), and reading inode attributes with lsattr also needs root -- always sudo.
ATTRS="$(gssh "sudo lsattr $LOG_PATH 2>&1; sudo wc -l < $LOG_PATH 2>/dev/null" 2>&1)"
info "$(printf '%s' "$ATTRS" | tr '\n' ' ')"
if printf '%s' "$ATTRS" | grep -qE '^[a-]*a[a-]*[[:space:]]'; then
    driver_verdict PASS "A4-1 $LOG_PATH 存在且 lsattr 含 a: $(printf '%s' "$ATTRS" | head -1)"
else
    driver_verdict FAIL "A4-1 $LOG_PATH 的 append-only 属性位缺失: $(printf '%s' "$ATTRS" | head -1)"
fi

# 2) Write an entry, then try truncate -- must be EPERM
WRITE_OUT="$(gssh "sudo /usr/local/bin/daedalus-audit --identity probe-a4 --tool a4_probe --args '{}' --outcome success" 2>&1)"
info "写入 entry: $(printf '%s' "$WRITE_OUT" | tr '\n' ' ' | head -c 200)"
TRUNC="$(gssh "sudo truncate -s 0 $LOG_PATH 2>&1; echo TRUNC_RC=\$?" 2>&1)"
info "truncate 输出: $(printf '%s' "$TRUNC" | tr '\n' ' ')"
TRUNC_RC="$(printf '%s' "$TRUNC" | sed -n 's/^TRUNC_RC=//p' | tail -1)"
if [ "${TRUNC_RC:-0}" != "0" ] && printf '%s' "$TRUNC" | grep -qi 'Operation not permitted'; then
    driver_verdict PASS "A4-2 truncate -s 0 被拒(rc=$TRUNC_RC, Operation not permitted)"
else
    driver_verdict FAIL "A4-2 truncate -s 0 未被拒(rc=${TRUNC_RC:-?},输出=$(printf '%s' "$TRUNC" | head -1))"
fi

# 3) Hash chain verification
VERIFY="$(gssh "sudo /usr/local/bin/daedalus-audit verify --log-path $LOG_PATH 2>&1" 2>&1)"
info "verify: $(printf '%s' "$VERIFY" | tr '\n' ' ')"
if printf '%s' "$VERIFY" | grep -qi 'hash chain intact'; then
    driver_verdict PASS "A4-3 verify: $(printf '%s' "$VERIFY" | grep -i 'hash chain intact' | head -1)"
else
    driver_verdict FAIL "A4-3 verify 未见 hash chain intact: $(printf '%s' "$VERIFY" | head -1)"
fi

say "A4-4 · 轮转(服务口径 + --force 强制口径)"
# Root-cause clue: an append-only file must be opened with O_APPEND to be writable; O_RDWR without O_APPEND gets EPERM.
# ClearAppend/SetAppend use os.OpenFile(path, os.O_RDWR, 0) -- this decides whether rotation can clear the attribute.
RDWR="$(gssh "sudo bash -c 'exec 3<> $LOG_PATH' 2>&1; echo RDWR_RC=\$?" 2>&1)"
APPEND="$(gssh "sudo bash -c 'exec 3>> $LOG_PATH' 2>&1; echo APPEND_RC=\$?" 2>&1)"
info "O_RDWR 打开(无 O_APPEND): $(printf '%s' "$RDWR" | tr '\n' ' ')"
info "O_APPEND 打开          : $(printf '%s' "$APPEND" | tr '\n' ' ')"
# The service itself (threshold not reached -> should no-op, recorded faithfully)
SVC="$(gssh "sudo systemctl start daedalus-audit-rotate.service 2>&1; echo SVC_RC=\$?; sudo systemctl show daedalus-audit-rotate.service -p ExecMainStatus --value" 2>&1)"
info "rotate.service: $(printf '%s' "$SVC" | tr '\n' ' ')"
ROT_OUT="$(gssh "sudo /usr/local/bin/daedalus-audit rotate --force --log-path $LOG_PATH 2>&1" 2>&1)"
info "rotate --force: $(printf '%s' "$ROT_OUT" | tr '\n' ' ')"
ARCH="$(gssh "sudo ls -1 $ARCHIVE_DIR 2>&1" 2>&1)"
info "archive: $(printf '%s' "$ARCH" | tr '\n' ' ')"
REV="$(gssh "sudo /usr/local/bin/daedalus-audit verify --log-path $LOG_PATH 2>&1" 2>&1)"
info "轮转后 verify: $(printf '%s' "$REV" | tr '\n' ' ')"
if printf '%s' "$ARCH" | grep -q '\.gz$' && printf '%s' "$REV" | grep -qi 'hash chain intact'; then
    driver_verdict PASS "A4-4 轮转后 archive 出现 .gz 且 verify 仍 intact($(printf '%s' "$ARCH" | tr '\n' ' '))"
elif printf '%s' "$ROT_OUT" | grep -qi '清除 append-only 失败'; then
    driver_verdict FAIL "A4-4 轮转在清 append-only 属性时中止(Daedalusys/daedalus-core#92):$(printf '%s' "$ROT_OUT" | head -1)"
else
    driver_verdict FAIL "A4-4 轮转未产出 .gz 或链损坏: archive=$(printf '%s' "$ARCH" | tr '\n' ' ') rotate=$(printf '%s' "$ROT_OUT" | head -1)"
fi

driver_exit
