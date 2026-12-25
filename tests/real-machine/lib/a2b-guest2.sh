#!/usr/bin/env bash
# shellcheck shell=bash
# a2b-guest2.sh -- guest2 half of the A2B probe: boot the installed disk, then upgrade on it.
#
# Sourced by tests/real-machine/probe-a2-boot.sh (not executed on its own). It expects the main
# script's variables (A2B_VDB, A2B_REF, SRC_TAR, DRIVER_*) and the a2b_qemu_alive helper to be
# in place, and it ends the leg with a2b_exit (the archived-verdict wrapper).

# ---- A2B-5 · guest2 boots the installed vdb disk (serial login:) ----------
say "A2B-5 · 第二个 qemu 引导 a2-boot-vdb.qcow2（串口等 login:）"
# VERIFY_SSH_PORT already holds guest1's resolved port; clear it for this call so
# ssh_port_resolve returns the guest2 default 2224 instead of guest1's port.
A2B_PORT2="$(VERIFY_SSH_PORT= ssh_port_resolve 2224)" || exit 2
ssh_port_guard "$A2B_PORT2" || exit 3
info "guest2 SSH 端口: $A2B_PORT2"
A2B_SERIAL2="$DRIVER_WORK/a2-boot-serial.log"
: > "$A2B_SERIAL2"

# a2b_wait_login <serial> <seconds> -- wait until the serial log prints login:
# (case-insensitive); stop early on kernel panic or a dead qemu process.
a2b_wait_login() {
    local serial="$1" timeout="$2" t=0
    while [ "$t" -lt "$timeout" ]; do
        grep -qiE "login:" "$serial" 2>/dev/null && return 0
        grep -qiE "Kernel panic" "$serial" 2>/dev/null && return 1
        a2b_qemu_alive "$A2B_QEMU_PID" || return 1
        sleep 3
        t=$((t + 3))
    done
    grep -qiE "login:" "$serial" 2>/dev/null
}

# a2b_qemu_stop -- stop guest2's qemu and wait for exit so the hostfwd port is free.
a2b_qemu_stop() {
    [ -n "${A2B_QEMU_PID:-}" ] || return 0
    kill "$A2B_QEMU_PID" 2>/dev/null || true
    sleep 1
    kill -9 "$A2B_QEMU_PID" 2>/dev/null || true
    wait "$A2B_QEMU_PID" 2>/dev/null || true
    A2B_QEMU_PID=""
}

# json_get <json> <dotted-path> -- fetch one string field from JSON; empty string when absent.
# No jq: not guaranteed in the guest; python3 ships with the AlmaLinux base image, and without it we fall back to grep.
json_get() {
    local json="$1" path="$2" val=""
    if printf '%s' "$json" | grep -q '{'; then
        val="$(printf '%s' "$json" | python3 -c '
import json,sys
d=json.load(sys.stdin)
for k in sys.argv[1].split("."):
    d=(d or {}).get(k) if isinstance(d,dict) else None
print(d if isinstance(d,str) else "")' "$path" 2>/dev/null)"
    fi
    [ -n "$val" ] || val="$(printf '%s' "$json" | sed -n "s/.*\"${path##*.}\": *\"\([^\"]*\)\".*/\1/p" | head -1)"
    printf '%s' "$val"
}

# SeaBIOS path: a single vdb drive; snapshot=on keeps guest2 writes off the host file.
# No -no-reboot: Task 4 reboots inside guest2 and the overlay must survive that reboot.
qemu-system-x86_64 -machine q35,accel=kvm -cpu host -m "$DRIVER_MEM" -smp 2 \
    -nographic -boot c \
    -drive file="$A2B_VDB",if=virtio,format=qcow2,snapshot=on \
    -netdev user,id=net0,hostfwd=tcp::$A2B_PORT2-:22 -device virtio-net,netdev=net0 \
    </dev/null >"$A2B_SERIAL2" 2>&1 &
A2B_QEMU_PID=$!
info "guest2 qemu pid=$A2B_QEMU_PID（SeaBIOS）,串口 → $A2B_SERIAL2"

A2B_FIRMWARE=""
if a2b_wait_login "$A2B_SERIAL2" "$DRIVER_BOOT_TIMEOUT"; then
    A2B_FIRMWARE="SeaBIOS"
    ok "SeaBIOS 路径引导到 login:"
else
    info "SeaBIOS 路径 ${DRIVER_BOOT_TIMEOUT}s 内未出现 login:,串口尾部 30 行:"
    tail -30 "$A2B_SERIAL2" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
fi

# ---- A2B-5 OVMF fallback (only when A2B-5 failed and OVMF is installed) ----
A2B_OVMF_CODE=/usr/share/edk2/ovmf/OVMF_CODE.fd
A2B_OVMF_VARS=/usr/share/edk2/ovmf/OVMF_VARS.fd
if [ -z "$A2B_FIRMWARE" ]; then
    if [ ! -f "$A2B_OVMF_CODE" ]; then
        info "OVMF 不存在，SeaBIOS 单路径"
    else
        info "SeaBIOS 未引导成功,切 OVMF 候选($A2B_OVMF_CODE)"
        # Keep the SeaBIOS serial tail as evidence: the OVMF retry reuses A2B_SERIAL2.
        cp -f "$A2B_SERIAL2" "$DRIVER_WORK/a2-boot-serial-seabios.log" 2>/dev/null || true
        a2b_qemu_stop
        if [ ! -f "$DRIVER_WORK/OVMF_VARS.fd" ]; then
            cp "$A2B_OVMF_VARS" "$DRIVER_WORK/OVMF_VARS.fd" 2>>"$DRIVER_LOG" || true
        fi
        if [ -f "$DRIVER_WORK/OVMF_VARS.fd" ]; then
            : > "$A2B_SERIAL2"
            qemu-system-x86_64 -machine q35,accel=kvm -cpu host -m "$DRIVER_MEM" -smp 2 \
                -nographic -boot c \
                -drive if=pflash,format=raw,unit=0,readonly=on,file="$A2B_OVMF_CODE" \
                -drive if=pflash,format=raw,unit=1,file="$DRIVER_WORK/OVMF_VARS.fd" \
                -drive file="$A2B_VDB",if=virtio,format=qcow2,snapshot=on \
                -netdev user,id=net0,hostfwd=tcp::$A2B_PORT2-:22 -device virtio-net,netdev=net0 \
                </dev/null >"$A2B_SERIAL2" 2>&1 &
            A2B_QEMU_PID=$!
            info "guest2 qemu pid=$A2B_QEMU_PID（OVMF）,串口 → $A2B_SERIAL2"
            if a2b_wait_login "$A2B_SERIAL2" "$DRIVER_BOOT_TIMEOUT"; then
                A2B_FIRMWARE="OVMF"
                ok "OVMF 路径引导到 login:"
            else
                info "OVMF 路径 ${DRIVER_BOOT_TIMEOUT}s 内未出现 login:,串口尾部 30 行:"
                tail -30 "$A2B_SERIAL2" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
                info "SeaBIOS 路径串口尾部 30 行:"
                tail -30 "$DRIVER_WORK/a2-boot-serial-seabios.log" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
            fi
        else
            warn "OVMF_VARS.fd 复制失败($A2B_OVMF_VARS),OVMF 路径未启动"
        fi
    fi
fi

if [ -n "$A2B_FIRMWARE" ]; then
    driver_verdict PASS "A2B-5 vdb 盘引导到 login:（固件=$A2B_FIRMWARE）"
else
    driver_verdict FAIL "A2B-5 vdb 盘未引导到 login:（串口尾部见上）"
fi

# ---- A2B-6 · SSH into guest2 and compare booted deployment -----------------
say "A2B-6 · SSH 进 guest2 并比对 booted 部署 commit 与 origin"
export SSH_ASKPASS="$DRIVER_WORK/askpass.sh" SSH_ASKPASS_REQUIRE=force DISPLAY=:0
A2B_SSH_OPTS=(-p "$A2B_PORT2" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
              -o ConnectTimeout=8 -o LogLevel=ERROR -o PreferredAuthentications=password -o PubkeyAuthentication=no)
a2b_ssh() { ssh "${A2B_SSH_OPTS[@]}" "${DRIVER_USER}@127.0.0.1" "$@" </dev/null; }
a2b_scp() { scp -P "$A2B_PORT2" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
                "$1" "${DRIVER_USER}@127.0.0.1:$2"; }

A2B_BOOTED_BEFORE=""
A2B_SSH_OK=0
A2B_SSH_WAIT=0
while [ "$A2B_SSH_WAIT" -lt "$DRIVER_BOOT_TIMEOUT" ]; do
    if a2b_ssh true >/dev/null 2>&1; then A2B_SSH_OK=1; break; fi
    a2b_qemu_alive "$A2B_QEMU_PID" || break
    sleep 3
    A2B_SSH_WAIT=$((A2B_SSH_WAIT + 3))
done
if [ "$A2B_SSH_OK" -ne 1 ]; then
    driver_verdict FAIL "A2B-6 guest2 SSH 不可达"
else
    info "guest2 SSH 可达(等待 ${A2B_SSH_WAIT}s)"
    # The runtime under test is the one inside the installed system, so its versions are
    # read here instead of being inferred from the image the host happened to have.
    A2B_G2_ENV="$(a2b_ssh "echo '--- bootc ---'; sudo bootc --version 2>&1; echo '--- podman ---'; sudo podman version 2>&1; echo '--- uname ---'; uname -a" 2>&1)"
    printf '%s\n' "$A2B_G2_ENV" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    A2B_BOOTED_OUT="$(a2b_ssh "sudo ostree admin status --sysroot=/sysroot 2>/dev/null | head -6; echo '---origin---'; sudo cat /sysroot/ostree/deploy/*/deploy/*.origin 2>/dev/null | head -4" 2>&1)"
    printf '%s\n' "$A2B_BOOTED_OUT" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    A2B_G2_COMMIT="$(printf '%s\n' "$A2B_BOOTED_OUT" | sed -n 's/^[[:space:]]*default \([0-9a-f]\{64\}\)\.0.*/\1/p' | head -1 | tr -d '\r')"
    A2B_G2_ORIGIN="$(printf '%s\n' "$A2B_BOOTED_OUT" | sed -n '/^---origin---$/,$p' | grep -m1 '^container-image-reference=' | tr -d '\r')"
    A2B_STATUS_JSON="$(a2b_ssh "sudo bootc status --format json 2>/dev/null" 2>&1)"
    A2B_BOOTED_BEFORE="$(json_get "$A2B_STATUS_JSON" "status.booted.image.imageDigest")"
    info "guest2 booted commit=${A2B_G2_COMMIT:-<空>} 期望=${A2B_VDB_COMMIT:-<空>}"
    info "guest2 booted origin=${A2B_G2_ORIGIN:-<空>} 期望=${A2B_VDB_ORIGIN:-<空>}"
    info "A2B_BOOTED_BEFORE=${A2B_BOOTED_BEFORE:-<空>}"
    if [ -n "$A2B_VDB_COMMIT" ] && [ "$A2B_G2_COMMIT" = "$A2B_VDB_COMMIT" ] \
        && [ -n "$A2B_VDB_ORIGIN" ] && [ "$A2B_G2_ORIGIN" = "$A2B_VDB_ORIGIN" ]; then
        driver_verdict PASS "A2B-6 guest2 booted 部署与 vdb 部署一致（commit=$A2B_G2_COMMIT）"
    else
        driver_verdict FAIL "A2B-6 guest2 booted 部署与 vdb 部署不一致（commit=${A2B_G2_COMMIT:-<空>} 期望=${A2B_VDB_COMMIT:-<空>}）"
    fi
fi

# ---- A2B-7/8/9 · bootc upgrade on guest2 -----------------------------------
# guest2 was booted from the installed disk, so its root podman storage has neither the base
# image nor the registry image. Ship both from the host the same way guest1 got them.
say "A2B-7 前置 · guest2 内本地 registry（同地址 127.0.0.1:$A2B_REG_PORT）"
A2B2_REG_NAME=a2b2-registry
A2B2_REG_VOL=a2b2-registry-data

# a2b2_registry_up -- start a local registry inside guest2 on port 5000; returns 1 on failure.
a2b2_registry_up() {
    local img="" c regtar
    for c in "${A2B_REG_CANDIDATES[@]}"; do
        a2b_ssh "sudo podman image exists '$c'" >/dev/null 2>&1 && { img="$c"; break; }
    done
    if [ -z "$img" ]; then
        for c in "${A2B_REG_CANDIDATES[@]}"; do
            regtar="$DRIVER_WORK/a2b-registry-$(printf '%s' "$c" | tr '/:' '__').tar"
            if [ ! -s "$regtar" ]; then
                podman image exists "$c" >/dev/null 2>&1 || \
                    net_retry "$NET_PULL_TIMEOUT" "$NET_PULL_ATTEMPTS" \
                        podman pull --retry 3 --retry-delay 5s "$c" >>"$DRIVER_LOG" 2>&1 || continue
                rm -f "$regtar.part"
                net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
                    podman save --format oci-archive -o "$regtar.part" "$c" >>"$DRIVER_LOG" 2>&1 || continue
                mv -f "$regtar.part" "$regtar"
            fi
            a2b_scp "$regtar" /home/verify/a2b2-registry.tar >>"$DRIVER_LOG" 2>&1 || continue
            a2b_ssh "sudo podman load -i /home/verify/a2b2-registry.tar; sudo rm -f /home/verify/a2b2-registry.tar" >/dev/null 2>&1 || continue
            a2b_ssh "sudo podman image exists '$c'" >/dev/null 2>&1 && { img="$c"; break; }
        done
    fi
    [ -n "$img" ] || { warn "guest2 内拿不到 registry 镜像(候选: ${A2B_REG_CANDIDATES[*]})"; return 1; }
    a2b_ssh "sudo podman rm -f $A2B2_REG_NAME >/dev/null 2>&1; sudo podman run -d --name $A2B2_REG_NAME -p $A2B_REG_PORT:$A2B_REG_PORT -v $A2B2_REG_VOL:/var/lib/registry '$img'" >/dev/null 2>&1 || return 1
    local i=0 probe_out="" probe_rc=1
    while [ "$i" -lt 90 ]; do
        probe_out="$(a2b_ssh "sudo podman exec $A2B2_REG_NAME wget -q -O- http://127.0.0.1:$A2B_REG_PORT/v2/ 2>&1")"
        probe_rc=$?
        if [ "$probe_rc" -eq 0 ]; then
            printf '      [guest2 registry /v2/ 探测] wget 退出码=%s 响应体=%s\n' "$probe_rc" "$(printf '%s' "$probe_out" | tr -d '\r' | head -c 200)" | tee -a "$DRIVER_LOG"
            return 0
        fi
        sleep 2; i=$((i+2))
    done
    return 1
}

if a2b2_registry_up \
    && a2b_ssh "sudo mkdir -p /etc/containers/registries.conf.d && printf '[[registry]]\nlocation = \"127.0.0.1:$A2B_REG_PORT\"\ninsecure = true\n' | sudo tee /etc/containers/registries.conf.d/999-a2-boot.conf >/dev/null" >/dev/null 2>&1; then
    a2b_ssh "cat /etc/containers/registries.conf.d/999-a2-boot.conf" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    ok "guest2 本地 registry 就绪(127.0.0.1:$A2B_REG_PORT)"
else
    driver_verdict FAIL "A2B-7 前置不成立: guest2 内 registry 或 registries.conf 未就绪(127.0.0.1:$A2B_REG_PORT)"
    a2b_qemu_stop
    a2b_exit
fi

say "A2B-7/8/9 前置 · 基底镜像进 guest2，派生新 digest 推到 $A2B_REF"
if [ ! -s "$SRC_TAR" ]; then driver_oci_archive "$DRIVER_IMAGE_BASE" "$SRC_TAR"; fi
if ! a2b_scp "$SRC_TAR" /home/verify/a2b-source.tar >>"$DRIVER_LOG" 2>&1; then
    driver_verdict FAIL "A2B-7 前置不成立: 源镜像归档送进 guest2 失败"
    a2b_qemu_stop
    a2b_exit
fi
A2B_G2_LOAD="$(a2b_ssh "sudo podman load -i /home/verify/a2b-source.tar 2>&1; sudo rm -f /home/verify/a2b-source.tar" 2>&1)"
printf '%s\n' "$A2B_G2_LOAD" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
# The registry image from Step 1 is also in podman images; exclude it so the base ref is read verbatim.
A2B_G2_BASE="$(a2b_ssh "sudo podman images --format '{{.Repository}}:{{.Tag}}' | grep -v '<none>' | grep -v 'registry' | head -1" 2>&1 | tr -d '\r')"
info "guest2 本地 base 镜像: ${A2B_G2_BASE:-<空>}"
if [ -z "$A2B_G2_BASE" ] || ! printf '%s' "$A2B_G2_LOAD" | grep -q 'Loaded image'; then
    driver_verdict FAIL "A2B-7 前置不成立: 源镜像 load 进 guest2 失败(base=${A2B_G2_BASE:-<空>})"
    a2b_qemu_stop
    a2b_exit
fi
STAMP="$(date +%s)"
A2B_BUILD_OUT="$(a2b_ssh "printf 'FROM %s\nLABEL daedalus.a2=\"bump=%s\"\nRUN printf %%s %s > /etc/daedalus-a2-bump\n' '$A2B_G2_BASE' '$STAMP' '$STAMP' > /tmp/a2b-bump.Containerfile \
  && sudo podman build --security-opt label=disable -t '$A2B_REF' -f /tmp/a2b-bump.Containerfile /tmp 2>&1 | tail -4 \
  && sudo podman push --tls-verify=false '$A2B_REF' 2>&1 | tail -3" 2>&1)"
printf '%s\n' "$A2B_BUILD_OUT" | sed 's/^/      /' | tee -a "$DRIVER_LOG"

# ---- A2B-7 · bootc upgrade --check on guest2 -------------------------------
say "A2B-7 · guest2 bootc upgrade --check"
A2B_CHK="$(a2b_ssh "sudo timeout 300 bootc upgrade --check 2>&1; echo RC=\$?" 2>&1)"
printf '%s\n' "$A2B_CHK" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
A2B_CHK_RC="$(printf '%s\n' "$A2B_CHK" | sed -n 's/^RC=//p' | tail -1 | tr -d '\r')"
if [ "${A2B_CHK_RC:-1}" = "0" ] && ! printf '%s' "$A2B_CHK" | grep -qiE 'no updates? available|up to date|already (up to date|current)'; then
    driver_verdict PASS "A2B-7 guest2 bootc upgrade --check 报有更新(rc=$A2B_CHK_RC)"
else
    driver_verdict FAIL "A2B-7 guest2 bootc upgrade --check 没报有更新(rc=${A2B_CHK_RC:-?}): $(printf '%s\n' "$A2B_CHK" | tail -2 | tr '\n' ' ')"
fi

# ---- A2B-8 · bootc upgrade and staged digest --------------------------------
say "A2B-8 · guest2 bootc upgrade 并读 staged digest"
A2B_PRE_STATUS="$(a2b_ssh 'sudo bootc status --format json 2>/dev/null' 2>&1)"
A2B_PRE_DIG="$(json_get "$A2B_PRE_STATUS" 'status.booted.image.imageDigest')"
info "upgrade 前 booted digest=${A2B_PRE_DIG:-<空>}（A2B-6 记的=${A2B_BOOTED_BEFORE:-<空>}）"
if [ -n "$A2B_PRE_DIG" ] && [ -n "$A2B_BOOTED_BEFORE" ] && [ "$A2B_PRE_DIG" != "$A2B_BOOTED_BEFORE" ]; then
    warn "guest2 booted digest 与 A2B-6 记录不同（可能重启过）"
fi
A2B_UP="$(a2b_ssh "sudo timeout 1500 bootc upgrade 2>&1; echo RC=\$?" 2>&1)"
printf '%s\n' "$A2B_UP" | tail -12 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
A2B_UP_RC="$(printf '%s\n' "$A2B_UP" | sed -n 's/^RC=//p' | tail -1 | tr -d '\r')"
A2B_STATUS_AFTER="$(a2b_ssh 'sudo bootc status --format json 2>/dev/null' 2>&1)"
A2B_DIG_STAGED="$(json_get "$A2B_STATUS_AFTER" 'status.staged.image.imageDigest')"
info "A2B-8 upgrade rc=${A2B_UP_RC:-?} staged digest=${A2B_DIG_STAGED:-<空>}"
if [ "${A2B_UP_RC:-1}" = "0" ] && [ -n "$A2B_DIG_STAGED" ]; then
    driver_verdict PASS "A2B-8 guest2 bootc upgrade rc=0 且 staged digest=$A2B_DIG_STAGED"
else
    driver_verdict FAIL "A2B-8 guest2 bootc upgrade 未成功(rc=${A2B_UP_RC:-?},staged digest=${A2B_DIG_STAGED:-<空>})"
fi

# ---- A2B-9 · reboot and compare booted digest / ref / marker ---------------
say "A2B-9 · guest2 reboot 后比对 booted digest / ref / marker"
# a2b_reboot_and_wait <old boot_id> <seconds> -- same qemu process (no -no-reboot): wait for
# SSH to return and the boot_id to change; prints the new boot_id.
a2b_reboot_and_wait() {
    local old="$1" timeout="$2" t=0 b
    while [ "$t" -lt "$timeout" ]; do
        if a2b_ssh true >/dev/null 2>&1; then
            b="$(a2b_ssh 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | tr -d '\r')"
            [ -n "$b" ] && [ "$b" != "$old" ] && { printf '%s' "$b"; return 0; }
        fi
        a2b_qemu_alive "$A2B_QEMU_PID" || return 1
        sleep 3; t=$((t + 3))
    done
    return 1
}

A2B_OLD_BOOT="$(a2b_ssh 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | tr -d '\r')"
a2b_ssh "sudo systemctl reboot" >/dev/null 2>&1 || true
A2B_NEW_BOOT="$(a2b_reboot_and_wait "$A2B_OLD_BOOT" "$DRIVER_BOOT_TIMEOUT" || true)"
info "guest2 重启前 boot_id=${A2B_OLD_BOOT:-<空>} 重启后=${A2B_NEW_BOOT:-<超时>}"
A2B_STATUS_FINAL="$(a2b_ssh 'sudo bootc status --format json 2>/dev/null' 2>&1)"
A2B_DIG_FINAL="$(json_get "$A2B_STATUS_FINAL" 'status.booted.image.imageDigest')"
A2B_REF_FINAL="$(json_get "$A2B_STATUS_FINAL" 'status.booted.image.image')"
A2B_BUMP_LIVE="$(a2b_ssh 'cat /etc/daedalus-a2-bump 2>/dev/null' 2>&1 | tr -d '\r\n')"
# 1.16.13 sometimes leaves status.booted.image.image on the old ref; the deployment .origin
# carries the real container-image-reference and is the fallback check for the same ref.
A2B_ORIGIN_FINAL="$(a2b_ssh "sudo cat /sysroot/ostree/deploy/*/deploy/*.origin 2>/dev/null | grep -m1 '^container-image-reference='" 2>&1 | tr -d '\r\n')"
info "重启后 booted digest=${A2B_DIG_FINAL:-<空>} ref=${A2B_REF_FINAL:-<空>} marker=${A2B_BUMP_LIVE:-<空>}"
info "重启后 origin=${A2B_ORIGIN_FINAL:-<空>}"
A2B_REF_OK=0
if [ "${A2B_REF_FINAL%%@*}" = "$A2B_REF" ] \
    || [ "$A2B_ORIGIN_FINAL" = "container-image-reference=ostree-unverified-registry:$A2B_REF" ]; then
    A2B_REF_OK=1
fi
if [ -n "$A2B_DIG_FINAL" ] && [ "$A2B_DIG_FINAL" != "$A2B_BOOTED_BEFORE" ] \
    && [ "$A2B_REF_OK" = "1" ] && [ "$A2B_BUMP_LIVE" = "$STAMP" ]; then
    driver_verdict PASS "A2B-9 重启后 booted digest ${A2B_BOOTED_BEFORE:-?} → $A2B_DIG_FINAL, ref=$A2B_REF, marker=$A2B_BUMP_LIVE"
else
    driver_verdict FAIL "A2B-9 重启后不满足三条(digest=${A2B_DIG_FINAL:-<空>} 期望非空且≠${A2B_BOOTED_BEFORE:-<空>}, ref=${A2B_REF_FINAL:-<空>} origin=${A2B_ORIGIN_FINAL:-<空>} 期望=$A2B_REF, marker=${A2B_BUMP_LIVE:-<空>} 期望=$STAMP)"
fi

# ---- guest2 teardown -------------------------------------------------------
say "guest2 收尾 · 关 qemu"
a2b_qemu_stop
a2b_exit