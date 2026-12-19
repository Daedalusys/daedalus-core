#!/usr/bin/env bash
#
# Fetch layer: download the daedalus-agent shipping package from GitHub Release and assert the target's installed
# version is this tag. Sourced by tests/fleet/agent-e2e.sh; also executable directly to run selftest.
#
# Why this layer: the agent package was once distributed by "go build on the dev box + tar + scp to each machine",
# with artifacts and scripts scattered and a wrong version invisible -- a bare build reports `0.1.0-dev`, looking
# like a release. Fetching keeps one proper path (release asset + SHA256SUMS compare); local tarball is demoted to
# a dev bypass. After install the binary's own `version` is the counter-proof: only `commit=` proves the machine
# runs an ldflags release artifact.
#
# Three functions:
#   agent_asset_name <version> <arch>     -> daedalus-agent_<version>_linux_<arch>.tar.gz
#   fetch_agent_release <version> <dir>   -> download + checksum compare; stdout prints only the local tarball's
#                                           absolute path (usable directly in $(...))
#   assert_agent_version <ssh-alias> <version>  -> run version on the target; output must contain "<version> commit="
#
# The two version spellings are flattened here: asset names use the version **without v** (`0.1.0`), release lookup
# uses the **v-prefixed** tag (`v0.1.0`). Callers may pass either without stripping the prefix themselves.
#
# Usage: bash tests/fleet/lib/agent-release.sh --selftest
#
# Exit codes: 0 pass; 1 assertion/fetch failure; 2 usage error.

# Release repo, command name and target binary path are overridable: selftest drives fake gh/ssh prepended to PATH,
# real runs use real commands; extracting these three into variables keeps selftest offline and ssh-free.
AGENT_RELEASE_REPO="${DAEDALUS_AGENT_RELEASE_REPO:-Daedalusys/daedalus-agent}"
AGENT_GH="${DAEDALUS_GH:-gh}"
AGENT_SSH="${DAEDALUS_SSH:-ssh}"
AGENT_BIN="${DAEDALUS_AGENT_BIN:-/opt/daedalus-agent/bin/daedalus-agent}"

# Temp dir for the selftest. A global rather than run_selftest's local: the trap
# fires after the function returns, when local is out of scope, so the
# single-quoted trap's $SELFTEST_TMP can only point to a global.
SELFTEST_TMP=""

# --------------------------------------------------------- naming and fetch ----

# agent_asset_name <version> <arch>: release asset name.
#
# The naming exists only here: fetch (download --pattern), assertion script and
# evaluation criteria all take it from here; if the name drifts we get a 404 and
# the human sees only "fetch failed".
agent_asset_name() {
    local version="${1:-}" arch="${2:-}"
    if [ -z "$version" ] || [ -z "$arch" ]; then
        echo "用法: agent_asset_name <version> <arch>" >&2
        return 1
    fi
    version="${version#v}"
    if [ -z "$version" ]; then
        echo "agent_asset_name: 版本号为空(只给了 v 前缀)" >&2
        return 1
    fi
    # uname -m says x86_64/aarch64, release assets say amd64/arm64 -- both
    # vocabularies are right, but concatenating them yields a nonexistent name, so
    # normalise at the entry; all logic recognises only the release vocabulary.
    case "$arch" in
        amd64 | x86_64) arch=amd64 ;;
        arm64 | aarch64) arch=arm64 ;;
        *)
            echo "agent_asset_name: 不支持的架构 ${arch}(只支持 amd64 / arm64)" >&2
            return 1
            ;;
    esac
    printf 'daedalus-agent_%s_linux_%s.tar.gz\n' "$version" "$arch"
}

# fetch_agent_release <version> <destdir>: fetch + verify; on success stdout contains only the absolute path.
#
# Any step failing returns 1, never `|| true`: swallowing a checksum failure
# installs a truncated/tampered package while the caller thinks it fetched fine.
fetch_agent_release() {
    local rawver="${1:-}" destdir="${2:-}"
    if [ -z "$rawver" ] || [ -z "$destdir" ]; then
        echo "用法: fetch_agent_release <version> <destdir>" >&2
        return 1
    fi
    local version tag asset
    version="${rawver#v}"
    tag="v${version}"
    # Fetching runs on the driver machine, so use the driver's arch: target and
    # driver sharing an arch is a range assumption. DAEDALUS_AGENT_ARCH overrides
    # for cross-arch fetches.
    asset="$(agent_asset_name "$version" "${DAEDALUS_AGENT_ARCH:-$(uname -m)}")" || return 1

    mkdir -p "$destdir" || return 1
    # On a second fetch into the same destdir, leftovers from the last run would make
    # sha256sum verify old files (compare passes, but content is not this download).
    # Clear both names first so "checksum passes" covers only this run.
    rm -f "$destdir/$asset" "$destdir/SHA256SUMS" || return 1

    # Why download the other arch package too: SHA256SUMS is the **full** list of a
    # release (amd64 + arm64), and with only one tarball `sha256sum -c --strict`
    # fails as a whole because "another line in the list cannot read its file"
    # (coreutils: a missing listed file exits 1), misreporting a normal fetch as a
    # checksum failure. Downloading all and running -c also verifies the other arch,
    # at the cost of a few tens of MB of traffic.
    if ! "$AGENT_GH" release download "$tag" --repo "$AGENT_RELEASE_REPO" \
        --pattern '*.tar.gz' --pattern SHA256SUMS -D "$destdir"; then
        echo "fetch_agent_release: 从 release ${tag} 取件失败(该 tag 无 release,或资产缺失)" >&2
        return 1
    fi

    local tarball="$destdir/$asset"
    if [ ! -f "$tarball" ]; then
        echo "fetch_agent_release: release ${tag} 里没有 ${asset}(资产命名与本层推导不一致?)" >&2
        return 1
    fi
    if [ ! -f "$destdir/SHA256SUMS" ]; then
        echo "fetch_agent_release: release ${tag} 缺 SHA256SUMS,无法校验来源,拒绝安装" >&2
        return 1
    fi

    # LC_ALL=C: pin success/failure lines to English so evidence files can be
    # compared verbatim across hosts (same reason as agent-e2e.sh's pkg_probe_cmd).
    local out rc=0
    out="$(cd "$destdir" && LC_ALL=C sha256sum -c --strict SHA256SUMS 2>&1)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        echo "fetch_agent_release: checksum 校验失败(${destdir}/SHA256SUMS,$(printf '%s' "$asset"))" >&2
        printf '%s\n' "$out" >&2
        return 1
    fi

    printf '%s/%s\n' "$(cd "$destdir" && pwd)" "$asset"
}

# ------------------------------------------------------------- version assert ----

# assert_agent_version <ssh-alias> <expect-version>: run the version subcommand
# of the installed binary on the **target**; output must contain "<version> commit=".
#
# Why commit= is mandatory: a bare build (no ldflags) only reports `0.1.0-dev` and
# cannot produce commit; being able to produce commit= proves both things -- the
# machine installed this tag, and it is a release artifact.
assert_agent_version() {
    local alias="${1:-}" expect="${2:-}"
    if [ -z "$alias" ] || [ -z "$expect" ]; then
        echo "用法: assert_agent_version <ssh别名> <expect-version>" >&2
        return 1
    fi
    local out rc=0
    out="$("$AGENT_SSH" -n "$alias" "$AGENT_BIN version" 2>&1)" || rc=$?
    echo "  [版本核实] ${alias}: \$ ${AGENT_BIN} version"
    printf '%s\n' "$out" | sed 's/^/    /'
    if [ "$rc" -ne 0 ]; then
        echo "assert_agent_version: ${alias} 上跑 version 失败(rc=${rc},二进制没装上或不可执行)" >&2
        return 1
    fi
    if [[ "$out" != *"${expect} commit="* ]]; then
        echo "assert_agent_version: ${alias} 自报版本不含 \"${expect} commit=\"" >&2
        return 1
    fi
    return 0
}

# ---------------------------------------------------------------- selftest ----

run_selftest() {
    local tmp pass=0 fail=0
    tmp="$(mktemp -d)"
    SELFTEST_TMP="$tmp"
    trap 'rm -rf "$SELFTEST_TMP"' EXIT

    ok() { printf '  PASS  %s\n' "$*"; pass=$((pass + 1)); }
    bad() { printf '  FAIL  %s\n' "$*"; fail=$((fail + 1)); }

    # --- fixtures: real tar.gz for both arches (same layout as release) + matching SHA256SUMS ---
    local fx="$tmp/fixtures" ver="0.1.0" a mk
    mkdir -p "$fx"
    for a in amd64 arm64; do
        mk="$tmp/mk-$a/daedalus-agent_${ver}_linux_$a"
        mkdir -p "$mk/bin" "$mk/scripts"
        printf '#!/bin/sh\necho 假二进制\n' >"$mk/bin/daedalus-agent"
        printf '#!/bin/sh\nexit 0\n' >"$mk/scripts/install.sh"
        (cd "$tmp/mk-$a" && tar -czf "$fx/daedalus-agent_${ver}_linux_$a.tar.gz" \
            "daedalus-agent_${ver}_linux_$a")
    done
    (cd "$fx" && LC_ALL=C sha256sum ./*.tar.gz | sed 's|\./||' >SHA256SUMS)

    # --- fake gh / fake ssh prepended to PATH; no network, no real ssh ---
    mkdir -p "$tmp/bin"
    cat >"$tmp/bin/gh" <<'EOG'
#!/usr/bin/env bash
# Fake gh: implements only the one call this layer uses --
#   gh release download <tag> --repo <R> --pattern <P>... -D <DIR>
# Copies only fixtures matching pattern into DIR, matching real gh's fetch
# semantics, so "asset missing" can be truly triggered in the selftest.
set -uo pipefail
if [ "${FAKE_GH_FAIL:-0}" = 1 ]; then
    echo "release not found (假 gh 注入的失败)" >&2
    exit 1
fi
if [ "${1:-}" != release ] || [ "${2:-}" != download ]; then
    echo "假 gh: 只实现 release download" >&2
    exit 2
fi
shift 2
dest="" tag="" hit=0
patterns=()
while [ "$#" -gt 0 ]; do
    case "$1" in
        --repo) shift 2 ;;
        --pattern) patterns+=("$2"); shift 2 ;;
        -D) dest="$2"; shift 2 ;;
        *) [ -n "$tag" ] || tag="$1"; shift ;;
    esac
done
: "${tag:?假 gh: 缺 tag}"
: "${dest:?假 gh: 缺 -D}"
mkdir -p "$dest"
for p in ${patterns[@]+"${patterns[@]}"}; do
    hit=0
    for f in "$FAKE_GH_FIXTURES"/*; do
        b="$(basename "$f")"
        # shellcheck disable=SC2254  # 这里要的就是 glob 匹配,不是字面量
        case "$b" in $p) cp "$f" "$dest/$b" && hit=$((hit + 1)) ;; esac
    done
    [ "$hit" -gt 0 ] || { echo "no assets match pattern $p (假 gh)" >&2; exit 1; }
done
EOG
    cat >"$tmp/bin/ssh" <<'EOS'
#!/usr/bin/env bash
# Fake ssh: on the real machine this script only reads the target's stdout, so
# echo the preset version output verbatim. All arguments (-n / alias / remote
# command) are ignored -- what is tested is "how output is judged", not ssh.
printf '%s\n' "${FAKE_SSH_OUT:-daedalus-agent 0.1.0 commit=abc1234 built=2026-11-15T04:00:00Z}"
EOS
    chmod +x "$tmp/bin/gh" "$tmp/bin/ssh"
    PATH="$tmp/bin:$PATH"
    export PATH FAKE_GH_FIXTURES="$fx"

    local out rc

    # --- case 1/5: asset name ---
    out="$(agent_asset_name 0.1.0 arm64)" && rc=0 || rc=$?
    if [ "$rc" -eq 0 ] && [ "$out" = "daedalus-agent_0.1.0_linux_arm64.tar.gz" ]; then
        ok "用例 1/5 资产名 = $out"
    else
        bad "用例 1/5 资产名(rc=$rc,实际 ${out:-<空>})"
    fi

    # --- case 2/5: fetch succeeds, returns an existing local tarball ---
    out="$(fetch_agent_release 0.1.0 "$tmp/dl")" && rc=0 || rc=$?
    local want_name
    want_name="$(agent_asset_name 0.1.0 "$(uname -m)")"
    if [ "$rc" -eq 0 ] && [ -f "$out" ] && [ "$(basename "$out")" = "$want_name" ]; then
        ok "用例 2/5 取件成功且校验和通过:$out"
    else
        bad "用例 2/5 取件(rc=$rc,返回 ${out:-<空>},期望 basename $want_name)"
    fi

    # --- case 3/5: asset missing (fake gh returns 1) -> non-zero, message names release ---
    out="$(FAKE_GH_FAIL=1 fetch_agent_release 0.1.0 "$tmp/dl-missing" 2>&1)" && rc=0 || rc=$?
    if [ "$rc" -ne 0 ] && [[ "$out" == *release* ]]; then
        ok "用例 3/5 资产缺失 → rc=$rc,文案含 release"
    else
        bad "用例 3/5 资产缺失未按预期失败(rc=$rc,输出 ${out:-<空>})"
    fi

    # --- case 4/5: replace one segment of the hash in SHA256SUMS -> non-zero, message names checksum ---
    local fxbad="$tmp/fixtures-bad"
    cp -r "$fx" "$fxbad"
    # Replace the first line's (amd64) hash with 64 zeros: no real package hash is
    # all zeros, so this is a certain "tamper by one or more bits". Rewrite with
    # awk rather than sed-replacing the first char -- the first char may already
    # be 0, which would be no change and the case would be a false green.
    LC_ALL=C awk 'NR==1 { printf "%064d  %s\n", 0, $2; next } { print }' \
        "$fxbad/SHA256SUMS" >"$fxbad/SHA256SUMS.tmp" && mv "$fxbad/SHA256SUMS.tmp" "$fxbad/SHA256SUMS"
    out="$(FAKE_GH_FIXTURES="$fxbad" fetch_agent_release 0.1.0 "$tmp/dl-bad" 2>&1)" && rc=0 || rc=$?
    if [ "$rc" -ne 0 ] && [[ "$out" == *checksum* ]]; then
        ok "用例 4/5 校验和不符 → rc=$rc,文案含 checksum"
    else
        bad "用例 4/5 校验和不符未被拦住(rc=$rc,输出 ${out:-<空>})"
    fi

    # --- case 5/5: version assertion (positive: contains `<version> commit=`; negative: expecting another version must reject) ---
    local pos=0 neg=0
    FAKE_SSH_OUT="daedalus-agent 0.1.0 commit=abc1234 built=2026-11-15T04:00:00Z" \
        assert_agent_version 假机 0.1.0 >/dev/null 2>&1 && pos=1
    FAKE_SSH_OUT="daedalus-agent 0.1.0 commit=abc1234 built=2026-11-15T04:00:00Z" \
        assert_agent_version 假机 0.2.0 >/dev/null 2>&1 && neg=1
    if [ "$pos" -eq 1 ] && [ "$neg" -eq 0 ]; then
        ok "用例 5/5 assert_agent_version:自报 0.1.0 commit=… 过,期望 0.2.0 拒"
    else
        bad "用例 5/5 assert_agent_version(pos=$pos neg=$neg;正例须过、反例须拒)"
    fi

    echo
    if [ "$fail" -eq 0 ]; then
        printf 'RESULT: SELFTEST PASS (%d/5)\n' "$pass"
        return 0
    fi
    printf 'RESULT: SELFTEST FAIL (%d/5,失败 %d)\n' "$pass" "$fail"
    return 1
}

# Only run selftest when executed **directly**; when sourced by agent-e2e.sh this
# file only contributes functions and leaves the caller's shell options untouched
# (it already has set -euo pipefail).
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
    set -euo pipefail
    case "${1:-}" in
        --selftest) run_selftest ;;
        *)
            sed -n '2,30p' "${BASH_SOURCE[0]}"
            exit 2
            ;;
    esac
fi
