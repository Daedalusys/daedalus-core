#!/usr/bin/env bash
# Sync production policy.toml to the SDK test fixture (testdata/policy.toml).
#
# Background: the SDK's 3-point drift test only checks testdata <->
# policy.Default() <-> objectmodel constants, so drift between testdata and
# production policy would go undetected -- this script keeps testdata a full,
# identical copy of production policy.toml (not a shrunken fixture).
#
# Usage: run from the repo root (works for CI and local dev).
set -euo pipefail

SRC="files/system/opt/daedalus/shared/policy.toml"
DST="../daedalus-sdk/policy/testdata/policy.toml"

[ -f "$SRC" ] || { echo "错误:生产策略不存在: $SRC(请从 daedalus-core 仓库根执行)" >&2; exit 1; }
[ -d "$(dirname "$DST")" ] || { echo "错误:SDK 兄弟仓夹具目录不存在: $(dirname "$DST")(需 core 与 daedalus-sdk 平级检出)" >&2; exit 1; }
cp "$SRC" "$DST"
echo "已同步: $SRC -> $DST"