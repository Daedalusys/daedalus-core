#!/usr/bin/env bash
# Unattended install: install the image to the target disk from the generic-iso live environment, then reboot.
#
# Why "self-install from the live environment" instead of kickstart
#   generic-iso **does not consume blueprints** (measured: passing --blueprint builds fine but leaves no trace in the manifest,
#   manifestForGenericISO in the source does not take bp at all), and it has no Anaconda -- this ISO's live root
#   is just the payload container's rootfs. So letting the live environment run bootc install itself is the only path
#   that really puts the system on disk. Probe evidence: docs/superpowers/plans/notes/2026-11-06-iso-blueprint.md.
#
# Safety floor (one-to-one with Review Focus)
#   - The target disk **must** be named by kernel arg daedalus.install.disk=; refuse to run if missing,
#     there is no auto-picking of a default disk on this path;
#   - Accept whole disks only (lsblk TYPE=disk), and explicitly exclude the device backing the live medium;
#   - This script only runs on the live medium (enforced by the unit's ConditionKernelCommandLine),
#     the installed system will not trigger the same file again.
#
# Failure semantics (why not "one failure turns the whole leg red")
#   Pulling a 1.3G image hits occasional TLS timeouts; one blip turns the gate red while a rerun of the same commit goes green
#   -- that is an external cause, not an install-logic defect. So:
#     - transient network failures (see is_transient_log) retry the same source with backoff, count set by DAEDALUS_INSTALL_RETRIES;
#     - failures fall into three classes (transient / timeout / fatal), fatal is **never retried**: hiding real defects behind retries is costlier;
#     - there is a total budget DAEDALUS_INSTALL_BUDGET, strictly below outer iso-verify.sh's
#       INSTALL_TIMEOUT -- otherwise the outer layer reports "budget exhausted" as a generic TIMEOUT, the exact false cause to eliminate.
#     - per-attempt timeout has two shapes depending on whether a fallback source remains: with a next source use SRC_TIMEOUT to cut it off
#       (switch when it cannot finish); the last source gets the rest of the budget -- with no fallback, cutting it just wastes budget.
#   CI currently has only **one** source (the canonical ref, pulled through the proxy); the external mirror is retired (core#138).
#
# /etc/daedalus/iso-install.conf keys
#   DAEDALUS_INSTALL_IMGREF           canonical ref: both the install source and the installed target's
#                                    (the target decides the update channel)
#   DAEDALUS_INSTALL_SOURCE_IMGREF    optional: **CI no longer writes this key** (external mirror retired).
#                                    The script still supports "try another source first, fall back to the canonical ref",
#                                    left for local/diagnostics; pin it by manifest digest when needed.
#   DAEDALUS_INSTALL_SOURCE_TIMEOUT   optional: per-source install timeout (default 900 s; only takes effect while a **fallback source remains**
#                                    ; the last source gets the rest of the budget)
#   DAEDALUS_INSTALL_RETRIES          optional: retry count for transient failures on the same source (default 1; 1+N per source)
#   DAEDALUS_INSTALL_BUDGET           optional: total budget seconds for all attempts (default 2100, must be < outer 2400)
#   DAEDALUS_INSTALL_BACKOFF          optional: initial backoff seconds (default 10, doubles each time, capped at 60)
#
# Testability: with DAEDALUS_ISO_AUTOINSTALL_LIB=1 only constants and functions are defined, main flow is skipped
#   (tests/ci/iso-install-retry-test.sh drives this script as a library).
set -uo pipefail

TTY=/dev/ttyS0
IMGREF_FILE=/etc/daedalus/iso-install.conf
INSTALL_LOG=/run/daedalus-iso-autoinstall.log
# One summary line per attempt (class=ok/transient/timeout/fatal): on failure iso-verify.sh collects it into
# evidence, so "external cause unavailable" and "install-logic failure" are separable in the artifact without reading logs by hand.
INSTALL_SUMMARY="${DAEDALUS_INSTALL_SUMMARY:-/run/daedalus-iso-install-summary.txt}"

# Defaults used when conf omits a key. BUDGET must stay strictly below iso-verify.sh's INSTALL_TIMEOUT (2400):
# let the budget run out **first**, so we get the independent "budget exhausted" outcome instead of outer TIMEOUT.
SRC_TIMEOUT=900
RETRIES="${DAEDALUS_INSTALL_RETRIES:-1}"
INSTALL_BUDGET="${DAEDALUS_INSTALL_BUDGET:-2100}"
BACKOFF="${DAEDALUS_INSTALL_BACKOFF:-10}"
BACKOFF_MAX=60

DEV=""
IMGREF=""
SRC_REF=""
HTTP_PROXY_URL=""
installed=0
attempt=0
attempts=0

say() { printf 'daedalus-iso-autoinstall: %s\n' "$*" >"$TTY" 2>/dev/null || true; }
# die dumps **all** attempt logs to serial: one file per attempt, otherwise only the last remains
# and why the first attempt failed is gone forever ("Device ... is mounted" overwrites it).
die() {
    say "失败:$*"
    local f
    for f in "$INSTALL_LOG"*; do
        [ -f "$f" ] || continue
        printf -- '--- %s ---\n' "$f" >"$TTY" 2>/dev/null || true
        cat "$f" >"$TTY" 2>/dev/null || true
    done
    exit 1
}

# conf_num <key> <default> -- read a **numeric** key from conf; missing or non-numeric uses the default
# (one fat-fingered config must not turn a timeout/budget into 0 or empty).
conf_num() {
    local v
    v="$(sed -n "s/^$1=//p" "$IMGREF_FILE" 2>/dev/null | head -1)"
    case "$v" in
        ''|*[!0-9]*) printf '%s' "$2" ;;
        *) printf '%s' "$v" ;;
    esac
}

# bootc's --source-imgref needs an **explicit transport prefix** (measured: a bare ref gives Invalid transport),
# the config stores the human-readable bare ref; add the prefix here, pass through anything already prefixed.
with_transport() {
    case "$1" in
        registry:*|docker://*|containers-storage:*|oci:*|oci-archive:*|dir:*) printf '%s' "$1" ;;
        *) printf 'registry:%s' "$1" ;;
    esac
}

# Mount table. On real machines always /proc/self/mountinfo; the variable only lets behavior gates drive stub files.
MOUNTINFO="${DAEDALUS_MOUNTINFO:-/proc/self/mountinfo}"

# target_mountpoints -- list mountpoints on $DEV and its partitions.
#
# All three sources must be unioned: `findmnt -S $DEV` matches only **whole-disk** mounts; partition mounts are visible
# only to lsblk, and "a **subdirectory** of the device mounted" is invisible to both (see the awk comment below).
# Using only one, "check passed" may just mean "did not see it".
# Entries that are not absolute paths (`[SWAP]` render placeholders etc.) are not mountpoints; skip them.
target_mountpoints() {
    # When mountinfo cannot be read, **never** return "no mountpoints": that downgrades disk cleanup to "not seen = clean".
    # Return $DEV itself as a mountpoint -- umount fails and the scene errors loudly, better than silently passing.
    [ -r "$MOUNTINFO" ] || { printf '%s\n' "$DEV"; return 0; }
    { findmnt -rno TARGET -S "$DEV" 2>/dev/null
      lsblk -rno MOUNTPOINT "$DEV" 2>/dev/null
      # Device **subdirectory** mount: while pulling images bootc mounts /dev/vda3's /ostree/bootc/storage at
      # /run/bootc/storage. In this shape findmnt -S "$DEV" does not match (source is vda3, not the whole disk),
      # and lsblk does not list the mountpoint (its root is not /). The consequence was measured: after the first source timed out, cleanup
      # judged "clean" -> the re-check judged "still mounted" -> gave up, and the second source never ran once.
      #
      # mountinfo optional fields (shared:/master:/propagate_from:) shift the `-` separator position,
      # so read the source device as "the second field after the `-` found", not a hard-coded column.
      awk -v dev="$DEV" '
        # Partition suffix follows **device naming rules** (not lsblk): devices ending in a digit (nvme0n1 /
        # mmcblk0 / loop0) take a p suffix for partitions (nvme0n1p3); others (vda / sda) concatenate the number
        # (vda3); any number of digits -- vda10 is the 10th partition of vda, missing it means missing a mount to clean.
        # At the end also allow findmnt-style "device[subdir]".
        BEGIN {
          pat = (substr(dev, length(dev), 1) ~ /[0-9]/) \
                ? "^(p?[0-9]+)?(\\[.*\\])?$" : "^[0-9]*(\\[.*\\])?$"
        }
        { mp = $5; src = ""
          for (i = 7; i <= NF; i++) if ($i == "-") { src = $(i + 2); break }
          if (src == "") next
          # Prefix-different devices are excluded outright (/dev/vdb3, /dev/nvme0n2p3 must not match): prefix concatenation
          # ambiguity would clean another device as the target disk, which is a red line.
          if (substr(src, 1, length(dev)) != dev) next
          if (substr(src, length(dev) + 1) ~ pat) print mp
        }' "$MOUNTINFO" 2>/dev/null
    } | while read -r mp; do
        case "$mp" in /*) printf '%s\n' "$mp" ;; esac
    done | sort -u
}

# umount_target_disk -- clean leftover mounts/swap on $DEV and print disk state before/after cleanup to serial.
#
# Why clean before every attempt: the previous attempt (especially one cut by timeout) leaves partitions and
# mountpoints on the target disk, and the next bootc ends with "Creating rootfs: Device $DEV is mounted"
# -- that error names no mountpoint, so troubleshooting gets no information and the real first cause is buried.
#
# Touch only $DEV itself: the live medium's backing device was excluded earlier by topology (erasing oneself is the red line).
# No wipefs: this fault is leftover mount state, not old filesystem signatures; `bootc install --wipe`
# rewrites the partition table itself, and an extra wipefs only adds destructive surface.
#
# Do not fall back to `umount -l`: lazy umount removes the mount from mountinfo, but the kernel only really releases
# the block device after the last reference goes away -- the post-check would then see no leftover while bootc still gets EBUSY. If busy, error out
# directly and keep the evidence of "who is holding it".
umount_target_disk() {
    say "清理目标盘 $DEV(清理前)"
    lsblk -o NAME,SIZE,TYPE,MOUNTPOINT "$DEV" >"$TTY" 2>/dev/null || true
    local mp still
    # swap is not a mount: swapoff first, otherwise the partition stays held by the kernel when wiping.
    while read -r mp; do
        [ -n "$mp" ] || continue
        swapoff "$mp" 2>/dev/null || die "swapoff $mp 失败(目标盘仍被占用)"
    done < <(lsblk -rpno PATH,FSTYPE "$DEV" 2>/dev/null | awk '$2=="swap"{print $1}')
    while read -r mp; do
        [ -n "$mp" ] || continue
        umount -R "$mp" 2>/dev/null || {
            findmnt -T "$mp" -o TARGET,SOURCE,FSTYPE,OPTIONS >"$TTY" 2>/dev/null || true
            die "卸载 $mp 失败(仍被占用;现场见上)"
        }
    done < <(target_mountpoints)
    # The post-check must use the **same** set as cleanup, otherwise "cleaned" may only mean "not visible".
    still="$(target_mountpoints | tr '\n' ' ')"
    [ -z "$still" ] || die "目标盘 $DEV 清理后仍被挂载:$still(先查是谁挂的,不要直接重试)"
    say "清理目标盘 $DEV(清理后)"
    lsblk -o NAME,SIZE,TYPE,MOUNTPOINT "$DEV" >"$TTY" 2>/dev/null || true
}

# is_transient_log <logfile> -- whether the log has signatures of **client-side** transient network failures.
#
# Only this table counts; everything else is not transient: retrying an install-logic failure like
# "Creating ostree deployment: ... Device ... is mounted" as transient would hide real defects behind retries (and burn budget).
#
# Table addition 2026-11-19: the **same** external cause hit in real runs (ISO leg, two builds) looks like --
#   Get "https://ghcr.io/v2/": EOF            (guest via host proxy, connection closed early)
#   read tcp 10.0.2.15:46564->10.0.2.2:7890: read: connection reset by peer
# It was not in the table -> classified fatal -> no retry -> the shipping leg turned red (while it was really external network).
# The table grows by "client-side network signatures"; logic failures (Device is mounted / Invalid argument) still do not match.
is_transient_log() {
    local log="$1"
    [ -r "$log" ] || return 1
    grep -qE 'TLS handshake timeout|i/o timeout|net/http: request canceled|connection reset by peer|Client\.Timeout exceeded|Temporary failure in name resolution|no such host|502 Bad Gateway|503 Service Unavailable|429 Too Many Requests|: EOF$|: EOF"|unexpected EOF|connection refused|broken pipe' "$log"
}

# classify_failure <rc> <logfile> -- classify an attempt's outcome into one of four states (printed to stdout):
#   rc=0      -> empty (success, no class)
#   124|137   -> timeout (outer timeout hit / SIGKILLed; retrying the same source only burns another timeout)
#   transient table match -> transient
#   otherwise -> fatal  <- **never falls back to transient**: unrecognized failures are treated as install-logic failures
classify_failure() {
    local rc="$1" log="$2"
    [ "$rc" -eq 0 ] && return 0
    case "$rc" in
        124|137) printf 'timeout\n'; return 0 ;;
    esac
    if is_transient_log "$log"; then
        printf 'transient\n'
        return 0
    fi
    printf 'fatal\n'
}

# write_summary <attempt> <src> <rc> <class> -- append one attempt summary line.
# Best effort: the summary only serves evidence; failing to write it must not turn the install into a failure.
write_summary() {
    local cls="${4:-ok}"
    printf 'attempt=%s src=%s rc=%s class=%s at=%s\n' \
        "$1" "$2" "$3" "$cls" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
        >>"$INSTALL_SUMMARY" 2>/dev/null || true
}

# Source list: accelerated mirror first, canonical source as fallback. If the mirror is unreachable, fall back rather than turning the whole leg red.
build_sources() {
    if [ -n "$HTTP_PROXY_URL" ]; then
        # The proxy is already the transport: the canonical ref is both install source and target, one less third-party hop.
        SOURCES=("$IMGREF")
        return
    fi
    SOURCES=()
    [ -n "$SRC_REF" ] && SOURCES+=("$SRC_REF")
    SOURCES+=("$IMGREF")
}

# install_all_sources -- source loop. Each source gets at most 1+RETRIES attempts:
#   transient            -> backoff then retry same source (backoff doubles each time, capped at BACKOFF_MAX)
#   timeout / fatal / exhausted -> move to the next source
# Clean the disk before every attempt (leftover mounts make the next one end with "Device ... is mounted");
# budget is computed **before every attempt** and must never be exceeded. Per-attempt timeout has two shapes:
#   another source remains -> min(SRC_TIMEOUT, remaining budget): switch if it cannot finish, do not dump budget on one source;
#   last source            -> gets the whole remaining budget: no fallback to switch to, cutting by SRC_TIMEOUT only wastes budget
#                             (a slow-but-succeeding link ~0.6-1.4 MB/s sits exactly in the zone where 900s cannot hold it
#                              but 2100s can).
# "Is this the last source" is decided by position in SOURCES, no second source of truth.
# Sets globals installed (0/1) and attempts (total attempt count); both budget exhaustion and all-fail die with distinct messages.
install_all_sources() {
    local src cls rc tries backoff per_limit remaining used starts fatal_seen=0 last_class=""
    local idx=0 n_src
    build_sources
    n_src="${#SOURCES[@]}"
    installed=0
    attempts=0
    attempt=0
    starts=$SECONDS
    for src in "${SOURCES[@]}"; do
        idx=$(( idx + 1 ))
        SRC_IMGREF="$(with_transport "$src")"
        tries=0
        backoff="$BACKOFF"
        while :; do
            used=$(( SECONDS - starts ))
            remaining=$(( INSTALL_BUDGET - used ))
            if [ "$remaining" -le 0 ]; then
                die "预算耗尽(共 $attempts 次尝试,已用 ${used}s ≥ 预算 ${INSTALL_BUDGET}s;日志 $INSTALL_LOG.*)—— 拉取侧外因不可得(网络/加速源慢),不是装机逻辑失败"
            fi
            tries=$((tries + 1))
            attempt=$((attempt + 1))
            # One count, two names: the log filename keeps attempt (static gate pins this shape),
            # the public total attempt count is attempts (used in summary and messages).
            attempts=$attempt
            ATT_LOG="$INSTALL_LOG.$attempt"
            # Every attempt starts from a **clean disk**.
            umount_target_disk
            # Per-attempt timeout: last source has no fallback, takes all remaining budget; when fallback remains use
            # SRC_TIMEOUT so a source that cannot finish is abandoned in time for the next.
            if [ "$idx" -eq "$n_src" ]; then
                per_limit="$remaining"
            else
                per_limit="$SRC_TIMEOUT"
            fi
            # Per-attempt timeout lands in (0, remaining budget]: config as 0 / negative growth would disable the timeout and one attempt could
            # exceed the total budget, after which the outer layer reports budget exhaustion as TIMEOUT -- exactly the false cause to eliminate.
            if [ "$per_limit" -le 0 ] || [ "$per_limit" -gt "$remaining" ]; then
                per_limit="$remaining"
            fi
            say "目标盘 $DEV,源镜像 $SRC_IMGREF,开始无人值守安装(第 $attempt 次;单次时限 ${per_limit}s;剩余预算 ${remaining}s)"
            # --karg console=ttyS0: the installed system must be judged "done" on serial; the criterion is on the result, not the process.
            # --skip-fetch-check: the fetch check re-pulls the target ref with the installed system's credentials, which this gate does not
            # verify, and a failure there only false-kills (especially when source and target are the same public ref written differently).
            # --kill-after: timeout only sends SIGTERM by default. SIGKILL is added so the **process** surely dies and stops
            # pulling images/writing the disk; it does not clean mountpoints (mounts are kernel state and survive SIGKILL) --
            # leftovers are handled by umount_target_disk above.
            rc=0
            timeout --kill-after=30 "$per_limit" bootc install to-disk --wipe "$DEV" \
                    --source-imgref "$SRC_IMGREF" --target-imgref "$IMGREF" \
                    --skip-fetch-check --karg console=ttyS0,115200n8 >"$ATT_LOG" 2>&1 || rc=$?
            cls="$(classify_failure "$rc" "$ATT_LOG")"
            last_class="$cls"
            [ "$cls" = fatal ] && fatal_seen=1
            write_summary "$attempt" "$src" "$rc" "$cls"
            case "$rc" in
                0)
                    installed=1
                    say "源 $SRC_IMGREF 装机成功(第 $attempt 次)"
                    break
                    ;;
                124) say "源 $SRC_IMGREF 装机未成功(rc=124:该源 ${per_limit}s 内没装完,日志 $ATT_LOG),换下一个源" ;;
                137) say "源 $SRC_IMGREF 装机未成功(rc=137:SIGTERM 被忽略、已 SIGKILL,日志 $ATT_LOG),换下一个源" ;;
                *) say "源 $SRC_IMGREF 装机未成功(rc=$rc,分类 $cls,日志 $ATT_LOG)" ;;
            esac
            # Only transient (client-side) failures deserve another try on the same source; timeout/fatal move to the next source.
            if [ "$cls" = transient ] && [ "$tries" -le "$RETRIES" ]; then
                say "第 $attempt 次是瞬时网络失败,退避 ${backoff}s 后同源重试(本源第 $((tries + 1)) 次 / 上限 $((RETRIES + 1)) 次)"
                sleep "$backoff"
                backoff=$(( backoff * 2 ))
                [ "$backoff" -le "$BACKOFF_MAX" ] || backoff="$BACKOFF_MAX"
                continue
            fi
            break
        done
        [ "$installed" -eq 1 ] && break
    done
    if [ "$installed" -ne 1 ]; then
        if [ "$fatal_seen" -eq 1 ]; then
            die "所有安装源都失败(共 $attempts 次尝试,日志 $INSTALL_LOG.*)—— 其中至少一次是装机逻辑失败(fatal),这类失败重试不解决,先看日志里的真因"
        fi
        die "所有安装源都失败(共 $attempts 次尝试,日志 $INSTALL_LOG.*)—— 最后分类 ${last_class:-unknown}:拉取侧外因不可得(网络/加速源),不是装机逻辑失败"
    fi
}

main() {
    local arg _dmi LIVE_SRC LIVE_DISK
    for arg in $(cat /proc/cmdline); do
        case "$arg" in
            daedalus.install.disk=*) DEV="${arg#daedalus.install.disk=}" ;;
        esac
    done
    [ -n "$DEV" ] || die "内核参数未给出 daedalus.install.disk=<设备>,拒绝安装(本脚本不做任何选盘推测)"
    [ -b "$DEV" ] || die "$DEV 不是块设备"
    [ "$(lsblk -ndo TYPE "$DEV" 2>/dev/null)" = disk ] || die "$DEV 不是整盘(lsblk TYPE != disk),拒绝清空"

    # The live medium's backing device must never be treated as the target disk: that would erase the install medium itself.
    #
    # Compare by **topology**, not device-name strings: when the live medium is /dev/vda1 and the target is /dev/vda,
    # prefix matching lets it through and the following bootc --wipe erases the medium itself. lsblk -s gives the chain
    # from that device up to the top-level disk; tail -1 is the top-level disk.
    LIVE_SRC="$(findmnt -no SOURCE /run/initramfs/live 2>/dev/null || true)"
    if [ -n "$LIVE_SRC" ]; then
        LIVE_DISK="$(lsblk -sno NAME -p "$LIVE_SRC" 2>/dev/null | tail -1)"
        if [ -n "$LIVE_DISK" ]; then
            [ "$LIVE_DISK" != "$DEV" ] || die "$DEV 是当前 live 介质($LIVE_SRC)所在的磁盘,拒绝安装"
        else
            # Topology cannot be resolved: fall back to comparing device-name shapes only, and leave the fact on serial (do not silently pass).
            say "警告:解析不出 live 介质 $LIVE_SRC 的顶层磁盘,按设备名形状比对"
            case "$LIVE_SRC" in
                "$DEV"* ) die "$DEV 看起来是当前 live 介质的载体,拒绝安装" ;;
            esac
        fi
    else
        say "警告:findmnt 拿不到 /run/initramfs/live 的载体,无法排除介质自擦"
    fi

    IMGREF="$(sed -n 's/^DAEDALUS_INSTALL_IMGREF=//p' "$IMGREF_FILE" 2>/dev/null | head -1)"
    [ -n "$IMGREF" ] || die "$IMGREF_FILE 里没有 DAEDALUS_INSTALL_IMGREF,无法确定安装来源"

    # Source and target may differ: the source may point at an accelerated mirror (pinned by manifest digest), the target must always be
    # the canonical ref -- the target decides the update channel of the installed system; pointing it at a mirror hands update control to a third party.
    SRC_REF="$(sed -n 's/^DAEDALUS_INSTALL_SOURCE_IMGREF=//p' "$IMGREF_FILE" 2>/dev/null | head -1)"
    # Timeout and budget are two independent gates: per-source timeout (fall back quickly if the mirror is unreachable), total budget for
    # the whole run (no number of sources x retries may exhaust the outer wait limit).
    SRC_TIMEOUT="$(conf_num DAEDALUS_INSTALL_SOURCE_TIMEOUT "$SRC_TIMEOUT")"
    RETRIES="$(conf_num DAEDALUS_INSTALL_RETRIES "$RETRIES")"
    INSTALL_BUDGET="$(conf_num DAEDALUS_INSTALL_BUDGET "$INSTALL_BUDGET")"
    BACKOFF="$(conf_num DAEDALUS_INSTALL_BACKOFF "$BACKOFF")"

    # Install pull channel (optional): with a proxy configured use only the canonical ref -- the proxy itself is the transport, the mirror route
    # can retire. The two sides see different networks: on the runner the proxy listens on 127.0.0.1; inside the guest 127.0.0.1 is
    # itself, and QEMU user-net exposes the host as 10.0.2.2, so the guest side writes http://10.0.2.2:<port>.
    # The proxy address **must not carry credentials**: it goes into serial logs and artifacts.
    HTTP_PROXY_URL="$(sed -n 's/^DAEDALUS_INSTALL_HTTP_PROXY=//p' "$IMGREF_FILE" 2>/dev/null | head -1)"
    if [ -z "$HTTP_PROXY_URL" ] && [ -r /sys/class/dmi/id/product_serial ]; then
        # Normal channel: address passed in for this boot via QEMU SMBIOS (type=1 serial).
        # It is **not in the ISO** -- payload is baked into the ISO and promoted to a release asset, the address must not stay there.
        _dmi="$(tr -d '\r\n' < /sys/class/dmi/id/product_serial 2>/dev/null || true)"
        case "$_dmi" in
            http://*|https://*) HTTP_PROXY_URL="$_dmi" ;;
        esac
    fi
    if [ -n "$HTTP_PROXY_URL" ]; then
        case "$HTTP_PROXY_URL" in
            *@*) die "代理地址不得携带凭据(它会进串口日志与 artifact)" ;;
        esac
        export HTTPS_PROXY="$HTTP_PROXY_URL"
        export HTTP_PROXY="$HTTP_PROXY_URL"
        export NO_PROXY="localhost,127.0.0.1"
        # Do not print the address: it goes to serial logs, artifacts, and (if ever baked back into payload) release assets.
        say "拉取走代理(地址不打印;加速镜像本次不用)"
    fi

    install_all_sources

    # Completion marker independent of serial (stays in the live root; the primary criterion for install success is still "the installed disk boots to login:")
    : >/etc/daedalus-iso-installed
    say "安装完成,重启进装好的系统"
    sync
    systemctl reboot --force
}

# Library mode: only constants and functions are defined, main flow is skipped (behavior gate tests/ci/iso-install-retry-test.sh relies on it).
if [ "${DAEDALUS_ISO_AUTOINSTALL_LIB:-0}" = 1 ]; then return 0; fi
main "$@"
