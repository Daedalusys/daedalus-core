# Shared Daedalus copilot preparation logic -- sourced by the dev-copilot /
# cli-copilot recipes in scripts/justfile.demo, which then call prep_copilot.
# This file is not a standalone executable; it only defines functions. Any
# failing step returns non-zero for the caller's set -e to catch; errors are
# never swallowed.
#
# Path basis = **the repo root containing this file** (daedalus-core/), derived
# from BASH_SOURCE, independent of the caller's cwd. Since the repo split
# daedalus-core is no longer a subdirectory of the workspace root, so
# mono-repo-era `daedalus-core/...` prefixes are obsolete; all paths anchor to
# the repo root.
prep_copilot() {
    local repo_root
    repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
    export DAEDALUS_REPO_ROOT="$repo_root"

    # The demo binary (-tags demo path rewrite) overwrites the prod go-build
    # artifact under the same name.
    just go-build-demo

    # The deno --allow-run flags (after the demo rewrite) allow only paths under
    # this layout dir, so audit/shell must really exist here for the deno
    # sandbox to allow spawning. This layout dir is protected by .gitignore.
    local bin_layout="${repo_root}/files/system/usr/local/bin"
    install -Dm0755 "${repo_root}/bin/daedalus-audit" "${bin_layout}/daedalus-audit"
    # The shell capability binary is not built by this repo: after the
    # capability moved out, `just plugin-pack` builds it from the plugins repo
    # and places it in the **same** layout dir. Check only that it is present
    # (fail-closed), rather than reading the long-gone
    # daedalus-core/bin/daedalus-shell (the pre-split shape).
    [ -x "${bin_layout}/daedalus-shell" ] || {
        echo "prep_copilot: 缺少 ${bin_layout}/daedalus-shell —— 先跑 just plugin-pack(shell 能力二进制由插件仓现构后落位到该布局位)" >&2
        return 1
    }

    # Verify on extract: any digest mismatch makes daedalus-plugin-pack exit
    # non-zero directly.
    local plugdir
    plugdir=$(mktemp -d)
    local p
    for p in fs shell pkg sysinfo copilot; do
        "${repo_root}/bin/daedalus-plugin-pack" \
            -verify "${repo_root}/bin/daedalus.${p}.plugin.zip" --keep "${plugdir}/daedalus.${p}"
    done

    # audit.ts/exec.ts inside copilot resolve helper binaries from env, which
    # must match the layout dir installed above.
    export DAEDALUS_AUDIT_BIN="${bin_layout}/daedalus-audit"
    export DAEDALUS_SHELL_BIN="${bin_layout}/daedalus-shell"

    # The demo host's /opt/daedalus rewrite root must hold across cwds: it
    # replaces /opt/daedalus in the entrypoint with {prefix}/opt/daedalus, and
    # that result is **resolved against the caller's cwd**, so a relative prefix
    # gives different results when just runs from different directories. Hence a
    # temp dev config with an absolute prefix is generated here and pointed to
    # via DAEDALUS_DEV_PATHS (highest priority); a user-supplied deno path in
    # the repo-root daedalus-dev.toml is reused (it is the only
    # machine-specific item).
    local devcfg deno
    devcfg="$(mktemp)"
    {
        echo "# 由 scripts/copilot-prep.sh 生成(绝对 prefix,与 cwd 无关),每次 prep 重建;勿手改。"
        echo "prefix = \"${repo_root}/files/system\""
        if [ -f "${repo_root}/daedalus-dev.toml" ]; then
            deno="$(sed -n 's/^[[:space:]]*deno[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "${repo_root}/daedalus-dev.toml" | head -n 1)"
            [ -n "${deno}" ] && echo "deno = \"${deno}\""
        fi
    } > "${devcfg}"
    export DAEDALUS_DEV_PATHS="${devcfg}"

    # For the caller to assemble the daedalus-host -dir run-plugin argv, with no
    # file intermediary.
    export DAEDALUS_PLUGDIR="${plugdir}"
}
