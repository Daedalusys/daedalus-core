#!/usr/bin/env bash

set -xeuo pipefail

# Object-model capability server finishing step (same shape as
# 70-daedalus-mcp-servers.sh).
#
# Responsibility boundary (identical to 70; do not invent new mechanisms here):
#   - the only implementation of install/pack placement is `just plugin-pack`
#     (the capability loop packs daedalus-service into
#     plugins/daedalus.service/bin/ and syncs a copy to /usr/local/bin/; this
#     script does no cp/install -- 70 likewise only chmods and prints notes for
#     host/audit/shell and the 4 capabilities; copying never lives in numbered
#     scripts);
#   - this script does two things only: (1) fix the modes of newly placed
#     artifacts (0755), (2) emit non-fatal presence notes.
#
# Ordering proof (build.sh discovers scripts with
# find -maxdepth 1 -iname "*-*.sh" | sort --sort=human-numeric, so the
# Containerfile picks this up with zero edits):
#   - image build context (almalinux-bootc base has LANG unset -> C/POSIX
#     collation): with the same numeric prefix 70, whole-line byte comparison
#     applies: '-' (0x2D) < 'a' (0x61), so
#     70-daedalus-mcp-servers.sh -> 70a-object-model-mcp-servers.sh -> 75-...,
#     putting 70a exactly between 70 and 75 (measured with LC_ALL=C,
#     archived in w2-t11.log);
#   - a dev host's zh_CN.UTF-8 collation ignores hyphens, so 70-/70a tie and
#     order flips (also measured and archived). Semantically harmless: 70 and
#     70a are both idempotent chmod + notes with no data dependency, so either
#     order converges to the same final state.
#
# No units enabled: capability units (fs/shell/pkg/sysinfo/service) are never
# systemctl enabled in any build step -- 70 enables only the two one-shot init
# services (daedalus-audit/daedalus-env); this step has no init service to
# enable, hence no corresponding section.
#
# Dev-host caveat: this script is designed for the image build (root) context;
#             running `bash` directly on a host fails on /opt and /usr/local
#             write permissions (EACCES), consistent with sibling scripts
#             (63/65/70); the dev-equivalent assertion goes through
#             `just plugin-pack` + staging rehearsal.

# Ensure the modes of the installed daedalus.service plugin directory and
# binary (same chmod semantics as 70 for /opt/daedalus, but scoped to what
# this step adds so it does not re-chmod the whole tree -- 70 already covers
# the rest of plugins/)
if [ -d /opt/daedalus/plugins/daedalus.service ]; then
    chmod -R 0755 /opt/daedalus/plugins/daedalus.service
fi

# /usr/local/bin copy (dual placement so QA paths that launch by literal
# in-image path work)
if [ -f /usr/local/bin/daedalus-service ]; then
    chmod 0755 /usr/local/bin/daedalus-service
fi

# Go binary presence notes (informational; a missing binary does not fail --
# just plugin-pack installs it before the image build)
if [ ! -x "/usr/local/bin/daedalus-service" ]; then
    echo "NOTE: /usr/local/bin/daedalus-service 尚未安装（由 just plugin-pack 提供）"
fi
if [ ! -x "/opt/daedalus/plugins/daedalus.service/bin/daedalus-service" ]; then
    echo "NOTE: /opt/daedalus/plugins/daedalus.service/bin/daedalus-service 尚未安装（由 just plugin-pack 提供）"
fi
