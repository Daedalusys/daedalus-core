#!/usr/bin/env bash
# Fingerprint helper for the artifacts the gate caches.
#
# Why: the self-hosted runner's VERIFY_WORK persists across runs, and if the reuse criterion for
# qcow2 / derived images only looks at "the file exists", old artifacts survive the swap to a new
# image under test -- so "the fix did not work" conclusions never go away. The fingerprint key must be the image digest; tags change.

# Remote digest lookup and pull must both be bounded: one hung request stalls the whole real-machine
# leg in "no progress and no verdict", while a slow-but-succeeding pull cannot be cut by a short timeout (see net-retry.sh).
# shellcheck source=/dev/null
. "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/net-retry.sh"

# Does this ref point at a registry? Locally built tags (localhost/... or a bare name) take no part
# in the remote comparison: podman pull would fail for them and their content is local anyway.
artifact_fp_is_remote() {
    local ref="$1"
    case "$ref" in
        localhost/*) return 1 ;;
    esac
    case "${ref%%/*}" in
        *.*|*:*) return 0 ;;   # looks like ghcr.io / registry:5000
        *)       return 1 ;;   # bare name -> local
    esac
}

# Remote manifest digest. A failed lookup must fail explicitly: the gate must not vouch for an old image when it cannot confirm freshness.
artifact_fp_remote_digest() {
    local ref="$1" d
    command -v skopeo >/dev/null 2>&1 || {
        echo "ERROR: 缺 skopeo,无法查询 $ref 的远端 digest(装 skopeo,或设 VERIFY_OFFLINE=1 明确跳过校验)" >&2
        return 1
    }
    d="$(net_retry "$NET_INSPECT_TIMEOUT" "$NET_INSPECT_ATTEMPTS" \
            skopeo inspect --format '{{.Digest}}' "docker://$ref")" || return 1
    [ -n "$d" ] || return 1
    printf '%s\n' "$d"
}

# The manifest digest of this ref locally. An empty string when it cannot be read: the caller treats "empty != expected" as needing a fresh pull.
artifact_fp_local_digest() {
    podman image inspect --format '{{.Digest}}' "$1" 2>/dev/null || true
}

# All RepoDigests recorded for this ref locally. One tag can carry two at once (the old one
# survives a re-push) while .Digest returns only one of them -- trusting .Digest alone would
# misjudge an image whose content is already the expected one as stale and pull another 2.2GB before failing.
artifact_fp_local_repo_digests() {
    podman image inspect --format '{{.RepoDigests}}' "$1" 2>/dev/null || true
}

# Is the local content the expected version? Criterion: any RepoDigest or .Digest matches.
artifact_fp_has_digest() {
    local ref="$1" want="$2" d
    [ "$(artifact_fp_local_digest "$ref")" = "$want" ] && return 0
    for d in $(artifact_fp_local_repo_digests "$ref" | tr -d '[],' ); do
        [ "${d#*@}" = "$want" ] && return 0
    done
    return 1
}

# Only the manifest digest decides whether to pull: a tag says nothing about whether the content
# changed -- CI's :${github.sha} is also re-pushed with different content on a workflow_dispatch re-run.
artifact_fp_refresh() {
    local ref="$1" remote local_digest
    # The pull gets exactly one outer attempt, using "per-attempt budget x attempts" as the total ceiling
    # of that attempt: this file's existing self-test pins the number of podman pull calls to
    # exactly 1 (the remote != local case), and an outer retry would change that count; transient
    # retries are handled by podman's own --retry. The total ceiling matches "budget x attempts" elsewhere.
    local pull_budget="$NET_PULL_TOTAL_TIMEOUT"
    if ! artifact_fp_is_remote "$ref"; then
        return 0
    fi
    if [ "${VERIFY_OFFLINE:-0}" = "1" ]; then
        echo "WARN: VERIFY_OFFLINE=1 —— 未校验 $ref 的新鲜度,可能在旧镜像上判定" >&2
        return 0
    fi
    # The build leg passes down the digest of this run explicitly: with it there is no need to ask
    # the registry, and it avoids the transient mismatch of "the registry has not taken effect yet".
    if [ -n "${VERIFY_IMAGE_DIGEST:-}" ]; then
        if ! artifact_fp_has_digest "$ref" "$VERIFY_IMAGE_DIGEST"; then
            echo "本地镜像 digest 与本次构建产出的不一致 → 拉新。ref=$ref 期望=$VERIFY_IMAGE_DIGEST 本地=$(artifact_fp_local_digest "$ref" | sed 's/^$/ <无>/')" >&2
            net_retry "$pull_budget" 1 podman pull --retry 3 --retry-delay 5s "$ref" >/dev/null || {
                echo "ERROR: 拉取 $ref 失败" >&2
                return 1
            }
            # Still mismatched after the pull: the registry's tag does not hold this build's content yet.
            # Judging anyway would pass off another image's conclusion as this run's result, so fail explicitly.
            if ! artifact_fp_has_digest "$ref" "$VERIFY_IMAGE_DIGEST"; then
                echo "ERROR: 拉取后 $ref 的 digest 是 $(artifact_fp_local_digest "$ref" | sed 's/^$/ <无>/'),不是本次构建产出的 $VERIFY_IMAGE_DIGEST" >&2
                return 1
            fi
        fi
        return 0
    fi
    remote="$(artifact_fp_remote_digest "$ref")" || {
        echo "ERROR: 查不到 $ref 的远端 digest,拒绝在未确认新鲜度的镜像上判定" >&2
        return 1
    }
    local_digest="$(artifact_fp_local_digest "$ref")"
    if ! artifact_fp_has_digest "$ref" "$remote"; then
        echo "镜像内容已变 → 拉新。ref=$ref 远端=$remote 本地=${local_digest:-<无>}" >&2
        net_retry "$pull_budget" 1 podman pull --retry 3 --retry-delay 5s "$ref" >/dev/null || {
            echo "ERROR: 拉取 $ref 失败" >&2
            return 1
        }
    fi
    return 0
}

artifact_fingerprint() {
    local ref="$1" id digest
    artifact_fp_refresh "$ref" || return 1
    if ! podman image exists "$ref" >/dev/null 2>&1; then
        echo "ERROR: $ref 在本地不存在且未能拉取" >&2
        return 1
    fi
    # Use the config digest (.Id) instead of the manifest digest (.Digest):
    #   re-pushing the same content changes the manifest bytes (annotations/compression), so .Digest
    #   changes; measured, one tag's local image can carry two RepoDigests at once, .Digest returns
    #   the first of them, and the order shifts with every re-pull -- use that as the fingerprint
    #   and the same image gets judged as "changed". .Id is computed from the config JSON, whose
    #   rootfs.diff_ids cover every layer's content, so it is a content identity that stays stable
    #   across re-pushes; a locally built `podman build` image only has .Id, so .Id rescues that path.
    id="$(podman image inspect --format '{{.Id}}' "$ref" 2>/dev/null)"
    if [ -n "$id" ] && [ "$id" != "<none>" ]; then
        printf '%s\n' "$id"
        return 0
    fi
    digest="$(podman image inspect --format '{{.Digest}}' "$ref" 2>/dev/null)"
    # If neither can be read it must fail explicitly: an empty fingerprint would make every later comparison "match", the exact shape to be eliminated.
    if [ -z "$digest" ] || [ "$digest" = "<none>" ]; then
        echo "ERROR: 取不到 $ref 的指纹(镜像可能已被 prune)" >&2
        return 1
    fi
    printf '%s\n' "$digest"
}

artifact_fp_write() {
    local fpfile="$1" fp="$2"
    printf '%s\n' "$fp" > "$fpfile.tmp" && mv "$fpfile.tmp" "$fpfile"
}

artifact_fp_match() {
    local fpfile="$1" fp="$2" have
    [ -s "$fpfile" ] || return 1
    have="$(cat "$fpfile" 2>/dev/null)"
    [ -n "$have" ] || return 1
    [ "$have" = "$fp" ]
}

artifact_fp_describe() {
    local fpfile="$1"
    if [ -s "$fpfile" ]; then cat "$fpfile"; else printf '<无>\n'; fi
}

# Delete the fingerprint: it must go before deciding to rebuild, otherwise the half-built leftover
# of a failed build is judged "fingerprint matches" next round, gets reused, and gets stamped with this image's fingerprint.
artifact_fp_remove() {
    local fpfile="$1"
    rm -f "$fpfile"
}

# Mutable tag criterion: no tag (bare digest form) or a tag like latest/main/branch name counts.
# Only answers "is this tag name floating", not "did the content change" --
# a fixed-looking tag can be re-pushed with different content too (CI's :<commit sha> is re-pushed
# on re-runs), so freshness always goes through the remote digest comparison in artifact_fp_refresh.
artifact_fp_ref_is_mutable() {
    local ref="$1" tag
    case "$ref" in
        *@sha256:*) return 1 ;;                       # digest pinned directly, immutable
    esac
    case "$ref" in
        *:*) tag="${ref##*:}" ;;
        *)   return 0 ;;                              # no tag, treat as mutable
    esac
    # Drop the false positive caused by a registry port: the 5000 in host:5000/img is not a tag.
    case "$tag" in
        */*) return 0 ;;
    esac
    case "$tag" in
        latest|main|master|stable|edge|dev|develop|nightly|rolling) return 0 ;;
        v[0-9]*) return 1 ;;                          # version tag
        [0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]*) return 1 ;;  # commit sha
    esac
    return 0
}
