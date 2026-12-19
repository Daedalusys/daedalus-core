#!/usr/bin/env bash

set -xeuo pipefail

# python3-gobject-base is dnf's runtime backend dependency on bootc/ostree
# nodes. dnf uses /run/ostree-booted to decide it runs in a read-only
# deployment; that probe goes through dnf.util._BootcSystem and GObject
# introspection. Without this package `import gi` raises a Python traceback, so
# users see a stack trace instead of "the immutable node cannot install
# packages", and package.set's fail-closed verdict is corrupted.
#
# Why a separate Daedalus stage (66) instead of vendor's 10-50:
#   - 10-50 are upstream atomic-desktop sync scripts; edits are overwritten on
#     the next sync;
#   - not folded into 65-ai-safety: that layer is the AI toolchain, this is a
#     pure runtime dependency;
#   - as its own layer, changing it only invalidates this layer without
#     forcing the AI toolchain downloads to re-run.
dnf install -y python3-gobject-base

# Build-time proof: the package resolving/installing != import actually works
# (dependencies can install partially). Failure here fails the build so the
# problem is not left to the user's first dnf.
python3 -c 'import gi'

echo "66-bootc-dnf-gobject.sh: python3-gobject-base 已安装且 import gi 可用"
