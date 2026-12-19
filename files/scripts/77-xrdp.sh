#!/usr/bin/env bash

set -xeuo pipefail

# Skip on headless variant — the headless base image has no xrdp packages.
# Rescue path is sshd + serial console only (see tests/rescue-path.sh in fork).
if [[ "${VARIANT:-kde}" == "headless" ]]; then
    echo "77-xrdp.sh: VARIANT=headless; skip xrdp install"
    exit 0
fi

# Daedalus extension: install a real RDP server for headless KVM guests -- xrdp
# (option B1).
#
# Why xrdp and not gnome-remote-desktop:
#   The VM is created with --graphics none (no virtual GPU).
#   gnome-remote-desktop is a user service that "shares an already logged-in
#   graphical session", so without a display/login session on headless it cannot
#   start -> that was why print-rdp showed port 3389 unreachable. xrdp creates
#   its own Xorg session (sesman starts :10+), does not depend on a preexisting
#   display, and is the right RDP answer for a headless VM.
#
# Why COPR:
#   EPEL10 does not carry xrdp yet (EPEL9 does). Try EPEL first; if dnf cannot
#   install it, enable COPR mlampe/xrdp (which explicitly has RHEL+epel 10
#   x86_64 builds). The copr repo egresses through the dnf.conf proxy written
#   by 64-dnf-mirrors. If both fail, fall back to gnome-remote-desktop (at
#   least it does not block the build).
#
# firewall: the bootc build has no firewalld daemon, so use
#   firewall-offline-cmd to write rules; if the command is not found (PATH may
#   not include it after the 8-stage split), WARN and skip -- open the port
#   manually inside the VM after install.

# dnf proxy: write the fallback once more (64-dnf-mirrors already wrote it;
# idempotent)
if [ -n "${HTTP_PROXY:-}" ]; then
    grep -q '^proxy=' /etc/dnf/dnf.conf 2>/dev/null || echo "proxy=${HTTP_PROXY}" >> /etc/dnf/dnf.conf
fi

# 1) Enable EPEL
dnf install -y epel-release \
    || dnf install -y "https://dl.fedoraproject.org/pub/epel/epel-release-latest-$(rpm -E %rhel).noarch.rpm"
dnf makecache >/dev/null 2>&1 || true

# 2) Install xrdp: EPEL directly if available; on no match, retry with a
#    hand-written COPR repo file.
#    Do not use `dnf copr enable` -- its automatic chroot detection picks the
#    wrong `epel-10-x86_64`, while this project is actually
#    `rhel+epel-10-x86_64` (RHEL/AlmaLinux use the rhel+epel naming), and under
#    set -e an enable failure crashes the whole build. The hand-written repo
#    uses the right chroot; if everything fails, degrade gracefully to
#    gnome-remote-desktop, and if that fails set none and only warn without
#    blocking.
# Only xrdp (+ optional xrdp-selinux policy) is needed. xrdp 0.10.6 depends on
# tigervnc-server-minimal (Xvnc backend) + xorg-x11-xinit and **does not depend
# on xorgxrdp** -- and mlampe/xrdp copr **has no xorgxrdp** either. Putting
# xorgxrdp in the required package list earlier made `dnf install xrdp xorgxrdp`
# fail on the missing xorgxrdp (the whole && chain) -> fallback to
# gnome-remote-desktop -> no session on headless -> 3389 not listening. Without
# xorgxrdp, xrdp's own Xvnc backend starts a session and works headless too.
install_xrdp() { dnf install -y xrdp && { dnf install -y xrdp-selinux || true; }; }
RDP_TYPE="xrdp"
if ! install_xrdp >/dev/null 2>&1; then
    echo "==> EPEL 无 xrdp(EL10 未收录),手写 COPR mlampe/xrdp repo(chroot rhel+epel-\$releasever)"
    # baseurl uses $releasever (AlmaLinux=10); a quoted heredoc writes it
    # verbatim for dnf to expand, avoiding a dirty "%rhel" literal in the URL
    # if the `rpm -E %rhel` macro is missing.
    cat > /etc/yum.repos.d/_copr_mlampe-xrdp.repo <<'REPO'
[mlampe-xrdp]
name=Copr repo for xrdp owned by mlampe
baseurl=https://download.copr.fedorainfracloud.org/results/mlampe/xrdp/rhel+epel-$releasever-x86_64/
type=rpm-md
skip_if_unavailable=True
gpgcheck=1
gpgkey=https://download.copr.fedorainfracloud.org/results/mlampe/xrdp/pubkey.gpg
repo_gpgcheck=0
enabled=1
enabled_metadata=1
REPO
    dnf makecache >/dev/null 2>&1 || true
    if ! install_xrdp >/dev/null 2>&1; then
        echo "==> xrdp(EPEL + COPR)皆失败,回退 gnome-remote-desktop"
        if dnf install -y gnome-remote-desktop >/dev/null 2>&1; then
            RDP_TYPE="gnome-remote-desktop"
        else
            echo "!!! xrdp 与 gnome-remote-desktop 都装不上;跳过 RDP(不阻断 build)"
            RDP_TYPE="none"
        fi
    fi
fi
echo "77-xrdp.sh: RDP_TYPE=${RDP_TYPE}"

# Write firewall rules only if firewall-offline-cmd is found; otherwise WARN and
# skip (do it manually after install)
open_firewall_port() {
    local port_spec="$1"
    if command -v firewall-offline-cmd >/dev/null 2>&1; then
        firewall-offline-cmd --add-port="${port_spec}"
        echo "77-xrdp.sh: firewall 端口 ${port_spec} 已开"
    else
        echo "77-xrdp.sh: WARN firewall-offline-cmd 不在 PATH;装机后 VM 内手动:"
        echo "  firewall-cmd --add-port=${port_spec} --permanent && firewall-cmd --reload"
    fi
}

case "${RDP_TYPE}" in
    xrdp)
        # 3a) Session launcher: run KDE Plasma inside the Xorg (:10) started by
        #     sesman. The default startwm.sh falls back to twm, useless for a
        #     KDE image -> override it with startplasma-x11.
        cat > /etc/xrdp/startwm.sh <<'STARTWM'
#!/bin/sh
# Daedalus: KDE Plasma on xorgxrdp (dbus-launch wrapper to get a session bus)
[ -r /etc/profile.d/lang.sh ] && . /etc/profile.d/lang.sh
exec dbus-launch --exit-with-session startplasma-x11
STARTWM
        chmod 0755 /etc/xrdp/startwm.sh

        # 3b) xrdp server certificate (some versions do not generate it in
        #     post-install); generation is idempotent
        [ -x /usr/libexec/xrdp/genkeyrsa.sh ] && /usr/libexec/xrdp/genkeyrsa.sh >/dev/null 2>&1 || true

        # 3c) The primary remote-access path is KVM built-in VNC; the xrdp
        #     software stays installed but masked by default (the sesman/Xvnc
        #     chain is unusable on a headless VM). For RDP,
        #     `daedalus-host rescue enable-vnc` explicitly unmasks + starts it.
        #     mask rather than disable: prevents an accidental start or a
        #     sub-service dependency from pulling the unit up.
        systemctl mask xrdp xrdp-sesman 2>/dev/null || systemctl mask xrdp
        open_firewall_port "3389/tcp"
        echo "77-xrdp.sh: xrdp masked(默认禁;`daedalus-host rescue enable-vnc` 显式开)。"
        echo "  VM 内需有本地用户(xrdp 经 PAM 认证该账号);装机首次建用户:"
        echo "  virsh console 或临时加 --graphics vnc 登录后 useradd"

        # 3d) Force Xvnc depth=24: TigerVNC 1.15's Xvnc does not support depth
        #     32 (an RDP client's default 32bpp gets spliced into the Xvnc
        #     command line -> Xvnc exits on start -> waitforx times out ->
        #     "X server failed to start" -> RDP black screen / instant drop).
        #     Add -depth 24 explicitly in the sesman.ini [Xvnc] section to
        #     override the dynamically negotiated 32bpp.
        if grep -q '^\[Xvnc\]' /etc/xrdp/sesman.ini && ! grep -qE '^\[Xvnc\].*\n.*-depth' /etc/xrdp/sesman.ini; then
            sed -i '/^\[Xvnc\]/a param=-depth\nparam=24' /etc/xrdp/sesman.ini
        fi
        ;;
    gnome-remote-desktop)
        open_firewall_port "3389/tcp"
        echo "77-xrdp.sh: 回退 gnome-remote-desktop(headless 需有图形会话才起):"
        echo "  登录后 systemctl --user enable --now gnome-remote-desktop.service"
        ;;
    none)
        echo "77-xrdp.sh: 未装任何 RDP server(EPEL/COPR 均不可达?),跳过;装机后可手动 dnf copr 或换网重试"
        ;;
esac
