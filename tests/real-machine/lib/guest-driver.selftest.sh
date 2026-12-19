#!/usr/bin/env bash
# =============================================================================
# guest-driver.selftest.sh -- driver library self-test (no real QEMU, stubs replace external commands)
# =============================================================================
# Why it exists
#   The driver's decision logic (verdicts **accumulate**, any FAIL makes the exit non-zero)
#   and idempotency (an existing artifact skips the ~7GB derived build) are the kind of
#   code where "change the assertion and it stops being verifiable": without a self-test, turning accumulation into last-wins or breaking idempotency goes unnoticed.
# =============================================================================
set -uo pipefail

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

export VERIFY_WORK="$TMP/work"
mkdir -p "$VERIFY_WORK"

# shellcheck source=guest-driver.sh
source "$(dirname "${BASH_SOURCE[0]}")/guest-driver.sh"

fail_n=0
ck() { # ck <message> <expected> <actual>
    if [ "$2" = "$3" ]; then printf '  PASS  %s\n' "$1"
    else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$1" "$2" "$3"; fail_n=$((fail_n + 1)); fi
}

printf '== guest-driver.selftest ==\n'

# 1) After a FAIL, driver_exit is non-zero
( DRIVER_FAIL_N=0; driver_verdict FAIL "x" >/dev/null; driver_exit >/dev/null 2>&1 )
ck "FAIL → driver_exit 非零" 1 $?

# 2) Accumulation: PASS then FAIL still ends non-zero (not last-wins)
( DRIVER_FAIL_N=0; driver_verdict PASS "a" >/dev/null; driver_verdict FAIL "b" >/dev/null; driver_exit >/dev/null 2>&1 )
ck "PASS 后 FAIL 仍非零(累积)" 1 $?

# 3) All PASS -> zero
( DRIVER_FAIL_N=0; driver_verdict PASS "a" >/dev/null; driver_verdict PASS "b" >/dev/null; driver_exit >/dev/null 2>&1 )
ck "全 PASS → driver_exit 零" 0 $?

# 4) Idempotency: with qcow2, the derived image and a **matching** fingerprint already in the work dir,
#    driver_init must not re-run podman build.
#    The stub must answer digests: the fingerprint criterion fails closed when it cannot get one
#    (by design), so a silent stub would test the refusal path, not the reuse path.
PODMAN_DIGEST="sha256:cur"
build_n=0
run_n=0
# skopeo stub: the freshness criterion asks for the remote digest, while this test covers the reuse logic,
# not the network behaviour. The remote reports the same digest as local -> treated as up to date, no pull.
skopeo() { printf '%s\n' "$PODMAN_DIGEST"; }
podman() {
    case "${1:-}" in
        build) build_n=$((build_n + 1)) ;;
        run)
            run_n=$((run_n + 1))
            # Simulates the bootc-image-builder output: without it we reach "builder produced no qcow2".
            # EXTRA_QCOW2=1 leaves an extra "undeletable" stale artifact to pin the failure path
            # "taking the first by name can grab a stale one".
            # STUB_BUILDER_FAIL=1 simulates a build failure (half-built / no output).
            if [ "${STUB_BUILDER_FAIL:-0}" = 1 ]; then
                return 1
            fi
            mkdir -p "$VERIFY_WORK/output/qcow2"
            printf 'qcow2' > "$VERIFY_WORK/output/qcow2/disk.qcow2"
            [ "${EXTRA_QCOW2:-0}" = 1 ] && printf 'old' > "$VERIFY_WORK/output/qcow2/stale.qcow2"
            ;;
        image)
            case "${2:-}" in
                inspect) printf '%s\n' "$PODMAN_DIGEST" ;;
            esac
            ;;
    esac
    return 0
}
mkdir -p "$VERIFY_WORK/output/qcow2"
# The artifact must be non-empty: the reuse criterion uses -s, and an empty file counts as "no artifact" (a zero-byte leftover must not pass as a qcow2).
printf 'qcow2' > "$VERIFY_WORK/output/qcow2/disk.qcow2"
head -c6 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$VERIFY_WORK/.verify-pass"
artifact_fp_write "$VERIFY_WORK/.qcow2-fingerprint" "$PODMAN_DIGEST"
driver_init >/dev/null 2>&1
ck "幂等 driver_init rc=0" 0 $?
ck "幂等:已有产物时不重跑 podman build" 0 "$build_n"
ck "幂等:qcow2 路径被识别" 1 "$([ -n "${DRIVER_QCOW2:-}" ] && echo 1 || echo 0)"

# 4b) Zero-byte qcow2 + matching fingerprint -> must still rebuild (a matching fingerprint does not mean a usable artifact).
: > "$VERIFY_WORK/output/qcow2/disk.qcow2"
build_n=0
driver_init >/dev/null 2>&1
ck "空 qcow2(指纹一致)→ 重建" 1 "$build_n"
ck "空 qcow2 重建后产物非空" 1 "$([ -s "$VERIFY_WORK/output/qcow2/disk.qcow2" ] && echo 1 || echo 0)"

# 5) Regression pin for this incident: the image changed digest (qcow2 still there) -> must rebuild, must not reuse.
#    The old criterion only checked "file present + derived image present", so a previous run's artifact would pose as this run's result.
PODMAN_DIGEST="sha256:new"
build_n=0
driver_init >/dev/null 2>&1
ck "指纹不符 → 重建 rc=0" 0 $?
ck "指纹不符:确实重建(podman build 跑了一次)" 1 "$build_n"
ck "指纹不符:指纹被更新为新 digest" "sha256:new" "$(cat "$VERIFY_WORK/.qcow2-fingerprint")"

# 6) Fingerprint file missing (older cache layout) -> must rebuild, must not treat it as a match.
rm -f "$VERIFY_WORK/.qcow2-fingerprint"
build_n=0
driver_init >/dev/null 2>&1
ck "无指纹文件 → 重建" 1 "$build_n"

# 7) VERIFY_FORCE_REBUILD=1 -> rebuild even with a matching fingerprint (explicit escape hatch).
build_n=0
VERIFY_FORCE_REBUILD=1 driver_init >/dev/null 2>&1
ck "VERIFY_FORCE_REBUILD=1 → 重建" 1 "$build_n"

# 8) More than one .qcow2 in the artifact dir -> must refuse to run: taking the first by name can
#    grab a stale one and the fingerprint is written onto it (stale artifact posing as this run's result).
#    Change the digest first to force the rebuild path, otherwise the reuse branch returns early.
PODMAN_DIGEST="sha256:multi"
rc=0
( EXTRA_QCOW2=1 driver_init ) >/dev/null 2>&1 || rc=$?
ck "产物目录有多个 qcow2 → 拒跑" 1 "$rc"
ck "多个 qcow2 时没有写指纹(不能给不确定的产物盖章)" \
   0 "$([ -f "$VERIFY_WORK/.qcow2-fingerprint" ] && echo 1 || echo 0)"
rm -f "$VERIFY_WORK/output/qcow2/stale.qcow2"

# 9) The reuse branch must also enforce "exactly one qcow2": with a matching fingerprint but two
#    artifacts in the dir, taking the first by name can grab a stale one -- reuse must rebuild, not pick one.
PODMAN_DIGEST="sha256:reuse2"
mkdir -p "$VERIFY_WORK/output/qcow2"
printf 'qcow2' > "$VERIFY_WORK/output/qcow2/disk.qcow2"
head -c6 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$VERIFY_WORK/.verify-pass"
artifact_fp_write "$VERIFY_WORK/.qcow2-fingerprint" "$PODMAN_DIGEST"
printf 'old' > "$VERIFY_WORK/output/qcow2/stale.qcow2"
build_n=0
driver_init >/dev/null 2>&1
ck "复用路径:目录里有多个 qcow2 → 不复用(重建)" 1 "$build_n"
rm -f "$VERIFY_WORK/output/qcow2/stale.qcow2"

# 10) When the rebuild fails the old fingerprint must already be gone: otherwise the next round
#     reuses the half-built artifact for the same image and stamps it with this image's fingerprint.
#     Deliberately make the fingerprint **not match** (so the rebuild path runs) and let the builder fail.
PODMAN_DIGEST="sha256:failbuild"
mkdir -p "$VERIFY_WORK/output/qcow2"
printf 'qcow2' > "$VERIFY_WORK/output/qcow2/disk.qcow2"
artifact_fp_write "$VERIFY_WORK/.qcow2-fingerprint" "sha256:previousimage"
rc=0
( STUB_BUILDER_FAIL=1 driver_init ) >/dev/null 2>&1 || rc=$?
ck "builder 失败 → driver_init 非零" 1 "$rc"
ck "builder 失败后旧指纹已被删(半成品不得被下一轮复用)" \
   0 "$([ -f "$VERIFY_WORK/.qcow2-fingerprint" ] && echo 1 || echo 0)"

printf '\n'
if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
