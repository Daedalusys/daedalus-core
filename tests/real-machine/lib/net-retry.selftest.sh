#!/usr/bin/env bash
# Self-test for net-retry.sh: bounded (the timeout really kills), retried (attempts are countable),
# argument-guarded (invalid args refuse to run). Local scripts stand in for "the executed command", so no network, no podman, no KVM.
set -uo pipefail
HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=/dev/null
. "$HERE/net-retry.sh"

fail=0
st() { if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
       else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail=$((fail + 1)); fi }

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT

# Counting script: each call bumps the counter in $1 by one. From the 2nd call on it returns 0 (for the "fail then succeed" case).
cat > "$tmp/flaky.sh" <<'EOS'
#!/usr/bin/env bash
f="$1"; n=0
[ -f "$f" ] && n="$(cat "$f")"
n=$((n + 1)); printf '%s\n' "$n" > "$f"
[ "$n" -ge 2 ] || exit 7
exit 0
EOS
# Always-failing script: counts every call, then exits with 9.
cat > "$tmp/always-fail.sh" <<'EOS'
#!/usr/bin/env bash
f="$1"; n=0
[ -f "$f" ] && n="$(cat "$f")"
n=$((n + 1)); printf '%s\n' "$n" > "$f"
exit 9
EOS
chmod +x "$tmp/flaky.sh" "$tmp/always-fail.sh"

calls() { [ -f "$1" ] && cat "$1" || printf '0\n'; }

# 1) First attempt fails, second succeeds -> returns 0 and calls exactly twice (proved by the counter file, not guessed from output)
c1="$tmp/c1"
rc=0; net_retry 5 3 "$tmp/flaky.sh" "$c1" >/dev/null 2>&1 || rc=$?
st 0 "$rc" "先失败后成功 → 返回 0"
st 2 "$(calls "$c1")" "先失败后成功 → 恰好调用 2 次"

# 2) All attempts fail -> non-zero (the last exit code), call count == attempt count
c2="$tmp/c2"
rc=0; net_retry 5 2 "$tmp/always-fail.sh" "$c2" >/dev/null 2>&1 || rc=$?
st 9 "$rc" "全部失败 → 返回最后一次的退出码 9"
st 2 "$(calls "$c2")" "全部失败 → 调用次数等于尝试次数"

# 3) Command hangs (sleep 30) with a 1 s budget -> 124 (proves it was really killed, not waited out for 30 s)
t0="$(date +%s)"
rc=0; net_retry 1 1 sleep 30 >/dev/null 2>&1 || rc=$?
t1="$(date +%s)"
st 124 "$rc" "挂住的命令 → 124(timeout 退出码)"
st 1 "$([ $((t1 - t0)) -lt 10 ] && echo 1 || echo 0)" "挂住的命令 → 被砍掉而不是跑满 30s(用时 $((t1 - t0))s)"

# 4) Bad arguments -> return 2, and not a single command may run (the counter file proves 0)
c4="$tmp/c4"
rc=0; net_retry 5 2 >/dev/null 2>&1 || rc=$?
st 2 "$rc" "只给 2 个参数 → 2"
rc=0; net_retry 5 >/dev/null 2>&1 || rc=$?
st 2 "$rc" "只给 1 个参数 → 2"
rc=0; net_retry abc 3 "$tmp/always-fail.sh" "$c4" >/dev/null 2>&1 || rc=$?
st 2 "$rc" "预算非整数 → 2"
st 0 "$(calls "$c4")" "参数非法 → 一条命令都没执行(计数为 0)"
rc=0; net_retry 5 xyz "$tmp/always-fail.sh" "$c4" >/dev/null 2>&1 || rc=$?
st 2 "$rc" "尝试次数非整数 → 2"
st 0 "$(calls "$c4")" "次数非法 → 一条命令都没执行(计数仍为 0)"

# 5) Diagnostics go to stderr (never pollute stdout): a caller reading only stdout must not get retry logs
c5="$tmp/c5"
out="$tmp/out5"; err="$tmp/err5"
net_retry 5 2 "$tmp/always-fail.sh" "$c5" >"$out" 2>"$err"
st 0 "$(wc -c <"$out" | tr -d ' ')" "重试诊断不进 stdout"
st 1 "$([ -s "$err" ] && echo 1 || echo 0)" "重试诊断写在 stderr"

printf '\n'
if [ "$fail" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
echo "RESULT: SELFTEST FAIL ($fail)"; exit 1
