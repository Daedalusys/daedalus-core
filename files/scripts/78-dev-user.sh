#!/usr/bin/env bash

set -xeuo pipefail

# Daedalus dev image: inject a default sudo user + set the root password + enable
# sshd.
#
# Why needed: the bootc base image (almalinux-bootc) ships with **no regular
# user and root locked** -- that is the immutable image factory convention, so a
# KVM first boot has no account to log in with (bootc-image-builder writing a
# qcow2 directly also bypasses Anaconda's user wizard). For local dev
# (KVM/RDP/SSH) login, create a fixed account here.
#
# Warning: the password is gated by environment variables and the repo carries
# no credentials (the README does not list concrete values either). Credentials
# are injected only at build time via DAEDALUS_DEV_USER/DAEDALUS_DEV_PASS; if
# absent, user injection is skipped and the image stays publish-safe (no
# built-in account), so distribution needs no manual removal of this script.
#
# Placement: bootc merges the image's /etc (passwd/shadow/group/sudoers.d) into
#   the deployment, so the account and sudo persist; the home directory is
#   seeded with the image's /var. If SELinux blocks it, first-boot autorelabel
#   is the fallback.
# Slot 78: after 77-xrdp.sh (the xrdp group is created by the xrdp package at
#   this point, so adding the group is safe), before 90-signing.

# Credential gate: the password is not hardcoded in the repo (public-safe).
# Inject at build time via environment variables:
#   DAEDALUS_DEV_USER=xxx DAEDALUS_DEV_PASS=yyy podman build ...
# If either is unset, skip user injection (does not block build; local devs
# configure them in .env and pass them through just build's --env, or via
# Containerfile ARG).
DEV_USER="${DAEDALUS_DEV_USER:-}"
DEV_PASS="${DAEDALUS_DEV_PASS:-}"
if [ -z "${DEV_USER}" ] || [ -z "${DEV_PASS}" ]; then
    echo "78-dev-user.sh: DAEDALUS_DEV_USER/DAEDALUS_DEV_PASS 未设置,跳过开发用户注入(公开构建模式)"
    exit 0
fi

# sudo group: wheel on RHEL/AlmaLinux; video/render groups grant virtual-GPU DRM
# access -- headless KVM ships a virtio GPU, so the guest has /dev/dri/card0
# (root:video) and renderD128 (root:render), while SSH/RDP logins get no logind
# seat ACL; group membership is the only way for the user to open DRM nodes.
# The xrdp group exists only if 77 actually installed xrdp.
extra_groups="wheel,video,render"
getent group xrdp >/dev/null 2>&1 && extra_groups="wheel,video,render,xrdp"

# The EL10 bootc base image's video/render groups are in a pathological
# half-initialized state (reproduced three times in containers):
#   /etc/group: no entries;  /etc/gshadow: entries exist (video:::, render:!*:::);
#   getent: phantom answer (nsswitch systemd module);  groupadd -f: rc 0 but
#   zero writes to either file (shadow-utils sees "already exists" via the NSS
#   UserDB and does nothing).
# The tool layer (every groupadd form / getent check) is untrustworthy on this
# image; the only stable fix is writing /etc/group directly (conditional sed,
# idempotent) with the standard GIDs pinned to video=39 / render=105 (matching
# the existing gshadow entries and udevd runtime ownership). /etc is writable at
# build time and persists through bootc merge.
grep -qE '^video:'  /etc/group || echo 'video:x:39:'   >> /etc/group
grep -qE '^render:' /etc/group || echo 'render:x:105:' >> /etc/group

if ! id "${DEV_USER}" >/dev/null 2>&1; then
    useradd -m -G "${extra_groups}" -s /bin/bash "${DEV_USER}"
fi

# The bootc runtime does **not** seed /var from the image (only /usr + merged
# /etc) -- creating /var/home/... at build time is discarded on boot and login
# still fails with "Could not chdir /var/home/daedalus". Use a systemd-tmpfiles
# drop-in (in /etc, persisted with the deployment) instead: at boot
# systemd-tmpfiles-setup creates /var/home and the user's home before
# getty/login and sets ownership/modes. KDE/xrdp sessions need a writable home;
# without it the connection shows a black screen.
cat > /etc/tmpfiles.d/daedalus-dev-user.conf <<TMPF
d /var/home              0755 root       root       -
d /var/home/${DEV_USER}  0700 ${DEV_USER} ${DEV_USER} -
TMPF

# Set passwords + passwordless sudo: temporarily turn off xtrace so the
# password does not enter the build log
set +x
echo "${DEV_USER}:${DEV_PASS}" | chpasswd
# Also set the root password (for virsh console rescue); bootc's default root
# is locked with !!, and setting a password unlocks it too
echo "root:${DEV_PASS}" | chpasswd
passwd -u root >/dev/null 2>&1 || true
set -x

printf '%s\n' "${DEV_USER} ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/daedalus-dev
chmod 0440 /etc/sudoers.d/daedalus-dev
visudo -cf /etc/sudoers.d/daedalus-dev

# Enable SSH (the VM is on libvirt NAT, reachable from the host at
# 192.168.122.x; dev machines use an ssh -L tunnel)
command -v sshd >/dev/null 2>&1 || [ -x /usr/sbin/sshd ] || dnf install -y openssh-server
systemctl enable sshd >/dev/null 2>&1 || systemctl enable sshd.service

echo "78-dev-user.sh: 已建用户 ${DEV_USER}(sudo NOPASSWD)+ 设 root 密码 + 启用 sshd(凭据经环境变量注入,仓库不含明文)"
