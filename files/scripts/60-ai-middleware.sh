#!/usr/bin/env bash

set -xeuo pipefail

# AI middleware build step.
#
# The former duties (install the Python3 runtime, create the /opt/daedalus
# virtualenv and pip install the MCP SDK) were retired once the Go capability
# servers landed: the four capability servers (fs/shell/pkg/sysinfo) and
# audit/host/packer are built by the daedalus-core Go workspace as statically
# linked native binaries (`just plugin-pack` packs plugins and installs them
# to /usr/local/bin and /opt/daedalus/plugins).
#
# This script only keeps directory initialization: ensure the /opt/daedalus
# runtime root exists (the installed plugins/ layout mounts under this prefix;
# copilot source lives in daedalus-core/plugin/copilot/).
mkdir -p /opt/daedalus
