#!/usr/bin/env bash

set -xeuo pipefail

# MCP capability server finishing step.
#
# Former duties (create a Python virtualenv, pip install mcp/fastmcp, chmod
# reference implementation scripts) are all retired: capability servers and
# audit/host/packer are Go static binaries.
# Install layout (`just plugin-pack` wiring):
#   - /usr/local/bin/daedalus-{host,audit,shell}: host + copilot runtime deps
#   - /opt/daedalus/plugins/daedalus.<cap>/bin/: the 4 capability servers
#     (systemd ExecStart targets)
# No Python dependency chain is needed any more; this step only emits
# non-fatal presence notes and never blocks the build.

# Ensure the /opt/daedalus directory tree and modes (installed plugins/ lives
# under it)
if [ -d /opt/daedalus ]; then
    chmod -R 0755 /opt/daedalus
fi

# Go binary presence notes (informational check; a missing binary does not fail)
for bin in daedalus-host daedalus-audit daedalus-shell; do
    if [ ! -x "/usr/local/bin/${bin}" ]; then
        echo "NOTE: /usr/local/bin/${bin} 尚未安装（由 just plugin-pack 提供）"
    fi
done
for cap in fs shell pkg sysinfo blueprint; do
    if [ ! -x "/opt/daedalus/plugins/daedalus.${cap}/bin/daedalus-${cap}" ]; then
        echo "NOTE: /opt/daedalus/plugins/daedalus.${cap}/bin/daedalus-${cap} 尚未安装（由 just plugin-pack 提供）"
    fi
done

# Enable the base daedalus services (one-shot init services)
systemctl enable daedalus-audit.service || true
systemctl enable daedalus-audit-rotate.timer || true
systemctl enable daedalus-env.service || true
