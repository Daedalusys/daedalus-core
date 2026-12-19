#!/usr/bin/env bash
#
# The only implementation of target-side audit evidence: count lines in the
# agent's local hash chain (/var/lib/daedalus-agent/audit/chain.jsonl).
#
# Why trust only this chain: the only trustworthy agent-side credential for
# "did this intent reach this machine" is the chain -- no new line = RPC did not
# arrive (a fail-closed rejection also leaves a line, so "no record" is itself
# evidence). The control plane's status / tx_id also give no credential on
# failure and cannot substitute.
#
# Shared by tests/fleet/plan-c-e2e.sh's mixed leg and tests/fleet/agent-e2e.sh's
# high-risk leg: both must use the same implementation, never one each.

# agent_audit_count <ssh-alias> [ssh call and options...]: line count of the agent's local hash chain.
#
# Everything after the alias is the full ssh invocation (e.g. ssh -n / ssh -o
# BatchMode=yes); the default calls plain ssh. Each driver passes its own
# connection style, not guessed here; pass via "$@" without re-splitting a string
# (a command string with spaces is not word-split in zsh and becomes "command
# not found").
#
# Output: bare line count. When ssh fails the output is empty (callers must record FAIL on "empty", never treat it as 0).
agent_audit_count() {
    local alias="$1"; shift
    local -a sshcmd=("$@")
    if [ "${#sshcmd[@]}" -eq 0 ]; then
        sshcmd=(ssh)
    fi
    # Redirection must be done by the root-side shell (`sudo wc -l < file` is
    # redirected first by the login user's shell -> Permission denied), so use
    # cat | wc -l.
    "${sshcmd[@]}" "$alias" \
        'sudo cat /var/lib/daedalus-agent/audit/chain.jsonl 2>/dev/null | wc -l' |
        tr -dc '0-9'
}
