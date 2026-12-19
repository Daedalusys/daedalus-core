#!/bin/bash

# Daedalus extension on the vendor build.sh: supports **running a subset of
# scripts** plus first-stage copy and final cleanup. Containerfile splits the
# build into multiple RUN stages; each stage passes the matching script
# prefixes (65/77/...) so find runs only those.
#
# Usage:
#   build.sh                    # run all (backward compatible, old behaviour)
#   build.sh 65                 # run only 65-ai-safety.sh
#   build.sh 70 70a 75          # run these three
#   build.sh --init             # only copy system_files (first stage)
#   build.sh --finalize         # only run cleanup (last stage)
#
# Behaviour details:
# - system_files copy is guarded by the sentinel
#   /var/lib/daedalus/.build_init_done so it runs only in the first stage
#   (later stages see the file and skip it);
# - cleanup runs only when $# -eq 0 (full run, or explicit --finalize), so an
#   intermediate stage cannot delete files later stages still need;
# - set -ouex pipefail keeps vendor behaviour (pipeline errors fail immediately).

set -euo pipefail
set -x

CONTEXT_PATH="$(realpath "$(dirname "$0")/..")"   # /ctx
BUILD_SCRIPTS_PATH="$(realpath "$(dirname "$0")")" # /ctx/build_files

# === First stage: copy system files (sentinel prevents repeat) ===
if [ ! -f /var/lib/daedalus/.build_init_done ]; then
    printf "::group:: === Copying files ===\n"
    cp -avf "${CONTEXT_PATH}/system_files/." /
    mkdir -p /var/lib/daedalus
    touch /var/lib/daedalus/.build_init_done
    printf "::endgroup::\n"
fi

# === Decide which scripts to run ===
# --init: copy only (already guarded by the sentinel, skip here too)
# --finalize: cleanup only
# otherwise: find matching scripts by pattern (prefix match, e.g. "65" -->
# 65-ai-safety.sh)
if [ "${1:-}" = "--init" ]; then
    exit 0
fi

if [ "${1:-}" = "--finalize" ]; then
    printf "::group:: === Image Cleanup ===\n"
    "${BUILD_SCRIPTS_PATH}/cleanup.sh"
    printf "::endgroup::\n"
    exit 0
fi

if [ $# -eq 0 ]; then
    # Backward compatible: run all
    mapfile -t scripts < <(find "${BUILD_SCRIPTS_PATH}" -maxdepth 1 -iname "*-*.sh" -type f | sort --sort=human-numeric)
else
    # Match by prefix (multiple allowed)
    scripts=()
    for pattern in "$@"; do
        while IFS= read -r f; do
            scripts+=("$f")
        done < <(find "${BUILD_SCRIPTS_PATH}" -maxdepth 1 -iname "${pattern}*.sh" -type f 2>/dev/null | sort --sort=human-numeric)
    done
    # Dedupe and keep human order: sort -u dedupes whole lines first, then
    # --sort=human-numeric orders execution.
    # Never write `sort --sort=human-numeric -u`: human-numeric treats full
    # paths starting with non-digits (like "base_image/...") as equal keys, so
    # -u collapses multiple scripts into one and 20-desktop / 70a / 75 etc. are
    # silently skipped (the image lost KDE because of this).
    mapfile -t scripts < <(printf '%s\n' "${scripts[@]}" | sort -u | sort --sort=human-numeric)
fi

# === Run the selected scripts ===
for script in "${scripts[@]}"; do
    printf "::group:: === $(basename "$script") ===\n"
    "$(realpath "$script")"
    printf "::endgroup::\n"
done

# === Run cleanup only in full mode (no args) ===
# An intermediate stage running one or a few scripts must not clean up (it
# would delete files later stages depend on).
if [ $# -eq 0 ]; then
    printf "::group:: === Image Cleanup ===\n"
    "${BUILD_SCRIPTS_PATH}/cleanup.sh"
    printf "::endgroup::\n"
fi
