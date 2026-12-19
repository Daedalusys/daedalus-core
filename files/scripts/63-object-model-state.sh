#!/usr/bin/env bash

set -xeuo pipefail

# Pre-create the object-model state root (build step 63, ordered between
# 60-ai-middleware and 65-ai-safety).
#
# Purpose: provision /var/lib/daedalus inside the image rootfs as the system
# level root for state memory and transaction (tx) logs.
#
# Division of responsibility:
#   - dirs chain: Go side resolves the state/log directory path conventions;
#   - StateDirectory: systemd units (e.g. daedalus-fs.service) declare
#     StateDirectory=daedalus; under the DynamicUser sandbox systemd supplies
#     a bind-mounted private view of /var/lib/daedalus (fresh on every start);
#   - this script: pre-creates the directory itself in the image rootfs so
#     non-DynamicUser user-space processes can write to this path directly
#     without relying on the unit view; the two views do not replace each other.
#
# Dev-host caveat: this script is designed to run in the image build (root)
#             context; running it directly as a host user fails to create the
#             /var/lib subdirectory with EACCES. That is an expected context
#             difference, consistent with sibling scripts (65 etc. write /usr,
#             /var directly).

mkdir -p /var/lib/daedalus
chmod 0755 /var/lib/daedalus
chown root:root /var/lib/daedalus
