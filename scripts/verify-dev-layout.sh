#!/usr/bin/env bash
# 3-repo sibling layout gate: check that daedalus-core's sibling repos
# daedalus-sdk / daedalus-plugins are present as sibling directories for the
# go.work local dev bridge. Any missing/mismatched item exits 1 and reports each
# one missing.
#
# Layout convention (matches daedalus-core/go.work use paths):
#   ~/work/daedalusys/
#   ├── daedalus-core/      # this repo (go.work lives here)
#   ├── daedalus-sdk/       # sibling repo (module github.com/Daedalusys/daedalus-sdk)
#   └── daedalus-plugins/   # sibling repo (13 sub-modules, each with its own go.mod)
set -u

# Resolve the script's real path (guards against the symlink trap: on this
# host /home/lofibass/code -> /var/lofibass_ssd/code)
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CORE_ROOT="$(dirname "$SCRIPT_DIR")"   # daedalus-core 仓根
PARENT="$(dirname "$CORE_ROOT")"       # 3 仓平级父目录

fail=0

# 1) Sibling repo directories exist
for repo in daedalus-sdk daedalus-plugins; do
    if [ ! -d "$PARENT/$repo" ]; then
        echo "MISSING: 兄弟仓目录 $PARENT/$repo 不存在"
        echo "  3 仓须平级 clone: mkdir -p ~/work/daedalusys && cd ~/work/daedalusys &&"
        echo "  git clone <core> && git clone <sdk> && git clone <plugins>"
        echo "  仓名必须为 daedalus-core / daedalus-sdk / daedalus-plugins(与 go.work 路径对应)"
        fail=1
    fi
done

# 2) Each repo's go.mod exists + module path matches github.com/Daedalusys/...
check_module() {
    # $1 = module directory, $2 = expected module prefix
    local dir="$1" prefix="$2"
    if [ ! -f "$dir/go.mod" ]; then
        echo "MISSING: $dir/go.mod 不存在"
        fail=1
        return
    fi
    local mod
    mod="$(head -1 "$dir/go.mod")"
    case "$mod" in
        "module $prefix"*) ;;
        *)
            echo "MISMATCH: $dir/go.mod 首行 = '$mod',期望 'module $prefix...'"
            fail=1
            ;;
    esac
}

check_module "$CORE_ROOT" "github.com/Daedalusys/daedalus-core"
check_module "$PARENT/daedalus-sdk" "github.com/Daedalusys/daedalus-sdk"
for cap in fs shell pkg sysinfo service blueprint dupe diskclean organize trace proc osstate snapshot; do
    check_module "$PARENT/daedalus-plugins/$cap" "github.com/Daedalusys/daedalus-plugins/$cap"
done

if [ "$fail" -ne 0 ]; then
    echo "verify-dev-layout: FAIL(见上方缺失项;3 仓须平级 clone 且仓名固定为 daedalus-core/daedalus-sdk/daedalus-plugins)"
    exit 1
fi
echo "verify-dev-layout: OK(3 仓平级布局就位: daedalus-core + daedalus-sdk + daedalus-plugins)"