#!/usr/bin/env bash
# =============================================================================
# probe-bootc-install-upgrade.sh -- A2: bootc install to-disk and bootc upgrade
# =============================================================================
# What it falsifies
#   P2-1 already covers "switch deployment / rollback" (bootc switch / rollback). But `bootc install
#   to-disk` and `bootc upgrade` were never verified on their own -- the qcow2 produced by
#   bootc-image-builder had install run inside it, which is not the same as "running install by hand in the guest".
#
# Two assertions
#   1. `bootc install to-disk` runs against the **second virtual disk** (/dev/vdb); on success an ostree
#      deployment appears on the target disk (visible via ostree admin status after mounting). **Never point it at a host disk**;
#      the case passes only when both hold: rc=0 **and** a deployment on the target disk's root partition -- judging rc alone records
#      "installed an empty shell" as success.
#   2. `bootc upgrade`: two digests of the same ref (not switch semantics).
#
# Calibration history (why we no longer grind on "four transport spellings")
#   The 2026-11-07 version tried the same OCI archive as oci-archive: / oci: / registry: /
#   docker:// once each, and all stopped at `Creating source info from a given
#   imageref`, so the criterion could only land on PROBE_WIP -- it cannot tell "wrong call shape" from "bootc is broken for this
#   image kind". Those spellings are **four spellings of the same path**: each has to re-import the source image as
#   an ostree commit.
#   The 2026-11-17 calibration (issue #105) switched to a **structural** difference, not yet another spelling:
#     candidate #1  run bootc in a privileged container -- the shape bootc's own --help demands
#              ("This command must be invoked inside of the container, which
#               will be installed" + "--privileged"), with the image's /usr as the install source;
#     candidate #2  containers-storage:<the actual ref in the guest's root podman storage>
#     candidate #3  registry:127.0.0.1:5000/... -- a local registry inside the guest (http/insecure)
#   Candidates #2/#3 on 1.16.13 stop at the same line as the four remote spellings (child process verbatim:
#   `error: Multiple commit objects found`). They are kept only to capture the raw error **in one go**,
#   not to keep grinding through the candidate list: once candidate #1 succeeds we stop there.
#
# Usage: sudo VERIFY_WORK=/tmp/probe-a2 bash tests/real-machine/probe-bootc-install-upgrade.sh
# =============================================================================
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export VERIFY_WORK="${VERIFY_WORK:-/tmp/daedalus-probe-suite}"
export DRIVER_LOG="$VERIFY_WORK/probe-bootc-install-upgrade.log"
# shellcheck source=lib/guest-driver.sh
source "$HERE/lib/guest-driver.sh"

driver_init
# Second virtual disk: the only target of install to-disk. It is **a file on the host**, not a host disk.
# Rebuilt on every rerun: a previously failed attempt leaves a half-built ostree repo on the disk.
VDB="$DRIVER_WORK/a2-vdb.qcow2"
rm -f "$VDB"
qemu-img create -f qcow2 "$VDB" 20G >/dev/null
export DRIVER_QEMU_EXTRA_ARGS="-drive file=$VDB,if=virtio,format=qcow2"
DRIVER_QEMU_SNAPSHOT=1
# The guest must hold both the 2.2GB source image (podman storage) and the local registry's copy;
# 4G brings OOM and writeback to a crawl; 8G still leaves headroom against the host's 15G of RAM.
DRIVER_MEM="${VERIFY_MEM:-8192}"

# A2-3's criterion: compare **block device structure and filesystem identity** (NAME/SIZE/TYPE/FSTYPE/UUID),
# not MOUNTPOINT. The host uses btrfs subvolumes (/var/lib/containers/storage/overlay is a
# persistent mount), and the same nvme carries both / and /home; podman's mount/unmount inside the storage tree makes
# lsblk's MOUNTPOINT column wobble over "which mountpoint to print" -- that is a mount action, not
# "writing into the host disk". With the UUID criterion a real re-partition or reformat is caught immediately (NAME/SIZE/
# TYPE/FSTYPE/UUID all change), while mount wobble no longer false-reports.
HOST_LSBLK_CMD=(lsblk -o NAME,SIZE,TYPE,FSTYPE,UUID)
HOST_LSBLK_BEFORE="$("${HOST_LSBLK_CMD[@]}" 2>&1)"
driver_boot

# ---- constants and guest-side helpers ---------------------------------------
# All podman actions run as root: bootc install also runs as root, and both must see the same
# storage. The rootless ~/.local/share/containers/storage is invisible to bootc --
# "load succeeded but bootc says the ref does not exist" comes from there (it looks like "transport unsupported").
REG_PORT=5000
REG_NAME=a2-registry
REG_VOL=a2-registry-data
REG_REPO=daedalus-verify
REG_HOST="127.0.0.1:$REG_PORT"
# Candidate source for the registry image: sent from the host into the guest, so the guest needs no outside network (QEMU user-mode NAT).
REG_IMAGE_CANDIDATES=(
    "public.ecr.aws/docker/library/registry:2"
    "docker.io/library/registry:2"
)

# bootc_json <subcmd...> -- bootc's JSON output inside the guest (--format json exists since 1.16).
bootc_json() { gssh "sudo bootc $* --format json 2>/dev/null" 2>&1; }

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

say "A2-0 · guest 内盘位 / bootc 版本 / podman 与存储"
# The verbatim --help output goes into the log: every criterion must be checkable against bootc's own documentation.
gssh "lsblk -o NAME,SIZE,TYPE; echo '--- bootc ---'; bootc --version; echo '--- status ---'; sudo bootc status 2>&1 | head -12; echo '--- podman ---'; sudo podman --version; sudo podman info --format 'storage_driver={{.Store.GraphDriverName}} graph_root={{.Store.GraphRoot}}'; echo '--- disk ---'; df -h / /var /sysroot 2>/dev/null; echo '--- ostree prepare-root ---'; ls -l /usr/lib/ostree/prepare-root.conf 2>&1; echo '--- ostree deploy ---'; sudo ostree admin status 2>&1 | head -6; echo '--- repo commit 数 ---'; sudo ls /sysroot/ostree/repo/objects/*/*.commit 2>/dev/null | wc -l" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"

say "A2-1 · bootc install to-disk /dev/vdb"
gssh "sudo bootc install to-disk --help 2>&1 | sed -n '1,24p'" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"

# Source image: packed host-side into an OCI archive and sent into the guest: no credentials, no guest outside network.
ARCHIVE="$DRIVER_WORK/a2-source.tar"
driver_oci_archive "$DRIVER_IMAGE_BASE" "$ARCHIVE"
gssh_scp "$ARCHIVE" /home/verify/a2-source.tar || die "源镜像归档送进 guest 失败"
info "源镜像归档: $ARCHIVE → guest:/home/verify/a2-source.tar"

say "A2-1 · 源镜像 load 进 guest 的 root podman storage"
LOAD_OUT="$(gssh "sudo podman load -i /home/verify/a2-source.tar 2>&1 | tail -3; echo '---refs---'; sudo podman images --format '{{.Repository}}:{{.Tag}}'" 2>&1)"
printf '%s\n' "$LOAD_OUT" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
CS_REF="$(printf '%s\n' "$LOAD_OUT" | sed -n '/^---refs---$/,$p' | tail -n +2 | tr -d '\r' | grep -vE '^<none>' | head -1)"
# The archive is useless inside the guest afterwards: the guest's root disk is only 8.4G. The source image must be **kept until A2-2 pushes it**
# (A2-2's B/C are derived inside the guest from this image).
gssh "rm -f /home/verify/a2-source.tar" || true

# ---- local registry inside the guest -----------------------------------------
guest_registry_up() {
    local img="" c regtar
    for c in "${REG_IMAGE_CANDIDATES[@]}"; do
        gssh "sudo podman image exists '$c'" >/dev/null 2>&1 && { img="$c"; break; }
    done
    if [ -z "$img" ]; then
        for c in "${REG_IMAGE_CANDIDATES[@]}"; do
            regtar="$DRIVER_WORK/a2-registry-$(printf '%s' "$c" | tr '/:' '__').tar"
            if [ ! -s "$regtar" ]; then
                # podman save only reads **local** storage: when the host never pulled the image it fails with
                # `image not known` (rc=125), and this code previously only saved without pulling -- implicitly assuming
                # "the lab host already has it". On a clean runner it always fails (measured in the 2026-11-17 run
                # 44077372941: the A2-2 precondition did not hold and the whole guest-probes leg turned red).
                # registry:2 is about 10MB, and the "export" budget (900s x 2) already leaves a 30x margin;
                # the pull budget (2400s x 2) would let this leg, shared by 10 probes, hang for up to 80 minutes.
                podman image exists "$c" >/dev/null 2>&1 || \
                    net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
                        podman pull --retry 3 --retry-delay 5s "$c" >>"$DRIVER_LOG" 2>&1 || continue
                # Write a temp name first, then rename: a save killed midway leaves a half-written tar, and the
                # `[ -s ]` check below only tests non-emptiness -- a half archive would be taken as "exported" and scp'd.
                rm -f "$regtar.part"
                net_retry "$NET_SAVE_TIMEOUT" "$NET_SAVE_ATTEMPTS" \
                    podman save --format oci-archive -o "$regtar.part" "$c" >>"$DRIVER_LOG" 2>&1 || continue
                mv -f "$regtar.part" "$regtar"
            fi
            gssh_scp "$regtar" /home/verify/a2-registry.tar >/dev/null 2>&1 || continue
            gssh "sudo podman load -i /home/verify/a2-registry.tar" >/dev/null 2>&1 || continue
            gssh "sudo podman image exists '$c'" >/dev/null 2>&1 && { img="$c"; break; }
        done
    fi
    [ -n "$img" ] || { warn "guest 内拿不到 registry 镜像(候选: ${REG_IMAGE_CANDIDATES[*]})"; return 1; }
    REG_IMAGE="$img"
    # Data goes into a **named volume**, not a bind mount: a bind mount is refused under SELinux enforcing
    # (registry reports 500 `mkdir /var/lib/registry/docker: permission denied`);
    # a named volume is labeled by podman and lives on the guest's own disk -- **the data survives a reboot**,
    # so the upgrade phase need not push A again. The container itself disappears with the reboot, hence rm then run.
    gssh "sudo podman rm -f $REG_NAME >/dev/null 2>&1; sudo podman run -d --name $REG_NAME -p $REG_PORT:$REG_PORT -v $REG_VOL:/var/lib/registry '$img'" >/dev/null 2>&1 || return 1
    local i=0
    while [ "$i" -lt 90 ]; do
        # registry:2 is alpine, busybox wget suffices; no curl dependency in the guest.
        gssh "sudo podman exec $REG_NAME wget -q -O- http://127.0.0.1:$REG_PORT/v2/" >/dev/null 2>&1 && return 0
        sleep 2; i=$((i+2))
    done
    return 1
}

# guest_push <src-ref> <repo:tag> -- tag inside the guest and push to the local registry.
# The http loopback needs --tls-verify=false, otherwise you get a TLS handshake error (it looks like "image does not exist").
# The digest is written with --digestfile and read back: podman push does not guarantee putting the digest into the log.
guest_push() {
    local src="$1" dst="$2"
    gssh "sudo rm -f /tmp/a2-push.digest; sudo podman tag '$src' '$REG_HOST/$dst' && sudo podman push --tls-verify=false --digestfile /tmp/a2-push.digest '$REG_HOST/$dst' 2>&1 | tail -3; printf 'PUSH_DIGEST=%s\n' \"\$(sudo cat /tmp/a2-push.digest 2>/dev/null)\"" 2>&1
}
push_digest() { printf '%s\n' "$1" | sed -n 's/^PUSH_DIGEST=//p' | tail -1 | tr -d '\r'; }

# guest_build_bump <tag> <stamp> -- derive inside the guest an image from the **loaded source image** that differs only by
# one inert marker file. A pure LABEL change does not alter the filesystem -> the ostree commit may be identical
# -> the digest does not change -> upgrade cannot tell "old -> new", so the marker file is necessary (it changes no behavior).
guest_build_bump() {
    local tag="$1" stamp="$2" b64
    b64="$(printf 'FROM %s\nLABEL daedalus.a2="bump=%s"\nRUN printf %%s %s > /etc/daedalus-a2-bump\n' \
        "$DRIVER_IMAGE_BASE" "$stamp" "bump=$stamp" | base64 -w0)"
    gssh "echo '$b64' | base64 -d | sudo tee /tmp/a2-bump.Containerfile >/dev/null && sudo podman build -t '$tag' -f /tmp/a2-bump.Containerfile /tmp 2>&1 | tail -2" 2>&1
}

# insecure registry: the bootc side uses containers/image and reads the same registries.conf.
# Without this line bootc reports an x509 error, which also looks like "image does not exist".
guest_registry_insecure() {
    gssh "sudo mkdir -p /etc/containers/registries.conf.d && printf '[[registry]]\nlocation = \"127.0.0.1:$REG_PORT\"\ninsecure = true\n' | sudo tee /etc/containers/registries.conf.d/999-a2-probe.conf >/dev/null && cat /etc/containers/registries.conf.d/999-a2-probe.conf" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
}

say "A2-1 · bootc install to-disk /dev/vdb(逐候选,成功即停)"
# Each candidate is tried once; --wipe makes every attempt start from a clean disk.
INS=""; INS_RC=1; SRC_USED=""
try_install() {
    local kind="$1" cmd="$2"
    INS="$(gssh "$cmd > /tmp/a2-install.log 2>&1; echo RC=\$?; tail -18 /tmp/a2-install.log" 2>&1)"
    INS_RC="$(printf '%s' "$INS" | sed -n 's/^RC=//p' | tail -1)"
    SRC_USED="$kind"
    info "候选=$kind → rc=${INS_RC:-?}"
    printf '%s\n' "$INS" | sed 's/^/        /' | tee -a "$DRIVER_LOG"
}
if [ -n "$CS_REF" ]; then
    # Candidate #1: the shape bootc's --help demands -- run bootc **inside the image being installed**.
    # --pid=host is a precondition bootc checks itself (`This command must be run with the
    # podman --pid=host flag`); --privileged lets it see /dev/vdb;
    # mounting the guest's root storage lets it find "its own image".
    try_install "container($CS_REF)" "sudo timeout 1500 podman run --rm --privileged --pid=host --security-opt label=disable -v /var/lib/containers/storage:/var/lib/containers/storage --entrypoint /usr/bin/bootc '$CS_REF' install to-disk --wipe /dev/vdb"
    # Candidates #2/#3: call bootc directly from the booted system (old path), keeping the raw error as evidence.
    if [ "${INS_RC:-1}" != "0" ]; then
        try_install "containers-storage:$CS_REF" "sudo timeout 1500 bootc install to-disk --wipe --source-imgref 'containers-storage:$CS_REF' /dev/vdb"
    fi
else
    driver_verdict FAIL "A2-1 源镜像没进 guest 的 root podman storage,后续候选都无从谈起"
fi
info "install rc=$INS_RC (source=${SRC_USED:-<无候选>})"

# The local registry starts after install: it occupies the guest's disk, and during install the disk belongs to the image.
say "A2-2 前置 · guest 内本地 registry"
REG_OK=0
if [ -n "$CS_REF" ] && guest_registry_up; then
    REG_OK=1
    ok "本地 registry 已就绪($REG_HOST,http,镜像 ${REG_IMAGE:-?})"
    guest_registry_insecure
else
    driver_verdict FAIL "A2-2 前置不成立:guest 内 registry 起不来(podman / registry 镜像 / storage 之一,见上)"
fi

# Target disk partitions: the root partition is **not** the first xfs (if the image ships a separate /boot, that one is xfs too),
# mounting the wrong partition means ostree admin status never sees the deployment. The criterion becomes "this partition holds
# ostree/deploy" to identify the root partition.
PART="$(gssh "lsblk -ln -o NAME,FSTYPE /dev/vdb 2>&1" 2>&1)"
info "目标盘分区: $(printf '%s' "$PART" | tr '\n' ' ')"
ROOT_PART=""; OST=""; INST_ORIGIN=""
for p in $(printf '%s' "$PART" | awk '$2=="xfs"{print $1}'); do
    probe="$(gssh "sudo mkdir -p /mnt/a2probe && sudo mount -o ro /dev/$p /mnt/a2probe 2>/dev/null && (ls -d /mnt/a2probe/ostree/deploy 2>/dev/null || echo NOT_ROOT) && sudo umount /mnt/a2probe" 2>&1)"
    printf '%s\n' "$probe" | sed "s/^/      [候选根分区 $p] /" | tee -a "$DRIVER_LOG"
    if printf '%s' "$probe" | grep -q "ostree/deploy"; then ROOT_PART="$p"; break; fi
done
if [ -n "$ROOT_PART" ]; then
    OST="$(gssh "sudo mkdir -p /mnt/a2root && sudo mount -o ro /dev/$ROOT_PART /mnt/a2root && sudo ostree admin status --sysroot=/mnt/a2root 2>&1 | head -10; echo '---origin---'; sudo sh -c 'cat /mnt/a2root/ostree/deploy/*/deploy/*.origin 2>/dev/null | head -8'; sudo umount /mnt/a2root" 2>&1)"
    printf '%s\n' "$OST" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    INST_ORIGIN="$(printf '%s\n' "$OST" | sed -n '/^---origin---$/,$p' | tail -n +2 | grep -E '^(ref|container-image-reference)' | head -1)"
    info "目标盘部署来源: ${INST_ORIGIN:-<读不到>}"
fi
if [ "${INS_RC:-1}" = "0" ] && printf '%s' "$OST" | grep -qE '[0-9a-f]{64}\.'; then
    driver_verdict PASS "A2-1 install to-disk 成功且目标 /dev/vdb 根分区($ROOT_PART)上有 ostree 部署(source=$SRC_USED)"
elif [ "${INS_RC:-1}" = "0" ]; then
    driver_verdict FAIL "A2-1 install 返回 0 但目标盘根分区上看不到 ostree 部署(分区探测: ${PART})"
elif [ -z "$CS_REF" ]; then
    driver_verdict FAIL "A2-1 无可用候选源(load 失败)"
else
    driver_verdict FAIL "A2-1 install to-disk 未成功(rc=${INS_RC:-?},source=$SRC_USED): $(printf '%s' "$INS" | grep -m1 -E '^error|Error' | tr -d '\n' | head -c 200)"
fi

# =============================================================================
# A2-2 · bootc upgrade: same ref, two digests
# =============================================================================
# Semantics: upgrade = old digest of the same ref -> new digest. Swapping in two different repoTags is
# switch semantics, not upgrade semantics.
# Key fact (measured 2026-11-17): `bootc switch` to **the same content** does not rewrite the deployment's source
# ref -- ostree commits are content-addressed, same content = same commit, and the
# container-image-reference in the commit metadata stays old. So the first step must switch to an image of
# **different content**, so the new commit carries the registry's ref.
say "A2-2 · bootc upgrade(同一 ref、两个 digest)"
gssh "sudo bootc switch --help 2>&1 | sed -n '1,14p'; echo '--- upgrade help ---'; sudo bootc upgrade --help 2>&1 | sed -n '1,14p'" 2>&1 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
BEFORE_STATUS="$(bootc_json status)"
DIG_BEFORE="$(json_get "$BEFORE_STATUS" "status.booted.image.imageDigest")"
info "upgrade 前 booted 部署: ref=$(json_get "$BEFORE_STATUS" "status.booted.image.image") digest=${DIG_BEFORE:-<空>}"

DIG_A=""; DIG_B=""; DIG_C=""
if [ "$REG_OK" = 1 ]; then
    # A = the current image pushed as-is to :latest (the "old digest" end).
    PUSH_A="$(guest_push "$CS_REF" "$REG_REPO:latest")"
    printf '%s\n' "$PUSH_A" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    DIG_A="$(push_digest "$PUSH_A")"
    [ -n "$DIG_A" ] && driver_verdict PASS "A2-2a registry 可用且 A 已推上 $REG_HOST/$REG_REPO:latest(digest=$DIG_A)" \
        || driver_verdict FAIL "A2-2a A 推到本地 registry 失败"

    # B = a derived image differing only by one inert marker file (another digest under the same tag).
    guest_build_bump localhost/daedalus-verify:bump-a "a$(date +%s)" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    PUSH_B="$(guest_push localhost/daedalus-verify:bump-a "$REG_REPO:latest")"
    printf '%s\n' "$PUSH_B" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    DIG_B="$(push_digest "$PUSH_B")"
    if [ -n "$DIG_A" ] && [ -n "$DIG_B" ] && [ "$DIG_A" != "$DIG_B" ]; then
        driver_verdict PASS "A2-2b 同一 tag 上有两个 digest(A=$DIG_A B=$DIG_B)"
    else
        driver_verdict FAIL "A2-2b 同一 tag 上没拿到两个不同 digest(A=${DIG_A:-?} B=${DIG_B:-?})"
    fi

    # Switch the booted deployment to B on the registry (different content -> new commit carries the registry ref).
    SW="$(gssh "sudo timeout 1500 bootc switch --transport registry $REG_HOST/$REG_REPO:latest 2>&1; echo RC=\$?" 2>&1)"
    printf '%s\n' "$SW" | tail -10 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
    SW_RC="$(printf '%s' "$SW" | sed -n 's/^RC=//p' | tail -1)"
    info "switch rc=$SW_RC"
    if [ "${SW_RC:-1}" = "0" ]; then
        OLD_BOOT="$(gssh 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | tr -d '\r')"
        gssh "sudo systemctl reboot" >/dev/null 2>&1 || true
        NEW_BOOT="$(driver_reboot_and_wait "$OLD_BOOT" "$DRIVER_BOOT_TIMEOUT" || true)"
        info "重启后 boot_id: ${NEW_BOOT:-<超时>}"
        # The registry container disappears with the reboot, its data in the named volume -- just start it again.
        if guest_registry_up; then
            ok "registry 重启后恢复(数据在命名卷 $REG_VOL)"
        else
            warn "registry 重启后没起来"
        fi
        AFTER_SW="$(bootc_json status)"
        REF_SW="$(json_get "$AFTER_SW" "status.booted.image.image")"
        DIG_SW="$(json_get "$AFTER_SW" "status.booted.image.imageDigest")"
        ORIGIN_SW="$(gssh "sudo sh -c 'cat /sysroot/ostree/deploy/*/deploy/*.origin 2>/dev/null | head -6'" 2>&1 | tr -d '\r')"
        printf '%s\n' "$ORIGIN_SW" | sed 's/^/      [origin] /' | tee -a "$DRIVER_LOG"
        info "switch 后 booted: ref=${REF_SW:-<空>} digest=${DIG_SW:-<空>}"
        if printf '%s' "$REF_SW$ORIGIN_SW" | grep -q "$REG_HOST/$REG_REPO:latest"; then
            # Note: in 1.16.13 status.booted.image.image sometimes still shows the old ref (commit metadata),
            # the deployment's real source is the container-image-reference in the origin file -- the criterion reads both.
            driver_verdict PASS "A2-2c booted 部署的 origin 已指向 registry ref(status.image=${REF_SW:-<空>})"
        else
            driver_verdict FAIL "A2-2c booted 部署来源不是 registry ref(ref=${REF_SW:-<空>},期望含 $REG_HOST/$REG_REPO:latest)"
        fi
        DIG_BEFORE="$DIG_SW"

        # C = a third digest under the same tag: the "new" end of the upgrade.
        guest_build_bump localhost/daedalus-verify:bump-b "c$(date +%s)" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
        PUSH_C="$(guest_push localhost/daedalus-verify:bump-b "$REG_REPO:latest")"
        printf '%s\n' "$PUSH_C" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
        DIG_C="$(push_digest "$PUSH_C")"
        info "C digest: ${DIG_C:-?}"
        CHK="$(gssh "sudo timeout 300 bootc upgrade --check 2>&1; echo RC=\$?" 2>&1)"
        printf '%s\n' "$CHK" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
        CHK_RC="$(printf '%s' "$CHK" | sed -n 's/^RC=//p' | tail -1)"
        if [ "${CHK_RC:-1}" = "0" ] && ! printf '%s' "$CHK" | grep -qiE 'no updates? available|up to date|already (up to date|current)'; then
            driver_verdict PASS "A2-2d bootc upgrade --check 报有更新(rc=$CHK_RC;booted=${DIG_BEFORE:-?} registry=${DIG_C:-?})"
        else
            driver_verdict FAIL "A2-2d bootc upgrade --check 没报有更新(rc=${CHK_RC:-?}): $(printf '%s' "$CHK" | tail -2 | tr '\n' ' ')"
        fi
        UP="$(gssh "sudo timeout 1500 bootc upgrade 2>&1; echo RC=\$?" 2>&1)"
        printf '%s\n' "$UP" | tail -12 | sed 's/^/      /' | tee -a "$DRIVER_LOG"
        UP_RC="$(printf '%s' "$UP" | sed -n 's/^RC=//p' | tail -1)"
        STAGED="$(bootc_json status)"
        DIG_STAGED="$(json_get "$STAGED" "status.staged.image.imageDigest")"
        info "upgrade 后 staged digest=${DIG_STAGED:-<空>}"
        if [ "${UP_RC:-1}" = "0" ] && [ -n "$DIG_STAGED" ]; then
            driver_verdict PASS "A2-2e bootc upgrade rc=0 且 staged 部署 digest=$DIG_STAGED"
        else
            driver_verdict FAIL "A2-2e bootc upgrade 未成功(rc=${UP_RC:-?},staged digest=${DIG_STAGED:-<空>})"
        fi
        # Reboot makes the staged deployment effective, then compare booted: same ref, changed digest.
        OLD_BOOT2="$(gssh 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | tr -d '\r')"
        gssh "sudo systemctl reboot" >/dev/null 2>&1 || true
        driver_reboot_and_wait "$OLD_BOOT2" "$DRIVER_BOOT_TIMEOUT" >/dev/null || true
        FINAL="$(bootc_json status)"
        REF_FINAL="$(json_get "$FINAL" "status.booted.image.image")"
        DIG_FINAL="$(json_get "$FINAL" "status.booted.image.imageDigest")"
        BUMP_LIVE="$(gssh 'cat /etc/daedalus-a2-bump 2>/dev/null' 2>&1 | tr -d '\r')"
        info "重启后 booted: ref=${REF_FINAL:-<空>} digest=${DIG_FINAL:-<空>} 新内容=$(printf '%s' "$BUMP_LIVE")"
        REF_SAME=0
        [ -n "$REF_FINAL" ] && [ "${REF_FINAL%%@*}" = "${REG_HOST}/${REG_REPO}:latest" ] && REF_SAME=1
        if [ "$REF_SAME" = "1" ] && [ -n "$DIG_FINAL" ] && [ "$DIG_FINAL" != "$DIG_BEFORE" ]; then
            driver_verdict PASS "A2-2f 重启后 booted 部署同 ref(${REF_FINAL})且 digest 由 ${DIG_BEFORE:-?} 变为 ${DIG_FINAL}(新内容: $(printf '%s' "$BUMP_LIVE"))"
        else
            driver_verdict FAIL "A2-2f 重启后 booted 部署不满足「同 ref、digest 变」(ref=${REF_FINAL:-?},digest ${DIG_BEFORE:-?} → ${DIG_FINAL:-?})"
        fi
    else
        driver_verdict FAIL "A2-2c bootc switch 到本地 registry 失败(rc=${SW_RC:-?}): $(printf '%s' "$SW" | grep -m1 -E '^error' | head -c 160)"
    fi
fi

say "A2-3 · 宿主盘未被触碰"
HOST_LSBLK_AFTER="$("${HOST_LSBLK_CMD[@]}" 2>&1)"
printf '%s\n' "--- 宿主块设备(前) ---" "$HOST_LSBLK_BEFORE" "--- 宿主块设备(后) ---" "$HOST_LSBLK_AFTER" | sed 's/^/      /' | tee -a "$DRIVER_LOG"
if [ "$HOST_LSBLK_BEFORE" = "$HOST_LSBLK_AFTER" ]; then
    driver_verdict PASS "A2-3 宿主块设备结构与文件系统 UUID 前后逐字节一致(install 目标是宿主上的一个 qcow2 文件)"
else
    driver_verdict FAIL "A2-3 宿主块设备结构/文件系统 UUID 发生变化(见上两段)"
fi

driver_exit
