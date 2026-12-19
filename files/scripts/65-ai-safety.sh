#!/usr/bin/env bash

set -xeuo pipefail

# Install prerequisites (unzip extracts release assets; sha256sum comes from
# coreutils).
# Do not force-install curl: some base images ship curl-minimal and
# `dnf install curl` conflicts ("curl-minimal conflicts with curl"), while the
# existing curl-minimal is enough for this script.
command -v curl >/dev/null || dnf install -y curl
dnf install -y unzip

# Single source of truth for the Deno version / checksum; CI reads the same file.
# shellcheck source=/dev/null
. "$(dirname "$0")/deno-version.env"

# Only pin x86_64: the image only builds --platform=linux/amd64. Other
# architectures fail-closed rather than falling back to latest -- a
# wrong-architecture binary is harder to debug than a build failure.
case "$(uname -m)" in
    x86_64) DENO_TARGET="x86_64-unknown-linux-gnu" ;;
    *) echo "ERROR: 未钉 $(uname -m) 架构的 Deno 资产(当前只钉 x86_64)" >&2; exit 1 ;;
esac

DENO_BASE="https://dl.deno.land/release/v${DENO_VERSION}"
DENO_ZIP="deno-${DENO_TARGET}.zip"
DENO_WORK="$(mktemp -d)"
trap 'rm -rf "$DENO_WORK"' EXIT

# Download + verify: the criterion is "bytes equal the pinned artifact", not
# the installer exit code.
curl -fsSL -o "${DENO_WORK}/${DENO_ZIP}" "${DENO_BASE}/${DENO_ZIP}"
printf '%s  %s\n' "${DENO_SHA256_X86_64}" "${DENO_WORK}/${DENO_ZIP}" | sha256sum -c -

# Extract to /usr/local/bin; unzip preserves zip entry modes, and the explicit
# chmod is a fallback.
# Explicitly create the target directory first: unzip -d does not create a
# missing parent and fails with rc=2 when it is absent. Real bootc bases
# usually already have it, but this does not rely on that implicit assumption.
mkdir -p /usr/local/bin
unzip -o -d /usr/local/bin "${DENO_WORK}/${DENO_ZIP}" >/dev/null
chmod +x /usr/local/bin/deno

# Hard check: the installed version must be exactly the pinned one (the
# checksum covers bytes; this self-verifies the version string)
installed="$(/usr/local/bin/deno --version | head -n1 | awk '{print $2}')"
if [ "$installed" != "$DENO_VERSION" ]; then
    echo "ERROR: 安装的 Deno 版本 ${installed} != ${DENO_VERSION}" >&2
    exit 1
fi

mkdir -p /var/deno
mkdir -p /var/usrlocal/bin
