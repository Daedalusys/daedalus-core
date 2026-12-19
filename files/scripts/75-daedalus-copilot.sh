#!/usr/bin/env bash
set -xeuo pipefail

# Daedalus Copilot permission cleanup.
#
# Copilot source lives in daedalus-core/plugin/copilot/ (the code logic and
# plugin definition layer, outside the image); the authoritative installed
# state inside the image is /opt/daedalus/plugins/daedalus.copilot/ (packed
# artifact copied with the rootfs tree; file modes are fixed by the
# plugin-pack extractor).
echo "=== Configuring Daedalus Copilot CLI permissions ==="
# Ensure the installed directory mode when present (a missing directory is a
# build-wiring issue owned by the plugin packaging pipeline, not a failure
# here).
if [ -d /opt/daedalus/plugins/daedalus.copilot ]; then
    chmod 0755 /opt/daedalus/plugins/daedalus.copilot
fi
if [ -f /usr/local/bin/daedalus ]; then
    chmod +x /usr/local/bin/daedalus
fi
# Copilot's runtime dependencies, the audit CLI and shell server, are placed
# into the rootfs tree /usr/local/bin/ at 0755 by `just plugin-pack`
# (production default paths for audit.ts/exec.ts); the overlay COPY keeps the
# mode bits. Mirror the wrapper's idempotent permission fallback above without
# adding install duties.
for bin in daedalus-audit daedalus-shell; do
    if [ -f "/usr/local/bin/${bin}" ]; then
        chmod +x "/usr/local/bin/${bin}"
    fi
done
echo "Daedalus Copilot configuration completed."
