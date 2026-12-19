#!/usr/bin/env bash
# 76-daedalus-plugin-gen.sh -- build-time plugin unit rendering + policy consistency + self-check.
#
# Responsibilities:
#   1. Read each installed plugin's /opt/daedalus/plugins/daedalus.<cap>/daedalus.plugin.json and
#      run daedalus-host verify for a zero-relaxation integrity check (per-entry sha256 + normalized
#      manifest self-digest + executable bit);
#   2. Run daedalus-host render-unit to render the ExecStart line from the manifest, write it back
#      idempotently and re-read to confirm -- unit content comes solely from the manifest, removing
#      hand drift; systemd is the process parent, the host only renders and never spawns;
#   3. Cross-check manifest.tools against the binary's real MCP tools/list (stdio handshake);
#      any mismatch fails the build;
#   4. Sandbox semantics regression guard: the unit body's DynamicUser/ProtectSystem/
#      NoNewPrivileges and the .service.d/{landlock,credentials}.conf drop-ins must exist verbatim;
#      this script changes none of those bytes;
#   5. Policy single source of truth: pre-check /opt/daedalus/shared/policy.toml existence,
#      required sections and the [shell].allowed_commands set, and inject DAEDALUS_POLICY_PATH
#      into the capability server startup handshake -- an explicitly pointed file that is
#      corrupted / has unknown keys / misses fields makes the SDK policy Go parser fail-closed and
#      refuse startup, failing the handshake, so the real parser (not a bash approximation) does
#      the TOML validity check;
#   6. Policy consumption contract ("read at runtime"): units **do not render**
#      Environment=ALLOW_COMMANDS; Go servers read policy.toml at startup. If a unit does carry
#      that override it must match [shell].allowed_commands exactly (set equality) or the build
#      fails -- a unit must never become a second source of truth. Injecting ALLOW_COMMANDS into
#      any other capability unit or repointing DAEDALUS_POLICY_PATH is drift and fails;
#   7. DynamicUser policy readability: ProtectSystem=strict only mounts /opt read-only and does
#      not block reads; whether DynamicUser can read policy.toml depends on the file's o+r bit
#      and ancestor dirs' o+x bits. Verify each, **without** relaxing BindReadOnlyPaths/
#      ReadWritePaths (relaxing would break the "whole disk read-only + single policy point"
#      sandbox semantics). Failure fails the build, preventing boot-time fail-closed;
#   8. Object-model resource gate: CAPS covers all capability plugins (fs/shell/pkg/sysinfo/
#      service/blueprint/dupe/diskclean/organize/trace/proc/osstate/snapshot/tx; the
#      daedalus.service unit is likewise rendered and idempotently checked via render-unit).
#      Policy pre-check additionally asserts [objectmodel].enabled_kinds is non-empty and
#      includes service (the only authorization source for service resources; missing/removed
#      = fail-closed build refusal); per-plugin cross-check manifest.resources[].kind subset of
#      enabled_kinds (jq parses the installed manifest; a missing resources field counts as empty
#      and always passes -- the existing 4 capabilities are that shape); declaring a disabled
#      kind = overreach, fail-closed. Like other non-shell capabilities, the daedalus-service
#      unit must not carry Environment=ALLOW_COMMANDS / DAEDALUS_POLICY_PATH (rule 6 covers it).
#
# Failure semantics (adversarial surface): missing host binary, missing/corrupt/tampered manifest,
# checksums mismatch, missing executable or missing exec bit, tools drift, resources kind not
# enabled in enabled_kinds, enabled_kinds missing service, ExecStart re-read mismatch, missing/
# corrupt policy.toml, unit ALLOW_COMMANDS drifting from policy, policy unreadable by DynamicUser
# -- all exit 1 and fail the build.
#
# Dev-mode simulation: DAEDALUS_PLUGIN_GEN_ROOT=<staging root> relocates the four absolute path
# prefixes (plugins/unit dir/host binary/shared policy) so the script can be exercised end-to-end
# without building an image (unset in the image build, defaults to /).
set -euo pipefail

ROOT="${DAEDALUS_PLUGIN_GEN_ROOT:-/}"
PLUGINS="${ROOT%/}/opt/daedalus/plugins"
UNIT_DIR="${ROOT%/}/usr/lib/systemd/system"
HOST="${ROOT%/}/usr/local/bin/daedalus-host"
POLICY="${ROOT%/}/opt/daedalus/shared/policy.toml"
# Capability list:
# The loop derives id=daedalus.<cap>, unit=daedalus-<cap>.service, drop-in dir=daedalus-<cap>.service.d.
# daedalus.blueprint is shaped the same as the existing capabilities: manifest -> render-unit ->
# idempotent ExecStart write-back + tools/list cross-check + landlock/credentials drop-in sandbox
# regression guard. blueprint's ReadWritePaths output dir is provided by the unit itself (rule 7
# only forbids shell/fs /opt masking/rebinding; ReadWritePaths does not block policy reads, so
# keeping it is legitimate).
CAPS="fs shell pkg sysinfo service blueprint dupe diskclean organize trace proc osstate snapshot tx"
# core's own systemd units are not capability plugins (not rendered from plugin manifests) and
# are excluded from the reverse set comparison:
#   audit / audit-rotate / env / host-controller -- core services themselves;
#   blueprint-ui -- the daedalus.blueprint binary's **other mode** (`daedalus-blueprint ui`,
#   a long-lived listener on 127.0.0.1:8787 for browsing blueprints); it shares business
#   functions with the MCP one but is not rendered from a manifest (ExecStart is hardcoded in
#   the unit), so it must be excluded too or the reverse set never matches;
#   patrol -- patrol oneshot (core's own binary, no plugin manifest attached).
CORE_UNITS="audit audit-rotate env host-controller blueprint-ui patrol"

fail() { echo "76-daedalus-plugin-gen: 错误: $*" >&2; exit 1; }

[ -x "$HOST" ] || fail "宿主二进制缺失或不可执行: $HOST(插件接线必须先安装 daedalus-host)"
# jq is required for the resource kind cross-check (this repo's JSON tool, same as
# scripts/plugin-i18n-sync.sh); missing jq fails closed and refuses the build -- the gate must
# never be silently skipped.
command -v jq >/dev/null || fail "构建环境缺 jq:resources[].kind 与 enabled_kinds 交叉核对无法执行"

# manifest_tools <manifest file> -- extract the tools array elements and sort them.
# The installed manifest is produced by the packer's MarshalIndent (multi-line array), while
# the source dir is hand-written single-line; flatten the file to one line then cut the
# "tools": [...] section, handling both layouts uniformly.
manifest_tools() {
    tr -d '\n' < "$1" \
        | sed -n 's/.*"tools": \[\([^]]*\)\].*/\1/p' \
        | tr ',' '\n' | tr -d ' "' | sed '/^$/d' | sort
}

# binary_tools <executable> [<stderr path>] -- perform the MCP stdio handshake
# (initialize -> initialized -> tools/list) to fetch and sort the tool names the binary
# actually registers. The sleep keeps stdin alive so an early EOF does not kill the response.
# The server process carries DAEDALUS_POLICY_PATH (see the policy pre-check below), so a
# successful handshake also proves the Go parser accepted the policy file -- a corrupted
# policy makes main()'s applyPolicy os.Exit(1).
# The real refusal reason (unknown policy key, missing dependency) is only written to
# stderr: dropping it turns failures like "plugin binary vs policy.toml version skew" into a
# riddle that can only be reproduced by copying the image + binary to a local machine.
binary_tools() {
    { printf '%s\n' \
        '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"plugin-gen","version":"0"}}}' \
        '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
        '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
      sleep 2; } \
        | timeout 30 "$1" 2>"${2:-/dev/null}" \
        | grep -m1 '"tools":\[' \
        | grep -o '"name":"[^"]*"' | sed 's/^"name":"//; s/"$//' | sort
}

# norm_csv -- read a comma-separated list from stdin, strip quotes/whitespace, drop empty
# items, sort, and produce the canonical set form.
norm_csv() {
    tr ',' '\n' | tr -d ' "' | sed '/^$/d' | sort
}

# policy_toml_list <key> <policy file> -- extract a single-line TOML array value (e.g.
# allowed_commands).
# policy.toml is hand-maintained and arrays are always single-line; flatten the file then cut
# the "key = [ ... ]" section, the same trick as manifest_tools. Missing -> empty string, the
# caller judges corruption.
policy_toml_list() {
    tr -d '\n' < "$2" \
        | sed -n "s/.*${1}[[:space:]]*=[[:space:]]*\[\([^]]*\)\].*/\1/p" \
        | norm_csv
}

# --- 0) Policy single-source-of-truth pre-check: existence -> required sections/keys -> non-empty shell allowlist ---
[ -f "$POLICY" ] || fail "policy.toml 缺失: $POLICY(单一事实源必须随镜像落位)"
[ -s "$POLICY" ] || fail "policy.toml 为空文件: $POLICY"
for sec in '^\[shell\]' '^\[fs\]' '^\[audit\]'; do
    grep -q "$sec" "$POLICY" || fail "policy.toml 损坏: 缺节 $sec (期望 [shell]/[fs]/[audit] 三节齐备)"
done
grep -Eq '^[[:space:]]*allowed_commands[[:space:]]*=' "$POLICY" || fail "policy.toml 损坏: [shell] 缺 allowed_commands"
grep -Eq '^[[:space:]]*allowed_dirs[[:space:]]*=' "$POLICY" || fail "policy.toml 损坏: [fs] 缺 allowed_dirs"
grep -Eq '^[[:space:]]*log_path[[:space:]]*=' "$POLICY" || fail "policy.toml 损坏: [audit] 缺 log_path"
# section_has_key: only look for a key inside the named TOML section (avoids a global grep
# treating [state].max_size_mb as satisfying [audit].max_size_mb).
section_has_key() {
    awk -v want_sec="[$1]" -v want_key="$2" '
        /^[[:space:]]*\[/ { s=$0; gsub(/[[:space:]]/, "", s); next }
        s==want_sec && $0 ~ ("^[[:space:]]*" want_key "[[:space:]]*=") { found=1 }
        END { exit(found?0:1) }
    ' "$POLICY"
}
section_has_key audit max_size_mb || fail "policy.toml 损坏: [audit] 缺 max_size_mb(轮转阈值)"
section_has_key audit retain_days || fail "policy.toml 损坏: [audit] 缺 retain_days(保留阈值,硬底线 >=30)"
grep -q '^\[state\]' "$POLICY" || fail "policy.toml 损坏: 缺节 ^[state]"
section_has_key state max_size_mb \
    || fail "policy.toml 损坏: [state] 缺 max_size_mb(state 轮转阈值)"
# retain_days hard floor (acceptance): <30 refuses the build.
POLICY_RETAIN="$(awk '/^[[:space:]]*\[/{s=$0; gsub(/[[:space:]]/,"",s); next} s=="[audit]" && /^[[:space:]]*retain_days[[:space:]]*=/{gsub(/[^0-9]/,"",$0); print $0; exit}' "$POLICY")"
[ -n "$POLICY_RETAIN" ] || fail "policy.toml [audit].retain_days 无法解析"
[ "$POLICY_RETAIN" -ge 30 ] || fail "policy.toml [audit].retain_days=$POLICY_RETAIN < 30(验收硬底线)"
POLICY_ALLOW="$(policy_toml_list allowed_commands "$POLICY")"
[ -n "$POLICY_ALLOW" ] || fail "policy.toml 损坏: [shell].allowed_commands 无法解析出任何命令项"

# --- 0+') Object-model resource gate pre-check: the [objectmodel] section and
# enabled_kinds key must exist, and the enabled set must include service -- the sole
# authorization source for the daedalus-service provider and daedalus.service plugin
# declarations. fail-closed: empty list or missing service refuses the build (same direction as
# the Go SDK policy package's requireList).
grep -q '^\[objectmodel\]' "$POLICY" || fail "policy.toml 损坏: 缺节 ^[objectmodel] (对象模型策略节必须存在)"
grep -Eq '^[[:space:]]*enabled_kinds[[:space:]]*=' "$POLICY" || fail "policy.toml 损坏: [objectmodel] 缺 enabled_kinds"
OM_KINDS="$(policy_toml_list enabled_kinds "$POLICY")"
printf '%s\n' "$OM_KINDS" | grep -qx 'service' \
    || fail "policy.toml enabled_kinds does not include 'service'([objectmodel].enabled_kinds{$(echo "$OM_KINDS" | tr '\n' ' ')},fail-closed:service 资源种类未授权,daedalus.service 单元拒绝渲染)"

# --- 0a) DynamicUser policy readability: ProtectSystem=strict does not block reads;
# readability = file o+r bit + ancestor dirs' o+x bits within the ROOT subtree (DynamicUser
# accesses as world/other). Failure fails the build rather than a boot-time fail-closed
# after deployment. No BindReadOnlyPaths-style relaxation is needed or allowed here -- the
# read-only whole-disk semantics stay intact.
pol_mode="$(stat -c '%a' "$POLICY")"
[ $(( 8#$pol_mode & 8#004 )) -ne 0 ] \
    || fail "policy.toml 缺 o+r 位(mode $pol_mode):DynamicUser 无法读取,服务器将拒绝启动: $POLICY"
pol_stop="${ROOT%/}"
pol_dir="$(dirname "$POLICY")"
while [ "$pol_dir" != "$pol_stop" ] && [ "$pol_dir" != "/" ]; do
    d_mode="$(stat -c '%a' "$pol_dir")"
    [ $(( 8#$d_mode & 8#001 )) -ne 0 ] \
        || fail "policy.toml 祖先目录缺 o+x 位(mode $d_mode):DynamicUser 无法穿越: $pol_dir"
    pol_dir="$(dirname "$pol_dir")"
done

# Explicitly point at the policy: the shell/fs binary's startup handshake doubles as a
# "real parser loadability" check (corrupted TOML syntax / unknown key / missing field ->
# SDK policy fail-closed -> server refuses to start -> handshake fails).
export DAEDALUS_POLICY_PATH="$POLICY"
echo "76-daedalus-plugin-gen: policy.toml 预检通过($(echo "$POLICY_ALLOW" | wc -l) 项 shell 白名单,DynamicUser 可读,objectmodel 启用 kinds:$(echo "$OM_KINDS" | tr '\n' ' '))"

# Handshake stderr target: each call truncates on 2> open, so no previous plugin's output
# remains; only read in the failure branch.
BIN_ERR="$(mktemp "${TMPDIR:-/tmp}/daedalus-handshake-stderr.XXXXXX")"
trap 'rm -f "$BIN_ERR"' EXIT

# --- Plugin manifest set equality (reverse direction) ---
# The loop below guarantees "every cap in CAPS has a manifest and unit"; here the reverse:
# **no** plugin unit outside CAPS exists in the image. Any mismatch refuses the build -- drift
# must not survive silently (historical shape: 8 "manifest but no binary" device plugin units
# shipped in an image with nobody noticing). core's own 4 units are not plugins and are
# excluded from the comparison.
plugin_units=""
for u in "$UNIT_DIR"/daedalus-*.service; do
    [ -e "$u" ] || continue
    base="$(basename "$u" .service)"
    cap="${base#daedalus-}"
    skip=0
    for cu in $CORE_UNITS; do
        if [ "$cap" = "$cu" ]; then skip=1; fi
    done
    if [ "$skip" -eq 1 ]; then continue; fi
    plugin_units="${plugin_units} ${cap}"
done
[ "$(echo $plugin_units | tr ' ' '\n' | sort | tr '\n' ' ')" = "$(echo $CAPS | tr ' ' '\n' | sort | tr '\n' ' ')" ] \
    || fail "插件单元集合与 CAPS 不等: 单元={$plugin_units} CAPS={$CAPS}"

for cap in $CAPS; do
    id="daedalus.${cap}"
    manifest="$PLUGINS/$id/daedalus.plugin.json"
    unit="$UNIT_DIR/daedalus-$cap.service"
    dropin_dir="$UNIT_DIR/daedalus-$cap.service.d"

    [ -f "$manifest" ] || fail "$id: manifest 缺失: $manifest"
    [ -f "$unit" ] || fail "$id: systemd 单元缺失: $unit"

    # --- 1) Manifest integrity (corrupt/tampered/missing checksums -> host exits non-zero) ---
    "$HOST" verify "$id" -dir "$PLUGINS" || fail "$id: daedalus-host verify 失败(manifest 损坏或文件被篡改)"

    # --- 2) Render ExecStart from the manifest (render-unit refuses degraded plugins) ---
    rendered="$("$HOST" render-unit "$id" -dir "$PLUGINS" | grep '^ExecStart=' || true)"
    [ -n "$rendered" ] || fail "$id: render-unit 未产出 ExecStart 行"
    exe="${rendered#ExecStart=}"
    case "$exe" in
        "$PLUGINS/$id/"*) ;; # path must stay inside this plugin's install dir; blocks out-of-bounds manifest declarations
        *) fail "$id: 渲染出的可执行路径 $exe 不在插件目录 $PLUGINS/$id 内" ;;
    esac
    [ -f "$exe" ] || fail "$id: manifest executable 声明的文件不存在: $exe"
    [ -x "$exe" ] || fail "$id: 可执行文件缺可执行位: $exe"

    # --- 3) Compare manifest.tools with the binary's tools/list item by item (count + set) ---
    want="$(manifest_tools "$manifest")"
    [ -n "$want" ] || fail "$id: manifest tools 为空,能力服务器必须声明工具"
    got="$(binary_tools "$exe" "$BIN_ERR")" || {
        reason="$(cat "$BIN_ERR")"
        fail "$id: 二进制未应答 tools/list(启动失败、30s 超时,或 DAEDALUS_POLICY_PATH 指向的策略被 Go 解析器拒绝): $exe
    二进制 stderr: ${reason:-(无输出)}"
    }
    [ "$want" = "$got" ] || fail "$id: tools 与二进制不符 —— manifest{$(echo "$want" | tr '\n' ' ')} vs 二进制{$(echo "$got" | tr '\n' ' ')}"

    # --- 3b) Resource kind cross-check: manifest.resources[].kind must all fall inside
    # policy.toml [objectmodel].enabled_kinds. The single source of truth for the resources
    # entry schema is daedalus-sdk/objectmodel/objectmodel.go -- this only checks
    # authorization and does not duplicate validation rules.
    # jq parses the installed manifest (authoritative JSON form); a missing resources field
    # = empty set and always passes (the existing fs/shell/pkg/sysinfo are that shape);
    # any kind not enabled = the provider over-declared resources, fail-closed build refusal. ---
    res_kinds="$(jq -r '.resources // [] | .[] | .kind' "$manifest" 2>/dev/null)" \
        || fail "$id: manifest resources 字段无法被 jq 解析(损坏): $manifest"
    while IFS= read -r kind; do
        [ -n "$kind" ] || continue
        printf '%s\n' "$OM_KINDS" | grep -qx "$kind" \
            || fail "$id: manifest 声明的资源 kind '$kind' 不在 policy.toml [objectmodel].enabled_kinds{$(echo "$OM_KINDS" | tr '\n' ' ')} 中(fail-closed:未授权资源种类)"
    done <<< "$res_kinds"

    # --- 4) Sandbox semantics regression guard: unit body lines + drop-ins must exist verbatim ---
    grep -qx 'DynamicUser=yes' "$unit" || fail "$id: 单元主体丢失 DynamicUser=yes(沙箱语义不可变)"
    grep -qx 'ProtectSystem=strict' "$unit" || fail "$id: 单元主体丢失 ProtectSystem=strict(沙箱语义不可变)"
    grep -qx 'NoNewPrivileges=yes' "$unit" || fail "$id: 单元主体丢失 NoNewPrivileges=yes(沙箱语义不可变)"
    for d in landlock credentials; do
        [ -f "$dropin_dir/$d.conf" ] || fail "$id: 沙箱 drop-in 缺失: $dropin_dir/$d.conf"
    done
    grep -q 'SystemCallFilter=@system-service' "$dropin_dir/landlock.conf" || fail "$id: landlock.conf 丢失 seccomp 过滤行"
    grep -q 'LoadCredential=daedalus_token' "$dropin_dir/credentials.conf" || fail "$id: credentials.conf 丢失 LoadCredential 行"

    # --- 5) Idempotent write-back + re-read self-check: the unit must have exactly one ExecStart line, byte-equal to the render after writing ---
    n="$(grep -c '^ExecStart=' "$unit" || true)"
    [ "$n" = "1" ] || fail "$id: 单元应恰有一行 ExecStart,实际 $n 行: $unit"
    sed -i "s|^ExecStart=.*|${rendered}|" "$unit"
    grep -Fxq "$rendered" "$unit" || fail "$id: 写回后复读与渲染不符(单元写入异常): $rendered"

    # --- 6) Policy consumption consistency (contract = read at runtime):
    # Units do not render Environment=ALLOW_COMMANDS; the allowlist's only source is
    # policy.toml. If a unit explicitly carries that override, its value must equal the
    # [shell].allowed_commands set exactly, otherwise the unit becomes a second source of
    # truth and the build fails. ALLOW_COMMANDS only means anything for shell; injecting it
    # into other capability units is likewise drift. DAEDALUS_POLICY_PATH is injected by the
    # deployment/test and must not be baked into the unit (else the in-image production policy
    # path is silently repointed).
    # Both systemd forms are recognised: Environment=KEY=... and Environment="KEY=...". ---
    policy_env="$(grep -E '^Environment="?(DAEDALUS_POLICY_PATH|ALLOW_COMMANDS)=' "$unit" || true)"
    case "$policy_env" in
        *DAEDALUS_POLICY_PATH*)
            fail "$id: 单元不得固化 Environment=DAEDALUS_POLICY_PATH(生产策略路径 /opt/daedalus/shared/policy.toml 由运行时解析)" ;;
    esac
    env_line="$(printf '%s\n' "$policy_env" | grep '^Environment="\?ALLOW_COMMANDS=' || true)"
    if [ "$cap" = shell ]; then
        if [ -n "$env_line" ]; then
            # Strip the Environment= prefix -> optional leading quote -> KEY= -> optional
            # trailing quote; norm_csv then normalises whitespace/quotes to give the
            # canonical set form comparable with POLICY_ALLOW.
            env_val="${env_line#Environment=}"; env_val="${env_val#\"}"
            env_val="${env_val#ALLOW_COMMANDS=}"; env_val="${env_val%\"}"
            [ -n "$env_val" ] || fail "$id: Environment=ALLOW_COMMANDS 为空值——约定是运行时读取策略,要么删除该行要么逐字等于 [shell].allowed_commands"
            env_set="$(printf '%s' "$env_val" | norm_csv)"
            [ "$env_set" = "$POLICY_ALLOW" ] \
                || fail "$id: 单元 ALLOW_COMMANDS{$(echo "$env_set" | tr '\n' ' ')} 与 policy.toml [shell].allowed_commands{$(echo "$POLICY_ALLOW" | tr '\n' ' ')} 不一致(REPLACE 语义下单元覆盖即第二事实源,禁止)"
        fi
        # Empty env_line = no override -> read policy.toml at runtime, the normal case for this contract.
    else
        [ -z "$env_line" ] || fail "$id: ALLOW_COMMANDS 仅 daedalus-shell 消费,注入 $id 单元属漂移: $env_line"
    fi

    # --- 7) Policy readability regression guard (shell/fs): no mount directive may mask/rebind /opt ---
    # ProtectSystem=strict is read-only without blocking reads; TemporaryFileSystem=/opt...
    # (masks with an empty mount), InaccessiblePaths=/opt... (denies reads), BindPaths=/opt...
    # (rebinding) all sever DynamicUser's read of policy.toml -> the server fail-closed refuses
    # startup. Blocked here in advance. BindReadOnlyPaths/ReadWritePaths do not block reads
    # and are deliberately not forbidden.
    if [ "$cap" = shell ] || [ "$cap" = fs ]; then
        if grep -Eq '^(TemporaryFileSystem=|InaccessiblePaths=|BindPaths=).*/opt' "$unit" "$dropin_dir"/*.conf 2>/dev/null; then
            fail "$id: 出现遮蔽/重绑定 /opt 的挂载指令,会切断 policy.toml 读取(见 76 脚本注释第 7 条)"
        fi
    fi

    echo "76-daedalus-plugin-gen: $id 渲染通过 -> $rendered"
done

echo "76-daedalus-plugin-gen: 全部 ${CAPS} 能力插件单元渲染、策略一致性与自校验通过"
