#!/usr/bin/env bash
# shellcheck shell=bash
# Pure judgement primitives for tests/fleet/agent-e2e.sh (plan complete check,
# package probe command and output parsing, low-risk verdict). Sourced by the
# main script; moved verbatim from agent-e2e.sh.
# ------------------------------------------------------------ primitives ----
#
# All pure functions: no ssh, no printing, no counting. The real-machine matrix
# and --selftest use the same judgement code -- what the selftest proved is what
# runs for real, so the two cannot drift.

# plan_is_complete <plan-status-json>: whether the control plane reports the Plan as complete.
plan_is_complete() {
    printf '%s' "$1" | "$JQ" -e '.status == "complete"' >/dev/null 2>&1
}

# pkg_probe_cmd <distro> <pkg>: minimal command to observe package state
# **independently** on the target. Picks the host-native package manager by
# distro (dpkg for Ubuntu/Debian, rpm otherwise); query only, never install, fully
# decoupled from what the agent side claims it did.
#
# Two traps, both hit on real machines:
#   - dpkg-query's field syntax is `${Status}`, not rpm's `%{Status}`. With the
#     wrong form an absent package prints "no packages found" (looks fine), and
#     only an installed one echoes `%{Status}` -- the judgement then fails closed
#     to "not installed", misreporting a really-installed host as missing.
#   - rpm/dpkg messages are gettext-localised: on a zh_CN host "package nginx is
#     not installed" becomes the Chinese equivalent. The judgement fails closed
#     for either text, but pinning the output to English removes a whole class of
#     locale-dependent surprises and lets evidence files be compared across hosts.
pkg_probe_cmd() {
    local distro="$1" pkg="$2"
    case "$distro" in
        ubuntu|debian)
            printf "LC_ALL=C dpkg-query -W -f='\${Status} \${Version}' %s 2>&1 || true" "$pkg"
            ;;
        *)
            printf 'LC_ALL=C rpm -q %s 2>&1 || true' "$pkg"
            ;;
    esac
}

# pkg_installed_from_output <distro> <pkg> <probe-output>: judge the probe output
# as "confirmed installed". dpkg matches the line "install ok installed"; rpm
# matches a first line of "<pkg>-<digits>" (the shape of rpm -q on a hit). Any
# missing evidence (empty output, probe error, unknown shape) is **not
# installed** -- same fail-closed direction: no proof means not installed.
pkg_installed_from_output() {
    local distro="$1" pkg="$2" out="$3"
    case "$distro" in
        ubuntu|debian)
            [[ "$out" == *"install ok installed"* ]]
            return
            ;;
    esac
    local first="${out%%$'\n'*}"
    [[ "$first" == "$pkg"-* ]] || return 1
    local rest="${first#"$pkg"-}"
    [[ "${rest:0:1}" == [0-9] ]]
}

# low_risk_verdict <plan-json> <distro> <pkg> <probe-output>: the **conjunction**
# for the low-risk leg -- the control plane says complete **and** the target
# confirms installed. When the target side cannot prove it, the verdict fails
# regardless of what the control plane reports (the applyStub lesson, pinned).
low_risk_verdict() {
    plan_is_complete "$1" || return 1
    pkg_installed_from_output "$2" "$3" "$4"
}

# Choosing the high-risk leg target is **no longer** answered by this driver
# ("which kind has no rollback point on this node"): that local table once
# judged package as having no rollback point (opposite of the control plane), so
# the high-risk intent was really dispatched (a kernel package was actually
# installed, core#141). The single decision source is the SDK's
# objectmodel.AdmitsHighRisk (called by the control plane's internal/fleet); the
# driver only picks a machine that the fixture can confirm is rejected before
# dispatch -- see the high-risk section in run_matrix.
