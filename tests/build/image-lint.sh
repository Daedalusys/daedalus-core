#!/usr/bin/env bash
# Image final-state assertions: a re-check beyond the build-time lint (`RUN bootc container
# lint` at the end of the Containerfile), confirming from the "boot a container from this
# image" perspective that the image still satisfies its build-time invariants.
#
# Why a separate script: this CI step used to be two `podman run ... || true` calls plus an
# echo -- always green and asserting nothing (one of the core#60 false greens). Assertions
# must fail closed inside the script, and the script itself must be testable, so
# `--selftest` dry-runs with a fake podman proving the command list and failure exit-code
# propagation are not blind, without podman or an image.
#
# Usage:
#   image-lint.sh [IMAGE_REF]             # needs podman + a built image
#   image-lint.sh [IMAGE_REF] --selftest  # checks decision logic only, no real podman
set -euo pipefail

IMAGE="${1:-localhost/daedalus-os:latest}"

# ---------------------------------------------------------------- assertions -----
# run_one <label> <in-container argv...>: run one command in the image; non-zero fails
# immediately (fail-closed). On failure, propagate the asserted command's exit code so CI
# logs show directly which command failed and why (e.g. podman 125).
run_one() {
    local label="$1" rc=0; shift
    printf '  ...  %s\n' "$label"
    podman run --rm "${IMAGE}" "$@" || rc=$?
    if [ "$rc" -ne 0 ]; then
        echo "FAIL: ${label}(退出码 ${rc})" >&2
        return "$rc"
    fi
    printf '  OK   %s\n' "$label"
}

# run_checks -- assertion list. Order is execution order; any failure turns the step red.
run_checks() {
    # The build already ran lint at the end of the Containerfile; running it again gives
    # the image final state a gate that can really turn red -- this step was historically
    # `podman run ... || true` and never asserted anything.
    run_one "bootc container lint" bootc container lint
    # The /etc/os-release VARIANT tag is a contract shared by daedalus-host rescue and
    # headless-variant.sh (the Containerfile appends VARIANT=headless); without it the image cannot prove its variant.
    run_one "VARIANT=headless 标记" grep -q '^VARIANT=headless$' /etc/os-release
    # The host CLI is the entry point for all plugin operations and rescue paths in the image; it must be executable.
    run_one "宿主 CLI 可执行(/usr/local/bin/daedalus-host)" test -x /usr/local/bin/daedalus-host
    # On bootc/ostree nodes dnf relies on python3-gobject-base to detect the read-only
    # deployment; without the package `dnf` throws a Python traceback and package.set's
    # fail-closed messaging never happens. rpm proves the package is present; import
    # proves the backend is actually usable (not the same thing).
    run_one "dnf bootc 后端包(rpm -q python3-gobject-base)" rpm -q python3-gobject-base
    run_one "dnf bootc 后端可导入(python3 -c 'import gi')" python3 -c 'import gi'
    # End-to-end QA: daedalus-smoke self-checks inside the image and must pass. It was
    # never installed into the image before, so F1 in tests/deploy/headless-test.sh was
    # always SKIPPED (false green); once installed its exit code is the criterion.
    run_one "qa: daedalus-smoke 端到端" /usr/local/bin/daedalus-smoke
}

# ---------------------------------------------------------------- selftest -----
# Dry-run with a fake podman to assert the command list and failure propagation; no real podman or image.
if [ "${1:-}" = "--selftest" ] || [ "${2:-}" = "--selftest" ]; then
    SELF="${BASH_SOURCE[0]}"
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }

    cat >"$tmp/podman" <<'EOS'
#!/usr/bin/env bash
# 假 podman:记录调用;PODMAN_FAIL_AT 指定第几次调用返回 99,用于验证失败传播。
printf '%s\n' "$*" >>"$PODMAN_LOG"
n="$(wc -l <"$PODMAN_LOG")"
if [ "${PODMAN_FAIL_AT:-0}" = "$n" ]; then exit 99; fi
exit 0
EOS
    chmod +x "$tmp/podman"

    # Expected command list (verbatim match with run_checks).
    expected_log() {
        cat <<'EOF'
run --rm test-image bootc container lint
run --rm test-image grep -q ^VARIANT=headless$ /etc/os-release
run --rm test-image test -x /usr/local/bin/daedalus-host
run --rm test-image rpm -q python3-gobject-base
run --rm test-image python3 -c import gi
run --rm test-image /usr/local/bin/daedalus-smoke
EOF
    }

    printf '== image-lint.sh --selftest ==\n'
    # All green: exit code 0 and the podman call list equals expected verbatim.
    rm -f "$tmp/log"
    if PATH="$tmp:$PATH" PODMAN_LOG="$tmp/log" bash "$SELF" test-image >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 0 "$rc" "全部断言通过 → 退出码 0"
    st "$(expected_log)" "$(cat "$tmp/log" 2>/dev/null || true)" "podman 调用清单与顺序逐字一致"

    # Failure propagation: first assertion (bootc lint) fails -> non-zero.
    rm -f "$tmp/log"
    if PATH="$tmp:$PATH" PODMAN_LOG="$tmp/log" PODMAN_FAIL_AT=1 bash "$SELF" test-image >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 99 "$rc" "第 1 条断言失败 → 退出码透传(非零)"

    # Failure propagation: last assertion (daedalus-smoke) fails -> non-zero.
    # The last index is derived from the expected list, never hardcoded -- otherwise
    # appending an assertion to run_checks would silently make this case test a middle
    # one while still claiming to be the "last".
    last_at="$(expected_log | grep -c .)"
    rm -f "$tmp/log"
    if PATH="$tmp:$PATH" PODMAN_LOG="$tmp/log" PODMAN_FAIL_AT="$last_at" bash "$SELF" test-image >/dev/null 2>&1; then rc=0; else rc=$?; fi
    st 99 "$rc" "最后一条断言失败 → 退出码透传(非零)"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# ---------------------------------------------------------------- main flow -----
command -v podman >/dev/null \
    || { echo "image-lint: 缺 podman,无法在镜像内断言(fail-closed)" >&2; exit 1; }
echo "== 镜像最终态断言:${IMAGE} =="
run_checks
echo "OK: 镜像 lint + VARIANT + 宿主 CLI + daedalus-smoke 断言通过"
