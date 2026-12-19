#!/usr/bin/env bash
# Behavioral gate for install retry / failure classification. iso-autoinstall-test.sh checks static forms (whether lines exist);
# this script loads iso-autoinstall.sh in library mode and actually runs install_all_sources with a fake bootc, pinning three
# things only a real run can show:
#
#   retry  transient network failures on the same source back off and retry; retry count comes from DAEDALUS_INSTALL_RETRIES,
#          and after exhausting retries it moves to the next source instead of hanging on one
#   classify  rc -> transient / timeout / fatal is an explicit mapping that never falls back to transient --
#          retrying install logic failures like "Device is mounted" as transient would hide a real defect behind retries
#   budget  the total budget expires before the outer INSTALL_TIMEOUT, yielding "budget exhausted" (distinct from an ordinary failure and
#          from the outer TIMEOUT): otherwise the outer layer reports external slowness as TIMEOUT, the false cause this kills
#
# Usage: iso-install-retry-test.sh    # all green prints RESULT: SELFTEST PASS
set -uo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
INST="$REPO/tests/real-machine/iso-autoinstall.sh"
VERIFY="$REPO/tests/real-machine/iso-verify.sh"
WORKFLOW="$REPO/.github/workflows/build.yml"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

fail_n=0
pass_n=0
st() { # st <condition result 0/1> <label>
    if [ "$1" -eq 0 ]; then
        pass_n=$((pass_n + 1)); printf 'PASS %s\n' "$2"
    else
        fail_n=$((fail_n + 1)); printf 'FAIL %s\n' "$2"
    fi
}
has() { grep -qF -- "$1" "$2" 2>/dev/null; }
contains() { case "$1" in *"$2"*) return 0 ;; esac; return 1; }
nlines() { wc -l <"$1" 2>/dev/null | tr -d ' '; }

# Fake bootc: consume one line of "<rc>|<log text>" per call from $BOOTC_PLAN and write the text to stderr.
# In real calls both stdout+stderr of bootc go to ATT_LOG, and classification reads that log --
# so "what is in the log" must be captured by the script under test, not fed directly to classify_failure by the test.
mkdir -p "$WORK/bin"
cat >"$WORK/bin/bootc" <<'FAKE'
#!/usr/bin/env bash
plan="${BOOTC_PLAN:?假 bootc 需要 BOOTC_PLAN}"
line="$(head -1 "$plan" 2>/dev/null)"
[ -n "$line" ] || { printf 'fake bootc: plan 已耗尽\n' >&2; exit 98; }
tail -n +2 "$plan" >"$plan.next" && mv "$plan.next" "$plan"
msg="${line#*|}"
case "$msg" in ''|-) : ;; *) printf '%s\n' "$msg" >&2 ;; esac
exit "${line%%|*}"
FAKE
chmod +x "$WORK/bin/bootc"

# Load the script under test in a subshell in **library mode**: the main flow does not run (it would read /proc/cmdline and die),
# and block devices and backoff sleeps are all stubbed out. The argument is the bash code to run in that environment.
lib_eval() {
    (
        set +u
        export PATH="$WORK/bin:$PATH"
        export DAEDALUS_ISO_AUTOINSTALL_LIB=1
        # shellcheck disable=SC1090
        source "$INST" || exit 90
        set +u
        : "${LIB_TTY:=$WORK/tty-default}"
        TTY="$LIB_TTY"
        # say writes to the serial port in production (one write per line); in the test, if it went to one ordinary file, later writes would
        # overwrite earlier ones and process facts like "how much time/budget this attempt got" would be invisible. So say is redefined to
        # append to a separate file; die() dumping logs into $TTY stays unchanged.
        say() { printf 'daedalus-iso-autoinstall: %s\n' "$*" >>"${LIB_SAY_LOG:-$WORK/say-default}"; }
        # The test does not touch block devices, but call **count** must leave a trace -- static grep for "clean before every attempt" is not enough.
        umount_target_disk() { printf 'umount\n' >>"${LIB_UMOUNT_LOG:-$WORK/umount-default}"; }
        sleep() { :; }
        eval "$1"
    )
}

# Run install_all_sources once.
#   $1 tag (filename suffix for plan/summary/umount/tty/log)  $2 RETRIES  $3 BUDGET  $4 two sources (0/1)
# Exit code passes through unchanged (die -> 1). The OUTCOME line comes from the EXIT trap: die exits, a plain printf would not run.
run_install() {
    local tag="$1" retries="$2" budget="$3" two="${4:-0}"
    local plan="$WORK/plan.$tag" sum="$WORK/summary.$tag" ulog="$WORK/umount.$tag"
    local log="$WORK/install.$tag" tty="$WORK/tty.$tag" saylog="$WORK/say.$tag"
    : >"$sum"; : >"$ulog"; : >"$saylog"
    BOOTC_PLAN="$plan" LIB_TTY="$tty" LIB_SAY_LOG="$saylog" LIB_UMOUNT_LOG="$ulog" \
    lib_eval "
        DEV=/dev/vda
        IMGREF='ghcr.io/daedalusys/daedalus-os:test'
        SRC_REF=''
        [ '$two' = 1 ] && SRC_REF='ghcr.1ms.run/daedalusys/daedalus-os:test'
        HTTP_PROXY_URL=''
        SRC_TIMEOUT=900
        RETRIES=$retries
        BACKOFF=1
        BACKOFF_MAX=60
        INSTALL_BUDGET=$budget
        INSTALL_LOG='$log'
        INSTALL_SUMMARY='$sum'
        trap 'printf \"OUTCOME installed=%s attempts=%s\n\" \"\${installed:-?}\" \"\${attempts:-?}\"' EXIT
        install_all_sources
    "
}

# Post assertions: summary line count == attempts, every line has class=, and cleanup ran before every attempt.
summary_ok() { # summary_ok <tag> <expected attempts>
    local sum="$WORK/summary.$1" want="$2"
    [ "$(nlines "$sum")" = "$want" ]; st $? "摘要 $1:行数 == attempts($want;实得 $(nlines "$sum"))"
    [ "$(grep -c 'class=' "$sum")" = "$want" ]; st $? "摘要 $1:每行带 class=($want/$want;实得 $(grep -c 'class=' "$sum"))"
    [ "$(nlines "$WORK/umount.$1")" = "$want" ]; st $? "清理 $1:每次尝试前都 umount_target_disk($want 次;实得 $(nlines "$WORK/umount.$1"))"
}

# ------------------------------------------------------------ classification (table-driven, explicit) --
printf '%s\n' 'error: Installing to disk: Creating ostree deployment: Preparing import: Fetching manifest: failed to invoke method GetFullConfig: Get "https://ghcr-cf.mrs.1ms.run/ghcrblobs07/blobs/sha256:d7601b6e...": net/http: TLS handshake timeout' >"$WORK/log-tls"
printf '%s\n' 'error: Installing to disk: Creating rootfs: Device /dev/vda is mounted' >"$WORK/log-mounted"
printf '%s\n' 'error: Installing to disk: Creating ostree deployment: Preparing import: writing deployment: Invalid argument' >"$WORK/log-ostree"
printf '%s\n' 'error: pulling image: read tcp 10.0.2.15:37666->1.2.3.4:443: i/o timeout' >"$WORK/log-iotimeout"
# Verbatim from a real run on 2026-11-19 (both ISO leg builds hit it): the guest pulls ghcr through the host proxy and the connection is closed early.
# The table had no EOF entry -> classified fatal -> no retry -> whole shipping leg red -- but it is external network and must match.
printf '%s\n' 'error: Installing to disk: Creating ostree deployment: Preparing import: Fetching manifest: failed to invoke method OpenImage: fetching manifest f641a9c253fc0ced0402cd8e6b1f5d1b5cd39b4d in ghcr.io/daedalusys/daedalus-os: pinging container registry ghcr.io: Get "https://ghcr.io/v2/": EOF' >"$WORK/log-eof"

classify_case() { # classify_case <rc> <log path> <expected class> <label>
    local out
    out="$(LIB_TTY="$WORK/tty.classify" lib_eval "classify_failure $1 '$2'")"
    [ "$out" = "$3" ]; st $? "$4(期望 [${3}] 实得 [${out}])"
}
classify_case 1 "$WORK/log-tls" transient "分类 rc=1 + TLS handshake timeout → transient"
classify_case 1 "$WORK/log-mounted" fatal "分类 rc=1 + Device is mounted → fatal(装机逻辑失败不重试)"
classify_case 1 "$WORK/log-ostree" fatal "分类 rc=1 + Creating ostree deployment 失败 → fatal"
classify_case 1 "$WORK/log-eof" transient "分类 rc=1 + 拉取时 EOF(实跑原文)→ transient"
classify_case 124 "$WORK/log-tls" timeout "分类 rc=124 → timeout(同源不重试)"
classify_case 137 "$WORK/log-tls" timeout "分类 rc=137(SIGKILL) → timeout"
classify_case 0 "$WORK/log-tls" "" "分类 rc=0 → 空输出(成功不分类,哪怕日志里有超时字样)"

out="$(LIB_TTY="$WORK/tty.tr" lib_eval "is_transient_log '$WORK/log-tls' && echo hit || echo miss")"
[ "$out" = hit ]; st $? "分类 is_transient_log 命中 TLS 超时日志"
out="$(LIB_TTY="$WORK/tty.tr" lib_eval "is_transient_log '$WORK/log-mounted' && echo hit || echo miss")"
[ "$out" = miss ]; st $? "分类 is_transient_log 不命中装机逻辑失败日志(不兜底成 transient)"
out="$(LIB_TTY="$WORK/tty.tr" lib_eval "is_transient_log '$WORK/log-iotimeout' && echo hit || echo miss")"
[ "$out" = hit ]; st $? "分类 is_transient_log 命中 i/o timeout"
out="$(LIB_TTY="$WORK/tty.tr" lib_eval "is_transient_log '$WORK/log-eof' && echo hit || echo miss")"
[ "$out" = hit ]; st $? "分类 is_transient_log 命中拉取时 EOF(2026-11-19 实跑原文)"
out="$(LIB_TTY="$WORK/tty.tr" lib_eval "is_transient_log '$WORK/log-ostree' && echo hit || echo miss")"
[ "$out" = miss ]; st $? "分类 is_transient_log 仍不命中 ostree 逻辑失败(表只认网络特征)"

# ------------------------------------------------------------------ loop: retry --
# Attempt 1 hits TLS timeout, attempt 2 succeeds: one same-source retry suffices and must not open a second source.
printf '%s\n' '1|Get "https://ghcr-cf.mrs.1ms.run/x": net/http: TLS handshake timeout' '0|-' >"$WORK/plan.retry"
out="$(run_install retry 1 2100 0)"; rc=$?
contains "$out" 'installed=1 attempts=2'; st $? "循环 同源瞬时失败 → 退避重试一次后成功(期望 installed=1 attempts=2;实得 $(printf '%s' "$out" | tr '\n' ' '))"
[ "$rc" -eq 0 ]; st $? "循环 重试成功后正常返回(rc=$rc)"
summary_ok retry 2

# rc=124 is the **outer time limit**, not a transient network failure: retrying the same source would just burn another SRC_TIMEOUT.
printf '%s\n' '124|-' '0|-' >"$WORK/plan.tmo"
out="$(run_install tmo 1 2100 0)"; rc=$?
contains "$out" 'installed=0 attempts=1'; st $? "循环 rc=124 同源不重试(期望 attempts=1;实得 $(printf '%s' "$out" | tr '\n' ' '))"
[ "$rc" -ne 0 ]; st $? "循环 全部失败时 die(rc=$rc)"
summary_ok tmo 1
if has '预算耗尽' "$WORK/say.tmo"; then
    st 1 "循环 普通失败的 die 消息不得是「预算耗尽」(否则两种结局无法区分)"
else
    st 0 "循环 普通失败的 die 消息与「预算耗尽」可区分"
fi

# Both sources always fail transiently: 1+RETRIES attempts per source, then die (do not die on the first source).
printf '%s\n' '1|read tcp: i/o timeout' '1|read tcp: i/o timeout' \
                '1|read tcp: i/o timeout' '1|read tcp: i/o timeout' >"$WORK/plan.exhaust"
out="$(run_install exhaust 1 2100 1)"; rc=$?
contains "$out" 'installed=0 attempts=4'; st $? "循环 每源 1+RETRIES 次后换下一源(期望 attempts=4;实得 $(printf '%s' "$out" | tr '\n' ' '))"
[ "$rc" -ne 0 ]; st $? "循环 两源用尽后 die(rc=$rc)"
summary_ok exhaust 4

# First source exhausts retries, second succeeds: source switching works and stops on success.
printf '%s\n' '1|read tcp: i/o timeout' '1|read tcp: i/o timeout' '0|-' >"$WORK/plan.next"
out="$(run_install next 1 2100 1)"; rc=$?
contains "$out" 'installed=1 attempts=3'; st $? "循环 第一源用尽 → 第二源成功(期望 installed=1 attempts=3;实得 $(printf '%s' "$out" | tr '\n' ' '))"
[ "$rc" -eq 0 ]; st $? "循环 换源后成功正常返回(rc=$rc)"
summary_ok next 3

# fatal must not retry: retrying fatal hides real defects and burns budget.
printf '%s\n' '1|error: Installing to disk: Creating rootfs: Device /dev/vda is mounted' >"$WORK/plan.fatal"
out="$(run_install fatal 1 2100 0)"; rc=$?
contains "$out" 'installed=0 attempts=1'; st $? "循环 fatal 不重试同源(期望 attempts=1;实得 $(printf '%s' "$out" | tr '\n' ' '))"
[ "$rc" -ne 0 ]; st $? "循环 fatal 直接 die(rc=$rc)"

# ---------------------------------------------------------------- loop: budget --
# Budget 0: no attempt is started and the outcome is "budget exhausted" -- distinct from ordinary failure and outer TIMEOUT(124).
printf '%s\n' '0|-' >"$WORK/plan.budget"
out="$(run_install budget 1 0 0)"; rc=$?
contains "$out" 'installed=0 attempts=0'; st $? "预算 预算耗尽前不发起尝试(期望 attempts=0;实得 $(printf '%s' "$out" | tr '\n' ' '))"
if has '预算耗尽' "$WORK/say.budget"; then
    st 0 "预算 结局报「预算耗尽」(不是笼统的失败)"
else
    st 1 "预算 结局必须报「预算耗尽」(串口末尾:$(tail -1 "$WORK/say.budget" 2>/dev/null))"
fi
[ "$rc" -ne 124 ]; st $? "预算 预算耗尽的退出码不是 124(外层的 TIMEOUT 才有权用 124)"
[ "$(nlines "$WORK/summary.budget")" = 0 ]; st $? "预算 没发起尝试就不写摘要行"

# ------------------------------------------------ budget: per-attempt limit shapes by whether a backup source exists --
# CI has only one source left (accelerated mirror retired, core#138): with no backup to switch to, truncating at SRC_TIMEOUT only wastes budget,
# so the last source must get all remaining budget. With two sources truncation stays: move on if the install does not finish.
# Do not assert exact limits: budget is computed at SECONDS whole-second granularity (used = SECONDS - starts),
# and crossing a second boundary on one attempt reduces remaining budget by 1-2s (observed 2099 on CI). So this pins an
# **invariant**: per-attempt limit == remaining budget from the same line, then checks it is really above/below SRC_TIMEOUT.
say_limits() { # say_limits <say file> <attempt no>: print "<per-attempt limit> <remaining budget>"
    local line
    line="$(grep -F "开始无人值守安装(第 $2 次" "$1" | tail -1)"
    printf '%s %s\n' \
        "$(printf '%s\n' "$line" | sed -n 's/.*单次时限 \([0-9][0-9]*\)s.*/\1/p')" \
        "$(printf '%s\n' "$line" | sed -n 's/.*剩余预算 \([0-9][0-9]*\)s.*/\1/p')"
}

printf '%s\n' '124|-' >"$WORK/plan.lastsrc"
out="$(run_install lastsrc 1 2100 0)"; rc=$?
read -r pl rb < <(say_limits "$WORK/say.lastsrc" 1)
[ -n "$pl" ] && [ "$pl" = "$rb" ]; st $? "时限 单源(最后一个源)拿剩余预算全部(期望 单次时限 == 剩余预算;实得 [$pl] vs [$rb])"
[ -n "$rb" ] && [ "$rb" -ge 2098 ] && [ "$rb" -le 2100 ]; st $? "时限 单源没被截断吃掉预算(期望剩余预算 2098..2100s;实得 [$rb])"
contains "$out" 'installed=0 attempts=1'; st $? "时限 单源仍是 rc=124 即 die、同源不重试(期望 attempts=1;实得 $(printf '%s' "$out" | tr '\n' ' '))"

printf '%s\n' '124|-' '0|-' >"$WORK/plan.firstsrc"
out="$(run_install firstsrc 1 2100 1)"; rc=$?
read -r pl1 rb1 < <(say_limits "$WORK/say.firstsrc" 1)
read -r pl2 rb2 < <(say_limits "$WORK/say.firstsrc" 2)
[ "$pl1" = '900' ]; st $? "时限 还有后备源时仍按 SRC_TIMEOUT 截断(期望 [900s] 实得 [$pl1])"
[ -n "$pl2" ] && [ "$pl2" = "$rb2" ] && [ "$pl2" -gt 900 ]; st $? "时限 换到最后一个源后拿剩余预算全部(期望 单次时限 == 剩余预算 且 >900;实得 [$pl2] vs [$rb2])"
contains "$out" 'installed=1 attempts=2'; st $? "时限 多源换源后成功(期望 installed=1 attempts=2;实得 $(printf '%s' "$out" | tr '\n' ' '))"

# When remaining budget is below SRC_TIMEOUT, clamping to (0, remaining budget] still applies -- never exceed the total budget.
printf '%s\n' '124|-' >"$WORK/plan.smallbudget"
out="$(run_install smallbudget 1 600 0)"; rc=$?
read -r pl rb < <(say_limits "$WORK/say.smallbudget" 1)
[ -n "$pl" ] && [ "$pl" = "$rb" ] && [ "$rb" -lt 900 ]; st $? "时限 剩余预算小于 SRC_TIMEOUT 时取剩余预算(期望 单次时限 == 剩余预算 <900;实得 [$pl] vs [$rb])"

# ------------------------------------------------------------ budget vs outer timeout --
# Total budget must be **strictly less than** iso-verify.sh's wait limit for guest reboot, otherwise the outer layer reports
# "budget exhausted" as TIMEOUT -- the false cause this work eliminates.
lib_budget="$(LIB_TTY="$WORK/tty.cfg" lib_eval 'printf "%s" "$INSTALL_BUDGET"')"
verify_timeout="$(sed -n 's/.*VERIFY_INSTALL_TIMEOUT:-\([0-9][0-9]*\)}.*/\1/p' "$VERIFY" | head -1)"
if [ -n "$lib_budget" ] && [ -n "$verify_timeout" ] && [ "$lib_budget" -lt "$verify_timeout" ]; then
    st 0 "预算 默认总预算 ${lib_budget}s 严格小于外层 INSTALL_TIMEOUT ${verify_timeout}s"
else
    st 1 "预算 必须满足 总预算 < 外层 INSTALL_TIMEOUT(budget=${lib_budget:-?} timeout=${verify_timeout:-?})"
fi

# --------------------------------------------------------------------- wiring --
if [ -f "$WORKFLOW" ]; then
    has 'bash tests/ci/iso-install-retry-test.sh' "$WORKFLOW"
    st $? "接线 build.yml 的 CI gate selftests 真的跑了本测试(静态门禁不接线等于不存在)"
else
    st 1 "接线 出货档 workflow 存在:$WORKFLOW"
fi
has '/run/daedalus-iso-install-summary.txt' "$VERIFY"
st $? "接线 iso-verify.sh 装机失败时收集 summary(否则证据只活在 live 根里)"

# ------------------------------------------------ cleanup criterion: device subdirectory mounts (detection) --
# Live shape: when bootc pulls the image it mounts /dev/vda3's subdirectory /ostree/bootc/storage at
# /run/bootc/storage. findmnt -S /dev/vda does not match (the source is vda3, not the whole disk), and lsblk does not list
# such "mount root is not /" entries -- both old sources missed it and cleanup called the disk "clean". Here both old sources are stubbed
# as "blind" (exactly live behavior), leaving only the mountinfo source under assertion and pinning the prefix-ambiguity red line.
mkdir -p "$WORK/blind"
printf '#!/usr/bin/env bash\nexit 1\n' >"$WORK/blind/findmnt"
printf '#!/usr/bin/env bash\nexit 1\n' >"$WORK/blind/lsblk"
chmod +x "$WORK/blind/findmnt" "$WORK/blind/lsblk"

# Stub mountinfo: column 5 is the mount point; after `-` the second column is the source device.
mi="$WORK/mountinfo.subvol"
cat >"$mi" <<'EOF'
36 35 98:0 / / rw - xfs /dev/vda rw
37 36 98:1 /ostree/bootc/storage /run/bootc/storage rw - xfs /dev/vda3 rw
38 36 98:2 / /mnt/other rw - xfs /dev/vdb3 rw
39 36 98:3 / /mnt/ten rw - xfs /dev/vda10 rw
EOF
out="$(PATH="$WORK/blind:$PATH" DAEDALUS_MOUNTINFO="$mi" bash -c "
  DAEDALUS_ISO_AUTOINSTALL_LIB=1 source '$INST'
  DEV=/dev/vda
  target_mountpoints")"
[ "$(printf '%s\n' "$out" | grep -cx '/run/bootc/storage')" = 1 ]
st $? "清盘判据 设备子目录挂载被看见(/run/bootc/storage;实得 [$(printf '%s' "$out" | tr '\n' ' ')])"
[ "$(printf '%s\n' "$out" | grep -cx '/')" = 1 ]
st $? "清盘判据 整盘挂载仍被看见(/)"
[ "$(printf '%s\n' "$out" | grep -cx '/mnt/other')" = 0 ]
st $? "清盘判据 前缀歧义:/dev/vdb3 不得命中"
# The target disk is always a whole disk (main flow forces lsblk TYPE=disk), so vda10 is its 10th partition:
# missing it = residual mount not cleaned = back to the bug being fixed; it must match.
[ "$(printf '%s\n' "$out" | grep -cx '/mnt/ten')" = 1 ]
st $? "清盘判据 两位数字分区 /dev/vda10 必须命中(它是 vda 的真分区)"

# Device naming differs: nvme0n1 partitions carry p (nvme0n1p3). Matching only single-digit suffixes would miss all such disks.
mi_nvme="$WORK/mountinfo.nvme"
cat >"$mi_nvme" <<'EOF'
40 36 259:0 / / rw - xfs /dev/nvme0n1 rw
41 36 259:3 /ostree/bootc/storage /run/bootc/storage rw - xfs /dev/nvme0n1p3 rw
42 36 259:5 /srv/data /mnt/nvme-bracket rw - xfs /dev/nvme0n1p4[/srv/data] rw
43 36 259:4 / /mnt/nvme-other rw - xfs /dev/nvme0n2p3 rw
EOF
out="$(PATH="$WORK/blind:$PATH" DAEDALUS_MOUNTINFO="$mi_nvme" bash -c "
  DAEDALUS_ISO_AUTOINSTALL_LIB=1 source '$INST'
  DEV=/dev/nvme0n1
  target_mountpoints")"
[ "$(printf '%s\n' "$out" | grep -cx '/run/bootc/storage')" = 1 ]
st $? "清盘判据 NVMe 分区子目录挂载被看见(/dev/nvme0n1p3;实得 [$(printf '%s' "$out" | tr '\n' ' ')])"
[ "$(printf '%s\n' "$out" | grep -cx '/')" = 1 ]
st $? "清盘判据 NVMe 整盘挂载仍被看见(/)"
[ "$(printf '%s\n' "$out" | grep -cx '/mnt/nvme-bracket')" = 1 ]
st $? "清盘判据 NVMe 分区 findmnt 风格「设备[子目录]」被看见(/dev/nvme0n1p4[/srv/data])"
[ "$(printf '%s\n' "$out" | grep -cx '/mnt/nvme-other')" = 0 ]
st $? "清盘判据 前缀歧义:/dev/nvme0n2p3 不得命中"

# When mountinfo is unreadable it must not mean "no mount points" -- that degrades cleanup to "blind means clean" (false green).
out="$(PATH="$WORK/blind:$PATH" DAEDALUS_MOUNTINFO="$WORK/mountinfo.不存在" bash -c "
  DAEDALUS_ISO_AUTOINSTALL_LIB=1 source '$INST'
  DEV=/dev/vda
  target_mountpoints")"
[ -n "$(printf '%s' "$out" | tr -d '[:space:]')" ]
st $? "清盘判据 mountinfo 读不到时不返回空(否则清盘失明还算干净)"

# ------------------------------------- cleanup criterion: end-to-end reproduction of the live failure (behavior) --
# Besides consuming rc from $BOOTC_PLAN, fake bootc simulates real bootc's precondition: residual mounts on the target disk
# make it refuse to write (real error "Device /dev/vda is mounted"). Unless cleanup actually unmounts the subdirectory mount,
# the second source never gets to succeed -- exactly the live red (stuck in cleanup after source 1 timed out).
mkdir -p "$WORK/e2ebin"
cat >"$WORK/e2ebin/bootc" <<'FAKE'
#!/usr/bin/env bash
mi="${DAEDALUS_MOUNTINFO:?端到端假 bootc 需要桩 mountinfo}"
if awk '$5 == "/run/bootc/storage" { found = 1 } END { exit !found }' "$mi"; then
    printf 'error: Installing to disk: Creating rootfs: Device /dev/vda is mounted\n' >&2
    exit 1
fi
plan="${BOOTC_PLAN:?假 bootc 需要 BOOTC_PLAN}"
line="$(head -1 "$plan" 2>/dev/null)"
[ -n "$line" ] || { printf 'fake bootc: plan 已耗尽\n' >&2; exit 98; }
tail -n +2 "$plan" >"$plan.next" && mv "$plan.next" "$plan"
msg="${line#*|}"
case "$msg" in ''|-) : ;; *) printf '%s\n' "$msg" >&2 ;; esac
exit "${line%%|*}"
FAKE
chmod +x "$WORK/e2ebin/bootc"

# Same as lib_eval, but **keep the real umount_target_disk** -- the cleanup criterion itself is what is being verified;
# stubbing it would replace the code under test with a stub. umount/swapoff are stubbed to "really remove the mount from stub mountinfo"
# (what the kernel does after unmount), so the before/after cleanup checks see the same mutable state.
lib_eval_real_umount() {
    (
        set +u
        export PATH="$WORK/blind:$WORK/e2ebin:$PATH"
        export DAEDALUS_ISO_AUTOINSTALL_LIB=1
        # shellcheck disable=SC1090
        source "$INST" || exit 90
        set +u
        TTY="${LIB_TTY:?}"
        umount() {
            local a mp=""
            for a in "$@"; do case "$a" in -*) ;; *) mp="$a" ;; esac; done
            printf 'umount %s\n' "$mp" >>"${LIB_UMOUNT_LOG:?}"
            [ -n "$mp" ] || return 0
            awk -v mp="$mp" '$5 != mp' "$MOUNTINFO" >"$MOUNTINFO.next" &&
                mv "$MOUNTINFO.next" "$MOUNTINFO"
        }
        swapoff() { return 0; }
        sleep() { :; }
        eval "$1"
    )
}

run_install_e2e() { # run_install_e2e <tag> <stub mountinfo> <plan>
    local tag="$1" mi="$2" plan="$3"
    local sum="$WORK/summary.$tag" ulog="$WORK/umount.$tag"
    local log="$WORK/install.$tag" tty="$WORK/tty.$tag"
    : >"$sum"; : >"$ulog"
    DAEDALUS_MOUNTINFO="$mi" BOOTC_PLAN="$plan" LIB_TTY="$tty" LIB_UMOUNT_LOG="$ulog" \
    lib_eval_real_umount "
        DEV=/dev/vda
        IMGREF='ghcr.io/daedalusys/daedalus-os:test'
        SRC_REF='ghcr.1ms.run/daedalusys/daedalus-os:test'
        HTTP_PROXY_URL=''
        SRC_TIMEOUT=900
        RETRIES=1
        BACKOFF=1
        BACKOFF_MAX=60
        INSTALL_BUDGET=2100
        INSTALL_LOG='$log'
        INSTALL_SUMMARY='$sum'
        trap 'printf \"OUTCOME installed=%s attempts=%s\n\" \"\${installed:-?}\" \"\${attempts:-?}\"' EXIT
        install_all_sources
    "
}

# Source 1 times out (rc=124) while a vda3 subdirectory mount remains on the target disk -> cleanup must really unmount it,
# letting source 2 run and succeed. Before the fix cleanup could not see it and source 2 never ran once (live behavior).
e2e_mi="$WORK/mountinfo.e2e"
cat >"$e2e_mi" <<'EOF'
36 35 98:0 / / rw - xfs /dev/vda rw
37 36 98:1 /ostree/bootc/storage /run/bootc/storage rw - xfs /dev/vda3 rw
38 36 98:2 / /mnt/other rw - xfs /dev/vdb3 rw
EOF
printf '%s\n' '124|-' '0|-' >"$WORK/plan.e2e"
out="$(run_install_e2e e2e "$e2e_mi" "$WORK/plan.e2e")"; rc=$?
contains "$out" 'installed=1 attempts=2'
st $? "端到端 第一个源超时后清盘 → 第二个源跑起来并成功(期望 installed=1 attempts=2;实得 $(printf '%s' "$out" | tr '\n' ' '))"
[ "$rc" -eq 0 ]; st $? "端到端 换源后成功正常返回(rc=$rc)"
[ "$(grep -cx 'umount /run/bootc/storage' "$WORK/umount.e2e" 2>/dev/null)" = 1 ]
st $? "端到端 子目录挂载被真正 umount(umount 记录:$(printf '%s' "$(tr '\n' ' ' <"$WORK/umount.e2e" 2>/dev/null)"))"
[ "$(grep -cx 'umount /mnt/other' "$WORK/umount.e2e" 2>/dev/null)" = 0 ]
st $? "端到端 前缀歧义盘 /dev/vdb3 的挂载不得被 umount"
[ "$(nlines "$WORK/summary.e2e")" = 2 ]
st $? "端到端 摘要行数 == attempts(2;实得 $(nlines "$WORK/summary.e2e"))"

echo
printf -- '---------------- %d 条通过 / %d 条失败 ----------------\n' "$pass_n" "$fail_n"
if [ "$fail_n" -eq 0 ]; then
    echo "RESULT: SELFTEST PASS"
    exit 0
fi
echo "RESULT: SELFTEST FAIL ($fail_n)"
exit 1
