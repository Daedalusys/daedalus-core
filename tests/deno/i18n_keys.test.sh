#!/usr/bin/env bash
# i18n key-set cross-check:
#   (i)  en_US and zh_CN key sets must be identical (sorted jq keys diff is empty);
#   (ii) every t("<key>") literal in main.ts / policy.ts must exist in both locales.
# Why: just i18n-sync only checks manifest declarations against locale files and
#       Go-side t() keys; it does not cover TS-side t() literals or en<->zh key
#       symmetry, which this CI gate adds.
# Regex rule: lookbehind excludes suffix t false positives such as get( / split(
#       (measured: 3 false-positive shapes); keeps the regex identical to the TS
#       version in tests/deno/tx_aggregate.test.ts.
set -euo pipefail

# Resolve repo root from the script's own location so any cwd works
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
EN="$ROOT/plugin/copilot/i18n/en_US.json"
ZH="$ROOT/plugin/copilot/i18n/zh_CN.json"
SRC_MAIN="$ROOT/plugin/copilot/main.ts"
SRC_POLICY="$ROOT/plugin/copilot/policy.ts"

rc=0

# ---- (i) en <-> zh key-set symmetry -------------------------------------------
if ! diff <(jq -r 'keys[]' "$EN" | sort) <(jq -r 'keys[]' "$ZH" | sort); then
  echo "FAIL: en_US.json 与 zh_CN.json 键集不一致(上方 diff)" >&2
  rc=1
fi

# ---- (ii) t() literals exist in both locales ----------------------------------
# Extract all t("key") literal keys (grep -P supports \K and lookbehind)
keys=$(grep -hoPr '(?<![\w$])t\(\s*"\K[^"]+' "$SRC_MAIN" "$SRC_POLICY" | sort -u)

while IFS= read -r key; do
  [ -n "$key" ] || continue
  # Exact jq key lookup; // empty yields empty output rather than null for a missing key
  if [ -z "$(jq -r --arg k "$key" '.[$k] // empty' "$EN")" ]; then
    echo "missing key: $key in en_US.json" >&2
    rc=1
  fi
  if [ -z "$(jq -r --arg k "$key" '.[$k] // empty' "$ZH")" ]; then
    echo "missing key: $key in zh_CN.json" >&2
    rc=1
  fi
done <<< "$keys"

# ---- Summary ------------------------------------------------------------------
n=$(echo "$keys" | grep -c . || true)
if [ "$rc" -eq 0 ]; then
  echo "OK: $(jq -r 'keys | length' "$EN") 键 en↔zh 对称;$n 个 t() 字面量双 locale 全存在"
fi
exit "$rc"
