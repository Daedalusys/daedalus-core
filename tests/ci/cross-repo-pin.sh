#!/usr/bin/env bash
# Cross-repo artifact pin gate: SDK and plugins versions have exactly one source of truth,
# files/scripts/cross-repo-pins.env; all four consumers must agree with it, and none may
# fall back to a default branch or latest.
# Fully static: no downloads, no network, no image access.
#
# Why this gate exists: before 2026-11-17 go.mod carried a placeholder version (CI fell back
# to the SDK default branch) and plugins were fetched with `gh release download` without a
# tag (always latest). Re-running the same commit the next day could pull different SDK /
# plugin code, so "the image built from sha X" could not be reproduced -- the evidence chain
# broke here.
#
# Usage: cross-repo-pin.sh [--selftest]
set -euo pipefail

ROOT="${CROSS_REPO_PIN_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
ENV_FILE="$ROOT/files/scripts/cross-repo-pins.env"
GOMOD="$ROOT/go.mod"
GOWORK_EXAMPLE="$ROOT/go.work.example"
WORKFLOW="$ROOT/.github/workflows/build.yml"
FETCH="$ROOT/scripts/fetch-plugins.sh"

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

# load_pins -- read both values in a subshell; missing values become empty strings.
load_pins() {
    [ -f "$ENV_FILE" ] || return 0
    # shellcheck disable=SC1090
    ( set +u; . "$ENV_FILE"; printf '%s\t%s\n' \
        "${SDK_VERSION:-}" "${PLUGINS_VERSION:-}" )
}

read_pins() {
    IFS=$'\t' read -r SDK_VERSION PLUGINS_VERSION <<<"$(load_pins)" || true
}

# Establish shape first: every downstream consumer takes these two as input; a bad shape
# distorts both later checks and the build.
check_env_form() {
    if [ ! -f "$ENV_FILE" ]; then
        fail "缺少 files/scripts/cross-repo-pins.env(跨仓版本唯一事实源)"
        return
    fi
    read_pins
    [[ "$SDK_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] \
        || fail "SDK_VERSION 形态非法: '$SDK_VERSION'(需 x.y.z,不带 v 前缀)"
    [[ "$PLUGINS_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] \
        || fail "PLUGINS_VERSION 形态非法: '$PLUGINS_VERSION'(需 x.y.z,不带 v 前缀)"
    if [ "$fail_n" -eq 0 ]; then ok "cross-repo-pins.env 两项形态合法(SDK $SDK_VERSION / plugins $PLUGINS_VERSION)"; fi
}

# go.mod is the only version location the Go toolchain recognizes; if it disagrees with the
# source of truth, CI's checkout ref silently becomes another version -- the entry point for
# the old "placeholder falls back to default branch" hole.
check_gomod() {
    if [ ! -f "$GOMOD" ]; then fail "缺少 go.mod"; return; fi
    if grep -qF 'v0.0.0-00010101000000-000000000000' "$GOMOD"; then
        fail "go.mod 的 SDK require 仍是占位伪版本(CI 会回退 SDK 默认分支)"
    fi
    local got
    got="$(sed -n 's/.*Daedalusys\/daedalus-sdk v\([0-9.]*\).*/\1/p' "$GOMOD" | head -n1)"
    if [ "$got" != "$SDK_VERSION" ]; then
        fail "go.mod require SDK '$got',但事实源是 '$SDK_VERSION'"
    else
        ok "go.mod require SDK v$got,与事实源一致"
    fi
}

# The side-by-side workspace replace must follow require: without it local go build tries
# to resolve a non-existent ../daedalus-plugins/daedalus-sdk path and "local build breaks
# after changing the dependency".
check_gowork_example() {
    if [ ! -f "$GOWORK_EXAMPLE" ]; then fail "缺少 go.work.example"; return; fi
    if ! non_comment_lines "$GOWORK_EXAMPLE" \
        | grep -qE "replace github\.com/Daedalusys/daedalus-sdk v${SDK_VERSION} => \.\./daedalus-sdk"; then
        fail "go.work.example 缺少 'replace ... daedalus-sdk v${SDK_VERSION} => ../daedalus-sdk' 行"
    else
        ok "go.work.example 的 workspace replace 覆盖 v${SDK_VERSION}"
    fi
}

# CI value chain: the version must flow from one step's output to the checkout ref / download
# tag, and the producing step must exist (if it disappears the expression still looks legal
# but always resolves to an empty string -> floating).
check_workflow() {
    if [ ! -f "$WORKFLOW" ]; then fail "缺少 .github/workflows/build.yml"; return; fi
    local body
    body="$(non_comment_lines "$WORKFLOW")"

    if ! grep -qE '^[[:space:]]*(-[[:space:]]+)?id:[[:space:]]*cross-repo-pins[[:space:]]*$' <<<"$body"; then
        fail "build.yml 里没有 'id: cross-repo-pins' 的 step(版本取值链的生产端不存在)"
    fi

    # SDK checkout ref: must be the expression from pins output, never empty or a literal.
    # Take the first ref: line after `repository: Daedalusys/daedalus-sdk`.
    local sdk_ref
    sdk_ref="$(awk '
        /repository:[[:space:]]*Daedalusys\/daedalus-sdk[[:space:]]*$/ { want=1; next }
        want && /^[[:space:]]*ref:/ {
            sub(/^[[:space:]]*ref:[[:space:]]*/, ""); sub(/[[:space:]]+$/, ""); print; exit
        }' <<<"$body")"
    if [ -z "$sdk_ref" ]; then
        fail "build.yml 的 daedalus-sdk checkout 没有 ref:(会吃默认分支)"
    elif [ "$sdk_ref" != 'v${{ steps.cross-repo-pins.outputs.sdk_version }}' ]; then
        fail "build.yml 的 daedalus-sdk ref 是 '$sdk_ref',期望 pins 输出的表达式"
    else
        ok "build.yml 的 SDK checkout 钉在 pins 输出的 tag 上"
    fi

    # Plugin download: anything fetching zips from the daedalus-plugins release must carry
    # the pinned version. The gh release download tag is a **positional argument** (there is
    # no --tag flag -- a version using `--tag` failed in CI with "unknown flag: --tag"), so
    # the criterion is "the download line carries the version expression".
    local dl
    dl="$(grep 'gh release download' <<<"$body" | grep 'Daedalusys/daedalus-plugins' || true)"
    if [ -z "$dl" ]; then
        fail "build.yml 里找不到从 daedalus-plugins release 取料的步骤"
    elif ! grep -qF 'steps.cross-repo-pins.outputs.plugins_version' <<<"$dl"; then
        fail "build.yml 的插件下载没带钉死的版本(取的是 latest,历史镜像无法重建)"
    elif grep -q -- '--tag' <<<"$dl"; then
        fail "build.yml 的插件下载用了 --tag:gh release download 没有这个 flag(tag 是位置参数)"
    else
        ok "build.yml 的插件下载钉在 pins 输出的版本上"
    fi
}

# The local leg must use the same source as CI, or locally tested and CI-built images use different dependencies.
check_fetch_script() {
    if [ ! -f "$FETCH" ]; then fail "缺少 scripts/fetch-plugins.sh"; return; fi
    local body dl
    body="$(non_comment_lines "$FETCH")"
    dl="$(grep 'gh release download' <<<"$body" || true)"
    if [ -z "$dl" ]; then
        fail "fetch-plugins.sh 里找不到 gh release download"
    elif ! grep -qF 'PLUGINS_VERSION' <<<"$dl"; then
        fail "fetch-plugins.sh 的下载没带钉死的版本(本机腿会取 latest)"
    elif grep -q -- '--tag' <<<"$dl"; then
        fail "fetch-plugins.sh 的下载用了 --tag:gh release download 没有这个 flag(tag 是位置参数)"
    else
        ok "fetch-plugins.sh 的下载钉在 PLUGINS_VERSION 上"
    fi
    if ! grep -qE '^[[:space:]]*(\.|source)[[:space:]]+.*cross-repo-pins\.env' <<<"$body"; then
        fail "fetch-plugins.sh 没有非注释的 source 行读取 cross-repo-pins.env"
    else
        ok "fetch-plugins.sh 从事实源取值"
    fi
}

run_checks() {
    fail_n=0
    check_env_form
    read_pins
    check_gomod
    check_gowork_example
    check_workflow
    check_fetch_script
    return "$fail_n"
}

# Selftest: the gate must turn red on a known-bad tree, otherwise it is just a script that always prints OK.
selftest() {
    local tmp good bad rc=0
    tmp="$(mktemp -d)"
    trap 'rm -rf "${tmp:-}"' EXIT

    mk_good_tree() {
        mkdir -p "$1/files/scripts" "$1/scripts" "$1/.github/workflows"
        cat >"$1/files/scripts/cross-repo-pins.env" <<'EOF'
SDK_VERSION=9.9.9
PLUGINS_VERSION=8.8.8
EOF
        cat >"$1/go.mod" <<'EOF'
module example
require github.com/Daedalusys/daedalus-sdk v9.9.9
replace github.com/Daedalusys/daedalus-sdk => ../daedalus-sdk
EOF
        cat >"$1/go.work.example" <<'EOF'
replace github.com/Daedalusys/daedalus-sdk v9.9.9 => ../daedalus-sdk
EOF
        cat >"$1/.github/workflows/build.yml" <<'EOF'
jobs:
  t:
    steps:
      - id: cross-repo-pins
        run: echo ok
      - uses: actions/checkout
        with:
          repository: Daedalusys/daedalus-sdk
          path: daedalus-sdk
          ref: v${{ steps.cross-repo-pins.outputs.sdk_version }}
      - run: gh release download "v${{ steps.cross-repo-pins.outputs.plugins_version }}" --repo Daedalusys/daedalus-plugins --pattern '*.plugin.zip'
EOF
        cat >"$1/scripts/fetch-plugins.sh" <<'EOF'
. "$(dirname "$0")/../files/scripts/cross-repo-pins.env"
gh release download "v${PLUGINS_VERSION}" --repo Daedalusys/daedalus-plugins --pattern '*.plugin.zip'
EOF
    }

    good="$tmp/good"; mk_good_tree "$good"
    if CROSS_REPO_PIN_ROOT="$good" bash "${BASH_SOURCE[0]}" >/dev/null 2>&1; then
        echo "PASS selftest/good-tree"
    else
        echo "FAIL selftest/good-tree(合格树被判红)" >&2
        rc=1
    fi

    bad="$tmp/bad"; mk_good_tree "$bad"
    printf 'require github.com/Daedalusys/daedalus-sdk v0.0.0-00010101000000-000000000000\n' \
        >>"$bad/go.mod"
    if CROSS_REPO_PIN_ROOT="$bad" bash "${BASH_SOURCE[0]}" >/dev/null 2>&1; then
        echo "FAIL selftest/placeholder-go.mod(占位伪版本没被拒)" >&2
        rc=1
    else
        echo "PASS selftest/placeholder-go.mod"
    fi

    bad="$tmp/bad2"; mk_good_tree "$bad"
    sed -i 's|gh release download "v${{ steps.cross-repo-pins.outputs.plugins_version }}" |gh release download |' \
        "$bad/.github/workflows/build.yml"
    if CROSS_REPO_PIN_ROOT="$bad" bash "${BASH_SOURCE[0]}" >/dev/null 2>&1; then
        echo "FAIL selftest/latest-plugins(不带 tag 没被拒)" >&2
        rc=1
    else
        echo "PASS selftest/latest-plugins"
    fi

    bad="$tmp/bad3"; mk_good_tree "$bad"
    sed -i 's|v9\.9\.9|v7.7.7|' "$bad/go.work.example"
    if CROSS_REPO_PIN_ROOT="$bad" bash "${BASH_SOURCE[0]}" >/dev/null 2>&1; then
        echo "FAIL selftest/gowork-drift(workspace replace 漂移没被拒)" >&2
        rc=1
    else
        echo "PASS selftest/gowork-drift"
    fi

    # --tag is a real pitfall: gh release download has no such flag and CI fails with
    # "unknown flag: --tag". The gate must flag this form or it slips back into the workflow.
    bad="$tmp/bad4"; mk_good_tree "$bad"
    sed -i 's|gh release download "v${{ steps.cross-repo-pins.outputs.plugins_version }}" |gh release download --tag "v${{ steps.cross-repo-pins.outputs.plugins_version }}" |' \
        "$bad/.github/workflows/build.yml"
    if CROSS_REPO_PIN_ROOT="$bad" bash "${BASH_SOURCE[0]}" >/dev/null 2>&1; then
        echo "FAIL selftest/gh-flag(不存在的 --tag 没被拒)" >&2
        rc=1
    else
        echo "PASS selftest/gh-flag"
    fi

    echo "RESULT: SELFTEST $([ "${rc:-0}" -eq 0 ] && echo PASS || echo FAIL)(5)"
    return "${rc:-0}"
}

case "${1:-}" in
    --selftest) selftest ;;
    "") run_checks ;;
    *) echo "用法: $0 [--selftest]" >&2; exit 2 ;;
esac
