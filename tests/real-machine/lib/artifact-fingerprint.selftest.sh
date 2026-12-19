#!/usr/bin/env bash
# Decision-logic self-test for artifact-fingerprint.sh: no qemu, no KVM, no real image.
set -euo pipefail
HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=/dev/null
. "$HERE/artifact-fingerprint.sh"

fail=0
st() { if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
       else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail=$((fail + 1)); fi }

tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
fp="$tmp/fp"

# 1) No fingerprint file -> no match (must trigger a rebuild, never count as equal)
if artifact_fp_match "$fp" "sha256:aaa" 2>/dev/null; then rc=0; else rc=$?; fi
st 1 "$rc" "指纹文件不存在 → 不匹配"

# 2) After writing it can be read back and matches
artifact_fp_write "$fp" "sha256:aaa"
st "sha256:aaa" "$(cat "$fp")" "写入后可读回"
if artifact_fp_match "$fp" "sha256:aaa"; then rc=0; else rc=$?; fi
st 0 "$rc" "指纹一致 → 匹配"

# 3) The image changed -> no match
if artifact_fp_match "$fp" "sha256:bbb"; then rc=0; else rc=$?; fi
st 1 "$rc" "指纹不同 → 不匹配"

# 4) Empty fingerprint file -> no match (corruption must not fail open)
: > "$fp"
if artifact_fp_match "$fp" "sha256:aaa"; then rc=0; else rc=$?; fi
st 1 "$rc" "指纹文件为空 → 不匹配"

# 5) The write is atomic: no tmp file left behind
artifact_fp_write "$fp" "sha256:ccc"
st 0 "$(ls "$tmp" | grep -c '\.tmp$' || true)" "写入后无 .tmp 残留"

# 6) describe gives a readable placeholder for an unreadable file
st "<无>" "$(artifact_fp_describe "$tmp/nonexistent")" "describe 对缺失文件 → <无>"

# 7)+) artifact_fingerprint and the freshness criterion: stub out podman/skopeo.
#    Real podman differs across versions in the digest of a locally built image, so the assertions
#    must not depend on that difference. The pull count lives in a file, not a variable: the function under test runs in a $( ) subshell, so variable changes do not come back.
PULL_COUNT="$tmp/pull.calls"
stub_reset() {
    STUB_EXISTS_RC=0
    STUB_INSPECT=""
    STUB_PULL_RC=0
    STUB_ID=""
    STUB_REMOTE_DIGEST=""
    STUB_REMOTE_RC=0
    STUB_LOCAL_DIGEST=""
    STUB_PULL_STALE=0
    : > "$PULL_COUNT"
}
pull_calls() { wc -l < "$PULL_COUNT" | tr -d ' '; }

podman() {
    case "${1:-}" in
        image)
            case "${2:-}" in
                exists) return "$STUB_EXISTS_RC" ;;
                inspect)
                    # The podman inspect format template is in the arguments (not the last one):
                    # `podman image inspect --format '{{.Digest}}' <ref>`.
                    case "$*" in
                        *{{.Id}}*)         printf '%s\n' "$STUB_ID" ;;
                        *{{.RepoDigests}}*) if [ -n "${STUB_REPO_DIGESTS:-}" ]; then
                                               printf '%s\n' "$STUB_REPO_DIGESTS"
                                           elif [ -n "${STUB_LOCAL_DIGEST:-${STUB_INSPECT}}" ]; then
                                               printf '[example.invalid/x@%s]\n' "${STUB_LOCAL_DIGEST:-$STUB_INSPECT}"
                                           else
                                               printf '[]\n'
                                           fi ;;
                        *{{.Digest}}*)     printf '%s\n' "${STUB_LOCAL_DIGEST:-$STUB_INSPECT}" ;;
                        *)                 printf '%s\n' "$STUB_INSPECT" ;;
                    esac
                    ;;
            esac
            ;;
        pull)
            # The count lands in a file: the caller is a command substitution subshell, variable changes do not come back.
            printf 'pull\n' >> "$PULL_COUNT"
            [ "$STUB_PULL_RC" = "0" ] || return "$STUB_PULL_RC"
            # Simulates a real pull: after the pull the local content equals the remote one.
            # STUB_PULL_STALE=1 simulates "the tag in the registry is not the expected content yet".
            [ "${STUB_PULL_STALE:-0}" = "1" ] || STUB_LOCAL_DIGEST="$STUB_REMOTE_DIGEST"
            return 0
            ;;
    esac
    return 0
}
skopeo() {
    # STUB_REMOTE_RC simulates an unreachable registry / no credentials to query the remote.
    [ "$STUB_REMOTE_RC" = "0" ] || return "$STUB_REMOTE_RC"
    [ "${1:-}" = inspect ] || return 1
    printf '%s\n' "$STUB_REMOTE_DIGEST"
}

stub_reset
# The fingerprint key must be a content identity (.Id): tags get re-pushed and the manifest digest changes with them.
STUB_ID="sha256:configid" STUB_INSPECT="sha256:manifestdigest"
st "sha256:configid" "$(artifact_fingerprint some-ref)" "指纹取 config digest(.Id),不是 manifest digest"

# Re-pushing the same image changes the manifest digest, the fingerprint must not change (measured drift on a real machine).
STUB_INSPECT="sha256:anothermanifest"
st "sha256:configid" "$(artifact_fingerprint some-ref)" "manifest digest 漂移不影响指纹"

# A locally built image has only .Id and no RepoDigests -> a fingerprint is still obtainable (no false red).
STUB_ID="sha256:localbuild" STUB_INSPECT="<none>"
st "sha256:localbuild" "$(artifact_fingerprint local-ref)" "本地构建镜像(.Digest=<none>)→ 用 .Id"

# Neither readable -> explicit failure (an empty fingerprint would make every comparison "match").
STUB_ID="" STUB_INSPECT=""
if artifact_fingerprint some-ref >/dev/null 2>&1; then rc=0; else rc=$?; fi
st 1 "$rc" ".Id 与 .Digest 都取不到 → 显式失败"

STUB_ID="<none>" STUB_INSPECT="<none>"
if artifact_fingerprint some-ref >/dev/null 2>&1; then rc=0; else rc=$?; fi
st 1 "$rc" ".Id 与 .Digest 都是 <none> → 显式失败"

# Image cannot be pulled -> explicit failure
STUB_EXISTS_RC=1 STUB_ID="" STUB_INSPECT="" STUB_PULL_RC=1
if artifact_fingerprint some-ref >/dev/null 2>&1; then rc=0; else rc=$?; fi
st 1 "$rc" "本地无镜像且拉取失败 → 显式失败"

# 8) Mutable tag criterion: which refs need a refresh and which do not
st 0 "$(artifact_fp_ref_is_mutable ghcr.io/x/y:latest && echo 0 || echo 1)" "latest → 可变"
st 0 "$(artifact_fp_ref_is_mutable ghcr.io/x/y:main && echo 0 || echo 1)" "main → 可变"
st 1 "$(artifact_fp_ref_is_mutable ghcr.io/x/y:851bbcf8fa382aab2620126f2d2b5a95445e11c5 && echo 0 || echo 1)" "commit sha tag → 不可变"
st 1 "$(artifact_fp_ref_is_mutable ghcr.io/x/y:v1.2.3 && echo 0 || echo 1)" "版本 tag → 不可变"
st 1 "$(artifact_fp_ref_is_mutable ghcr.io/x/y@sha256:abc && echo 0 || echo 1)" "钉 digest → 不可变"
st 0 "$(artifact_fp_ref_is_mutable ghcr.io:5000/x/y:latest && echo 0 || echo 1)" "带端口的 latest → 可变"
st 1 "$(artifact_fp_ref_is_mutable ghcr.io:5000/x/y:851bbcf8fa382aab2620126f2d2b5a95445e11c5 && echo 0 || echo 1)" "带端口的 sha tag → 不可变"

# 9) Remote digest equals local -> no pull triggered
stub_reset
STUB_REMOTE_DIGEST=sha256:same STUB_LOCAL_DIGEST=sha256:same
st 0 "$(artifact_fp_refresh ghcr.io/x/y:851bbcf8fa382aab2620126f2d2b5a95445e11c5 && echo 0 || echo 1)" \
   "远端==本地 → 不 pull"
st 0 "$(pull_calls)" "远端==本地 → 确实没有调用 podman pull"

# 10) Remote digest differs from local (same tag re-pushed) -> must pull
stub_reset
STUB_REMOTE_DIGEST=sha256:new STUB_LOCAL_DIGEST=sha256:old STUB_PULL_RC=1
st 1 "$(artifact_fp_refresh ghcr.io/x/y:851bbcf8fa382aab2620126f2d2b5a95445e11c5 >/dev/null 2>&1 && echo 0 || echo 1)" \
   "远端≠本地 → 触发 pull(此处桩 make pull 失败以证明它被调用)"
st 1 "$(pull_calls)" "远端≠本地 → 确实调用了 podman pull"

# 11) A 40-char sha tag follows the same criterion (no longer skipped as immutable)
stub_reset
STUB_REMOTE_DIGEST=sha256:new STUB_LOCAL_DIGEST=sha256:old STUB_PULL_RC=1
st 1 "$(artifact_fp_refresh ghcr.io/x/y:0123456789abcdef0123456789abcdef01234567 >/dev/null 2>&1 && echo 0 || echo 1)" \
   "sha tag 同样按远端判据"

# 12) A locally built tag is never pulled
stub_reset
STUB_PULL_RC=1
st 0 "$(artifact_fp_refresh localhost/daedalus-verify:base && echo 0 || echo 1)" \
   "本地自建 tag → 不 pull,直接成功"
st 0 "$(pull_calls)" "本地自建 tag → 没有调用 podman pull"

# 13) Remote unreachable -> explicit failure (unless VERIFY_OFFLINE=1)
stub_reset
STUB_REMOTE_RC=1
st 1 "$(artifact_fp_refresh ghcr.io/x/y:abc >/dev/null 2>&1 && echo 0 || echo 1)" \
   "查不到远端 → 失败"
st 0 "$(VERIFY_OFFLINE=1 artifact_fp_refresh ghcr.io/x/y:abc >/dev/null 2>&1 && echo 0 || echo 1)" \
   "VERIFY_OFFLINE=1 → 跳过校验但放行"

# 13b) No skopeo -> explicit failure (never silently treated as "equal")
st 1 "$( unset -f skopeo; artifact_fp_refresh ghcr.io/x/y:abc >/dev/null 2>&1 && echo 0 || echo 1)" \
   "缺 skopeo → 显式失败"

# 14) The image is not present locally -> pull directly, no error
stub_reset
STUB_REMOTE_DIGEST=sha256:new
st 0 "$(artifact_fp_refresh ghcr.io/x/y:tag 2>/dev/null && echo 0 || echo 1)" \
   "本地无镜像 → 拉取成功即放行"
st 1 "$(pull_calls)" "本地无镜像 → 确实调用了 podman pull"

# 15) Image absent locally and the pull fails -> explicit failure (never degraded to "absent means latest")
stub_reset
STUB_REMOTE_DIGEST=sha256:new STUB_PULL_RC=1
st 1 "$(artifact_fp_refresh ghcr.io/x/y:tag >/dev/null 2>&1 && echo 0 || echo 1)" \
   "本地无镜像且拉取失败 → 失败"

# 16) The build leg passes down this run's digest explicitly (VERIFY_IMAGE_DIGEST): with it there is
#     no registry lookup, and a local mismatch pulls directly -- a registry that has not taken
#     effect yet does not let an old image decide. In the stub, STUB_REMOTE_DIGEST means "the content the local side has after the pull".
stub_reset
STUB_REMOTE_RC=1                       # if the remote query were called it would fail; proves this path skips the registry
STUB_LOCAL_DIGEST=sha256:stale
STUB_REMOTE_DIGEST=sha256:expected
st 0 "$(VERIFY_IMAGE_DIGEST=sha256:expected artifact_fp_refresh ghcr.io/x/y:tag 2>/dev/null && echo 0 || echo 1)" \
   "VERIFY_IMAGE_DIGEST 与本地不一致 → 拉新后放行(未查 registry)"
st 1 "$(pull_calls)" "VERIFY_IMAGE_DIGEST 与本地不一致 → 确实调用了 podman pull"

# 17) An explicit expected value overrides "the image is not present locally": it pulls anyway
stub_reset
STUB_REMOTE_RC=1
STUB_REMOTE_DIGEST=sha256:expected
st 0 "$(VERIFY_IMAGE_DIGEST=sha256:expected artifact_fp_refresh ghcr.io/x/y:tag 2>/dev/null && echo 0 || echo 1)" \
   "VERIFY_IMAGE_DIGEST + 本地无镜像 → 拉新"
st 1 "$(pull_calls)" "VERIFY_IMAGE_DIGEST + 本地无镜像 → 确实调用了 podman pull"

# 18) Still not matching the expected value after the pull -> explicit failure (the registry does not
#     hold this run's content yet, and judging anyway would pass off another image's conclusion as this run's result)
stub_reset
STUB_LOCAL_DIGEST=sha256:stale
STUB_REMOTE_DIGEST=sha256:somethingelse
STUB_PULL_STALE=1
st 1 "$(VERIFY_IMAGE_DIGEST=sha256:expected artifact_fp_refresh ghcr.io/x/y:tag >/dev/null 2>&1 && echo 0 || echo 1)" \
   "拉取后仍与 VERIFY_IMAGE_DIGEST 不一致 → 失败"

# 19) The local side already holds this run's content -> no pull (a single local inspect only)
stub_reset
STUB_REMOTE_RC=1
STUB_LOCAL_DIGEST=sha256:expected
st 0 "$(VERIFY_IMAGE_DIGEST=sha256:expected artifact_fp_refresh ghcr.io/x/y:tag 2>/dev/null && echo 0 || echo 1)" \
   "VERIFY_IMAGE_DIGEST 与本地一致 → 放行"
st 0 "$(pull_calls)" "VERIFY_IMAGE_DIGEST 与本地一致 → 没有调用 podman pull"

# 20) One tag carrying several RepoDigests (the old ones survive a re-push) with the expected value
#     on one of them -> the content is the expected one, so it must not pull another 2.2GB just because .Digest returned a different entry.
stub_reset
STUB_LOCAL_DIGEST=sha256:other
STUB_REPO_DIGESTS="[ghcr.io/x/y@sha256:other ghcr.io/x/y@sha256:expected]"
st 0 "$(VERIFY_IMAGE_DIGEST=sha256:expected artifact_fp_refresh ghcr.io/x/y:tag 2>/dev/null && echo 0 || echo 1)" \
   "期望值命中 RepoDigests 中的一条 → 放行"
st 0 "$(pull_calls)" "期望值命中 RepoDigests 中的一条 → 没有调用 podman pull"

# 21) Static regression guard: no script in the repo may use the "local tag exists -> skip the pull" criterion
#     -- that is exactly the shape of this incident (same tag re-pushed with different content, stale
#     cache judged as the new image). This selftest contains the grep pattern itself, so it is excluded.
REPO_ROOT="$(cd "$HERE/../../.." && pwd)"
st "" "$(grep -rn 'podman image exists[^|]*|| *podman pull' "$REPO_ROOT" \
            --include='*.sh' --exclude='artifact-fingerprint.selftest.sh' 2>/dev/null || true)" \
   "全仓脚本里没有「image exists || podman pull」形态的判据"

# 22) The iso leg must go through the same freshness criterion: it derives the payload from $IMAGE and
#     builds the ISO, so a "bootable + login works after install" verdict from an old image is a false green.
st 0 "$(grep -q 'artifact_fp_refresh' "$REPO_ROOT/tests/real-machine/iso-verify.sh" 2>/dev/null && echo 0 || echo 1)" \
   "iso-verify.sh 走共享的新鲜度判据"

if [ "$fail" -eq 0 ]; then echo "RESULT: ARTIFACT-FP SELFTEST PASS"; exit 0; fi
echo "RESULT: ARTIFACT-FP SELFTEST FAIL ($fail)"; exit 1
