#!/usr/bin/env bash
#
# provision-kvm-hosts.sh -- idempotently bring up six heterogeneous managed hosts on a KVM host
# (vmu/vmd/vmc/vma/vmr/vmr10) and pre-seed **shared PKI** and agent config into each guest.
# Six hosts = three heterogeneous (Ubuntu/Debian/CentOS) + one AlmaLinux 9 (vma) + one RHEL 9 (vmr)
#        + one RHEL 10 (vmr10).
# vma is a **temporary verification host** for the RHEL 9 row (memory sized to its >=2 GB acceptance bar);
# vmr is the real RHEL 9 host and vmr10 the real RHEL 10 host (images pre-provisioned by hand, see GUEST_IMAGE_URL).
#
# Three invariants that must not break (read before editing this script):
#   - all six guests share **one CA**: an agent bootstraps its own CA under ca_path/ca_key_path on
#     first start, while the control plane holds a single client certificate for every node in a
#     Plan -- with one CA per host no plan submit completes the handshake. Lay the same CA plus each
#     host's issued server cert into /etc/daedalus-agent/tls/ before the agent install (the agent
#     self-bootstraps only while CertPath is missing, so laying it down stops the bootstrap).
#   - the server cert SAN must contain DNS:localhost: the control plane dials 127.0.0.1:<agentport>
#     from the host, and TLS verification takes the host part as the ServerName.
#   - vmc deliberately gets no rsync / btrfs: it must report SNAPSHOT_CAPABILITY_NONE and serve as
#     the "no rollback point" leg (vmc only; vma/vmr get rsync, btrfs/snapper stay for later hosts).
#
# Usage:
#   tests/fleet/provision-kvm-hosts.sh --up                    (default) idempotently bring up six guests
#   tests/fleet/provision-kvm-hosts.sh --status                print each guest's state
#   tests/fleet/provision-kvm-hosts.sh --destroy [--purge-images]
#   tests/fleet/provision-kvm-hosts.sh --selftest              local dry run (no ssh / no KVM / no network)
#
# Environment variables:
#   DAEDALUS_KVM_HOST  ssh alias of the KVM host (default Masterwet_Server)
#   DAEDALUS_KVM_DIR   working directory name under the host's $HOME (default daedalus-fleet-kvm)
#
# Exit codes: 0 all succeeded; non-zero means some step failed (printed per line, see the ERR clue).

set -euo pipefail

# A real-machine driver fears "silent abort": under set -e any unexpected failure ends the run with a partial log.
trap 'echo "provision-kvm-hosts: 意外失败(exit=$?),用 bash -x 重跑定位" >&2' ERR

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SELF="$ROOT/tests/fleet/provision-kvm-hosts.sh"

KVM_HOST="${DAEDALUS_KVM_HOST:-Masterwet_Server}"
FLEET_DIR_NAME="${DAEDALUS_KVM_DIR:-daedalus-fleet-kvm}"
SSH="${DAEDALUS_SSH:-ssh}"

pass=0
fail=0

# ================================================================ shared lib ====
#
# The code below is **one shared copy for local and remote** (the remote program is assembled
# and uploaded locally), so --selftest asserts the logic that runs for real; no two implementations.

SHARED_LIB=$(cat <<'SHARED_EOF'
# --- output helpers (the remote program uses them too, so they must live in the shared lib) ------------
#
# pass/fail are initialised by the local script; the remote program does not count, it only prints.
pass=${pass:-0}
fail=${fail:-0}
ok()   { echo "  ok   - $*"; pass=$((pass + 1)); }
bad()  { echo "  FAIL - $*" >&2; fail=$((fail + 1)); }
step() { echo; echo "== $*"; }

# --- the six guests' fact table ------------------------------------------------------------
# Three heterogeneous (Ubuntu / Debian / CentOS) + one AlmaLinux 9 (vma) + one RHEL 9 (vmr)
# + one RHEL 10 (vmr10).
# vma is the temporary verification host for the RHEL 9 row; vmr / vmr10 are the real RHEL 9 / 10
# (images must be pre-provisioned by hand, see GUEST_IMAGE_URL).

GUEST_NAMES=(vmu vmd vmc vma vmr vmr10)
GUEST_FAMILY=(ubuntu debian centos almalinux rhel rhel)
GUEST_AGENT_ID=(e2e-u24 e2e-d12 e2e-c9 e2e-a9 e2e-r99 e2e-r103)
GUEST_IMAGE=(
  noble-server-cloudimg-amd64.img
  debian-12-genericcloud-amd64.qcow2
  CentOS-Stream-GenericCloud-9-latest.x86_64.qcow2
  # The Alma directory has no -latest alias (measured), so pin a dated version; bump it here.
  AlmaLinux-9-GenericCloud-9.8-20261112.x86_64.qcow2
  # RHEL 9.9 KVM Guest Image: Red Hat developer subscription download, must be placed into images/ by hand.
  rhel-9.9-x86_64-kvm.qcow2
  # RHEL 10.3 KVM Guest Image: same, pre-provisioned by hand; the rhel 10 row has long lacked host evidence.
  rhel-10.3-x86_64-kvm.qcow2
)
GUEST_IMAGE_URL=(
  https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
  https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2
  https://cloud.centos.org/centos/9-stream/x86_64/images/CentOS-Stream-GenericCloud-9-latest.x86_64.qcow2
  https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/AlmaLinux-9-GenericCloud-9.8-20261112.x86_64.qcow2
  # Sentinel: Red Hat's download links carry expiring _auth_ signatures and cannot be committed; no URL
  # here, fleet_remote_images special-cases it as "do not download", and a missing image fails loudly.
  PREINSTALLED
  PREINSTALLED
)
GUEST_SSH_PORT=(9501 9502 9503 9504 9505 9506)
GUEST_AGENT_PORT=(9471 9472 9473 9474 9475 9476)

GUEST_USER="daedalus"          # built-in guest account (created by cloud-init)
# Host memory is limited and already loaded: 1G each for the first three is enough for apt/dnf and one
# static agent; vma / vmr / vmr10 are the RHEL rows whose acceptance bar requires >=2 GB, so 2048 each.
GUEST_MEM_MB=(1024 1024 1024 2048 2048 2048)
GUEST_CPUS=2
GUEST_DISK_SIZE=12G
GUEST_AGENT_LISTEN=9443        # agent listen port inside the guest

FLEET_SSH_BEGIN="# BEGIN daedalus-fleet-kvm (managed by tests/fleet/provision-kvm-hosts.sh)"
FLEET_SSH_END="# END daedalus-fleet-kvm"

# fleet_guest_rhel_major <index>: RHEL major version (9 / 10) from the image file name.
# The package source for an unsubscribed host must point at the same-generation AlmaLinux -- pointing
# RHEL 10 at an Alma 9 source installs wrong-version dependencies, so a failure errors out and never guesses.
fleet_guest_rhel_major() {
    local i="$1" img major
    img="${GUEST_IMAGE[i]}"
    case "$img" in
        rhel-*) major="${img#rhel-}"; major="${major%%.*}" ;;
        *) return 1 ;;
    esac
    case "$major" in
        ''|*[!0-9]*) return 1 ;;
    esac
    printf '%s' "$major"
}

# fleet_layout_validate: static self-check of ports / names / images. Any conflict returns 1.
fleet_layout_validate() {
    local rc=0 i j n col cnt
    n=${#GUEST_NAMES[@]}
    [ "$n" -gt 0 ] || { echo "guest 事实表为空" >&2; rc=1; }
    # Every fact column length must equal GUEST_NAMES: a short column shifts indices (ports cross-wired, images mismatched).
    for col in GUEST_FAMILY GUEST_AGENT_ID GUEST_IMAGE GUEST_IMAGE_URL \
               GUEST_SSH_PORT GUEST_AGENT_PORT GUEST_MEM_MB; do
        eval "cnt=\${#$col[@]}"
        [ "$cnt" -eq "$n" ] || {
            echo "$col 有 $cnt 项,应与 GUEST_NAMES 的 $n 项一致" >&2; rc=1; }
    done
    for ((i = 0; i < n; i++)); do
        [ -n "${GUEST_NAMES[i]}" ]     || { echo "第 $i 台缺名字" >&2; rc=1; }
        [ -n "${GUEST_AGENT_ID[i]}" ]  || { echo "${GUEST_NAMES[i]} 缺 agent_id" >&2; rc=1; }
        [ -n "${GUEST_IMAGE[i]}" ]     || { echo "${GUEST_NAMES[i]} 缺基础镜像名" >&2; rc=1; }
        [ -n "${GUEST_IMAGE_URL[i]}" ] || { echo "${GUEST_NAMES[i]} 缺基础镜像 URL" >&2; rc=1; }
        # memory must be given per host (array) and be positive
        case "${GUEST_MEM_MB[i]}" in
            ''|*[!0-9]*) echo "${GUEST_NAMES[i]} 内存非数字:${GUEST_MEM_MB[i]}" >&2; rc=1 ;;
            *) [ "${GUEST_MEM_MB[i]}" -gt 0 ] || {
                    echo "${GUEST_NAMES[i]} 内存非正数:${GUEST_MEM_MB[i]}" >&2; rc=1; } ;;
        esac
        for p in "${GUEST_SSH_PORT[i]}" "${GUEST_AGENT_PORT[i]}"; do
            case "$p" in
                ''|*[!0-9]*) echo "${GUEST_NAMES[i]} 端口非数字:$p" >&2; rc=1 ;;
                *) [ "$p" -ge 1024 ] && [ "$p" -le 65535 ] || {
                        echo "${GUEST_NAMES[i]} 端口越界:$p" >&2; rc=1; } ;;
            esac
        done
        # a host's ssh forward port and agent forward port must differ
        [ "${GUEST_SSH_PORT[i]}" != "${GUEST_AGENT_PORT[i]}" ] || {
            echo "${GUEST_NAMES[i]} 的 ssh 与 agent 端口相同:${GUEST_SSH_PORT[i]}" >&2; rc=1; }
    done
    # names / agent_id / ports pairwise distinct
    for ((i = 0; i < n; i++)); do
        for ((j = i + 1; j < n; j++)); do
            [ "${GUEST_NAMES[i]}" != "${GUEST_NAMES[j]}" ] || { echo "名字重复:${GUEST_NAMES[i]}" >&2; rc=1; }
            [ "${GUEST_AGENT_ID[i]}" != "${GUEST_AGENT_ID[j]}" ] || { echo "agent_id 重复:${GUEST_AGENT_ID[i]}" >&2; rc=1; }
            [ "${GUEST_SSH_PORT[i]}" != "${GUEST_SSH_PORT[j]}" ] || { echo "ssh 端口重复:${GUEST_SSH_PORT[i]}" >&2; rc=1; }
            [ "${GUEST_AGENT_PORT[i]}" != "${GUEST_AGENT_PORT[j]}" ] || { echo "agent 端口重复:${GUEST_AGENT_PORT[i]}" >&2; rc=1; }
            [ "${GUEST_SSH_PORT[i]}" != "${GUEST_AGENT_PORT[j]}" ] || { echo "ssh 端口撞 agent 端口:${GUEST_SSH_PORT[i]}" >&2; rc=1; }
            [ "${GUEST_AGENT_PORT[i]}" != "${GUEST_SSH_PORT[j]}" ] || { echo "agent 端口撞 ssh 端口:${GUEST_AGENT_PORT[i]}" >&2; rc=1; }
        done
    done
    return $rc
}

# fleet_render_user_data <index> <ssh public key>: cloud-init user-data.
fleet_render_user_data() {
    local i="$1" pubkey="$2" name groups pkgs
    name="${GUEST_NAMES[i]}"
    case "${GUEST_FAMILY[i]}" in
        almalinux|centos|rhel)
            groups="wheel"
            case "${GUEST_FAMILY[i]}" in
                centos|almalinux)
                    # Minimal CentOS / AlmaLinux cloud images may not ship sudo, and all our file
                    # placement and package installs rely on sudo, so let cloud-init install sudo at boot.
                    pkgs="packages: [sudo]"
                    ;;
                rhel)
                    # RHEL cloud images ship sudo, and dnf installs fail without a subscription,
                    # so only add the wheel group and write no packages (avoids booting stuck on installing sudo).
                    pkgs=""
                    ;;
            esac
            ;;
        *)
            groups="sudo"
            pkgs=""
            ;;
    esac
    cat <<EOF
#cloud-config
hostname: $name
manage_etc_hosts: true
users:
  - name: $GUEST_USER
    gecos: Daedalus fleet guest
    shell: /bin/bash
    groups: [$groups]
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: true
    ssh_authorized_keys:
      - $pubkey
ssh_pwauth: false
disable_root: true
package_update: false
package_upgrade: false
$pkgs
growpart:
  mode: auto
  devices: ['/']
resize_rootfs: true
runcmd:
  - [ sh, -c, "echo provisioned-by=daedalus-fleet-kvm > /etc/daedalus-fleet-provisioned" ]
EOF
}

# fleet_render_meta_data <index>: cloud-init meta-data.
fleet_render_meta_data() {
    local i="$1" name
    name="${GUEST_NAMES[i]}"
    cat <<EOF
instance-id: $name-001
local-hostname: $name
EOF
}

# fleet_render_agent_config <index>: the /etc/daedalus-agent/config.yaml laid into the guest.
fleet_render_agent_config() {
    local i="$1" aid
    aid="${GUEST_AGENT_ID[i]}"
    cat <<EOF
# Pre-seeded by tests/fleet/provision-kvm-hosts.sh; do not edit by hand.
# All four TLS paths must be non-empty, otherwise the agent degrades mTLS to "off" (see agent main.go).
agent_id: $aid
# The control plane runs on the KVM host; in slirp user-mode networking the host address is 10.0.2.2.
control_plane_addr: https://10.0.2.2:7443
cert_path: /etc/daedalus-agent/tls/agent.pem
key_path: /etc/daedalus-agent/tls/agent.key
ca_path: /etc/daedalus-agent/tls/ca.pem
# The shared CA private key stays on the host and is never laid into the guest: the pre-seeded server
# certs are valid for 10 years and so never trigger the agent's rotation path (rotation needs ca.key).
ca_key_path: /etc/daedalus-agent/tls/ca.key
data_dir: /var/lib/daedalus-agent
audit_dir: /var/log/daedalus-agent
EOF
}

# fleet_render_ssh_config_block <host HOME> <absolute key path>: the marker block written into the host's
# ~/.ssh/config. Put it **first**: ssh takes the first matching value per parameter, so a user's own
# `Host *` block ahead of it would swallow our User/IdentityFile.
fleet_render_ssh_config_block() {
    local home="$1" key="$2" i n
    n=${#GUEST_NAMES[@]}
    printf '%s\n' "$FLEET_SSH_BEGIN"
    for ((i = 0; i < n; i++)); do
        cat <<EOF
Host ${GUEST_NAMES[i]}
    HostName 127.0.0.1
    Port ${GUEST_SSH_PORT[i]}
    User $GUEST_USER
    IdentityFile $key
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
    UserKnownHostsFile $home/$FLEET_DIR_NAME/known_hosts
    LogLevel ERROR
EOF
    done
    printf '%s\n' "$FLEET_SSH_END"
}

# fleet_upsert_ssh_config <target file> <marker block file>: idempotently write the marker block into
# the target file (replace the whole block if present, keep the content verbatim). The block stays first.
fleet_upsert_ssh_config() {
    local target="$1" blockfile="$2" tmp body
    tmp="$(mktemp)"
    body="$(mktemp)"
    if [ -f "$target" ]; then
        awk -v b="$FLEET_SSH_BEGIN" -v e="$FLEET_SSH_END" '
            $0 == b { skip = 1; next }
            $0 == e { skip = 0; next }
            !skip { print }
        ' "$target" > "$body"
    else
        : > "$body"
    fi
    {
        cat "$blockfile"
        cat "$body"
    } > "$tmp"
    if [ -f "$target" ]; then
        chmod --reference="$target" "$tmp" 2>/dev/null || chmod 600 "$tmp"
    else
        chmod 600 "$tmp"
    fi
    mv "$tmp" "$target"
    rm -f "$body"
}

# fleet_remove_ssh_config_block <target file>: remove the marker block (used on destroy).
fleet_remove_ssh_config_block() {
    local target="$1" tmp body
    [ -f "$target" ] || return 0
    tmp="$(mktemp)"
    body="$(mktemp)"
    awk -v b="$FLEET_SSH_BEGIN" -v e="$FLEET_SSH_END" '
        $0 == b { skip = 1; next }
        $0 == e { skip = 0; next }
        !skip { print }
    ' "$target" > "$body"
    cat "$body" > "$tmp"
    chmod --reference="$target" "$tmp" 2>/dev/null || chmod 600 "$tmp"
    mv "$tmp" "$target"
    rm -f "$body"
}

# fleet_remote_pkg_retry <guest> <label> <remote command>: the package manager gets its lock grabbed by
# the cloud image's apt-daily / unattended-upgrades / dnf-makecache, and `cloud-init status --wait` does
# not wait for those timers; waiting and retrying here turns "locked right after boot" into a normal
# path instead of a failure. It lives in the shared layer so the selftest can verify "failure is not swallowed as success".
fleet_remote_pkg_retry() {
    local name="$1" label="$2" cmd="$3" attempt=1 max=8 out=""
    while :; do
        if out="$(fleet_remote_ssh "$name" "$cmd" 2>&1)"; then
            return 0
        fi
        if [ "$attempt" -ge "$max" ]; then
            echo "  FAIL - $name:$label 失败(已重试 $attempt 次);原文:" >&2
            printf '%s\n' "$out" | sed 's/^/         /' >&2
            return 1
        fi
        echo "  ..   - $name:$label 撞锁/失败,第 $attempt 次重试前等 15s"
        sleep 15
        attempt=$((attempt + 1))
    done
}

fleet_remote_guest_prep_needed() {
    # Returns 0 only when this guest was "never prepped" or "the target state is broken".
    #
    # State alone is not enough: Ubuntu cloud images ship rsync, so a state-only check would always
    # skip `apt-get update`, and the image index is a factory snapshot (later installs hit "no
    # candidate version"). The marker is written only after prep really succeeded, so a failure is
    # not swallowed as "prepped"; it lives in vms/<guest>/, rebuilt with the guest, so it disappears.
    local i="$1" name marker
    name="${GUEST_NAMES[i]}"
    marker="${FLEET_WORK:-$HOME/$FLEET_DIR_NAME}/vms/$name/.prepped"
    [ -f "$marker" ] || return 0
    case "${GUEST_FAMILY[i]}" in
        ubuntu|debian)
            fleet_remote_ssh "$name" 'command -v rsync >/dev/null 2>&1' && return 1
            return 0
            ;;
        almalinux|rhel)
            # vma / vmr need rsync (= rsync rollback point); btrfs/snapper are left for later standalone hosts.
            fleet_remote_ssh "$name" 'command -v rsync >/dev/null 2>&1' && return 1
            return 0
            ;;
        centos)
            fleet_remote_ssh "$name" \
                '! rpm -q rsync >/dev/null 2>&1 && ! rpm -q btrfs-progs >/dev/null 2>&1' && return 1
            return 0
            ;;
    esac
    return 0
}

# fleet_render_qemu_args <index> <guest dir>: the qemu command line.
# Encoding convention: **one argv element per line** (not one "option+value" per line) -- "-name" and
# "vmu" must be on two lines, otherwise qemu treats "-name vmu" as an unknown option and refuses to
# start. User-mode network + hostfwd: host 127.0.0.1:<sshport> -> guest:22, <agentport> -> guest:9443.
fleet_render_qemu_args() {
    local i="$1" d="$2" name sp ap mem
    name="${GUEST_NAMES[i]}"; sp="${GUEST_SSH_PORT[i]}"; ap="${GUEST_AGENT_PORT[i]}"
    mem="${GUEST_MEM_MB[i]}"
    cat <<EOF
-name
$name
-machine
pc,accel=kvm
-cpu
host
-m
$mem
-smp
$GUEST_CPUS
-drive
file=$d/overlay.qcow2,if=virtio,format=qcow2
-drive
file=$d/seed.iso,media=cdrom,readonly=on
-netdev
user,id=net0,hostfwd=tcp:127.0.0.1:$sp-:22,hostfwd=tcp:127.0.0.1:$ap-:$GUEST_AGENT_LISTEN
-device
virtio-net-pci,netdev=net0
-display
none
-monitor
none
-serial
file:$d/console.log
-pidfile
$d/qemu.pid
-daemonize
EOF
}

# fleet_render_ssh_config_file <host HOME> <absolute key path>: the ssh_config used inside the script
# (same source as the marker block in ~/.ssh/config, but isolated from the user's own config).
fleet_render_ssh_config_file() {
    local home="$1" key="$2" i n
    n=${#GUEST_NAMES[@]}
    for ((i = 0; i < n; i++)); do
        cat <<EOF
Host ${GUEST_NAMES[i]}
    HostName 127.0.0.1
    Port ${GUEST_SSH_PORT[i]}
    User $GUEST_USER
    IdentityFile $key
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
    UserKnownHostsFile $home/$FLEET_DIR_NAME/known_hosts
    LogLevel ERROR
EOF
    done
}
SHARED_EOF
)

eval "$SHARED_LIB"

# ================================================================ remote lib ====
#
# The remote program runs on the KVM host (all resources live there), assembled and uploaded by this script.

REMOTE_LIB=$(cat <<'REMOTE_EOF'
FLEET_WORK="${HOME}/${FLEET_DIR_NAME}"

fleet_remote_preflight() {
    local missing=0 t
    for t in qemu-system-x86_64 qemu-img cloud-localds openssl curl sha256sum awk ssh-keygen; do
        command -v "$t" >/dev/null 2>&1 || { echo "宿主缺 $t" >&2; missing=1; }
    done
    [ "$missing" -eq 0 ] || return 1
    if [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
        echo "宿主 /dev/kvm 不可读写(需要 KVM 加速)" >&2
        return 1
    fi
    return 0
}

fleet_remote_layout() {
    mkdir -p "$FLEET_WORK" "$FLEET_WORK/images" "$FLEET_WORK/pki" \
             "$FLEET_WORK/keys" "$FLEET_WORK/vms"
}

fleet_remote_images() {
    local i name url img sz
    for i in "${!GUEST_NAMES[@]}"; do
        name="${GUEST_NAMES[i]}"; url="${GUEST_IMAGE_URL[i]}"
        img="$FLEET_WORK/images/${GUEST_IMAGE[i]}"
        if [ -s "$img" ] && qemu-img info "$img" >/dev/null 2>&1; then
            sz="$(du -h "$img" | cut -f1)"
            echo "  ok   - $name 基础镜像已有($img,$sz)"
            continue
        fi
        # Sentinel: PREINSTALLED means "no URL in the repo" (signed links expire); this image can only be
        # pre-provisioned by hand. A missing file must fail loudly -- else qemu-img create starts on an empty backing.
        if [ "$url" = "PREINSTALLED" ]; then
            echo "  FAIL - $name 基础镜像缺失:$img" >&2
            echo "         rhel 镜像需人工预置到 images/(Red Hat 开发者订阅的 KVM Guest Image)" >&2
            return 1
        fi
        echo "  ..   - $name 基础镜像下载中:$url"
        if ! curl -fL --retry 3 --retry-delay 5 --connect-timeout 20 \
             -o "$img.part" "$url"; then
            echo "  FAIL - $name 基础镜像下载失败:$url" >&2
            rm -f "$img.part"
            return 1
        fi
        mv "$img.part" "$img"
        sz="$(du -h "$img" | cut -f1)"
        echo "  ok   - $name 基础镜像就绪($img,$sz)"
    done
}

fleet_remote_keys() {
    local k="$FLEET_WORK/keys/id_ed25519"
    if [ ! -s "$k" ]; then
        ssh-keygen -q -t ed25519 -N "" -C "daedalus-fleet-kvm" -f "$k"
    fi
    chmod 600 "$k"
    chmod 644 "$k.pub"
}

fleet_remote_pki() {
    local p="$FLEET_WORK/pki" i name ext
    mkdir -p "$p"
    if [ ! -s "$p/ca.pem" ] || [ ! -s "$p/ca.key" ]; then
        openssl req -x509 -newkey rsa:4096 -nodes -keyout "$p/ca.key" -out "$p/ca.pem" \
            -days 3650 -subj "/O=Daedalusys/CN=daedalus-fleet-e2e-ca" \
            -addext "basicConstraints=critical,CA:TRUE" \
            -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1
        chmod 600 "$p/ca.key"
        echo "  ok   - 共享 CA 已生成:$p/ca.pem"
    else
        echo "  ok   - 共享 CA 复用:$p/ca.pem"
    fi
    for i in "${!GUEST_NAMES[@]}"; do
        name="${GUEST_NAMES[i]}"
        if [ -s "$p/$name.pem" ] && [ -s "$p/$name.key" ]; then
            echo "  ok   - $name server 证书复用:$p/$name.pem"
            continue
        fi
        openssl req -new -newkey rsa:2048 -nodes -keyout "$p/$name.key" \
            -out "$p/$name.csr" -subj "/O=Daedalusys/CN=$name" >/dev/null 2>&1
        ext="$p/$name.ext"
        cat > "$ext" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:localhost,IP:127.0.0.1
EOF
        openssl x509 -req -in "$p/$name.csr" -CA "$p/ca.pem" -CAkey "$p/ca.key" \
            -CAcreateserial -out "$p/$name.pem" -days 3650 -sha256 -extfile "$ext" \
            >/dev/null 2>&1
        rm -f "$p/$name.csr" "$ext"
        chmod 600 "$p/$name.key"
        echo "  ok   - $name server 证书已签发(SAN=DNS:localhost):$p/$name.pem"
    done
    if [ ! -s "$p/client.pem" ] || [ ! -s "$p/client.key" ]; then
        openssl req -new -newkey rsa:2048 -nodes -keyout "$p/client.key" \
            -out "$p/client.csr" -subj "/O=Daedalusys/CN=daedalus-fleet-client" >/dev/null 2>&1
        cat > "$p/client.ext" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=clientAuth
EOF
        openssl x509 -req -in "$p/client.csr" -CA "$p/ca.pem" -CAkey "$p/ca.key" \
            -CAcreateserial -out "$p/client.pem" -days 3650 -sha256 -extfile "$p/client.ext" \
            >/dev/null 2>&1
        rm -f "$p/client.csr" "$p/client.ext"
        chmod 600 "$p/client.key"
        echo "  ok   - 控制面客户端证书已签发:$p/client.pem"
    else
        echo "  ok   - 控制面客户端证书复用:$p/client.pem"
    fi
}

fleet_remote_ssh_config() {
    local home="$HOME" key="$FLEET_WORK/keys/id_ed25519" block work_cfg
    block="$(mktemp)"
    work_cfg="$(mktemp)"
    fleet_render_ssh_config_block "$home" "$key" > "$block"
    fleet_render_ssh_config_file "$home" "$key" > "$work_cfg"
    install -m 600 "$work_cfg" "$FLEET_WORK/ssh_config"
    fleet_upsert_ssh_config "$home/.ssh/config" "$block"
    rm -f "$block" "$work_cfg"
    echo "  ok   - 宿主 ~/.ssh/config 已写入标记块(可 ssh ${GUEST_NAMES[*]})"
}

fleet_remote_ssh() {
    local name="$1"; shift
    ssh -F "$FLEET_WORK/ssh_config" -o BatchMode=yes -o ConnectTimeout=10 "$name" "$@"
}

fleet_remote_pid_alive() {
    local pidfile="$1" pid
    [ -s "$pidfile" ] || return 1
    pid="$(cat "$pidfile" 2>/dev/null || true)"
    case "$pid" in
        ''|*[!0-9]*) return 1 ;;
    esac
    kill -0 "$pid" 2>/dev/null || return 1
    # Guard against a wrong kill: after pid reuse it may no longer be qemu
    grep -qa "qemu-system" "/proc/$pid/cmdline" 2>/dev/null || return 1
    return 0
}

fleet_remote_wait_ssh() {
    local name="$1" port="$2" limit="${3:-300}" waited=0 out
    while [ "$waited" -lt "$limit" ]; do
        if out="$(fleet_remote_ssh "$name" true 2>&1)"; then
            return 0
        fi
        # Rebuilding a guest changes its ssh host key while known_hosts still holds the old one.
        # accept-new only accepts "never seen" hosts and still hard-refuses a host whose key changed --
        # drop the old key and retry once, so a destroy+rebuild is not blocked by our own history.
        if printf '%s' "$out" | grep -q "REMOTE HOST IDENTIFICATION HAS CHANGED"; then
            ssh-keygen -q -R "[127.0.0.1]:$port" -f "$FLEET_WORK/known_hosts" >/dev/null 2>&1 || true
            echo "  ..   - $name:known_hosts 里的旧主机密钥已摘除(guest 被重建过)"
        fi
        sleep 5
        waited=$((waited + 5))
    done
    echo "  FAIL - $name 在 ${limit}s 内 ssh 不通" >&2
    printf '%s\n' "$out" | sed 's/^/       /' >&2
    return 1
}

fleet_remote_put() {
    # <guest> <local source file> <remote target> <mode>: idempotently place a file (skip when identical).
    local name="$1" src="$2" dst="$3" mode="$4" lsum rsum
    lsum="$(sha256sum "$src" | cut -d' ' -f1)"
    rsum="$(fleet_remote_ssh "$name" "sudo sha256sum '$dst' 2>/dev/null" 2>/dev/null | cut -d' ' -f1 || true)"
    if [ -n "$rsum" ] && [ "$rsum" = "$lsum" ]; then
        echo "  ok   - $name:$dst 已是目标内容(sha256 ${lsum:0:12}),跳过"
        return 0
    fi
    if ! fleet_remote_ssh "$name" \
        "sudo mkdir -p \$(dirname '$dst') && sudo tee '$dst' >/dev/null && sudo chmod $mode '$dst'" \
        < "$src"; then
        # Judge failure explicitly: this function is called in a conditional list where set -e is off,
        # so a missed check would report "not placed" as "placed".
        echo "  FAIL - $name:$dst 铺设失败" >&2
        return 1
    fi
    echo "  ok   - $name:$dst 已铺设(sha256 ${lsum:0:12},mode $mode)"
}

fleet_remote_guest_config() {
    # Lay the shared CA + each host's server cert + config.yaml into the guest (must happen before the agent install).
    local i="$1" name d p
    name="${GUEST_NAMES[i]}"; d="$FLEET_WORK/vms/$name"; p="$FLEET_WORK/pki"
    fleet_render_agent_config "$i" > "$d/config.yaml"
    fleet_remote_put "$name" "$p/$name.pem" /etc/daedalus-agent/tls/agent.pem 644 || return 1
    fleet_remote_put "$name" "$p/$name.key" /etc/daedalus-agent/tls/agent.key 600 || return 1
    fleet_remote_put "$name" "$p/ca.pem"    /etc/daedalus-agent/tls/ca.pem 644 || return 1
    fleet_remote_put "$name" "$d/config.yaml" /etc/daedalus-agent/config.yaml 600 || return 1
}

# fleet_remote_pkg_retry lives in the shared layer (see above).

fleet_remote_guest_packages() {
    # Refresh the package index; Ubuntu/Debian install rsync (= rsync rollback point), CentOS keeps no
    # rsync/btrfs; AlmaLinux (vma) and RHEL 9 (vmr) also use dnf but install rsync (has a rollback point), not the CentOS treatment.
    local i="$1" name
    name="${GUEST_NAMES[i]}"
    case "${GUEST_FAMILY[i]}" in
        ubuntu|debian)
            fleet_remote_pkg_retry "$name" "apt-get update + rsync" \
                'sudo DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 install -y -qq rsync' \
                || return 1
            echo "  ok   - $name:apt-get update + rsync 已装"
            ;;
        almalinux)
            fleet_remote_pkg_retry "$name" "dnf makecache" 'sudo LC_ALL=C dnf -y makecache' || return 1
            # dnf installs rsync (= rsync rollback point). btrfs/snapper are deliberately left alone:
            # they stay for later standalone hosts (agent#8); vma is only a temporary RHEL 9 verification host.
            fleet_remote_pkg_retry "$name" "dnf install rsync" \
                'sudo LC_ALL=C dnf -y install rsync' || return 1
            # Assert the result instead of assuming the command succeeded: rsync must be in place (has a rollback point).
            local rsync_path
            rsync_path="$(fleet_remote_ssh "$name" 'command -v rsync 2>/dev/null || true' 2>/dev/null || true)"
            if [ -z "$rsync_path" ]; then
                echo "  FAIL - $name:rsync 没装上(会退化成无回滚点)" >&2
                return 1
            fi
            echo "  ok   - $name:dnf makecache + rsync 已装(有回滚点)"
            ;;
        rhel)
            # RHEL 9 / 10 have two reachable states:
            # 1) subscribed (SCA) -> official repos work, use dnf directly;
            # 2) unsubscribed -> official repos do not work (dnf reports no enabled repos), so point
            #    the sources temporarily at the **same generation** AlmaLinux (same-family ABI);
            #    this is a test means, and the evidence must note "official repos not verified".
            # The decision is made inside the guest: a successful subscription-manager identity means registered.
            local registered=no
            if fleet_remote_ssh "$name" 'sudo subscription-manager identity >/dev/null 2>&1' >/dev/null 2>&1; then
                registered=yes
            fi
            if [ "$registered" = yes ]; then
                fleet_remote_pkg_retry "$name" "dnf makecache(Red Hat 官方仓库)" \
                    'sudo LC_ALL=C dnf -y makecache' || return 1
                fleet_remote_pkg_retry "$name" "dnf install rsync(Red Hat 官方仓库)" \
                    'sudo LC_ALL=C dnf -y install rsync' || return 1
            else
                local repo_file major
                major="$(fleet_guest_rhel_major "$i")" || {
                    echo "  FAIL - $name:从镜像名 ${GUEST_IMAGE[i]} 取不出 RHEL 主版本(装包源无法定代)" >&2
                    return 1
                }
                repo_file="$(cat <<REPO
# Test only: RHEL ${major} is unsubscribed, so the package source temporarily points at AlmaLinux ${major} (same-family ABI);
# the evidence must note "official repos not verified".
[daedalus-alma${major}-baseos]
name=AlmaLinux ${major} BaseOS (test only)
baseurl=https://repo.almalinux.org/almalinux/${major}/BaseOS/\$basearch/os/
enabled=1
gpgcheck=1
gpgkey=https://repo.almalinux.org/almalinux/RPM-GPG-KEY-AlmaLinux-${major}

[daedalus-alma${major}-appstream]
name=AlmaLinux ${major} AppStream (test only)
baseurl=https://repo.almalinux.org/almalinux/${major}/AppStream/\$basearch/os/
enabled=1
gpgcheck=1
gpgkey=https://repo.almalinux.org/almalinux/RPM-GPG-KEY-AlmaLinux-${major}
REPO
)"
                fleet_remote_pkg_retry "$name" "写入 Alma ${major} 测试仓库" \
                    "printf '%s\n' '$repo_file' | sudo tee /etc/yum.repos.d/daedalus-test-alma.repo >/dev/null" \
                    || return 1
                # --disablerepo='*' shuts off the empty repo set left by the missing subscription, leaving only the test source.
                fleet_remote_pkg_retry "$name" "dnf makecache(Alma ${major} 测试源)" \
                    "sudo LC_ALL=C dnf -y --disablerepo='*' --enablerepo='daedalus-alma${major}-*' makecache" \
                    || return 1
                fleet_remote_pkg_retry "$name" "dnf install rsync(Alma ${major} 测试源)" \
                    "sudo LC_ALL=C dnf -y --disablerepo='*' --enablerepo='daedalus-alma${major}-*' install rsync" \
                    || return 1
            fi
            # Assert the result instead of assuming the command succeeded: rsync must be in place (has a rollback point).
            local rsync_path
            rsync_path="$(fleet_remote_ssh "$name" 'command -v rsync 2>/dev/null || true' 2>/dev/null || true)"
            if [ -z "$rsync_path" ]; then
                echo "  FAIL - $name:rsync 没装上(会退化成无回滚点)" >&2
                return 1
            fi
            if [ "$registered" = yes ]; then
                echo "  ok   - $name:Red Hat 官方仓库 makecache + rsync 已装(有回滚点;已注册订阅)"
            else
                echo "  ok   - $name:Alma $(fleet_guest_rhel_major "$i") 测试源 makecache + rsync 已装(有回滚点;官方仓库未验)"
            fi
            ;;
        centos)
            fleet_remote_pkg_retry "$name" "dnf makecache" 'sudo LC_ALL=C dnf -y makecache' || return 1
            # RPM's stdout is noisy ("No packages marked for removal." and the like), so mute it here;
            # success is decided by the makecache above and the final rpm -q re-check.
            fleet_remote_ssh "$name" \
                'for p in rsync btrfs-progs; do if rpm -q "$p" >/dev/null 2>&1; then sudo LC_ALL=C dnf -y remove "$p" >/dev/null 2>&1; fi; done; true' \
                >/dev/null 2>&1 || true
            # Assert the result instead of assuming the command succeeded: CentOS wants exactly
            # "no rsync / btrfs" (so the agent finds SNAPSHOT_CAPABILITY_NONE).
            local still
            still="$(fleet_remote_ssh "$name" \
                'for p in rsync btrfs-progs; do rpm -q "$p" >/dev/null 2>&1 && echo "$p"; done; true' 2>/dev/null || true)"
            if [ -n "$still" ]; then
                echo "  FAIL - $name:仍装着 $still(无法得到 SNAPSHOT_CAPABILITY_NONE)" >&2
                return 1
            fi
            echo "  ok   - $name:dnf makecache + 已确保无 rsync / btrfs(SNAPSHOT_CAPABILITY_NONE)"
            ;;
    esac
}

fleet_remote_guest_up() {
    local i="$1" name d img fmt pid
    name="${GUEST_NAMES[i]}"; d="$FLEET_WORK/vms/$name"
    img="$FLEET_WORK/images/${GUEST_IMAGE[i]}"
    mkdir -p "$d"

    if fleet_remote_pid_alive "$d/qemu.pid"; then
        pid="$(cat "$d/qemu.pid")"
        echo "  ok   - $name:已在跑(pid $pid),复用不重建"
    else
        rm -f "$d/qemu.pid"
        fmt="$(qemu-img info "$img" 2>/dev/null | sed -n 's/^image format: //p' | head -1)"
        [ -n "$fmt" ] || fmt=qcow2
        if [ ! -s "$d/overlay.qcow2" ]; then
            if ! qemu-img create -f qcow2 -F "$fmt" -b "$img" "$d/overlay.qcow2" "$GUEST_DISK_SIZE" >/dev/null; then
                echo "  FAIL - $name:overlay 创建失败" >&2
                return 1
            fi
            echo "  ok   - $name:overlay 已建($GUEST_DISK_SIZE,backing $fmt)"
        else
            echo "  ok   - $name:overlay 复用:$d/overlay.qcow2"
        fi
        fleet_render_user_data "$i" "$(cat "$FLEET_WORK/keys/id_ed25519.pub")" > "$d/user-data"
        fleet_render_meta_data "$i" > "$d/meta-data"
        if ! cloud-localds "$d/seed.iso" "$d/user-data" "$d/meta-data" >/dev/null; then
            echo "  FAIL - $name:NoCloud seed 生成失败" >&2
            return 1
        fi
        echo "  ok   - $name:NoCloud seed 已造:$d/seed.iso"
        local -a qargs=()
        while IFS= read -r line; do qargs+=("$line"); done < <(fleet_render_qemu_args "$i" "$d")
        # The rendering convention is one argv element per line; if someone puts "option+value" on one
        # line qemu reports "invalid option", so block that class of error locally before starting.
        local bad_arg
        bad_arg="$(printf '%s\n' "${qargs[@]}" | grep -n '[[:space:]]' | head -1 || true)"
        if [ -n "$bad_arg" ]; then
            echo "  FAIL - $name:qemu 参数渲染有空格(第 $bad_arg 行):一行只能有一个 argv 元素" >&2
            return 1
        fi
        if ! qemu-system-x86_64 "${qargs[@]}"; then
            echo "  FAIL - $name:qemu 启动失败(见 $d/console.log)" >&2
            return 1
        fi
        pid="$(cat "$d/qemu.pid" 2>/dev/null || echo '?')"
        echo "  ok   - $name:qemu 已启动(pid $pid)"
    fi

    if ! fleet_remote_wait_ssh "$name" "${GUEST_SSH_PORT[i]}" 420; then
        echo "  FAIL - $name:ssh 不通" >&2
        return 1
    fi
    echo "  ok   - $name:ssh 已通"

    # Only touch the package manager after cloud-init finishes (otherwise it hits the apt/dnf lock).
    fleet_remote_ssh "$name" 'sudo cloud-init status --wait >/dev/null 2>&1 || true' >/dev/null 2>&1 || true

    # Configuration is reconciled every time (identical sha256 skips); prep (refresh package index +
    # install/remove rsync/btrfs) only runs when "never prepped" or "target state broken" (slow).
    #
    # Note: this function is called in a conditional list such as `fleet_remote_guest_up "$i" || return 1`,
    # where POSIX turns set -e off for the whole function body -- so every command that can fail must
    # carry an explicit `|| return 1`, or the failure is swallowed and `.prepped` gets written wrongly.
    fleet_remote_guest_config "$i" || return 1
    if fleet_remote_guest_prep_needed "$i"; then
        fleet_remote_guest_packages "$i" || return 1
        # The marker is written only after prep really succeeded -- a failure retries on the next round instead of being masked by "already prepped".
        : > "$d/.prepped" || return 1
        echo "  ok   - $name:prep 完成(标记 $d/.prepped)"
    else
        echo "  ok   - $name:prep 已做过且状态正确,跳过装包"
    fi
}

# fleet_remote_verify: convergence check -- read the facts inside the guests, never the script's own claims.
# agent_id must differ per host, rsync presence must match the "gives a rollback point / gives none" split,
# TLS material must be complete (so the agent's first start does not bootstrap a CA over the pre-seeded one).
fleet_remote_verify() {
    local i name not_ok=0 aid rs tls
    step "收敛校验(读 guest 内的事实)"
    for i in "${!GUEST_NAMES[@]}"; do
        name="${GUEST_NAMES[i]}"
        aid="$(fleet_remote_ssh "$name" \
            'sudo sed -n "s/^agent_id:[[:space:]]*//p" /etc/daedalus-agent/config.yaml' 2>/dev/null || true)"
        if [ "$aid" = "${GUEST_AGENT_ID[i]}" ]; then
            echo "  ok   - $name:agent_id=$aid"
        else
            echo "  FAIL - $name:agent_id 期望 ${GUEST_AGENT_ID[i]},实际 '$aid'" >&2
            not_ok=1
        fi
        tls="$(fleet_remote_ssh "$name" \
            'sudo test -s /etc/daedalus-agent/tls/agent.pem && sudo test -s /etc/daedalus-agent/tls/agent.key && sudo test -s /etc/daedalus-agent/tls/ca.pem && echo yes || echo no' \
            2>/dev/null || true)"
        if [ "$tls" = "yes" ]; then
            echo "  ok   - $name:TLS 材料齐(agent.pem/agent.key/ca.pem)"
        else
            echo "  FAIL - $name:TLS 材料不全" >&2
            not_ok=1
        fi
        rs="$(fleet_remote_ssh "$name" 'command -v rsync 2>/dev/null || true' 2>/dev/null || true)"
        case "${GUEST_FAMILY[i]}" in
            ubuntu|debian|almalinux|rhel)
                if [ -n "$rs" ]; then
                    echo "  ok   - $name:rsync 在位($rs)(宿主手段之一;回滚点仍按 kind 判,package/service 不因此有回滚点)"
                else
                    echo "  FAIL - $name:缺 rsync(会退化成无回滚点)" >&2
                    not_ok=1
                fi
                ;;
            centos)
                if [ -z "$rs" ]; then
                    echo "  ok   - $name:无 rsync → SNAPSHOT_CAPABILITY_NONE"
                else
                    echo "  FAIL - $name:不该有 rsync($rs)" >&2
                    not_ok=1
                fi
                ;;
        esac
    done
    [ "$not_ok" -eq 0 ]
}

fleet_remote_up() {
    local i
    step "宿主预检"
    if ! fleet_remote_preflight; then
        return 1
    fi
    echo "  ok   - qemu-system-x86_64 / qemu-img / cloud-localds / openssl 齐备,/dev/kvm 可写"

    fleet_remote_layout
    fleet_layout_validate || return 1

    step "基础镜像(不覆盖已下载的)"
    fleet_remote_images || return 1

    step "guest ssh 密钥"
    fleet_remote_keys
    echo "  ok   - ssh 密钥:$FLEET_WORK/keys/id_ed25519"

    step "共享 PKI(一张 CA + 每台一份 server 证书 + 一张控制面客户端证书)"
    fleet_remote_pki

    step "宿主 ssh 配置"
    fleet_remote_ssh_config

    step "六台 guest"
    for i in "${!GUEST_NAMES[@]}"; do
        fleet_remote_guest_up "$i" || return 1
    done

    fleet_remote_verify || return 1

    step "宿主上的产物"
    echo "  CA:            $FLEET_WORK/pki/ca.pem"
    echo "  控制面客户端:   $FLEET_WORK/pki/client.pem / $FLEET_WORK/pki/client.key"
    for i in "${!GUEST_NAMES[@]}"; do
        echo "  ${GUEST_NAMES[i]} server: $FLEET_WORK/pki/${GUEST_NAMES[i]}.pem"
    done
    echo "  guest 内已预置: /etc/daedalus-agent/config.yaml + tls/{agent.pem,agent.key,ca.pem}"
}

fleet_remote_status() {
    # Do not name a local variable bad -- bad() is a function in the shared lib and a same-named local would shadow it.
    local i name d pid alive sp ap ssh_state fwd_state listener not_ok=0
    step "宿主:$HOSTNAME($(id -un))"
    step "六台被控机(三台异构 + AlmaLinux 9 + RHEL 9 + RHEL 10)"
    for i in "${!GUEST_NAMES[@]}"; do
        name="${GUEST_NAMES[i]}"; d="$FLEET_WORK/vms/$name"
        sp="${GUEST_SSH_PORT[i]}"; ap="${GUEST_AGENT_PORT[i]}"
        pid="$(cat "$d/qemu.pid" 2>/dev/null || echo '-')"
        alive="no"
        if fleet_remote_pid_alive "$d/qemu.pid"; then alive="yes"; fi
        [ "$alive" = "yes" ] || not_ok=1
        ssh_state="down"
        if fleet_remote_ssh "$name" true >/dev/null 2>&1; then ssh_state="ok"; fi
        [ "$ssh_state" = "ok" ] || not_ok=1
        # Only qemu's hostfwd listener is probed: slirp accepts the TCP connection first, so open != a
        # process listening inside the guest; the guest-side listener is confirmed by the ss check below.
        fwd_state="closed"
        if (exec 3<>"/dev/tcp/127.0.0.1/$ap") 2>/dev/null; then fwd_state="open"; fi
        listener="n/a"
        if [ "$ssh_state" = "ok" ]; then
            if fleet_remote_ssh "$name" \
                "sudo ss -ltn 2>/dev/null | grep -q ':$GUEST_AGENT_LISTEN ' && echo yes || echo no" \
                2>/dev/null | grep -q yes; then
                listener="yes"
            else
                listener="no"
            fi
        fi
        printf '  %-4s pid=%-8s alive=%-3s ssh=127.0.0.1:%s(%s) agent=127.0.0.1:%s(fwd=%s) guest:%s监听=%s\n' \
            "$name" "$pid" "$alive" "$sp" "$ssh_state" "$ap" "$fwd_state" "$GUEST_AGENT_LISTEN" "$listener"
        if [ "$ssh_state" = "ok" ]; then
            echo "       guest 内: $(fleet_remote_ssh "$name" 'sudo sed -n "s/^agent_id:[[:space:]]*//p" /etc/daedalus-agent/config.yaml' 2>/dev/null || true)"
            fleet_remote_ssh "$name" \
                'sudo ls -l /etc/daedalus-agent/config.yaml /etc/daedalus-agent/tls/agent.pem /etc/daedalus-agent/tls/agent.key /etc/daedalus-agent/tls/ca.pem 2>&1' \
                2>/dev/null | sed 's/^/       /' || true
        fi
    done
    step "宿主上的产物"
    ls -l "$FLEET_WORK/pki" 2>/dev/null | sed 's/^/  /' || true
    if [ "$not_ok" -eq 0 ]; then
        echo "  ok   - 六台 guest 全部在跑且 ssh 可达"
    else
        echo "  FAIL - 至少一台 guest 没起来或 ssh 不通(见上)" >&2
    fi
}

fleet_remote_destroy() {
    local purge="${1:-0}" i name d pid
    step "停机与清理"
    # RHEL guest with a registered Red Hat subscription: destroying it deletes the overlay too and the
    # entitlement slot stays taken. Warn before destroy only; do not unregister for the user (account-level).
    for i in "${!GUEST_NAMES[@]}"; do
        [ "${GUEST_FAMILY[i]}" = rhel ] || continue
        name="${GUEST_NAMES[i]}"
        fleet_remote_pid_alive "$FLEET_WORK/vms/$name/qemu.pid" || continue
        if fleet_remote_ssh "$name" 'sudo subscription-manager identity >/dev/null 2>&1' >/dev/null 2>&1; then
            echo "  WARN - $name:已注册 Red Hat 订阅;销毁前建议先进 guest 跑 sudo subscription-manager unregister,否则席位仍被这台已删的机器占着" >&2
        fi
    done
    for i in "${!GUEST_NAMES[@]}"; do
        name="${GUEST_NAMES[i]}"; d="$FLEET_WORK/vms/$name"
        if fleet_remote_pid_alive "$d/qemu.pid"; then
            pid="$(cat "$d/qemu.pid")"
            kill "$pid" 2>/dev/null || true
            local waited=0
            while [ "$waited" -lt 30 ] && kill -0 "$pid" 2>/dev/null; do
                sleep 1; waited=$((waited + 1))
            done
            kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null || true
            echo "  ok   - $name:qemu(pid $pid)已停"
        else
            echo "  ok   - $name:未在跑"
        fi
    done
    for i in "${!GUEST_NAMES[@]}"; do
        name="${GUEST_NAMES[i]}"; d="$FLEET_WORK/vms/$name"
        rm -rf "$d"
        echo "  ok   - $name:overlay/seed/pid/log 已删($d)"
    done
    rm -f "$FLEET_WORK/ssh_config"
    fleet_remove_ssh_config_block "$HOME/.ssh/config"
    echo "  ok   - 宿主 ~/.ssh/config 标记块已移除"
    if [ "$purge" = "1" ]; then
        rm -rf "$FLEET_WORK/images"
        echo "  ok   - 基础镜像已删(--purge-images)"
    else
        echo "  ok   - 基础镜像保留在 $FLEET_WORK/images(要删加 --purge-images)"
    fi
    echo "  ok   - 共享 PKI 与 ssh 密钥保留在 $FLEET_WORK/pki、$FLEET_WORK/keys"
}

fleet_remote_main() {
    local mode="$1"; shift || true
    case "$mode" in
        up) fleet_remote_up "$@" ;;
        status) fleet_remote_status "$@" ;;
        destroy) fleet_remote_destroy "$@" ;;
        *) echo "远端程序:未知模式 $mode" >&2; exit 2 ;;
    esac
}

fleet_remote_main "$@"
REMOTE_EOF
)

# ================================================================= local layer ====

build_remote_program() {
    {
        printf '%s\n' '#!/usr/bin/env bash'
        printf '%s\n' '# 由 tests/fleet/provision-kvm-hosts.sh 生成并上传到 KVM 宿主;请勿手改。'
        printf '%s\n' 'set -euo pipefail'
        printf '%s\n' "FLEET_DIR_NAME='$FLEET_DIR_NAME'"
        printf '%s\n' "$SHARED_LIB"
        printf '%s\n' "$REMOTE_LIB"
    }
}

remote_program_path() {
    printf '~/%s/remote.sh' "$FLEET_DIR_NAME"
}

ensure_remote_program() {
    local local_sum remote_sum
    local_sum="$(build_remote_program | sha256sum | cut -d' ' -f1)"
    remote_sum="$("$SSH" -o BatchMode=yes -o ConnectTimeout=15 "$KVM_HOST" \
        "sha256sum $(remote_program_path) 2>/dev/null | cut -d' ' -f1" 2>/dev/null || true)"
    if [ -n "$remote_sum" ] && [ "$remote_sum" = "$local_sum" ]; then
        return 0
    fi
    build_remote_program | "$SSH" -o BatchMode=yes -o ConnectTimeout=15 "$KVM_HOST" \
        "mkdir -p ~/$FLEET_DIR_NAME && cat > $(remote_program_path) && chmod +x $(remote_program_path)"
}

run_remote() {
    local mode="$1"; shift
    ensure_remote_program
    "$SSH" -o BatchMode=yes -o ConnectTimeout=20 "$KVM_HOST" \
        "bash $(remote_program_path) $mode $*"
}

# Dump the remote program into a temp dir and run it, to dry-run the remote logic locally (selftest).
dump_remote_program() {
    build_remote_program
}

# ===================================================== selftest (dry-run assertions) ===

fleet_parse_args() {
    MODE=""
    PURGE=0
    while [ $# -gt 0 ]; do
        case "$1" in
            --up)         MODE="up" ;;
            --status)     MODE="status" ;;
            --destroy)    MODE="destroy" ;;
            --selftest)   MODE="selftest" ;;
            --purge-images) PURGE=1 ;;
            --host)       shift; KVM_HOST="${1:-}"
                          [ -n "$KVM_HOST" ] || { echo "--host 需要一个 ssh 别名" >&2; return 2; } ;;
            -h|--help)    usage; exit 0 ;;
            *)            echo "未知参数:$1" >&2; return 2 ;;
        esac
        shift
    done
    [ -n "$MODE" ] || MODE="up"
    if [ "$PURGE" -eq 1 ] && [ "$MODE" != "destroy" ]; then
        echo "--purge-images 只在 --destroy 时有意义" >&2
        return 2
    fi
    return 0
}

usage() {
    sed -n '2,30p' "${BASH_SOURCE[0]}"
}

run_selftest() {
    local tmp rc out block
    tmp="$(mktemp -d)"

    step "参数解析(真调用本脚本,断言退出码)"
    if "$BASH" "$SELF" --help >/dev/null 2>&1; then
        ok "--help 退出 0"
    else
        bad "--help 退出码不是 0"
    fi
    rc=0
    "$BASH" "$SELF" --definitely-not-a-flag >/dev/null 2>&1 || rc=$?
    if [ "$rc" -eq 2 ]; then
        ok "未知参数退出 2(实际 $rc)"
    else
        bad "未知参数退出码应为 2,实际 $rc"
    fi
    rc=0
    "$BASH" "$SELF" --purge-images >/dev/null 2>&1 || rc=$?
    if [ "$rc" -eq 2 ]; then
        ok "--purge-images 不带 --destroy 被拒(退出 2)"
    else
        bad "--purge-images 单独使用应退出 2,实际 $rc"
    fi
    rc=0
    ( fleet_parse_args --status ) || rc=$?
    if [ "$rc" -eq 0 ]; then
        ok "参数解析:合法参数退出 0"
    else
        bad "参数解析:合法参数退出码 $rc"
    fi
    if ( fleet_parse_args --status; [ "$MODE" = "status" ] ); then
        ok "参数解析:MODE 解析为 status"
    else
        bad "参数解析:MODE 不是 status"
    fi
    if ( fleet_parse_args; [ "$MODE" = "up" ] ); then
        ok "参数解析:缺省模式是 up"
    else
        bad "参数解析:缺省模式不是 up"
    fi

    step "端口与布局分配(自检 + 反证)"
    if fleet_layout_validate; then
        ok "${#GUEST_NAMES[@]} 台 guest 的名字/agent_id/端口无冲突"
    else
        bad "布局自检没过"
    fi
    if ( GUEST_SSH_PORT[1]=9501; fleet_layout_validate ) >/dev/null 2>&1; then
        bad "把两台的 ssh 端口改成同一个居然没被拒 —— 端口自检形同虚设"
    else
        ok "反证:两台 ssh 端口撞车被拒"
    fi
    if ( GUEST_AGENT_PORT[2]=9503; fleet_layout_validate ) >/dev/null 2>&1; then
        bad "agent 端口撞 ssh 端口居然没被拒"
    else
        ok "反证:agent 端口撞 ssh 端口被拒"
    fi
    if fleet_layout_validate >/dev/null 2>&1; then
        ok "端口均在 1024-65535 且两两不同"
    else
        bad "端口自检没过"
    fi
    # A memory column length differing from the name column must be rejected (else indices shift and the wrong memory is used silently).
    if ( GUEST_MEM_MB=("${GUEST_MEM_MB[@]}" 2048); fleet_layout_validate ) >/dev/null 2>&1; then
        bad "内存列多出一项居然没被拒 —— 各列长度校验形同虚设"
    else
        ok "反证:GUEST_MEM_MB 与 GUEST_NAMES 长度不一致被拒"
    fi

    step "guest 事实表(三台异构 + AlmaLinux 9 + RHEL 9 + RHEL 10)"
    if [ "${#GUEST_NAMES[@]}" -eq 6 ] &&
        [ "${GUEST_NAMES[3]}" = "vma" ] &&
        [ "${GUEST_FAMILY[3]}" = "almalinux" ] &&
        [ "${GUEST_AGENT_ID[3]}" = "e2e-a9" ] &&
        [ "${GUEST_SSH_PORT[3]}" = "9504" ] &&
        [ "${GUEST_AGENT_PORT[3]}" = "9474" ] &&
        [ "${GUEST_MEM_MB[3]}" = "2048" ] &&
        [ "${GUEST_NAMES[4]}" = "vmr" ] &&
        [ "${GUEST_FAMILY[4]}" = "rhel" ] &&
        [ "${GUEST_AGENT_ID[4]}" = "e2e-r99" ] &&
        [ "${GUEST_SSH_PORT[4]}" = "9505" ] &&
        [ "${GUEST_AGENT_PORT[4]}" = "9475" ] &&
        [ "${GUEST_MEM_MB[4]}" = "2048" ] &&
        [ "${GUEST_NAMES[5]}" = "vmr10" ] &&
        [ "${GUEST_FAMILY[5]}" = "rhel" ] &&
        [ "${GUEST_AGENT_ID[5]}" = "e2e-r103" ] &&
        [ "${GUEST_SSH_PORT[5]}" = "9506" ] &&
        [ "${GUEST_AGENT_PORT[5]}" = "9476" ] &&
        [ "${GUEST_MEM_MB[5]}" = "2048" ]; then
        ok "六台 guest 就位:vma=Alma 9 / e2e-a9 / 9504+9474 / 2048MB;vmr=RHEL 9 / e2e-r99 / 9505+9475 / 2048MB;vmr10=RHEL 10 / e2e-r103 / 9506+9476 / 2048MB"
    else
        bad "guest 事实表不是预期六台(vma/vmr/vmr10 缺失或字段不对)"
    fi
    case "${GUEST_IMAGE[3]}" in
        AlmaLinux-9-GenericCloud-*.qcow2) ok "vma 基础镜像钉了 AlmaLinux 9 日期版本:${GUEST_IMAGE[3]}" ;;
        *) bad "vma 基础镜像名不对:${GUEST_IMAGE[3]}" ;;
    esac
    case "${GUEST_IMAGE_URL[3]}" in
        https://repo.almalinux.org/almalinux/9/cloud/x86_64/images/*) ok "vma 镜像 URL 指向 Alma 官方 cloud 目录" ;;
        *) bad "vma 镜像 URL 不对:${GUEST_IMAGE_URL[3]}" ;;
    esac
    if [ "${GUEST_IMAGE[4]}" = "rhel-9.9-x86_64-kvm.qcow2" ]; then
        ok "vmr 基础镜像文件名正确:${GUEST_IMAGE[4]}"
    else
        bad "vmr 基础镜像名不对:${GUEST_IMAGE[4]}"
    fi
    if [ "${GUEST_IMAGE_URL[4]}" = "PREINSTALLED" ]; then
        ok "vmr 镜像 URL 是哨兵 PREINSTALLED(仓库里不留会过期的签名链接)"
    else
        bad "vmr 镜像 URL 不是 PREINSTALLED,可能把签名链接写进了仓库"
    fi
    if [ "${GUEST_IMAGE[5]}" = "rhel-10.3-x86_64-kvm.qcow2" ]; then
        ok "vmr10 基础镜像文件名正确:${GUEST_IMAGE[5]}"
    else
        bad "vmr10 基础镜像名不对:${GUEST_IMAGE[5]}"
    fi
    if [ "${GUEST_IMAGE_URL[5]}" = "PREINSTALLED" ]; then
        ok "vmr10 镜像 URL 是哨兵 PREINSTALLED(仓库里不留会过期的签名链接)"
    else
        bad "vmr10 镜像 URL 不是 PREINSTALLED,可能把签名链接写进了仓库"
    fi
    if [ "${GUEST_MEM_MB[0]}" = "1024" ] && [ "${GUEST_MEM_MB[1]}" = "1024" ] &&
        [ "${GUEST_MEM_MB[2]}" = "1024" ] &&
        [ "${GUEST_MEM_MB[3]}" = "2048" ] && [ "${GUEST_MEM_MB[4]}" = "2048" ] &&
        [ "${GUEST_MEM_MB[5]}" = "2048" ]; then
        ok "vmu/vmd/vmc 仍各 1024MB,vma/vmr/vmr10 各 2048MB"
    else
        bad "内存分配被改动(期望 1024/1024/1024/2048/2048/2048)"
    fi
    # The package source follows the generation: unsubscribed RHEL 10 must point at the Alma 10 source, never the Alma 9 one.
    if [ "$(fleet_guest_rhel_major 4)" = "9" ] && [ "$(fleet_guest_rhel_major 5)" = "10" ]; then
        ok "RHEL 主版本从镜像名取对(vmr→9,vmr10→10)"
    else
        bad "RHEL 主版本取错(vmr→$(fleet_guest_rhel_major 4 2>/dev/null),vmr10→$(fleet_guest_rhel_major 5 2>/dev/null))"
    fi
    if fleet_guest_rhel_major 3 >/dev/null 2>&1; then
        bad "非 RHEL guest(vma)居然取出了 RHEL 主版本"
    else
        ok "非 RHEL guest 取 RHEL 主版本时失败(不猜)"
    fi
    for i in "${!GUEST_NAMES[@]}"; do
        echo "       ${GUEST_NAMES[i]}: family=${GUEST_FAMILY[i]} agent_id=${GUEST_AGENT_ID[i]} mem=${GUEST_MEM_MB[i]}MB ssh=${GUEST_SSH_PORT[i]} agent=${GUEST_AGENT_PORT[i]}"
    done

    step "镜像层:PREINSTALLED 哨兵不下载、缺文件即失败"
    # fleet_remote_images lives only in the remote library (locally only the shared library is eval'd),
    # so extract the function under test from the **same text** -- byte-identical to the uploaded copy, no drift.
    eval "$(printf '%s\n' "$REMOTE_LIB" | sed -n '/^fleet_remote_images()/,/^}$/p')"
    local imgwork="$tmp/imgwork"
    mkdir -p "$imgwork/images"
    # Fake "image already in place" for all but the last host (-s passes + qemu-img info stubbed), concentrating the assertion on vmr10.
    for j in 0 1 2 3 4; do printf 'x' > "$imgwork/images/${GUEST_IMAGE[j]}"; done
    saved_fleet_work="${FLEET_WORK:-}"
    saved_qemu_img_fn="$(declare -f qemu-img || true)"
    saved_curl_fn="$(declare -f curl || true)"
    FLEET_WORK="$imgwork"
    qemu-img() { return 0; }
    curl() { echo called >> "$tmp/curl_called"; return 99; }
    if fleet_remote_images > "$tmp/img_out" 2>&1; then
        bad "vmr10 镜像缺失(只有 PREINSTALLED 哨兵)居然没被判失败"
    elif [ -e "$tmp/curl_called" ]; then
        bad "PREINSTALLED 仍触发了下载(curl 被调用)"
    elif grep -q "需人工预置" "$tmp/img_out"; then
        ok "PREINSTALLED 不下载;缺镜像时报错并提示人工预置到 images/"
    else
        bad "PREINSTALLED 缺镜像时的提示缺失"
    fi
    if [ -n "$saved_fleet_work" ]; then FLEET_WORK="$saved_fleet_work"; else unset FLEET_WORK; fi
    if [ -n "$saved_qemu_img_fn" ]; then eval "$saved_qemu_img_fn"; else unset -f qemu-img; fi
    if [ -n "$saved_curl_fn" ]; then eval "$saved_curl_fn"; else unset -f curl; fi
    unset -f fleet_remote_images

    step "cloud-init / seed 渲染"
    out="$(fleet_render_user_data 0 "ssh-ed25519 AAAA-selftest daedalus-fleet-kvm")"
    case "$out" in
        "#cloud-config"*) ok "user-data 以 #cloud-config 开头" ;;
        *) bad "user-data 缺 #cloud-config 头" ;;
    esac
    case "$out" in
        *"hostname: vmu"*) ok "user-data 写对 hostname(vmu)" ;;
        *) bad "user-data hostname 不对" ;;
    esac
    case "$out" in
        *"ssh-ed25519 AAAA-selftest"*) ok "user-data 带上 ssh 公钥" ;;
        *) bad "user-data 缺 ssh 公钥" ;;
    esac
    case "$out" in
        *"NOPASSWD:ALL"*) ok "user-data 给免密 sudo" ;;
        *) bad "user-data 缺免密 sudo" ;;
    esac
    case "$out" in
        *"groups: [sudo]"*) ok "Ubuntu guest 落进 sudo 组" ;;
        *) bad "Ubuntu guest 的组不对" ;;
    esac
    case "$(fleet_render_user_data 2 "k")" in
        *"groups: [wheel]"*) ok "CentOS guest 落进 wheel 组" ;;
        *) bad "CentOS guest 的组不对" ;;
    esac
    case "$(fleet_render_user_data 3 "k")" in
        *"groups: [wheel]"*) ok "AlmaLinux guest(vma)落进 wheel 组" ;;
        *) bad "AlmaLinux guest(vma)的组不对" ;;
    esac
    case "$(fleet_render_user_data 3 "k")" in
        *"packages: [sudo]"*) ok "AlmaLinux guest(vma)预装 sudo(精简云镜像可能没带)" ;;
        *) bad "AlmaLinux guest(vma)没预装 sudo" ;;
    esac
    case "$(fleet_render_user_data 4 "k")" in
        *"groups: [wheel]"*) ok "RHEL guest(vmr)落进 wheel 组" ;;
        *) bad "RHEL guest(vmr)的组不对" ;;
    esac
    case "$(fleet_render_user_data 4 "k")" in
        *"packages: [sudo]"*) bad "RHEL guest(vmr)不该写 packages: [sudo](未订阅时 dnf 装包必失败)" ;;
        *) ok "RHEL guest(vmr)不写 packages(未订阅时 dnf 装 sudo 会失败)" ;;
    esac
    case "$(fleet_render_user_data 5 "k")" in
        *"groups: [wheel]"*) ok "RHEL guest(vmr10)落进 wheel 组" ;;
        *) bad "RHEL guest(vmr10)的组不对" ;;
    esac
    case "$(fleet_render_user_data 5 "k")" in
        *"packages: [sudo]"*) bad "RHEL guest(vmr10)不该写 packages: [sudo](未订阅时 dnf 装包必失败)" ;;
        *) ok "RHEL guest(vmr10)不写 packages(未订阅时 dnf 装 sudo 会失败)" ;;
    esac
    case "$(fleet_render_meta_data 1)" in
        *"instance-id: vmd-001"*) ok "meta-data 的 instance-id 正确" ;;
        *) bad "meta-data 的 instance-id 不对" ;;
    esac
    case "$(fleet_render_agent_config 0)" in
        *"agent_id: e2e-u24"*) ok "config.yaml 带 vmu 自己的 agent_id" ;;
        *) bad "config.yaml 的 agent_id 不对" ;;
    esac
    case "$(fleet_render_agent_config 2)" in
        *"agent_id: e2e-c9"*) ok "config.yaml 带 vmc 自己的 agent_id" ;;
        *) bad "config.yaml 的 agent_id 不对(vmc)" ;;
    esac
    case "$(fleet_render_agent_config 3)" in
        *"agent_id: e2e-a9"*) ok "config.yaml 带 vma 自己的 agent_id" ;;
        *) bad "config.yaml 的 agent_id 不对(vma)" ;;
    esac
    case "$(fleet_render_agent_config 4)" in
        *"agent_id: e2e-r99"*) ok "config.yaml 带 vmr 自己的 agent_id" ;;
        *) bad "config.yaml 的 agent_id 不对(vmr)" ;;
    esac
    case "$(fleet_render_agent_config 5)" in
        *"agent_id: e2e-r103"*) ok "config.yaml 带 vmr10 自己的 agent_id" ;;
        *) bad "config.yaml 的 agent_id 不对(vmr10)" ;;
    esac
    for k in cert_path key_path ca_path ca_key_path; do
        case "$(fleet_render_agent_config 0)" in
            *"$k: /etc/daedalus-agent/tls/"*) ok "config.yaml 的 $k 非空(agent 才开 mTLS)" ;;
            *) bad "config.yaml 的 $k 不对" ;;
        esac
    done
    if [ "$(fleet_render_agent_config 0)" != "$(fleet_render_agent_config 1)" ]; then
        ok "各台 guest 的 config.yaml 各自不同(agent_id 不串台)"
    else
        bad "各台 guest 的 config.yaml 相同 —— agent_id 串台了"
    fi

    step "qemu 命令行渲染(hostfwd / overlay / seed)"
    out="$(fleet_render_qemu_args 0 "/tmp/vmu")"
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9501-:22"*) ok "vmu 的 ssh 端口转发已渲染" ;;
        *) bad "vmu 的 ssh hostfwd 没渲染对" ;;
    esac
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9471-:9443"*) ok "vmu 的 agent 端口转发已渲染" ;;
        *) bad "vmu 的 agent hostfwd 没渲染对" ;;
    esac
    case "$out" in
        *"file=/tmp/vmu/overlay.qcow2"*) ok "overlay 挂在 virtio 上" ;;
        *) bad "overlay 路径没渲染对" ;;
    esac
    case "$out" in
        *"seed.iso,media=cdrom"*) ok "NoCloud seed 以 cdrom 挂载" ;;
        *) bad "seed 挂载方式不对" ;;
    esac
    case "$out" in
        *"-daemonize"*) ok "qemu 以 daemon 方式起(有 pidfile)" ;;
        *) bad "qemu 没以 daemon 方式起" ;;
    esac
    # Regression pin: "-name vmu" once went as one argv and qemu refused to start with `invalid option`.
    if printf '%s\n' "$out" | grep -q '[[:space:]]'; then
        bad "qemu 参数里有空格 —— 一行必须只放一个 argv 元素"
    else
        ok "qemu 参数一行一个 argv(没有被空格粘成非法选项)"
    fi
    if [ "$(printf '%s\n' "$out" | grep -A1 -x -- '-name' | tail -1)" = "vmu" ]; then
        ok "-name 与 guest 名分属两个 argv(顺序正确)"
    else
        bad "-name 后面跟的不是独立的 vmu"
    fi
    if [ "$(printf '%s\n' "$out" | grep -c '^-')" = "14" ]; then
        ok "qemu 选项数符合预期(14 个 - 开头元素)"
    else
        bad "qemu 选项数异常(实际 $(printf '%s\n' "$out" | grep -c '^-'))"
    fi
    # vma (temporary RHEL 9 row verification host): memory and ports must render per host.
    out="$(fleet_render_qemu_args 3 "/tmp/vma")"
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9504-:22"*) ok "vma 的 ssh 端口转发已渲染(9504)" ;;
        *) bad "vma 的 ssh hostfwd 没渲染对" ;;
    esac
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9474-:9443"*) ok "vma 的 agent 端口转发已渲染(9474)" ;;
        *) bad "vma 的 agent hostfwd 没渲染对" ;;
    esac
    if [ "$(printf '%s\n' "$out" | grep -A1 -x -- '-m' | tail -1)" = "2048" ]; then
        ok "vma 的 -m 是 2048(RHEL 9 验收门槛 ≥2 GB)"
    else
        bad "vma 的 -m 不是 2048(实际 $(printf '%s\n' "$out" | grep -A1 -x -- '-m' | tail -1))"
    fi
    # vmr (RHEL 9): memory 2048 and both forward ports must render per host.
    out="$(fleet_render_qemu_args 4 "/tmp/vmr")"
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9505-:22"*) ok "vmr 的 ssh 端口转发已渲染(9505)" ;;
        *) bad "vmr 的 ssh hostfwd 没渲染对" ;;
    esac
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9475-:9443"*) ok "vmr 的 agent 端口转发已渲染(9475)" ;;
        *) bad "vmr 的 agent hostfwd 没渲染对" ;;
    esac
    if [ "$(printf '%s\n' "$out" | grep -A1 -x -- '-m' | tail -1)" = "2048" ]; then
        ok "vmr 的 -m 是 2048(RHEL 9 验收门槛 ≥2 GB)"
    else
        bad "vmr 的 -m 不是 2048(实际 $(printf '%s\n' "$out" | grep -A1 -x -- '-m' | tail -1))"
    fi
    # vmr10 (RHEL 10): memory 2048 and both forward ports must render per host.
    out="$(fleet_render_qemu_args 5 "/tmp/vmr10")"
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9506-:22"*) ok "vmr10 的 ssh 端口转发已渲染(9506)" ;;
        *) bad "vmr10 的 ssh hostfwd 没渲染对" ;;
    esac
    case "$out" in
        *"hostfwd=tcp:127.0.0.1:9476-:9443"*) ok "vmr10 的 agent 端口转发已渲染(9476)" ;;
        *) bad "vmr10 的 agent hostfwd 没渲染对" ;;
    esac
    if [ "$(printf '%s\n' "$out" | grep -A1 -x -- '-m' | tail -1)" = "2048" ]; then
        ok "vmr10 的 -m 是 2048(RHEL 10 验收门槛 ≥2 GB)"
    else
        bad "vmr10 的 -m 不是 2048(实际 $(printf '%s\n' "$out" | grep -A1 -x -- '-m' | tail -1))"
    fi
    # The first three hosts' memory must not be changed along the way; vma/vmr/vmr10 each 2048.
    if [ "$(fleet_render_qemu_args 0 "/tmp/vmu" | grep -A1 -x -- '-m' | tail -1)" = "1024" ] &&
        [ "$(fleet_render_qemu_args 1 "/tmp/vmd" | grep -A1 -x -- '-m' | tail -1)" = "1024" ] &&
        [ "$(fleet_render_qemu_args 2 "/tmp/vmc" | grep -A1 -x -- '-m' | tail -1)" = "1024" ] &&
        [ "$(fleet_render_qemu_args 3 "/tmp/vma" | grep -A1 -x -- '-m' | tail -1)" = "2048" ] &&
        [ "$(fleet_render_qemu_args 4 "/tmp/vmr" | grep -A1 -x -- '-m' | tail -1)" = "2048" ] &&
        [ "$(fleet_render_qemu_args 5 "/tmp/vmr10" | grep -A1 -x -- '-m' | tail -1)" = "2048" ]; then
        ok "vmu/vmd/vmc 仍各 1024,vma/vmr/vmr10 各 2048(内存不被串台)"
    else
        bad "内存渲染与事实表不一致(期望 1024/1024/1024/2048/2048/2048)"
    fi

    step "包管理器撞锁的重试语义(失败不能被吞成成功)"
    # First confirm the function under test really exists (otherwise "command not found" is taken as "judged false" and the test passes falsely).
    if command -v fleet_remote_pkg_retry >/dev/null 2>&1 \
        && command -v fleet_remote_guest_prep_needed >/dev/null 2>&1; then
        ok "被测函数(重试 / prep 门槛)确实已定义"
    else
        bad "被测函数缺失 —— 下面的断言会假通过"
    fi
    # Stub: the first two ssh calls fail (simulating apt-daily grabbing the lock), the third succeeds.
    saved_ssh_fn="$(declare -f fleet_remote_ssh || true)"
    saved_sleep_fn="$(declare -f sleep || true)"
    # The counter must live in a file: fleet_remote_pkg_retry runs ssh in a command substitution, which
    # is a subshell, so an ordinary variable cannot be incremented back.
    pkg_count_file="$tmp/pkg_calls"
    : > "$pkg_count_file"
    fleet_remote_ssh() {
        echo x >> "$pkg_count_file"
        if [ "$(wc -l < "$pkg_count_file")" -lt 3 ]; then
            printf 'E: Could not get lock /var/lib/apt/lists/lock\n' >&2
            return 100
        fi
        return 0
    }
    sleep() { :; }
    if fleet_remote_pkg_retry vmu "apt-get update" true >/dev/null 2>&1 \
        && [ "$(wc -l < "$pkg_count_file")" -eq 3 ]; then
        ok "前两次撞锁后第 3 次成功(重试而不是放弃)"
    else
        bad "撞锁重试不对(调用 $(wc -l < "$pkg_count_file") 次)"
    fi
    : > "$pkg_count_file"
    fleet_remote_ssh() {
        echo x >> "$pkg_count_file"
        return 100
    }
    if fleet_remote_pkg_retry vmu "apt-get update" true >/dev/null 2>&1; then
        bad "始终失败的命令居然被判成成功"
    else
        ok "始终失败时最终判失败(不会被静默放过;重试 $(wc -l < "$pkg_count_file") 次)"
    fi

    # Prep gate: the marker (was this host prepped) plus the current state (is the target state broken).
    saved_fleet_work="${FLEET_WORK:-}"
    FLEET_WORK="$tmp/fleet"
    mkdir -p "$FLEET_WORK/vms/vmu" "$FLEET_WORK/vms/vmc"

    # A brand-new guest (Ubuntu cloud images ship rsync) must still be prepped once: otherwise the apt
    # index stays a factory snapshot and later installs hit "no candidate version". Hit on a real host.
    fleet_remote_ssh() { return 0; }
    if fleet_remote_guest_prep_needed 0; then
        ok "全新 guest 即使自带 rsync 也要 prep 一次(刷新旧索引)"
    else
        bad "全新 guest 被误判为已 prep —— apt 索引会一直是出厂快照"
    fi

    : > "$FLEET_WORK/vms/vmu/.prepped"
    if fleet_remote_guest_prep_needed 0; then
        bad "已 prep 且 rsync 在位却仍判定需要装包"
    else
        ok "已 prep + rsync 在位 → 跳过装包"
    fi
    fleet_remote_ssh() { return 1; }
    if fleet_remote_guest_prep_needed 0; then
        ok "已 prep 但 rsync 没了 → 判定需要补装"
    else
        bad "rsync 缺失却没判定需要补装"
    fi
    : > "$FLEET_WORK/vms/vmc/.prepped"
    fleet_remote_ssh() { return 0; }
    if fleet_remote_guest_prep_needed 2; then
        bad "vmc 已 prep 且无 rsync/btrfs 却仍判定需要装包"
    else
        ok "vmc 已 prep 且无 rsync/btrfs → 跳过装包(SNAPSHOT_CAPABILITY_NONE 成立)"
    fi
    if [ -n "$saved_fleet_work" ]; then FLEET_WORK="$saved_fleet_work"; else unset FLEET_WORK; fi
    if [ -n "$saved_ssh_fn" ]; then eval "$saved_ssh_fn"; else unset -f fleet_remote_ssh; fi
    if [ -n "$saved_sleep_fn" ]; then eval "$saved_sleep_fn"; else unset -f sleep; fi

    step "宿主 ~/.ssh/config 标记块的幂等性"
    block="$(mktemp)"
    fleet_render_ssh_config_block "/home/tester" "/home/tester/keys/id_ed25519" > "$block"
    printf 'Host keepme\n    User someone\n' > "$tmp/ssh_config"
    fleet_upsert_ssh_config "$tmp/ssh_config" "$block"
    cp "$tmp/ssh_config" "$tmp/once"
    fleet_upsert_ssh_config "$tmp/ssh_config" "$block"
    if cmp -s "$tmp/once" "$tmp/ssh_config"; then
        ok "写两次结果逐字节相同(幂等)"
    else
        bad "写两次结果不同 —— 标记块 upsert 不幂等"
    fi
    if [ "$(grep -c -F "$FLEET_SSH_BEGIN" "$tmp/ssh_config")" = "1" ]; then
        ok "标记块只出现一次(没有叠加)"
    else
        bad "标记块出现次数不是 1"
    fi
    if grep -q "Host keepme" "$tmp/ssh_config"; then
        ok "用户原有的 ssh 配置内容被保留"
    else
        bad "用户原有的 ssh 配置内容被弄丢了"
    fi
    if grep -q "Host vmu" "$tmp/ssh_config" && grep -q "Host vmd" "$tmp/ssh_config" &&
        grep -q "Host vmc" "$tmp/ssh_config" && grep -q "Host vma" "$tmp/ssh_config" &&
        grep -q "Host vmr" "$tmp/ssh_config" && grep -q "Host vmr10" "$tmp/ssh_config"; then
        ok "标记块里有 vmu/vmd/vmc/vma/vmr/vmr10 六个 Host 条目"
    else
        bad "标记块内容不全"
    fi
    fleet_remove_ssh_config_block "$tmp/ssh_config"
    if grep -q -F "$FLEET_SSH_BEGIN" "$tmp/ssh_config"; then
        bad "移除标记块失败"
    else
        ok "标记块可整块移除(销毁用)"
    fi
    if grep -q "Host keepme" "$tmp/ssh_config"; then
        ok "移除标记块不动用户原有内容"
    else
        bad "移除标记块误伤了用户原有内容"
    fi

    step "干跑边界:不 ssh、不碰 KVM、不联网"
    local stubdir="$tmp/stub" marker="$tmp/touched"
    mkdir -p "$stubdir"
    for t in ssh curl qemu-img qemu-system-x86_64 cloud-localds openssl; do
        printf '#!/bin/sh\ntouch "%s"\necho "selftest 不该调用 %s" >&2\nexit 97\n' "$marker" "$t" \
            > "$stubdir/$t"
        chmod +x "$stubdir/$t"
    done
    # Break the recursion with DAEDALUS_SELFTEST_PROBE: the inner run only asserts and does not nest another stub test.
    if [ "${DAEDALUS_SELFTEST_PROBE:-0}" = "1" ]; then
        ok "内层探测运行(跳过硬跑边界自检,避免递归)"
    elif PATH="$stubdir:$PATH" DAEDALUS_SELFTEST_PROBE=1 \
        "${BASH:-bash}" "$SELF" --selftest >/dev/null 2>&1; then
        if [ -e "$marker" ]; then
            bad "selftest 期间调用了 ssh/qemu/网络类命令"
        else
            ok "selftest 期间未调用 ssh/qemu/网络类命令(桩文件未被触发)"
        fi
    else
        bad "桩环境下重跑 selftest 失败(说明 selftest 依赖了本不该依赖的外部命令)"
    fi

    rm -rf "$tmp" "$block"
}

# =================================================================== entry ====

MODE=""
PURGE=0

fleet_parse_args "$@" || exit 2

case "$MODE" in
    selftest)
        run_selftest
        trap - ERR
        echo
        echo "provision-kvm-hosts: $pass 通过 / $fail 失败"
        [ "$fail" -eq 0 ]
        ;;
    up|status|destroy)
        trap - ERR
        case "$FLEET_DIR_NAME" in
            *[!A-Za-z0-9._-]*|'') echo "工作目录名不合法:$FLEET_DIR_NAME" >&2; exit 2 ;;
        esac
        if ! "$SSH" -o BatchMode=yes -o ConnectTimeout=15 "$KVM_HOST" true; then
            echo "ssh $KVM_HOST 不通(BatchMode);检查 ~/.ssh/config 与该别名" >&2
            exit 1
        fi
        if [ "$MODE" = "destroy" ]; then
            run_remote destroy "$PURGE"
        else
            run_remote "$MODE"
        fi
        ;;
    *)
        usage
        exit 2
        ;;
esac
