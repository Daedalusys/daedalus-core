#!/usr/bin/env bash
# Behavioural self-test for stage-evidence.sh.
#
# Why it must exist: it is the only execution point of "evidence packages no longer upload disks".
# Neither degradation gets noticed daily -- A (fail-open): the size check breaks and 206 GB of
# artifacts grow back overnight; B (fail-closed): logs get skipped as large files too, so the
# failure scene is gone and the gate turns red without a clue. Hence both directions are pinned here: large files excluded, small files included.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
STAGE="$ROOT/tests/real-machine/lib/stage-evidence.sh"

PASS_N=0; FAIL_N=0
st() { # st <expected> <actual> <message>
    if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"; PASS_N=$((PASS_N + 1))
    else printf '  FAIL  %s (期望 %q,实际 %q)\n' "$3" "$1" "$2"; FAIL_N=$((FAIL_N + 1)); fi
}
ok() { # ok <exit-code> <message> (expected 0)
    if [ "$1" -eq 0 ]; then printf '  PASS  %s\n' "$2"; PASS_N=$((PASS_N + 1))
    else printf '  FAIL  %s (退出码 %s)\n' "$2" "$1"; FAIL_N=$((FAIL_N + 1)); fi
}

printf '== stage-evidence.selftest.sh ==\n'
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# Build a fake run work dir: a 9 MiB "disk", a 100 B log, a nested log, a symlink, and a file exactly at the 8 MiB boundary
SRC="$TMP/switch-verify-1"
mkdir -p "$SRC/nested"
truncate -s 9M "$SRC/switch-target.tar"
printf 'line one\n' >"$SRC/serial-console.log"
printf 'nested log\n' >"$SRC/nested/probe-x.log"
truncate -s 8M "$SRC/edge.bin"
ln -s "$SRC/serial-console.log" "$SRC/link.log"

# 1) Normal path: small files in, large files skipped, symlinks not followed
rc=0; out="$("$STAGE" "$SRC" "$TMP/out1" 2>&1)" || rc=$?
ok "$rc" "src 有证据 → 退出码 0"
[ -f "$TMP/out1/serial-console.log" ] && r=0 || r=1; st 0 "$r" "小日志被收进 dst"
[ -f "$TMP/out1/nested/probe-x.log" ] && r=0 || r=1; st 0 "$r" "嵌套小日志保留相对路径"
[ -f "$TMP/out1/edge.bin" ] && r=0 || r=1; st 0 "$r" "正好等于上限(8 MiB)的文件被收"
[ -e "$TMP/out1/switch-target.tar" ] && r=1 || r=0; st 0 "$r" "9 MiB 的磁盘载荷没进 dst"
[ -e "$TMP/out1/link.log" ] && r=1 || r=0; st 0 "$r" "符号链接不跟(-type f 排除)"
st 1 "$(grep -c '^SKIPPED' "$TMP/out1/MANIFEST.txt")" "MANIFEST 记下了被跳过的文件"
st 1 "$(grep -c 'switch-target.tar' "$TMP/out1/MANIFEST.txt")" "MANIFEST 里那条 SKIPPED 就是它"
case "$out" in *"跳过 1 个 9437184 字节"*) r=0 ;; *) r=1 ;; esac; st 0 "$r" "摘要打印跳过字节数"

# 2) dst inside src (the real workflow shape): must not collect our own MANIFEST again
rc=0; "$STAGE" "$SRC" "$SRC/evidence" >/dev/null 2>&1 || rc=$?
ok "$rc" "dst 在 src 里面也能跑"
[ -e "$SRC/evidence/evidence" ] && r=1 || r=0; st 0 "$r" "不递归拷贝 dst 自身"

# 3) Ceiling lowered to 10 bytes: nothing collected -> exit code 1 (missing evidence must be explicit)
#    Use a separate dir: the run above left an evidence/ subdir in $SRC, whose small files
#    would break the "nothing collected" premise (reusing $SRC always false-greens in a real repo).
BIGONLY="$TMP/bigonly"
mkdir -p "$BIGONLY"
truncate -s 9M "$BIGONLY/target-disk.qcow2"
rc=0; "$STAGE" "$BIGONLY" "$TMP/out3" --max-bytes 10 >/dev/null 2>&1 || rc=$?
st 1 "$rc" "一个文件都没收到 → 退出码 1"

# 4) src does not exist -> exit code 1
rc=0; "$STAGE" "$TMP/nope" "$TMP/out4" >/dev/null 2>&1 || rc=$?
st 1 "$rc" "src 不存在 → 退出码 1"

# 5) Bad argument -> exit code 2
rc=0; "$STAGE" "$SRC" "$TMP/out5" --max-bytes abc >/dev/null 2>&1 || rc=$?
st 2 "$rc" "--max-bytes 非整数 → 退出码 2"

if [ "$FAIL_N" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
echo "RESULT: SELFTEST FAIL ($FAIL_N)"; exit 1
