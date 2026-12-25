# A2B —— 装出来的盘引导 + 在那块盘上升级(2026-12-25)

**关联**:`Daedalusys/daedalus-core#176`
**前序**:`../2026-11-17-a2-recalibration/EVIDENCE.md`(A2-1/A2-2 证了 install/upgrade 本身,但装出来的盘没有真的引导过;本轮补「引导装出来的盘 + 在其上升级」)
**原始输出**:`probe-a2-boot.log`(完整 probe/driver 日志)与 `a2-boot-serial.log`(guest2 串口全文,含 ANSI 控制序列)。
下面每个数字/行都在该文件里逐条对得上;引用处标注行号。

## 环境(全部取自靶场自身,不引用任何文档)

| 项 | 值 |
|---|---|
| 靶场宿主 | `Masterwet_Server`(hostname `undef-dev`),Fedora Linux 44 `7.3.3-200.fc44.x86_64`,20 核 / 15G,`/dev/kvm` 可写(`crw-rw-rw-`) |
| 宿主 bootc / podman | `bootc 1.17.1` / `podman version 5.8.9`(只做宿主侧打包与环境核对,不参与 guest 内判定) |
| **guest 内 bootc** | **`bootc 1.16.13`**(被测运行时;取自被测镜像 `localhost/daedalus-verify:base`) |
| guest 内 podman | `podman version 6.1.0` |
| 被测镜像 | `ghcr.io/daedalusys/daedalus-os:latest`,rootful 本地 `.Id`=`5b45f08f793d0123b80931ef7b79a645f305a717d19220ec8b24cda675164726`,manifest digest `sha256:9b3ddaea4f931525f85d71ca1b9f536e5571e82d8db13bbc064e940037d2caf2`;派生的 verify 镜像 `localhost/daedalus-verify:base` `.Id`=`67def03246ab4069b6db74180bacfcf62c9f50df3764185ace57727f3ace63cc`,digest `sha256:59306664fc5dd90ee567a43745e4fe1c7a5f55aa6038a3252c8028006fd37196`(guest1/guest2 都跑它) |
| guest1 盘位 | `vda` 10G(系统 qcow2,`bootc-image-builder` 出,`snapshot=on`)+ `vdb` 20G(**install 目标**,宿主上的 qcow2 文件) |
| 目标盘 | 宿主侧 `/tmp/a2b-probe/a2-boot-vdb.qcow2`;每轮 `rm -f` 后 `qemu-img create -f qcow2 ... 20G` 重建;install 后实测 `2326724608` 字节,`qemu-img info`: virtual size 20 GiB / disk size 2.17 GiB |
| qemu | QEMU `10.2.2`。guest1 由 `lib/guest-driver.sh` 起:`-machine q35,accel=kvm -cpu host -m 8192 -smp 2 -nographic`,`snapshot=on`,hostfwd `2223->22`,追加 `-drive file=<a2-boot-vdb.qcow2>,if=virtio,format=qcow2`;guest2 由探针自起(SeaBIOS,OVMF 回退未触发):`qemu-system-x86_64 -machine q35,accel=kvm -cpu host -m 8192 -smp 2 -nographic -boot c -drive file=<a2-boot-vdb.qcow2>,if=virtio,format=qcow2,snapshot=on -netdev user,id=net0,hostfwd=tcp::2224-:22 -device virtio-net,netdev=net0` |
| guest2 固件 | SeaBIOS `1.17.0-10.fc44`(串口原始第 1 行 / 第 396 行) |
| 本腿耗时 | `A2B_ELAPSED_SECONDS=305`(5 分 05 秒,脚本自记 `date +%s`;含空工作目录里 `driver_init` 派生镜像 + 出 qcow2;`probe-a2-boot.log` 第 760 行) |

## 判定总表(2026-12-25 本轮 fresh run,`判定: PASS`,`EXIT=0`)

| 判定 | 结果 | 证据(行号指 `probe-a2-boot.log`) |
|---|---|---|
| **A2B-1** guest1 内本地 registry | **PASS** | `127.0.0.1:5000` `/v2/` 回 200;镜像 `public.ecr.aws/docker/library/registry:2`(559–563 行) |
| **A2B-1b** 源镜像 push 成 registry ref 再 pull 回本地 | **PASS** | 本地 refs 含 `127.0.0.1:5000/daedalus-verify:latest`(594–598 行) |
| **A2B-2** `bootc install to-disk --wipe /dev/vdb` | **PASS** | `RC=0` **且** 目标是宿主上的 qcow2 文件、根分区 `vdb3` 上有 ostree 部署(commit=`7452282d…`)(600–648 行) |
| **A2B-3** vdb 部署 origin 是 registry ref | **PASS** | origin 整行 `container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest`(635–636 行,649 行) |
| **A2B-4** guest1 正常关机 + 宿主盘已落盘 | **PASS** | `systemctl poweroff` 后 qemu 2s 内退出;`a2-boot-vdb.qcow2` 实测 `2326724608` 字节(≥ 1 GiB),`qemu-img info` 无 stderr(651–667 行) |
| **A2B-5** guest2 引导装出来的 vdb 盘到 `login:` | **PASS** | SeaBIOS 一次成功,串口出 `10 login:`(串口第 320 行;674–678 行) |
| **A2B-6** guest2 booted 部署与 vdb 部署一致 | **PASS** | guest2 booted commit=`7452282d…` == vdb commit;origin 整行一致(680–690 行) |
| **A2B-7** guest2 `bootc upgrade --check` 报有更新 | **PASS** | `rc=0`,输出 `Update available for: docker://127.0.0.1:5000/daedalus-verify:latest`(730–737 行) |
| **A2B-8** guest2 `bootc upgrade` rc=0 且 staged | **PASS** | `rc=0`,staged digest=`sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134`(739–750 行) |
| **A2B-9** guest2 重启后同 ref、digest 变、marker 生效 | **PASS** | digest `sha256:f1bd5b61…` → `sha256:75b4f627…`,ref=`127.0.0.1:5000/daedalus-verify:latest`,marker 内容=`1798214345`(752–756 行) |

## A2B-1 / A2B-1b · registry 就绪 + 源镜像回读

`probe-a2-boot.log` 559–563 行:

```
      [[registry]]
      location = "127.0.0.1:5000"
      insecure = true
   OK 本地 registry 就绪(127.0.0.1:5000,镜像 public.ecr.aws/docker/library/registry:2)
PASS A2B-1 guest1 内 registry 就绪 (127.0.0.1:5000)
```

源镜像 push 到 `127.0.0.1:5000/daedalus-verify:latest` 再 pull 回本地后的 refs(594–598 行):

```
      ---refs---
      127.0.0.1:5000/daedalus-verify:latest
      localhost/daedalus-verify:base
      public.ecr.aws/docker/library/registry:2
PASS A2B-1b 本地已回读到 127.0.0.1:5000/daedalus-verify:latest
```

## A2B-2 · install 全文 + 分区表 + ostree admin status + origin

`probe-a2-boot.log` 600–626 行(install 输出;探针用 `tail -25` 落日志):

```
== A2B-2 · bootc install to-disk /dev/vdb ==
      The partition table has been altered.
      Calling ioctl() to re-read partition table.
      Syncing disks.
      Creating root filesystem (xfs) on device /dev/vdb3 (size=20.9 GB)
      > mkfs.xfs -f -m uuid=a7e94ab4-ce2d-428e-9e7e-0d198cec9f98 -L root /dev/vdb3
      Creating ESP filesystem
      > mkfs.fat /dev/vdb2 -n EFI-SYSTEM
      Initializing ostree layout
      layers already present: 0; layers needed: 18 (1.4 GB)
      Deploying container image...done (7 seconds)
      Bootloader: grub
      Installing bootloader via bootupd
      Added 01_users.cfg
      Added 10_blscfg.cfg
      Added 14_menu_show_once.cfg
      Added 30_uefi-firmware.cfg
      Added 41_custom.cfg
      Installed: grub.cfg
      Installed: bootuuid.cfg
      Trimming root
      .: 19.5 GiB (20934819840 bytes) trimmed
      Finalizing filesystem root
      Unmounting filesystems
      Installation complete!
      RC=0
   install rc=0
```

分区表线索(629 行 `lsblk -ln -o NAME,FSTYPE`;带尺寸的 lsblk 在 653–657 行):

```
   目标盘分区: vdb   vdb1  vdb2 vfat vdb3 xfs
      NAME    SIZE TYPE FSTYPE
      vdb      20G disk 
      ├─vdb1    1M part 
      ├─vdb2  512M part vfat
      └─vdb3 19.5G part xfs
```

`ostree admin status --sysroot=<挂载的 vdb3>`、origin 整行、loader entry(630–649 行):

```
      ---ostree-status---
        default 7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c.0
          origin: <unknown origin type>
      ---origin---
      [origin]
      container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
      ---loader-entries---
      title AlmaLinux Kitten 10 (Lion Cub) (ostree:0)
      version 1
      options root=UUID=a7e94ab4-ce2d-428e-9e7e-0d198cec9f98 rw console=ttyS0,115200n8 splash quiet loglevel=3 ostree=/ostree/boot.1/default/bb85bf89899ef2310a11ede166721a9f0d58e591bf221c83e3f0b46d4d25ffd0/0
      linux /boot/ostree/default-bb85bf89899ef2310a11ede166721a9f0d58e591bf221c83e3f0b46d4d25ffd0/vmlinuz-6.12.0-273.el10.x86_64
      initrd /boot/ostree/default-bb85bf89899ef2310a11ede166721a9f0d58e591bf221c83e3f0b46d4d25ffd0/initramfs-6.12.0-273.el10.x86_64.img
      ---end---
   loader entries 含 console=ttyS0
   loader entries 含 root=UUID=
   A2B_VDB_COMMIT=7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c
   A2B_VDB_ORIGIN=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
PASS A2B-2 install rc=0 且 vdb 根分区(vdb3)上有 ostree 部署(commit=7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c)
PASS A2B-3 vdb 部署 origin 是 registry ref(container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest)
```

## A2B-4 · 正常关机 + 宿主侧 qcow2 落盘

`probe-a2-boot.log` 651–667 行:

```
== A2B-4 · guest1 正常关机并核对宿主侧 a2-boot-vdb.qcow2 落盘 ==
   A2B-4 step1 · guest1 sync 与关停前 lsblk
      NAME    SIZE TYPE FSTYPE
      vdb      20G disk 
      ├─vdb1    1M part 
      ├─vdb2  512M part vfat
      └─vdb3 19.5G part xfs
   A2B-4 step2 · guest1 内 systemctl poweroff,轮询 qemu 退出(上限 240s)
   A2B-4 guest1 正常关机,qemu 在 2s 内退出(pid=2354327)
      -rw-r--r--. 1 root root 2326724608 Dec 25 23:58 /tmp/a2b-probe/a2-boot-vdb.qcow2
      image: /tmp/a2b-probe/a2-boot-vdb.qcow2
      file format: qcow2
      virtual size: 20 GiB (21474836480 bytes)
      disk size: 2.17 GiB
      cluster_size: 65536
   A2B-4 实测字节数: 2326724608(下限 1073741824, qemu-img info rc=0)
PASS A2B-4 宿主侧盘已落盘 (/tmp/a2b-probe/a2-boot-vdb.qcow2 实测 2326724608 字节, qemu-img info 无错误)
```

## A2B-5 / A2B-6 · guest2 串口片段 + SSH 比对

`a2-boot-serial.log` 第 1 次引导(原始行号;控制序列已略去便于阅读):

```
1:   SeaBIOS (version 1.17.0-10.fc44)
8:   Booting from Hard Disk...
10:  Welcome to GRUB!
12:  ... *AlmaLinux Kitten 10 (Lion Cub) (ostree:0)
36:  ... Booting `AlmaLinux Kitten 10 (Lion Cub) (ostree:0)'
317: AlmaLinux Kitten 10 (Lion Cub)
318: Kernel 6.12.0-273.el10.x86_64 on x86_64
320: 10 login:
```

`probe-a2-boot.log` 674–690 行:

```
== A2B-5 · 第二个 qemu 引导 a2-boot-vdb.qcow2（串口等 login:） ==
   guest2 SSH 端口: 2224
   guest2 qemu pid=2354808（SeaBIOS）,串口 → /tmp/a2b-probe/a2-boot-serial.log
   OK SeaBIOS 路径引导到 login:
PASS A2B-5 vdb 盘引导到 login:（固件=SeaBIOS）

== A2B-6 · SSH 进 guest2 并比对 booted 部署 commit 与 origin ==
   guest2 SSH 可达(等待 0s)
        default 7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c.0
          origin: <unknown origin type>
      ---origin---
      [origin]
      container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
   guest2 booted commit=7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c 期望=7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c
   guest2 booted origin=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest 期望=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
   A2B_BOOTED_BEFORE=sha256:f1bd5b6141c2d3e04180a7fa958961dd45d9ad0853694464214bd72656c302a8
PASS A2B-6 guest2 booted 部署与 vdb 部署一致（commit=7452282d9d7d0744b61084fcb3f141b649ecc1893f47a9727ce3dc7786b1453c）
```

A2B-9 reboot 后同一串口第二次引导(原始行号 391–431、710–713):

```
395: [   69.690846] reboot: Restarting system
396: SeaBIOS (version 1.17.0-10.fc44)
403: Booting from Hard Disk...
407: ... *AlmaLinux Kitten 10 (Lion Cub) (ostree:0) ... AlmaLinux Kitten 10 (Lion Cub) (ostree:1)
431: Booting `AlmaLinux Kitten 10 (Lion Cub) (ostree:0)'
710: AlmaLinux Kitten 10 (Lion Cub)
711: Kernel 6.12.0-273.el10.x86_64 on x86_64
713: 10 login:
```

(第二次引导 GRUB 菜单出现两个部署项 `ostree:0` / `ostree:1`,与 A2B-8 的 staged 部署一致。)

## A2B-7 · guest2 `bootc upgrade --check` 全文

`probe-a2-boot.log` 730–737 行:

```
== A2B-7 · guest2 bootc upgrade --check ==
      Update available for: docker://127.0.0.1:5000/daedalus-verify:latest
        Digest: sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134
      Total new layers: 19    Size: 1.4 GB
      Removed layers:   7     Size: 1.4 GB
      Added layers:     8     Size: 1.4 GB
      RC=0
PASS A2B-7 guest2 bootc upgrade --check 报有更新(rc=0)
```

## A2B-8 · upgrade 前后 digest

`probe-a2-boot.log` 739–750 行:

```
== A2B-8 · guest2 bootc upgrade 并读 staged digest ==
   upgrade 前 booted digest=sha256:f1bd5b6141c2d3e04180a7fa958961dd45d9ad0853694464214bd72656c302a8（A2B-6 记的=sha256:f1bd5b6141c2d3e04180a7fa958961dd45d9ad0853694464214bd72656c302a8）
      layers already present: 18; layers needed: 1 (158 bytes)
      Deploying...done (2 seconds)
      Queued for next boot: 127.0.0.1:5000/daedalus-verify:latest
        Digest: sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134
      Total new layers: 19    Size: 1.4 GB
      Removed layers:   7     Size: 1.4 GB
      Added layers:     8     Size: 1.4 GB
      RC=0
   A2B-8 upgrade rc=0 staged digest=sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134
PASS A2B-8 guest2 bootc upgrade rc=0 且 staged digest=sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134
```

## A2B-9 · reboot 后 booted digest / ref / marker 内容

`probe-a2-boot.log` 752–756 行:

```
== A2B-9 · guest2 reboot 后比对 booted digest / ref / marker ==
   guest2 重启前 boot_id=3b1b829c-efb4-4d06-addb-6251677e957b 重启后=5757faf9-8db2-424e-a284-291a2a6cd515
   重启后 booted digest=sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134 ref=127.0.0.1:5000/daedalus-verify:latest marker=1798214345
   重启后 origin=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
PASS A2B-9 重启后 booted digest sha256:f1bd5b6141c2d3e04180a7fa958961dd45d9ad0853694464214bd72656c302a8 → sha256:75b4f6271e58fbf58bb05befc841c066f69d27f5a50c912b965adc99fbffa134, ref=127.0.0.1:5000/daedalus-verify:latest, marker=1798214345
```

marker 文件内容:升级镜像由 guest2 内 `podman build` 派生(`RUN printf %s 1798214345 > /etc/daedalus-a2-bump`),重启后 guest2 的 `/etc/daedalus-a2-bump` 读出 `1798214345`(上面 A2B-9 判定行 `marker=1798214345`)。

## 耗时与 CI 接线判定

- 脚本自记:`A2B_ELAPSED_SECONDS=305`(`probe-a2-boot.log` 760 行;本轮起始工作目录为空,含 `driver_init` 派生镜像 + 出 qcow2)。
- **决策规则**:本腿 elapsed ≤ 15 分钟 → 留在 `deploy-verify-guest-probes`,沿用该 job 的 `VERIFY_WORK`;在 `for p in ...` 的 `probe-bootc-install-upgrade` 之后追加 `probe-a2-boot`。新腿用独立盘名 `a2-boot-vdb.qcow2`(不与 A2 探针的 `a2-vdb.qcow2` 冲突),guest2 SSH 端口 2224(不与 guest1 的 2223 冲突)。CI 里共享 `VERIFY_WORK` 时镜像/qcow2 由前面的 probe 复用,耗时只会更短。

## 残余风险 / 下一条要试的方向

1. **OVMF 路径本轮未实跑**:SeaBIOS 一次引导成功,探针里的 OVMF 回退分支没有被走到;若要保证固件二选一都验过,需要制造一次 SeaBIOS 失败(或单独跑 OVMF 分支)。
2. **升级后的状态只在本 qemu 会话内的 `snapshot=on` overlay 上验证**:这是防脏写宿主盘的有意选择;同盘多轮 upgrade / `bootc rollback` 未验。
3. **升级后二次启动串口有一行 `[FAILED] Failed to start daedalus-audit.service`**(`a2-boot-serial.log` 原始第 672 行;首次引导同 unit 是 Finished,串口第 283 行)。A2B-9 判据只覆盖 digest/ref/marker,本轮未排查该 unit 失败原因 —— 下一条方向:进 guest2 查 `systemctl status daedalus-audit` / journal,确认是派生 bump 镜像的问题还是产品缺陷。
4. 未覆盖:跨大版本 upgrade、`bootc upgrade --apply`(自动重启)语义、多 stateroot。
5. 本轮为单次实跑,没有重复运行统计。

## 复现

```bash
# 靶场侧:工作副本 rsync 到 ~/a2b-run,宿主侧 qcow2 每轮重建
rsync -a --delete tests/real-machine/ Masterwet_Server:~/a2b-run/tests/real-machine/
ssh Masterwet_Server 'cd ~/a2b-run && sudo rm -rf /tmp/a2b-probe && sudo VERIFY_WORK=/tmp/a2b-probe \
  VERIFY_IMAGE=ghcr.io/daedalusys/daedalus-os:latest bash tests/real-machine/probe-a2-boot.sh'
```
