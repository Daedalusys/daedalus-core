#!/usr/bin/env bash
# Self-test for cleanup-verify-work.sh: the retained count must be bounded and unrelated dirs must never be removed.
set -euo pipefail
HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
SUT="$HERE/cleanup-verify-work.sh"

fail=0
st() { if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
       else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail=$((fail + 1)); fi }

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/verify-out-1" "$tmp/verify-out-2" "$tmp/verify-out-3" \
         "$tmp/verify-out-4" "$tmp/unrelated-dir"

# 1) Keep the newest 2, remove the rest
bash "$SUT" --keep 2 "$tmp" verify-out- >/dev/null
st 2 "$(find "$tmp" -maxdepth 1 -type d -name 'verify-out-*' | wc -l | tr -d ' ')" "只保留最新 2 个"

# 2) Unrelated dirs must stay untouched
st 1 "$([ -d "$tmp/unrelated-dir" ] && echo 1 || echo 0)" "不碰非目标目录"

# 3) dry-run removes nothing
mkdir -p "$tmp/verify-out-5" "$tmp/verify-out-6"
before="$(find "$tmp" -maxdepth 1 -type d -name 'verify-out-*' | wc -l | tr -d ' ')"
bash "$SUT" --keep 1 --dry-run "$tmp" verify-out- >/dev/null
st "$before" "$(find "$tmp" -maxdepth 1 -type d -name 'verify-out-*' | wc -l | tr -d ' ')" "dry-run 不删"

# 4) Fewer dirs than the keep count -> remove none
mkdir -p "$tmp/few-1"
bash "$SUT" --keep 5 "$tmp" few- >/dev/null
st 1 "$(find "$tmp" -maxdepth 1 -type d -name 'few-*' | wc -l | tr -d ' ')" "不足保留数 → 不删"

# 5) No prefix -> refuse to run (otherwise every dir under the root is a target)
rc=0; bash "$SUT" --keep 1 "$tmp" >/dev/null 2>&1 || rc=$?
st 2 "$rc" "缺前缀 → 拒跑"

# 6) --keep not an integer -> refuse to run
rc=0; bash "$SUT" --keep abc "$tmp" verify-out- >/dev/null 2>&1 || rc=$?
st 2 "$rc" "--keep 非整数 → 拒跑"

# 7) --keep without a value -> refuse to run (no infinite loop: shift 2 fails with a single arg left)
rc=0
timeout 5 bash "$SUT" --keep "$tmp" verify-out- >/dev/null 2>&1 || rc=$?
st 2 "$rc" "--keep 不带值 → 拒跑(且不死循环)"

# 8) Empty prefix -> refuse to run (an empty string makes -name "*" match every dir under the root)
rc=0; timeout 5 bash "$SUT" --keep 1 "$tmp" "" >/dev/null 2>&1 || rc=$?
st 2 "$rc" "空前缀 → 拒跑"

# 9) Prefix with a wildcard -> refuse to run (it would match past the prefix)
rc=0; timeout 5 bash "$SUT" --keep 1 "$tmp" "verify-*" >/dev/null 2>&1 || rc=$?
st 2 "$rc" "前缀含通配符 → 拒跑"

# 10) Root dir missing -> refuse to run
rc=0; bash "$SUT" --keep 1 "$tmp/nonexistent" verify-out- >/dev/null 2>&1 || rc=$?
st 2 "$rc" "根目录不存在 → 拒跑"

# 11) --keep 0 -> refuse to run (0 would delete the current run's own dir)
rc=0; timeout 5 bash "$SUT" --keep 0 "$tmp" verify-out- >/dev/null 2>&1 || rc=$?
st 2 "$rc" "--keep 0 → 拒跑(不能删当前 run 自己的目录)"

# 12) A failed removal must not report success: that is exactly the case that matters when the disk is full
#     Use a fake rm on PATH to force the failure (on a real machine chmod cannot stop rm when the parent dir is writable).
mkdir -p "$tmp/ro-1" "$tmp/ro-2" "$tmp/ro-3" "$tmp/fakebin"
printf '#!/bin/sh\nexit 1\n' > "$tmp/fakebin/rm"; chmod +x "$tmp/fakebin/rm"
rc=0
PATH="$tmp/fakebin:$PATH" timeout 10 bash "$SUT" --keep 1 "$tmp" ro- >/dev/null 2>&1 || rc=$?
st 1 "$rc" "有目录删不掉 → 非零退出"
st 1 "$([ -d "$tmp/ro-3" ] && echo 1 || echo 0)" "删不掉时目录确实还在(不是假装删了)"

# 13) Normal cleanup exits 0
mkdir -p "$tmp/ok-1" "$tmp/ok-2"
rc=0; bash "$SUT" --keep 1 "$tmp" ok- >/dev/null 2>&1 || rc=$?
st 0 "$rc" "清理成功 → 退出 0"

printf '\n'
if [ "$fail" -eq 0 ]; then echo "RESULT: CLEANUP SELFTEST PASS"; exit 0; fi
echo "RESULT: CLEANUP SELFTEST FAIL ($fail)"; exit 1
