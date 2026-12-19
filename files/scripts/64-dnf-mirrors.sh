#!/usr/bin/env bash

set -xeuo pipefail

# Daedalus extension: switch dnf repos to the Aliyun mirror, raising build
# speed on machines in China from ~MB/s to ~100 MB/s.
#
# Pitfall history (chronological; each fix was partial):
#  1. First only sed'd mirrorlist= -> bootc images use metalink=, not
#     mirrorlist=, so that missed.
#  2. sed also handled metalink= -> but bootc .repo files often **have only
#     metalink= and no baseurl= line**; sed replacement has no effect without
#     baseurl.
#  3. Added grep -q baseurl + echo append -> but bootc's appstream repo
#     definition is **not in /etc/yum.repos.d/**, it is an inline section in
#     /etc/dnf/dnf.conf.
#  4. Added dnf.conf scanning + cat verification -> dnf **still** had a 4th
#     source (maybe /usr/share/dnf/repos/, modular repos,
#     /etc/dnf/repos.d/...?).
#
# Nuclear option (this version): **never patch old files again**. Instead:
#  a) disable all existing .repo files (enabled=0)
#  b) disable all non-[main] sections in /etc/dnf/dnf.conf
#  c) create a fresh /etc/yum.repos.d/daedalus-aliyun.repo with every needed
#     repo pointing at Aliyun
#  d) dnf proxy fallback
#  e) finish with dnf repolist printing the enabled repos so the build log
#     shows right/wrong at a glance

ALIYUN_BASE="https://mirrors.aliyun.com"

# === Step 1: disable all existing .repo files ===
# Keep file names, only flip enabled=1 -> enabled=0 (other fields untouched so
# the original config is still visible when debugging)
for repo_file in /etc/yum.repos.d/*.repo; do
    if [ -f "${repo_file}" ]; then
        sed -i 's|^enabled=1|enabled=0|' "${repo_file}"
        echo "64-dnf-mirrors: disabled ${repo_file}"
    fi
done

# === Step 2: disable all non-[main] sections in /etc/dnf/dnf.conf ===
# bootc images often inline repo definitions in dnf.conf (e.g. [appstream],
# [extras]). awk rewrite: keep [main] as-is; inside any other [xxx] flip
# enabled=1 -> enabled=0; lines outside sections (none expected) stay as-is.
DNF_CONF="/etc/dnf/dnf.conf"
if [ -f "${DNF_CONF}" ]; then
    # Keep a backup for rollback/debug
    cp -p "${DNF_CONF}" "${DNF_CONF}.bak.64-dnf-mirrors"
    awk '
        BEGIN { in_non_main = 0 }
        /^\[main\]/ { in_non_main = 0; print; next }
        /^\[/        { in_non_main = 1; print; next }
        in_non_main && /^enabled=1/ { print "enabled=0"; next }
        { print }
    ' "${DNF_CONF}" > "${DNF_CONF}.new" && mv "${DNF_CONF}.new" "${DNF_CONF}"
    echo "64-dnf-mirrors: disabled all non-[main] sections in ${DNF_CONF} (备份 .bak.64-dnf-mirrors)"
fi

# === Step 3: create a fresh daedalus-aliyun.repo (all needed repos on Aliyun) ===
# dnf prefers enabled .repo files; the new file is enabled=1 and the old ones
# are all disabled=0, so even on a name clash dnf uses the enabled one (the
# daedalus- prefix avoids clashing with original names).
cat > /etc/yum.repos.d/daedalus-aliyun.repo <<'REPO_EOF'
[daedalus-aliyun-baseos]
name=Daedalus Aliyun BaseOS (AlmaLinux 10)
baseurl=https://mirrors.aliyun.com/almalinux/10/BaseOS/x86_64/os/
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-10

[daedalus-aliyun-appstream]
name=Daedalus Aliyun AppStream (AlmaLinux 10)
baseurl=https://mirrors.aliyun.com/almalinux/10/AppStream/x86_64/os/
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-10

[daedalus-aliyun-extras]
name=Daedalus Aliyun Extras (AlmaLinux 10)
baseurl=https://mirrors.aliyun.com/almalinux/10/extras/x86_64/os/
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-10

[daedalus-aliyun-highavailability]
name=Daedalus Aliyun HighAvailability (AlmaLinux 10)
baseurl=https://mirrors.aliyun.com/almalinux/10/HighAvailability/x86_64/os/
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-10

[daedalus-aliyun-crb]
name=Daedalus Aliyun CRB (AlmaLinux 10)
baseurl=https://mirrors.aliyun.com/almalinux/10/CRB/x86_64/os/
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-10

[daedalus-aliyun-epel]
name=Daedalus Aliyun EPEL 10
baseurl=https://mirrors.aliyun.com/epel/10/Everything/x86_64/
enabled=1
gpgcheck=1
# Note: cannot use file:///etc/pki/rpm-gpg/RPM-GPG-KEY-EPEL-10 -- that key file
# is installed by the epel-release package, while this script (64) runs in
# stage 0.5 (before epel-release is installed), so the file does not exist yet
# and dnf refreshing EPEL metadata dies with Curl error 37 (exit 1). Use the
# HTTPS key URL on the Aliyun mirror instead (dnf downloads and imports it).
gpgkey=https://mirrors.aliyun.com/epel/RPM-GPG-KEY-EPEL-10
REPO_EOF
echo "64-dnf-mirrors: created /etc/yum.repos.d/daedalus-aliyun.repo (6 repos 全部阿里云)"

# === Step 3.5: provide /etc/dnf/vars/releasever ===
# The kitten base image **lacks** the almalinux-release / system-release
# package and /etc/dnf/vars/ only has stream. So any repo referencing
# $releasever (such as the leftover kitten mirrorlist) requests the literal
# string "$releasever" -> 404, and dnf aborts the whole transaction because
# that repo's metadata is unreachable. Worse than slow: the image cannot
# install packages at all in a **container / builder context** -- `dnf install`
# fails and `bootc-image-builder --type iso` (which downloads Anaconda
# environment RPMs) fails outright. Provide releasever here, matching the
# /almalinux/10/ in the baseurl.
echo 10 > /etc/dnf/vars/releasever
echo "64-dnf-mirrors: 写入 /etc/dnf/vars/releasever=10(修 \$releasever 无法展开导致的 404)"

# === Step 4: dnf proxy fallback (any leftover repo goes via host proxy) ===
if [ -n "${HTTP_PROXY:-}" ]; then
    echo "proxy=${HTTP_PROXY}" >> /etc/dnf/dnf.conf
    echo "64-dnf-mirrors: dnf proxy=${HTTP_PROXY} (兜底)"
fi

# === Step 5: verify -- dnf repolist shows at a glance which repos are enabled ===
echo "===== 64-dnf-mirrors 验证 dnf repolist ====="
dnf --disablerepo="*" --enablerepo="daedalus-aliyun-*" repolist 2>&1 || true
echo "===== 验证完毕 ====="

echo "64-dnf-mirrors: 完成(nuclear: disable all + create 1 fresh .repo + dnf.conf inline disable)"
