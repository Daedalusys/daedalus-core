#!/usr/bin/env bash
# Static gate for unattended ISO installs. It touches no target machine and needs no KVM; it only
# asserts on repo artifacts, so it can run fast and early. The runs that burn real target-machine time (P2-2a/P2-2b) are done by iso-verify.sh on real hardware.
#
# Invariants asserted (each maps to a real pitfall or a security floor):
#   Rule 1  live install script exists and is executable, and picks the target disk **only from kernel args**
#           (any "auto-pick the first disk" logic is a precursor to wiping the host's real disk)
#   Rule 2  target disk must be a whole disk: the script has both an lsblk TYPE=disk check and a live-medium exclusion
#   Rule 3  no plaintext passwords / private key material in the script (password is generated randomly; only the fingerprint is recorded)
#   Rule 4  no losetup / dd-to-block-device host disk operations in the script
#   Rule 5  the system unit triggers only on live media (otherwise the installed system reinstalls forever)
#   Rule 6  iso-verify.sh still uses generic-iso and no longer depends on blueprint/kickstart
#           (measured in Task 1: generic-iso does not consume blueprint; that path is dead)
#   Rule 7  iso-verify.sh creates a fresh target qcow2 per run and self-proves live via hostfwd 2222
#   Rule 8  independent proof of successful install required by Task 2: serial completion line + partition layout assertion on the target disk
#   Rule 9  stage two (P2-2b) is a **default hard criterion** and the shipping-tier workflow sets it explicitly (never silently optional)
#
# Usage:
#   iso-autoinstall-test.sh          # static assertions; prints RESULT: SELFTEST PASS when all green
set -uo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
INST="$REPO/tests/real-machine/iso-autoinstall.sh"
UNIT="$REPO/tests/real-machine/iso-autoinstall.service"
VERIFY="$REPO/tests/real-machine/iso-verify.sh"

fail_n=0
pass_n=0
st() { # st <condition result 0/1> <label>
    if [ "$1" -eq 0 ]; then
        pass_n=$((pass_n + 1)); printf 'PASS %s\n' "$2"
    else
        fail_n=$((fail_n + 1)); printf 'FAIL %s\n' "$2"
    fi
}
has() { grep -qF -- "$1" "$2" 2>/dev/null; }
hasre() { grep -qE -- "$1" "$2" 2>/dev/null; }

# ---------------------------------------------------------- rules 1/2/3/4: install script --
if [ -f "$INST" ]; then
    st 0 "规则1 装机脚本存在:$INST"
    [ -x "$INST" ]; st $? "规则1 装机脚本带可执行位"
    has 'daedalus.install.disk=' "$INST"; st $? "规则1 装机脚本从内核参数取目标盘"
    hasre 'die .*拒绝安装|拒绝安装' "$INST"; st $? "规则1 未给目标盘时 fail-closed 拒绝执行"
    # Reverse assertion: no "auto-pick disk" logic may appear
    if hasre 'lsblk[^|]*\|[[:space:]]*head|/dev/sda|/dev/nvme0n1|first disk' "$INST"; then
        st 1 "规则1 装机脚本不得自动挑第一块盘(发现猜测式选盘)"
    else
        st 0 "规则1 装机脚本不做任何自动选盘"
    fi
    hasre 'lsblk -ndo TYPE|lsblk.*TYPE' "$INST"; st $? "规则2 目标盘要求 lsblk TYPE=disk(整盘)"
    hasre 'run/initramfs/live|live 介质' "$INST"; st $? "规则2 排除 live 介质自身所在设备"
    # Plaintext credentials: phrase matching (placeholders/variable names do not count)
    if hasre 'password=[^$"{]|rootpw[[:space:]]+--plaintext|BEGIN [A-Z ]*PRIVATE KEY' "$INST" "$UNIT"; then
        st 1 "规则3 产物里不得出现明文口令或私钥材料"
    else
        st 0 "规则3 产物里没有明文口令 / 私钥材料"
    fi
    if hasre 'losetup|dd .*of=/dev/(sd|vd|nvme)' "$INST"; then
        st 1 "规则4 不得出现 losetup / dd 到块设备的操作"
    else
        st 0 "规则4 没有宿主块设备直写操作"
    fi
    hasre 'bootc install to-disk' "$INST"; st $? "规则1 装机动作是 bootc install to-disk"
    has '--wipe' "$INST"; st $? "规则1 显式 --wipe(整盘清空是意图明确的动作)"
    has '--source-imgref' "$INST"; st $? "规则1 显式给出 --source-imgref(live 环境无隐式来源)"
    hasre 'SRC_IMGREF="registry:|registry:' "$INST"
    st $? "规则1 source-imgref 带显式 transport 前缀(bootc 拒裸 ref)"
    # Rule 10: install source may be separated from target (accelerated source), but three floors may not be broken:
    #   (a) the source override must be read and used for --source-imgref
    #   (b) --target-imgref must always be the canonical ref -- it determines the update channel of
    #       the installed system; pointing it at an accelerated mirror hands update control to a third party
    #   (c) each individual source needs a time limit: an unreachable accelerated source must fall back
    has 'DAEDALUS_INSTALL_SOURCE_IMGREF' "$INST"
    st $? "规则10 装机脚本读安装源覆盖项(加速源)"
    hasre '--source-imgref "\$SRC_IMGREF"' "$INST"
    st $? "规则10 --source-imgref 用的是源 ref"
    hasre '--target-imgref "\$IMGREF"' "$INST"
    st $? "规则10 --target-imgref 用的是规范 ref(更新通道不交给加速镜像)"
    if hasre '--target-imgref "\$SRC' "$INST"; then
        st 1 "规则10 --target-imgref 不得指向加速源"
    else
        st 0 "规则10 --target-imgref 不指向加速源"
    fi
    hasre 'timeout .*bootc install to-disk' "$INST"
    st $? "规则10 单个安装源有独立时限(加速源不通可回落)"
    # Rule 12: every attempt must start from a **clean disk**. A previous attempt (especially one
    # interrupted by timeout) leaves partitions and mount points on the target disk, and the next bootc
    # fails with "Creating rootfs: Device ... is mounted" -- that error has no mount point info and hides the real root cause.
    hasre '^[[:space:]]+umount_target_disk[[:space:]]*$' "$INST"
    st $? "规则12 循环体里调用 umount_target_disk(每次尝试前清理)"
    # Position checks only care about containment: the main flow is inside functions and for/while/done
    # are indented, so these location patterns must tolerate leading whitespace (no assertion is relaxed).
    for_line="$(grep -nE '^[[:space:]]*for src in' "$INST" | head -1 | cut -d: -f1)"
    umount_line="$(grep -n '^[[:space:]]*umount_target_disk[[:space:]]*$' "$INST" | head -1 | cut -d: -f1)"
    done_line="$(awk -v f="${for_line:-0}" 'NR>f && /^[[:space:]]*done$/ {print NR; exit}' "$INST")"
    install_line="$(grep -n 'bootc install to-disk' "$INST" | head -1 | cut -d: -f1)"
    if [ -n "$for_line" ] && [ -n "$umount_line" ] && [ -n "$done_line" ] && [ -n "$install_line" ] \
       && [ "$umount_line" -gt "$for_line" ] && [ "$umount_line" -lt "$done_line" ] \
       && [ "$umount_line" -lt "$install_line" ]; then
        st 0 "规则12 清理调用落在 for 循环体内且早于 bootc install(第 ${umount_line} 行 ∈ (${for_line}, ${done_line}))"
    else
        st 1 "规则12 清理调用必须在 for 循环体内且早于 bootc install(只清一次不算:第二次尝试仍是脏盘)"
    fi
    has '清理后仍被挂载' "$INST"
    st $? "规则12 清理后仍被占用时当场报出挂载点(不给 bootc 那句无信息的错)"
    # Only code lines: mentioning umount -l in comments (explaining why not) is not a violation.
    if grep -v '^[[:space:]]*#' "$INST" | grep -qE 'umount[[:space:]]+-l'; then
        st 1 "规则12 不得用 lazy umount(-l):它把挂载从 mountinfo 摘掉,后置检查会看不见残留"
    else
        st 0 "规则12 不用 lazy umount(busy 时直接报错收工)"
    fi
    # Rule 13: timeout sends only SIGTERM by default. Adding SIGKILL guarantees the **process** dies and
    # stops pulling images/writing disk; it does not clean mount points (mounts are kernel state and remain after SIGKILL).
    hasre 'timeout --kill-after=' "$INST"
    st $? "规则13 timeout 带 --kill-after(SIGTERM 被忽略时补 SIGKILL)"
    hasre 'case "\$rc" in' "$INST"
    st $? "规则13 失败按 rc 分情况报告(case 判定,不是消息里的字样)"
    hasre '124\)' "$INST"; st $? "规则13 超时(rc=124)单独报告"
    hasre '137\)' "$INST"; st $? "规则13 SIGKILL(rc=137)单独报告"
    # Rule 14: one log per attempt. Keeping only the last one means the first failure is never visible.
    hasre 'INSTALL_LOG\.\$attempt' "$INST"
    st $? "规则14 每次尝试一份日志(不是只有最后一份)"
    has 'for f in "$INSTALL_LOG"*' "$INST"
    st $? "规则14 die 把所有尝试的日志倒进串口"

    # Rule 15: optional proxy channel. Two hard constraints:
    #   (a) the value comes only from repo secret / SMBIOS, **never into the repo, logs, or ISO**;
    #   (b) the proxy is only a **transport channel** -- when a proxy is configured only the canonical ref is used, never another third-party mirror.
    has 'DAEDALUS_INSTALL_HTTP_PROXY' "$INST"
    st $? "规则15 装机脚本支持代理配置(conf 通道,供本地/诊断用)"
    has '/sys/class/dmi/id/product_serial' "$INST"
    st $? "规则15 装机脚本从 SMBIOS 读代理(常规通道:地址不烘进 ISO)"
    has 'export HTTPS_PROXY=' "$INST"
    st $? "规则15 代理导出到 bootc 拉取环境"
    has '*@*) die' "$INST"
    st $? "规则15 带凭据的代理地址一律拒绝(凭据会进串口日志)"
    # Reverse assertion: the address must not appear in any say/echo (serial logs and artifacts would carry it).
    if grep -nE 'say .*\$HTTP_PROXY_URL|echo .*\$HTTP_PROXY_URL|printf .*\$HTTP_PROXY_URL' "$INST" >/dev/null 2>&1; then
        st 1 "规则15 代理地址不得被打印(会进串口日志与 artifact)"
    else
        st 0 "规则15 代理地址不被打印"
    fi
    proxy_line="$(grep -n 'if \[ -n "\$HTTP_PROXY_URL" \]' "$INST" | head -1 | cut -d: -f1)"
    ret_line="$(awk -v p="${proxy_line:-0}" 'NR>p && /^[[:space:]]*return$/ {print NR; exit}' "$INST")"
    src_line="$(grep -n 'SOURCES+=("\$SRC_REF")' "$INST" | head -1 | cut -d: -f1)"
    if [ -n "$proxy_line" ] && [ -n "$ret_line" ] && [ -n "$src_line" ] \
       && [ "$proxy_line" -lt "$ret_line" ] && [ "$ret_line" -lt "$src_line" ]; then
        st 0 "规则15 配了代理就只走规范 ref(加速镜像分支在 return 之后)"
    else
        st 1 "规则15 代理分支必须先 return,SRC_REF 只留在无代理分支(proxy=${proxy_line:-?} ret=${ret_line:-?} src=${src_line:-?})"
    fi
else
    st 1 "规则1 装机脚本存在:$INST"
fi

# -------------------------------------------------------------- rule 5: system unit --
if [ -f "$UNIT" ]; then
    st 0 "规则5 单元文件存在:$UNIT"
    hasre 'ConditionKernelCommandLine=.*rd\.live\.image' "$UNIT"
    st $? "规则5 单元只在 live 介质触发(装好的系统不具备 rd.live.image)"
    has 'WantedBy=multi-user.target' "$UNIT"; st $? "规则5 单元挂在 multi-user.target"
else
    st 1 "规则5 单元文件存在:$UNIT"
fi

# ---------------------------------------------------------- rules 6/7/8: iso-verify --
if [ -f "$VERIFY" ]; then
    hasre 'generic-iso' "$VERIFY"; st $? "规则6 iso-verify.sh 仍用 generic-iso"
    # Reverse assertion: do not pass blueprint through and do not reference kickstart templates.
    # (The script header explains why this path is dead, so the word in comments is not a violation; this checks **usage**.)
    if hasre -- '--blueprint|iso-kickstart' "$VERIFY"; then
        st 1 "规则6 iso-verify.sh 不得再依赖 blueprint/kickstart(generic-iso 不消费 blueprint)"
    else
        st 0 "规则6 iso-verify.sh 不再把 blueprint / kickstart 当真用"
    fi
    has '2026-11-06-iso-blueprint.md' "$VERIFY"
    st $? "规则6 脚本里锚定了 Task 1 探查笔记(避免有人再走回头路)"
    hasre 'SSH_PORT="\$\{VERIFY_SSH_PORT:-2222\}"' "$VERIFY"
    st $? "规则7 live 自证端口可配(默认 2222;并行 worker 用 VERIFY_SSH_PORT 避让)"
    hasre 'hostfwd=tcp::.*-:22' "$VERIFY"; st $? "规则7 live 自证走 hostfwd"
    hasre 'qemu-img create' "$VERIFY"; st $? "规则7 每次新建目标盘 qcow2(不复用旧盘)"
    hasre 'daedalus\.install\.disk=/dev/vda' "$VERIFY"; st $? "规则7 目标盘通过内核参数点名"
    # The upstream iso.yaml field name is kernel_args; writing kernelargs would be silently ignored (measured)
    has 'kernel_args:' "$VERIFY"; st $? "规则7 iso.yaml 用上游的 kernel_args 字段名"
    hasre 'live-cmdline|daedalus\.install\.disk=' "$VERIFY"
    st $? "规则7 运行时校验内核参数是否真的带上了目标盘"
    has 'login:' "$VERIFY"; st $? "规则8 判据含装好后系统的 login:"
    hasre 'fdisk -l|sfdisk -d|parted -s' "$VERIFY"; st $? "规则8 独立断言目标盘有分区表"
    hasre 'INSTALLED_LOGIN|LIVE_OK' "$VERIFY"; st $? "规则8 判定态含 live 自证与装机完成两级"
    hasre 'findmnt' "$VERIFY"; st $? "规则7 live 自证断言根是 live 介质"
    # Rule 9: stage two must be a **default hard criterion**, and the shipping-tier workflow must
    # also set it explicitly -- otherwise any regression in the install chain (unit / kernel args / dmsquash-live) is masked as green by LIVE_OK.
    hasre 'VERIFY_REQUIRE_INSTALL:-1' "$VERIFY"; st $? "规则9 脚本默认要求装完能引导(不是可选)"
    # Rule 11 (changed): the external accelerated mirror (ghcr.1ms.run) is **retired** -- guest pulls go only through the proxy.
    # It was a single point of failure: blobs redirect to another CDN host, and measured TLS handshake timeouts or whole-leg hangs
    # turned the leg red (core#138: 4 of the last 5 runs red). This gate guards **against bringing it back**.
    # Only **non-comment lines** are checked: comments documenting that it is retired are correct and must not turn it red.
    verify_code="$(grep -vE '^[[:space:]]*#' "$VERIFY" 2>/dev/null)"
    if printf '%s\n' "$verify_code" | grep -qE 'VERIFY_INSTALL_MIRROR|INSTALL_MIRROR=|INSTALL_SOURCE_REF='; then
        st 1 "规则11 iso-verify.sh 不得再读/再算加速镜像(VERIFY_INSTALL_MIRROR / INSTALL_MIRROR / INSTALL_SOURCE_REF)"
    else
        st 0 "规则11 iso-verify.sh 里没有加速镜像的可执行落点"
    fi
    has 'ISO_INSTALL_PROXY' "$VERIFY"; st $? "规则15 iso-verify.sh 读 workflow 注入的代理"
    has 'VERIFY_INSTALL_PROXY:-}' "$VERIFY"; st $? "规则15 runner 环境可兜底;默认空(不配代理时行为不变)"
    # The proxy only matters for installs inside the guest; the host build container must **never** get it:
    # podman passes proxy env vars into RUN steps verbatim, and 127.0.0.1 inside the container is the container itself,
    # so dnf reports "Failed to connect to 127.0.0.1 port 7890" and payload derivation fails
    # (measured in run 43664603334). The host can reach ghcr anyway.
    if has 'export HTTPS_PROXY=' "$VERIFY"; then
        st 1 "规则15 宿主侧不得 export 代理(podman build 会把 127.0.0.1 递进构建容器 → dnf 连不上)"
    else
        st 0 "规则15 宿主侧不 export 代理(只经 SMBIOS 递 guest)"
    fi
    hasre 'podman build .*--http-proxy=false' "$VERIFY"; st $? "规则15 构建容器显式 --http-proxy=false(runner 环境残留的代理也不许漏进去)"
    has 'smbios' "$VERIFY"; st $? "规则15 代理经 QEMU SMBIOS 递进 guest"
    has '*@*) die' "$VERIFY"; st $? "规则15 verify 侧也拒绝带凭据的代理"
    # Reverse assertion: the proxy must **not** be written into the payload's conf (the payload is baked
    # into the ISO and promoted as a Release asset -- the address must not stay there).
    if hasre 'DAEDALUS_INSTALL_HTTP_PROXY=%s' "$VERIFY"; then
        st 1 "规则15 代理不得写进 payload 的 iso-install.conf(会随 ISO 进 Release)"
    else
        st 0 "规则15 代理不写进 payload(只经 SMBIOS 递入)"
    fi
    if [ -f "$REPO/.github/workflows/build.yml" ]; then
        hasre 'secrets\.ISO_INSTALL_PROXY' "$REPO/.github/workflows/build.yml"
        st $? "规则15 出货档 workflow 从仓库 secret 取代理值(值不进仓库)"
        has 'ISO_INSTALL_PROXY="$PROXY"' "$REPO/.github/workflows/build.yml"
        st $? "规则15 代理经显式变量透传过 sudo(否则会被 sudo 清掉)"
        # Reverse assertion: do not set VERIFY_INSTALL_PROXY directly -- an empty value would override the runner's env var of the same name.
        if grep -nE '^[[:space:]]+VERIFY_INSTALL_PROXY:' "$REPO/.github/workflows/build.yml" >/dev/null 2>&1; then
            st 1 "规则15 workflow 不得直接设 VERIFY_INSTALL_PROXY(空值会覆盖 runner 环境)"
        else
            st 0 "规则15 workflow 不覆盖 runner 的 VERIFY_INSTALL_PROXY"
        fi
        # Reverse assertion: no literal proxy address may appear in the workflow.
        if grep -nE 'https?://(127\.0\.0\.1|localhost|10\.0\.2\.2):[0-9]+' "$REPO/.github/workflows/build.yml" >/dev/null 2>&1; then
            st 1 "规则15 workflow 里不得出现字面代理地址(一律走 secret)"
        else
            st 0 "规则15 workflow 里没有字面代理地址"
        fi
    fi
    if [ -f "$REPO/.github/workflows/build.yml" ]; then
        wf_code="$(grep -vE '^[[:space:]]*#' "$REPO/.github/workflows/build.yml" 2>/dev/null)"
        if printf '%s\n' "$wf_code" | grep -qE 'VERIFY_INSTALL_MIRROR'; then
            st 1 "规则11 出货档 workflow 不得再设 VERIFY_INSTALL_MIRROR(加速源退役)"
        else
            st 0 "规则11 出货档 workflow 不再配置加速源"
        fi
        if printf '%s\n' "$wf_code" | grep -qE '1ms\.run|dockerproxy|mirror\.'; then
            st 1 "规则11 出货档 workflow 的可执行行里不得出现第三方加速器地址"
        else
            st 0 "规则11 出货档 workflow 的可执行行里没有第三方加速器地址"
        fi
    else
        st 1 "规则11 出货档 workflow 存在:$REPO/.github/workflows/build.yml"
    fi
    if [ -f "$REPO/.github/workflows/build.yml" ]; then
        hasre 'VERIFY_REQUIRE_INSTALL: "?1"?' "$REPO/.github/workflows/build.yml"
        st $? "规则9 出货档 workflow 显式设 VERIFY_REQUIRE_INSTALL: 1"
    else
        st 1 "规则9 出货档 workflow 存在:$REPO/.github/workflows/build.yml"
    fi
else
    st 1 "规则6 iso-verify.sh 存在:$VERIFY"
fi

echo
printf -- '---------------- %d 条通过 / %d 条失败 ----------------\n' "$pass_n" "$fail_n"
if [ "$fail_n" -eq 0 ]; then
    echo "RESULT: SELFTEST PASS"
    exit 0
fi
echo "RESULT: SELFTEST FAIL ($fail_n)"
exit 1
