#!/bin/bash
# =============================================================================
# mcp-call.sh -- MCP stdio call helper used inside the guest
# =============================================================================
# Capability servers speak stdio JSON-RPC (MCP). This helper writes initialize + the
# initialized notification + tools/call into the server stdin in one go, then extracts the
# response line with id=2 (the only source of truth: the server's raw response, not our guess).
#
# Why sleep after writing the request: the SDK stdio transport closes the connection on EOF,
# so a request dumped instantly can cancel the in-flight tools/call before the response is
# written back (measured: empty output). Leave 3 extra seconds for the server to write the response, then close stdin.
#
# Usage: mcp-call.sh <server-binary> <tool-name> <json-args>
#   Example: mcp-call.sh /opt/daedalus/plugins/daedalus.fs/bin/daedalus-fs \
#         write_file '{"path":"/etc/shadow","content":"x"}'
#
# Exit code: the server's own exit code; with no id=2 response the output is empty (the caller reads that as "no response").
# Uses #!/bin/bash (not /usr/bin/env bash): the caller can tighten PATH to exercise the degraded path.
# =============================================================================
set -uo pipefail
bin="$1"; tool="$2"; args="$3"
{
    printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"daedalus-probe","version":"1.0.0"}}}'
    printf '%s\n' '{"jsonrpc":"2.0","method":"notifications/initialized"}'
    printf '%s\n' "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"${tool}\",\"arguments\":${args}}}"
    sleep 3
} | timeout 60 "$bin" 2>/dev/null | grep -E '"id"[[:space:]]*:[[:space:]]*2([^0-9]|$)' | tail -1
