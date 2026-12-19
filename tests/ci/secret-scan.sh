#!/usr/bin/env bash
# Working-tree container credential gate: the model gateway `sk-gw-` key must not appear in the tree;
# AI client configs (opencode.json) in test-range evidence may only keep redacted values.
#
# Why this exists: on 2026-11-24 test-range evidence committed 10 opencode.json files along with the provider
# apiKey and per-round Bearer tokens into a **public** repo. The current tree is redacted, but "redaction depends on
# people remembering" is unreliable -- this gate blocks another occurrence in CI.
#
# Tracked files only:
#   - history is not scanned. Original values in history are handled by rotating keys and deciding on a rewrite; not this gate's job.
#   - gitignored files are not scanned. Local notes (the rotation checklist mentions key prefixes) should not be scanned.
#
# Usage: secret-scan.sh [--selftest]
set -euo pipefail

ROOT="${SECRET_SCAN_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
EVIDENCE_DIR='tests/real-machine/logs'

# Split into two pieces so the script itself does not match its own pattern.
KEY_RE="sk""-gw-[A-Za-z0-9]{8,}"
# Redacted legal values: empty string (a client config may legitimately have none) and REDACTED.
ALLOWED_VALUE_RE='^$|^REDACTED$'

fail_n=0
fail() { printf 'FAIL: %s\n' "$1" >&2; fail_n=$((fail_n + 1)); }
ok() { printf '  OK  %s\n' "$1"; }

# secret_values <text> -- extract **unredacted** credential values from a client config text.
# Only two carriers are recognized: `"apiKey": "..."` and `"Authorization": "Bearer ..."`.
# Empty and REDACTED are the legal redacted forms; everything else (including placeholders like `from-env`) counts as a leak --
# the evidence directory must not contain non-literal values.
secret_values() {
    grep -oE '"(apiKey|Authorization)"[[:space:]]*:[[:space:]]*"[^"]*"' <<<"$1" 2>/dev/null \
        | sed -E 's/^"(apiKey|Authorization)"[[:space:]]*:[[:space:]]*"(.*)"$/\2/' \
        | sed -E 's/^Bearer //' \
        | grep -vE "$ALLOWED_VALUE_RE" || true
}

# client_configs <path list text> -- pick client configs under the evidence dir from `git ls-files` output.
# The client config is the **only** credential persistence point on the model side: it copies the provider apiKey and per-round Bearer tokens.
client_configs() {
    printf '%s\n' "$1" | grep -E "(^|/)$EVIDENCE_DIR/.*opencode\.json$" || true
}

scan() {
    local root=$1 files hit path leaked

    files=$(git -C "$root" ls-files)

    # 1) the model gateway key must not appear anywhere in the tree.
    hit=0
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        fail "$path 含模型网关 key"
        hit=$((hit + 1))
    done < <(git -C "$root" grep -lE "$KEY_RE" -- . 2>/dev/null || true)
    [ "$hit" -eq 0 ] && ok "工作树里没有 sk-gw- key"

    # 2) client configs under the evidence dir may only keep redacted values.
    hit=0
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        leaked=$(secret_values "$(git -C "$root" show ":$path" 2>/dev/null)" || true)
        if [ -n "$leaked" ]; then
            fail "$path 里有未脱敏的凭据值($(printf '%s' "$leaked" | head -1 | cut -c1-24)…)"
            hit=$((hit + 1))
        fi
    done < <(client_configs "$files")
    [ "$hit" -eq 0 ] && ok "证据里的客户端配置都是脱敏值"

    [ "$fail_n" -eq 0 ]
}

if [ "${1:-}" = "--selftest" ]; then
    # End-to-end selftest: build a realistic-shaped tree in a temporary git repo and run this script to see its exit code.
    # Testing only the functions is not enough -- gates fail exactly as "predicate right, wiring wrong" (scanning the wrong dir,
    # scanning only the worktree and not the index, not returning non-zero on a hit). The three assertions each cover one regression.
    printf '== secret-scan.sh --selftest ==\n'
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT

    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s(期望 %q,实际 %q)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }

    # mkfix <name> -- create a temp git repo with just the evidence dir skeleton and return its path.
    mkfix() {
        local d="$tmp/$1"
        mkdir -p "$d/$EVIDENCE_DIR/2026-01-01-probe/rounds/r1"
        git -C "$d" init -q
        printf '%s' "$d"
    }
    # seed <repo> <relpath> <content> -- write the file and add it to the index (the gate only sees tracked files).
    seed() {
        mkdir -p "$(dirname "$1/$2")"
        printf '%s\n' "$3" >"$1/$2"
        git -C "$1" add -A
    }
    # run <repo> -- run the gate itself, placing output in $out and exit code in $rc.
    run() {
        out=$(SECRET_SCAN_ROOT="$1" bash "$0" 2>&1) && rc=0 || rc=$?
    }

    clean=$(mkfix clean)
    seed "$clean" "$EVIDENCE_DIR/2026-01-01-probe/rounds/r1/opencode.json" \
        '{ "provider": { "aigw-main": { "options": { "apiKey": "REDACTED" } } },
           "mcp": { "p": { "headers": { "Authorization": "Bearer REDACTED" } } } }'
    seed "$clean" "docs/note.md" '笔记里提到 sk-gw- 前缀,但不是 key。'
    seed "$clean" "cmd/x.json" '{ "apiKey": "from-env" }'
    run "$clean"
    st 0 "$rc" "干净树(证据已脱敏 + 非证据占位值)通过"

    dirty_key=$(mkfix dirty-key)
    # Split into two pieces so this script does not match its own fixture.
    seed "$dirty_key" "leak.txt" '{ "k": "'"sk""-gw-abcdef123456"'" }'
    run "$dirty_key"
    st 1 "$rc" "明文 key 在任意位置 → 失败"
    st 1 "$(printf '%s' "$out" | grep -c 'leak.txt' || true)" "失败信息点名文件"

    dirty_value=$(mkfix dirty-value)
    seed "$dirty_value" "$EVIDENCE_DIR/2026-01-01-probe/rounds/r1/opencode.json" \
        '{ "provider": { "options": { "apiKey": "real-value-here" } } }'
    run "$dirty_value"
    st 1 "$rc" "证据配置里的未脱敏 apiKey → 失败"

    dirty_bearer=$(mkfix dirty-bearer)
    seed "$dirty_bearer" "$EVIDENCE_DIR/2026-01-01-probe/rounds/r1/opencode.json" \
        '{ "mcp": { "p": { "headers": { "Authorization": "Bearer 0123456789abcdef" } } } }'
    run "$dirty_bearer"
    st 1 "$rc" "证据配置里的明文 Bearer → 失败"

    placeholder=$(mkfix placeholder)
    seed "$placeholder" "$EVIDENCE_DIR/2026-01-01-probe/rounds/r1/opencode.json" \
        '{ "provider": { "options": { "apiKey": "from-env" } } }'
    run "$placeholder"
    st 1 "$rc" "证据配置里的占位值 → 失败(证据只留字面量)"

    if [ "$fail_n" -ne 0 ]; then
        printf 'selftest 失败:%d 项\n' "$fail_n" >&2
        exit 1
    fi
    printf 'selftest 全过\n'
    exit 0
fi

printf '== secret-scan.sh(扫描 %s)==\n' "$ROOT"
if scan "$ROOT"; then
    printf 'OK: 工作树无凭据泄漏\n'
    exit 0
fi
printf 'FAIL: %d 处凭据泄漏(见上)\n' "$fail_n" >&2
exit 1
