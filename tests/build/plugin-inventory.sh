#!/usr/bin/env bash
# Plugin inventory set-equality gate: four lists must agree --
#   1) CAPS in the 76 script            (source of truth for image wiring, hard gate)
#   2) tracked plugin systemd units     (daedalus-<cap>.service, excluding core's own units, hard gate)
#   3) sibling plugins repo author-side manifests (daedalus-plugins/<cap>/daedalus.plugin.json)
#   4) sibling plugins repo release feed cap set (its release workflow env.CAPS)
# Any extra or missing cap in any list exits 1 -- a plugin with a manifest but no binary
# must never ship in the image again.
# 3 and 4 depend on the sibling repo: when the source is unavailable (missing sibling in a
# single-repo clone) each prints a NOTE and skips that comparison; it must never be treated
# as a silent pass. core's own CI checks out all four repos side by side, so both are
# present and these are always hard checks in CI.
#
# Usage: plugin-inventory.sh [--selftest]
set -euo pipefail

# core's own units are not plugins and must be excluded from set comparison or the sets
# can never match:
#   daedalus-audit / daedalus-audit-rotate / daedalus-env / daedalus-host-controller
#   daedalus-blueprint-ui -- resident UI mode of the daedalus.blueprint binary (not manifest-rendered)
#   daedalus-patrol -- core patrol oneshot (not tied to any plugin manifest)
CORE_UNITS="audit audit-rotate env host-controller blueprint-ui patrol"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CAPS_SRC="$ROOT/files/scripts/76-daedalus-plugin-gen.sh"
# Sibling repo root for sources 3 and 4. If the sibling is missing (single-repo clone), both
# degrade to NOTE instead of failing.
PLUGINS_ROOT="${DAEDALUS_PLUGINS_ROOT:-$ROOT/../daedalus-plugins}"
# Fourth source: cap list fed by the sibling plugins repo's release workflow.
# Overridable via env: only --selftest points it at a synthetic "exists but yields no list"
# file to verify the main flow fails closed; production always uses the sibling release workflow.
PLUGINS_RELEASE_YML="${DAEDALUS_PLUGINS_RELEASE_YML:-$PLUGINS_ROOT/.github/workflows/release.yml}"

# caps_from_76 -- read CAPS from the 76 script (single source of truth, no second list).
caps_from_76() {
    sed -n 's/^CAPS="\(.*\)"$/\1/p' "$CAPS_SRC" | head -n 1 | tr ' ' '\n' | sed '/^$/d' | sort
}

# units_from_tree -- tracked plugin units in this repo (cap names).
units_from_tree() {
    local d="$ROOT/files/system/usr/lib/systemd/system"
    local f base cap cu skip
    for f in "$d"/daedalus-*.service; do
        [ -e "$f" ] || continue
        base="$(basename "$f" .service)"
        cap="${base#daedalus-}"
        skip=0
        for cu in $CORE_UNITS; do [ "$cap" = "$cu" ] && skip=1; done
        [ "$skip" -eq 1 ] && continue
        echo "$cap"
    done | sort
}

# manifests_from_sibling -- author-side plugin manifests in the sibling plugins repo (cap names).
#
# Why source 3 no longer reads this repo's installed tree: files/system/opt/daedalus/plugins/
# is a build-product directory (fetch-plugins / just plugin-pack unpack release zips there),
# and its manifest carries a Pack-injected **build-product sha256**. Build products are not
# reproducible across machines/commits (measured: the same source yields three different
# hashes under default flags, -buildvcs=false, and a committed value), so if that manifest
# were committed, every plugin-pack run would dirty it with no way to tell real drift from
# local toolchain differences. The whole directory is therefore untracked (see .gitignore and
# AGENTS "image install-state policy"), and source 3 returns to the author-side source of
# truth: cap directories in the plugin repo that declare a manifest. The check semantics are
# unchanged -- every plugin with a manifest must be shipped in the image.
manifests_from_sibling() {
    local d="$PLUGINS_ROOT"
    local f cap
    [ -d "$d" ] || return 1
    for f in "$d"/*/daedalus.plugin.json; do
        [ -e "$f" ] || continue
        cap="$(basename "$(dirname "$f")")"
        echo "$cap"
    done | sort
}

# release_caps -- cap list fed by the sibling plugins repo's release.yml (optional source).
#
# Since #72 the plugins repo consolidates its list into a workflow-level `env.CAPS` single
# source of truth, and release steps write `for cap in $CAPS; do`. When the value is a
# **reference** like `$CAPS`, resolve the real list from the env section of the same file --
# otherwise the literal `$CAPS` is treated as a cap and the gate reports a drift that does
# not exist (core main CI was red on this false drift starting 2026-11-04).
# Unresolvable -> return empty and let the caller fail closed: never silently skip source 4.
release_caps() {
    local f="$1" raw resolved var
    [ -f "$f" ] || return 1
    raw="$(sed -n 's/.*for cap in \(.*\); do.*/\1/p' "$f" | head -n 1)"
    [ -n "$raw" ] || return 1
    resolved="$raw"
    case "$raw" in
        '$'*|'${'*)
            var="${raw#\$\{}"; var="${var%\}}"; var="${var#\$}"
            resolved="$(awk -v var="$var" '
                /^[ \t]*#/ { next }
                $0 ~ "^[ \t]*" var ":" {
                    q = sprintf("%c", 39)
                    v = $0
                    sub("^[ \t]*" var ":[ \t]*", "", v)
                    gsub(/^[ \t]+|[ \t]+$/, "", v)
                    gsub(/^"|"$/, "", v)
                    gsub("^" q "|" q "$", "", v)
                    print v
                    exit
                }' "$f")"
            [ -n "$resolved" ] || return 1
            ;;
    esac
    printf '%s\n' "$resolved" | tr ' ' '\n' | sed '/^$/d' | sort
}

# compare_sets <labelA> <setA> <labelB> <setB> -- if the two newline-separated, sorted sets
# differ, print the difference and return 1. comm requires sorted input; callers guarantee it.
compare_sets() {
    local la="$1" a="$2" lb="$3" b="$4"
    [ "$a" = "$b" ] && return 0
    echo "plugin-inventory: 集合不等 —— ${la} vs ${lb}" >&2
    echo "  仅在 ${la}: $(comm -23 <(printf '%s\n' "$a") <(printf '%s\n' "$b") | tr '\n' ' ')" >&2
    echo "  仅在 ${lb}: $(comm -13 <(printf '%s\n' "$a") <(printf '%s\n' "$b") | tr '\n' ' ')" >&2
    return 1
}

# inventory_check <CAPS> <units> <manifests> [<release feed>] -- compare the four sets pairwise.
# Split into its own function so --selftest can drive it with synthetic input (no real tree).
# Empty manifests/release means that source is unavailable (missing sibling) and the pair is
# skipped; the caller prints the NOTE -- silent narrowing is the false green this gate exists
# to kill, so "skipped" must leave a mark and must not count as "passed".
inventory_check() {
    local caps="$1" units="$2" manifests="$3" release="${4:-}"
    local rc=0
    compare_sets "CAPS" "$caps" "插件单元" "$units" || rc=1
    if [ -n "$manifests" ]; then
        compare_sets "CAPS" "$caps" "插件 manifest" "$manifests" || rc=1
    fi
    if [ -n "$release" ]; then
        compare_sets "CAPS" "$caps" "plugins release 供料" "$release" || rc=1
    fi
    return "$rc"
}

# --- selftest: prove the gate is not blind -----------------------------------
if [ "${1:-}" = "--selftest" ]; then
    fail_n=0
    st() { # st <expected> <actual> <label>
        if [ "$1" = "$2" ]; then printf '  PASS  %s\n' "$3"
        else printf '  FAIL  %s (期望 %s,实际 %s)\n' "$3" "$1" "$2"; fail_n=$((fail_n + 1)); fi
    }
    # rc <command...> -- print only the exit code as 0/1, suppressing the command's stderr.
    rc() { "$@" >/dev/null 2>&1 && echo 0 || echo 1; }
    printf '== plugin-inventory.sh --selftest ==\n'

    good=$'blueprint\ndupe'
    extra=$'blueprint\ndupe\nzzz'
    short=$'blueprint'

    st 0 "$(rc inventory_check "$good" "$good" "$good" "$good")" "干净输入三方集合相等 → PASS"
    st 1 "$(rc inventory_check "$good" "$extra" "$good" "$good")" "多出一个单元 → 判不等"
    st 1 "$(rc inventory_check "$good" "$good" "$extra" "$good")" "多出一个 manifest → 判不等"
    st 1 "$(rc inventory_check "$short" "$good" "$good" "$good")" "CAPS 少一个 → 判不等"
    # Source 3/4 unavailable (empty set) -> skip the pair, never report mismatch and never
    # treat it as "verified".
    st 0 "$(rc inventory_check "$good" "$good" "" "$good")" "manifest 来源不可用(空集)→ 跳过该对"
    st 0 "$(rc inventory_check "$good" "$good" "$good" "")" "release 来源不可用(空集)→ 跳过该对"

    # 5) Source 4 exists but yields no list -> main flow must fail closed (exit 1), never
    #    silently skip (skipping would erase the fourth check while the gate still says OK).
    doctored="$(mktemp)"
    printf 'name: daedalus-plugins\non: push\n' > "$doctored"
    rc=0
    msg="$(DAEDALUS_PLUGINS_RELEASE_YML="$doctored" bash "$0" 2>&1 >/dev/null)" || rc=$?
    st 1 "$rc" "release.yml 存在但无 'for cap in' 行 → 正式流程 exit 1(fail-closed)"
    # The diagnostic line is required: a silent fail-closed exit leaves only a bare rc=1.
    st 1 "$(printf '%s' "$msg" | grep -c '解析不出 cap 集合')" "同一场景必须打印「解析不出 cap 集合」的诊断"
    rm -f "$doctored"

    # 6) Since #72 the plugins repo uses a workflow-level `env.CAPS` single source of truth
    #    and release steps write `for cap in $CAPS; do`. The parser must resolve the real list
    #    from the env section instead of treating `$CAPS` as a cap -- that was the false drift
    #    that kept core main CI red starting 2026-11-04.
    envform="$(mktemp)"
    cat > "$envform" <<'ENVEOF'
env:
  CAPS: "blueprint dupe"
jobs:
  release:
    steps:
      - run: |
          for cap in $CAPS; do
            echo "$cap"
          done
ENVEOF
    st $'blueprint\ndupe' "$(release_caps "$envform")" "release.yml 的 for cap in \$CAPS → 回 env.CAPS 解析出名单"
    rm -f "$envform"

    # 7) `$CAPS` reference with no resolvable env section -> must be empty (fail-closed),
    #    never let the literal `$CAPS` slip into the set as a cap.
    noenv="$(mktemp)"
    printf 'jobs:\n  release:\n    steps:\n      - run: for cap in $CAPS; do echo x; done\n' > "$noenv"
    st "" "$(release_caps "$noenv")" "\$CAPS 解析不出 → 空(fail-closed)"
    rm -f "$noenv"

    if [ "$fail_n" -eq 0 ]; then echo "RESULT: SELFTEST PASS"; exit 0; fi
    echo "RESULT: SELFTEST FAIL ($fail_n)"; exit 1
fi

# --- main flow: compute the four sets and compare pairwise ----------------------
caps="$(caps_from_76)"
units="$(units_from_tree)"
# `|| true` as with release_caps: manifests_from_sibling returns 1 when the sibling repo is
# missing, and set -e would exit at the assignment so the NOTE below would never print.
manifests="$(manifests_from_sibling)" || true
if [ -z "$caps" ]; then
    echo "plugin-inventory: 无法从 $CAPS_SRC 解析 CAPS(单一事实源缺失)" >&2
    exit 1
fi
if [ -z "$manifests" ]; then
    echo "NOTE: 兄弟仓 plugins 的作者态 manifest 不可用($PLUGINS_ROOT),跳过第三份(manifest)核对" >&2
fi

release=""
if [ -f "$PLUGINS_RELEASE_YML" ]; then
    # `|| true`: release_caps returns 1 on parse failure and set -e would exit at the
    # assignment -- the diagnostic below would never print and fail-closed would be a bare rc=1.
    release="$(release_caps "$PLUGINS_RELEASE_YML")" || true
    # File exists but yields no list = that source is unusable (format drift). This must
    # **not** count as skipped: a silent skip makes source 4 vanish while the gate still says
    # OK -- fail closed and reject.
    [ -n "$release" ] || {
        echo "plugin-inventory: release 工作流存在但解析不出 cap 集合(格式漂移?): $PLUGINS_RELEASE_YML" >&2
        exit 1
    }
else
    echo "NOTE: 兄弟仓 plugins 的 release.yml 不存在($PLUGINS_RELEASE_YML),跳过第四份(release 供料)核对" >&2
fi

if inventory_check "$caps" "$units" "$manifests" "$release"; then
    # Report the truthful source count: if sources 3/4 are unavailable only 2 were compared,
    # never still claim "all four agree".
    n_src=2
    [ -n "$manifests" ] && n_src=$((n_src + 1))
    [ -n "$release" ] && n_src=$((n_src + 1))
    echo "OK: 插件清单 ${n_src} 份一致($(printf '%s\n' "$caps" | grep -c .) 个 cap)"
else
    exit 1
fi
