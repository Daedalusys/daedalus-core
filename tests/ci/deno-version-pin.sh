#!/usr/bin/env bash
# Deno runtime pin gate: version / checksum / support window have one source of truth,
# deno-version.env; image scripts and CI must both read it, and any drift is rejected
# (fully static, no downloads, no image access).
# Usage: deno-version-pin.sh [--selftest]
set -euo pipefail

ROOT="${DENO_PIN_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
ENV_FILE="$ROOT/files/scripts/deno-version.env"
TOOL_VERSIONS="$ROOT/.tool-versions"
INSTALL_SH="$ROOT/files/scripts/65-ai-safety.sh"
WORKFLOW="$ROOT/.github/workflows/build.yml"

fail_n=0
fail() { printf 'FAIL: %s\n' "$1" >&2; fail_n=$((fail_n + 1)); }
ok() { printf '  OK  %s\n' "$1"; }

# non_comment_lines <file> -- effective lines after dropping full-line comments and blanks.
# "The string appears" is not "the code is present": a commented-out source line or the same
# token in a comment once gave the gate a false green, so every "action exists" assertion
# looks only at non-comment lines.
non_comment_lines() {
    awk '!/^[[:space:]]*#/ && !/^[[:space:]]*$/' "$1" 2>/dev/null || true
}

# load_env <file> -- read the three values in a subshell; missing values become empty strings.
load_env() {
    [ -f "$1" ] || return 0
    # shellcheck disable=SC1090
    ( set +u; . "$1"; printf '%s\t%s\t%s\n' \
        "${DENO_VERSION:-}" "${DENO_SHA256_X86_64:-}" "${DENO_LTS_END:-}" )
}

# Establish shape first: every downstream consumer takes these three as input; a bad shape
# distorts later checks and the image build alike.
check_env_form() {
    local v s d
    if [ ! -f "$ENV_FILE" ]; then fail "缺少 files/scripts/deno-version.env"; return; fi
    # read returns 1 on empty input and set -e would terminate the script; `|| true` lets empty values reach the shape checks below.
    IFS=$'\t' read -r v s d <<<"$(load_env "$ENV_FILE")" || true
    [[ "$v" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "DENO_VERSION 形态非法: '$v'(需 x.y.z,不带 v 前缀)"
    [[ "$s" =~ ^[0-9a-f]{64}$ ]] || fail "DENO_SHA256_X86_64 形态非法(需 64 位小写 hex)"
    [[ "$d" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || fail "DENO_LTS_END 形态非法(需 YYYY-MM-DD)"
    # Note: do not write `[ ... ] && ok ...` -- under set -e a false condition makes the function return 1 and aborts the script.
    if [ "$fail_n" -eq 0 ]; then ok "deno-version.env 三项形态合法"; fi
}

# Local asdf must run the same version as the image, or locally verified behavior means nothing in the image.
check_tool_versions() {
    local v _ _ tv
    IFS=$'\t' read -r v _ _ <<<"$(load_env "$ENV_FILE")" || true
    tv="$(awk '$1=="deno"{print $2; exit}' "$TOOL_VERSIONS" 2>/dev/null || true)"
    if [ "$tv" != "$v" ]; then
        fail ".tool-versions 的 deno='$tv' 与 DENO_VERSION='$v' 不一致"
    else
        ok ".tool-versions 与事实源一致($v)"
    fi
}

# If CI lets setup-deno resolve the version itself, the runtime inside the image decouples
# from the source of truth and the pin is void.
# The criterion is a whitelist, not a blacklist: a blacklist only knows "floating version"
# forms, while a quoted literal or an expression pointing at another step slips through;
# and a correct expression whose producing step was deleted resolves outputs to an empty
# string, making setup-deno fall back to its default version -- floating again, in a form
# a blacklist can never see.
check_workflow_no_floating() {
    local expected wfbody vals v
    expected='${{ steps.deno-pin.outputs.version }}'
    wfbody="$(non_comment_lines "$WORKFLOW")"
    # Take values only from non-comment `deno-version:` lines: the token in a comment is not a violation.
    vals="$(awk '/^[[:space:]]*deno-version:/{
                    sub(/^[[:space:]]*deno-version:[[:space:]]*/, "");
                    sub(/[[:space:]]+$/, "");
                    print
                }' <<<"$wfbody")"
    if ! grep -qE '^[[:space:]]*deno-version:' <<<"$wfbody"; then
        fail "build.yml 里找不到 deno-version: 行"
    elif [ -z "$vals" ]; then
        fail "build.yml 的 deno-version 值为空(空值会让 setup-deno 回落默认版本)"
    else
        while IFS= read -r v; do
            if [ "$v" != "$expected" ]; then
                fail "build.yml 的 deno-version 不是 '$expected',而是 '$v'(版本必须取自事实源;字面量、浮动版本、指向别的 step 都不算)"
            fi
        done <<<"$vals"
    fi
    # The producing step of the value chain must exist: if it vanishes the expression still looks legal but always resolves empty.
    if ! awk '/^[[:space:]]*id:[[:space:]]*deno-pin[[:space:]]*$/{found=1} END{exit !found}' <<<"$wfbody"; then
        fail "build.yml 里没有 'id: deno-pin' 的 step(取值表达式的生产端不存在,setup-deno 会回落默认版本)"
    fi
    # Note: do not write `[ ... ] && ok ...` -- under set -e a false condition makes the function return 1 and aborts the script.
    if [ "$fail_n" -eq 0 ]; then ok "build.yml 的 deno-version 取自事实源,且生产端 step 在位"; fi
}

# install.sh pulls "latest at the time" without checking a checksum: unreproducible and it
# bypasses the DENO_SHA256 integrity guarantee. Likewise "the file mentions deno-version.env"
# cannot catch a commented-out source line and does not prove the download was verified --
# so the three actions are asserted separately, always on non-comment lines.
check_install_script() {
    local body
    body="$(non_comment_lines "$INSTALL_SH")"
    if grep -q 'deno.land/install.sh' "$INSTALL_SH" 2>/dev/null; then
        fail "65-ai-safety.sh 仍走 deno.land/install.sh(不可复现)"
    fi
    if ! grep -qE '^[[:space:]]*\.[[:space:]].*deno-version\.env' <<<"$body"; then
        fail "65-ai-safety.sh 没有非注释的 source 行读取 deno-version.env(注释里的同名字样不算)"
    fi
    if ! grep -qF 'sha256sum -c' <<<"$body"; then
        fail "65-ai-safety.sh 没有非注释的 'sha256sum -c'(下载后不校验等于 CDN 给什么就装什么)"
    fi
    if ! grep -qF '${DENO_SHA256_X86_64}' <<<"$body"; then
        fail "65-ai-safety.sh 的校验行没引用 \${DENO_SHA256_X86_64}(校验和必须取自事实源)"
    fi
    # Note: do not write `[ ... ] && ok ...` -- under set -e a false condition makes the function return 1 and aborts the script.
    if [ "$fail_n" -eq 0 ]; then ok "65-ai-safety.sh 读事实源、按事实源校验和校验且不走 install.sh"; fi
}

# Once the support window ends there are no more security patches; shipping further would bake
# an unpatched runtime into the image, so the version must be re-decided.
check_support_window() {
    local _ _ d today
    IFS=$'\t' read -r _ _ d <<<"$(load_env "$ENV_FILE")" || true
    [ -n "$d" ] || return 0
    today="${DENO_PIN_TODAY:-$(date -u +%F)}"
    if [[ "$today" > "$d" ]]; then
        fail "Deno 支持窗口已过期(今天 $today > DENO_LTS_END $d):需重新裁决运行时版本"
    else
        ok "支持窗口未过期($today ≤ $d)"
    fi
}

run_checks() {
    check_env_form; check_tool_versions; check_workflow_no_floating
    check_install_script; check_support_window
}

if [ "${1:-}" = "--selftest" ]; then
    tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
    printf '== deno-version-pin.sh --selftest ==\n'
    st() { if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
           else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi; }

    mkfixture() { # mkfixture <dir> <version> <sha> <lts_end> <toolver> <wfval> <install_body> [<with_pin_step:1|0>]
        local d="$1" with_pin="${8:-1}"
        mkdir -p "$d/files/scripts" "$d/.github/workflows"
        printf 'DENO_VERSION=%s\nDENO_SHA256_X86_64=%s\nDENO_LTS_END=%s\n' "$2" "$3" "$4" >"$d/files/scripts/deno-version.env"
        printf 'deno %s\n' "$5" >"$d/.tool-versions"
        # Mirror the real build.yml structure: one step producing steps.deno-pin.outputs.version
        # and one setup-deno step consuming it. Three lines of YAML cannot express "broken
        # value chain", and that is exactly the structure the missed check broke on.
        {
            if [ "$with_pin" = 1 ]; then
                printf '      - name: Read pinned Deno version\n        id: deno-pin\n        run: |\n          echo "version=1" >> "$GITHUB_OUTPUT"\n'
            fi
            printf '      - uses: denoland/setup-deno@abc # v2\n        with:\n          deno-version: %s\n' "$6"
        } >"$d/.github/workflows/build.yml"
        printf '%s\n' "$7" >"$d/files/scripts/65-ai-safety.sh"
    }

    GOOD_SHA="$(printf 'a%.0s' $(seq 64))"
    GOOD_WF='${{ steps.deno-pin.outputs.version }}'
    # The fixture must include all three actions (source / verify checksum from source of truth / unpack),
    # otherwise the "all green" case itself turns red and negative cases lose meaning.
    GOOD_INSTALL="$(cat <<'EOF'
# Deno 版本 / 校验和的唯一事实源。
# shellcheck source=/dev/null
. "$(dirname "$0")/deno-version.env"
curl -fsSL -o "$zip" "$url"
printf '%s  %s\n' "${DENO_SHA256_X86_64}" "$zip" | sha256sum -c -
unzip -o -d /usr/local/bin "$zip"
EOF
)"
    NO_SUM_INSTALL="$(printf '%s\n' "$GOOD_INSTALL" | grep -v 'sha256sum -c')"
    COMMENTED_SRC_INSTALL="$(printf '%s\n' "$GOOD_INSTALL" | sed 's/^\. /#. /')"

    # run_child <root> <today> -- run the gate itself on a fixture and echo its exit code.
    # Must capture with `|| rc=$?`: a bare `( ... ); st 0 "$?"` lets set -e terminate the
    # selftest on the first expected-failure case, so the five remaining cases never run.
    run_child() {
        local rc=0
        ( DENO_PIN_ROOT="$1" DENO_PIN_TODAY="$2" bash "$0" ) >/dev/null 2>&1 || rc=$?
        printf '%s' "$rc"
    }

    # 1) all green
    d="$tmp/good"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 "$GOOD_WF" "$GOOD_INSTALL"
    st 0 "$(run_child "$d" 2026-11-12)" "全绿输入通过"

    # 2) .tool-versions drift
    d="$tmp/tv"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.5 "$GOOD_WF" "$GOOD_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "tool-versions 漂移被拒"

    # 3) CI floating version
    d="$tmp/wf"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 'v2.x' "$GOOD_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "CI 浮动版本被拒"

    # 4) still uses install.sh
    d="$tmp/sh"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 "$GOOD_WF" 'curl https://deno.land/install.sh | sh'
    st 1 "$(run_child "$d" 2026-11-12)" "install.sh 残留被拒"

    # 5) support window expired
    d="$tmp/exp"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 "$GOOD_WF" "$GOOD_INSTALL"
    st 1 "$(run_child "$d" 2027-02-01)" "窗口过期被拒"

    # 6) invalid checksum shape
    d="$tmp/sha"; mkfixture "$d" 2.9.8 "deadbeef" 2027-01-31 2.9.8 "$GOOD_WF" "$GOOD_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "sha256 形态非法被拒"

    # 7) checksum line removed: the file still mentions deno-version.env but no longer verifies after download
    d="$tmp/nosum"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 "$GOOD_WF" "$NO_SUM_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "缺 sha256sum -c 被拒"

    # 8) source line commented out: the string remains in the file but not in code
    d="$tmp/cmtsrc"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 "$GOOD_WF" "$COMMENTED_SRC_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "source 行被注释被拒"

    # 9) producing step removed: the expression looks unchanged but always resolves empty
    d="$tmp/nopin"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 "$GOOD_WF" "$GOOD_INSTALL" 0
    st 1 "$(run_child "$d" 2026-11-12)" "缺 deno-pin step 被拒"

    # 10) quoted literal: a blacklist only looks at unquoted forms; this once passed silently
    d="$tmp/quoted"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 '"2.9.8"' "$GOOD_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "带引号字面量被拒"

    # 11) value points at another step id: expression shape is right but the value chain points wrong
    d="$tmp/otherid"; mkfixture "$d" 2.9.8 "$GOOD_SHA" 2027-01-31 2.9.8 '${{ steps.other.outputs.version }}' "$GOOD_INSTALL"
    st 1 "$(run_child "$d" 2026-11-12)" "指向别的 step 被拒"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

printf '== deno-version-pin ==\n'
run_checks
if [ "$fail_n" -eq 0 ]; then echo "OK: Deno 运行时钉版本自洽"; exit 0; fi
echo "FAILED: $fail_n 处违规" >&2; exit 1
