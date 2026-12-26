# A2B —— 装出来的盘引导 + 在那块盘上升级(2026-12-25)

**关联**:`Daedalusys/daedalus-core#176`
**前序**:`../2026-11-17-a2-recalibration/EVIDENCE.md`(A2-1/A2-2 证了 install/upgrade 本身,但装出来的盘没有真的引导过;本轮补「引导装出来的盘 + 在其上升级」)
**原始输出**:`probe-a2-boot.log`(843 行,probe/driver 完整日志)与 `a2-boot-serial.log`(714 行,guest2 串口全文,含 ANSI 控制序列)。
**本轮实跑窗口**:2026-12-26 00:49:35 → 00:54:36(靶场宿主时钟,+0800;日志里 `A2B_ELAPSED_SECONDS=300` 与之相符)。归档目录沿用任务开立日 `2026-12-25`,里面的两个日志是这一轮 fresh run 的产物。

**引用口径**:下面「判定总表」与各节的原文块均**逐字复制**自这两个文件并标注行号;环境表每行给出出处(文件 + 行号),本轮没采集到的项写「未采集」,不留无出处的数字。串口摘录已剥除控制序列,省略处以 `…(略)…` 标出,行号前缀是**原始文件行号**,不是连续输出。

## 环境(全部取自本轮靶场自身,不引用任何文档)

| 项 | 值 | 出处 |
|---|---|---|
| 靶场宿主内核 | `7.3.3-200.fc44.x86_64`(`Linux undef-dev 7.3.3-200.fc44.x86_64 #1 SMP PREEMPT_DYNAMIC ... x86_64 GNU/Linux`) | `probe-a2-boot.log:4` |
| 靶场主机名 | `undef-dev`(SSH 别名 `Masterwet_Server`) | `probe-a2-boot.log:6` |
| 宿主 CPU / 内存 | `20` 核;`Mem: 15Gi`(total) | `probe-a2-boot.log:8` / `:11` |
| 宿主 QEMU | `10.2.2`(`qemu-10.2.2-1.fc44`) | `probe-a2-boot.log:14` |
| 宿主 podman | `5.8.9` | `probe-a2-boot.log:18` |
| 宿主 bootc | `1.17.1`(只做宿主侧打包与环境核对,不参与 guest 内判定) | `probe-a2-boot.log:26` |
| **guest 内 bootc** | **`1.16.13`**(被测运行时,读自装出来的系统内部) | `probe-a2-boot.log:749` |
| guest 内 podman | `6.1.0` | `probe-a2-boot.log:752` |
| guest 内内核 | `6.12.0-273.el10.x86_64`(guest2 内 `Linux 10.0.2.15 ...`) | `probe-a2-boot.log:760` |
| guest2 固件 | SeaBIOS `1.17.0-10.fc44` | `a2-boot-serial.log:1` / `:400` |
| 被测源镜像 | `ghcr.io/daedalusys/daedalus-os:latest`,rootful 本地 `.Id`=`5b45f08f793d0123b80931ef7b79a645f305a717d19220ec8b24cda675164726`,manifest digest `sha256:9b3ddaea4f931525f85d71ca1b9f536e5571e82d8db13bbc064e940037d2caf2` | `probe-a2-boot.log:577` |
| 派生 verify 镜像 | `localhost/daedalus-verify:base`,`.Id`=`90373827fec999cecf16911e20c2903e28df95c1b65f8ce39c75c0db2e0933d1`,digest `sha256:ef1f10bdcfbc15f38c1cf8cc47dcf7c754cf03b5205621fbf11e192cbcd4ba44`(guest1/guest2 都跑它) | `probe-a2-boot.log:579` |
| guest1 系统盘 | `bootc-image-builder` 出的 qcow2(文件 1.3G) | `probe-a2-boot.log:573`;虚拟容量本轮**未采集** |
| 目标盘 | `$DRIVER_WORK/a2-boot-vdb.qcow2`(本轮 `VERIFY_WORK=/tmp/a2b-probe` ⇒ `/tmp/a2b-probe/a2-boot-vdb.qcow2`);每轮 `rm -f` 后 `qemu-img create -f qcow2 ... 20G` 重建 | 脚本 `tests/real-machine/probe-a2-boot.sh:108-110`;日志 `probe-a2-boot.log:726-727` |
| 目标盘落盘实测 | `2322137088` 字节;`virtual size: 20 GiB` / `disk size: 2.16 GiB` | `probe-a2-boot.log:726-732` |
| guest1 SSH 端口 | `2223` | `probe-a2-boot.log:581` |
| guest2 SSH 端口 | `2224` | `probe-a2-boot.log:741` |
| 本腿耗时 | `A2B_ELAPSED_SECONDS=300`(5 分 00 秒,脚本自记 `date +%s`) | `probe-a2-boot.log:843` |
| 一次性 verify 口令 | 明文出现在日志里(`+ echo verify:...`),与既往归档同一做法,记一笔 | `probe-a2-boot.log:38` |

宿主环境采集块(`probe-a2-boot.log:3-26`):

```
      --- uname -a ---
      Linux undef-dev 7.3.3-200.fc44.x86_64 #1 SMP PREEMPT_DYNAMIC Fri Nov  6 20:34:09 UTC 2026 x86_64 GNU/Linux
      --- hostname ---
      undef-dev
      --- nproc ---
      20
      --- free -h ---
                     total        used        free      shared  buff/cache   available
      Mem:            15Gi       3.3Gi        10Gi       101Mi       2.3Gi        12Gi
      Swap:          8.0Gi       3.3Gi       4.7Gi
      --- qemu-system-x86_64 --version ---
      QEMU emulator version 10.2.2 (qemu-10.2.2-1.fc44)
      Copyright (c) 2003-2025 Fabrice Bellard and the QEMU Project developers
      --- podman version (host) ---
      Client:        Podman Engine
      Version:       5.8.9
      API Version:   5.8.9
      Go Version:    go1.26.9-X:nodwarf5
      Git Commit:    40030f4073bd4e1bf4f2fd9df2f6952b4d9d350a
      Built:         Mon Oct 12 08:00:00 2026
      Build Origin:  Fedora Project
      OS/Arch:       linux/amd64
      --- bootc --version (host) ---
      bootc 1.17.1
```

被测镜像采集块(`probe-a2-boot.log:576-579`):

```
      --- source image (ghcr.io/daedalusys/daedalus-os:latest) ---
      Id=5b45f08f793d0123b80931ef7b79a645f305a717d19220ec8b24cda675164726 Digest=sha256:9b3ddaea4f931525f85d71ca1b9f536e5571e82d8db13bbc064e940037d2caf2 RepoDigests=[ghcr.io/daedalusys/daedalus-os@sha256:9b3ddaea4f931525f85d71ca1b9f536e5571e82d8db13bbc064e940037d2caf2]
      --- derived verify image (localhost/daedalus-verify:base) ---
      Id=90373827fec999cecf16911e20c2903e28df95c1b65f8ce39c75c0db2e0933d1 Digest=sha256:ef1f10bdcfbc15f38c1cf8cc47dcf7c754cf03b5205621fbf11e192cbcd4ba44
```

## 判定总表(本轮 fresh run:`判定: PASS`,`EXIT=0`)

总判定与退出码(`probe-a2-boot.log:840-843`):

```
判定: PASS
EXIT=0

A2B_ELAPSED_SECONDS=300
```

| 判定 | 结果 | 证据(行号指 `probe-a2-boot.log`) |
|---|---|---|
| **A2B-1** guest1 内本地 registry | **PASS** | 就绪探测 `wget 退出码=0 响应体={}`(`:591`),`registries.conf` 三行(`:592-594`),PASS 行 `:596` |
| **A2B-1b** 源镜像 push 成 registry ref 再 pull 回本地 | **PASS** | 本地 refs 含 `127.0.0.1:5000/daedalus-verify:latest`(`:627-630`),PASS 行 `:631` |
| **A2B-2** `bootc install to-disk --wipe /dev/vdb` | **PASS** | install 输出全文(`:634-691`)+ `install rc=0`(`:692`);根分区 `vdb3` 上有 ostree 部署,commit=`a774d919…`(`:712`),PASS 行 `:714` |
| **A2B-3** vdb 部署 origin 是 registry ref | **PASS** | origin 整行 `container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest`(`:702`,`:713`),PASS 行 `:715` |
| **A2B-4** guest1 正常关机 + 宿主盘已落盘 | **PASS** | `systemctl poweroff` 后 qemu 2s 内退出(`:725`);`a2-boot-vdb.qcow2` 实测 `2322137088` 字节(≥ 1 GiB),`qemu-img info` 无 stderr(`:726-732`),PASS 行 `:733` |
| **A2B-5** guest2 引导装出来的 vdb 盘到 `login:` | **PASS** | SeaBIOS 一次成功(`:743`),串口出 `10 login:`(`a2-boot-serial.log:317`),PASS 行 `:744` |
| **A2B-6** guest2 booted 部署与 vdb 部署一致 | **PASS** | guest2 booted commit=`a774d919…` == vdb commit,origin 整行一致(`:766-767`),PASS 行 `:769` |
| **A2B-7** guest2 `bootc upgrade --check` 报有更新 | **PASS** | `rc=0`,输出 `Update available for: docker://127.0.0.1:5000/daedalus-verify:latest`(`:811-816`),PASS 行 `:817` |
| **A2B-8** guest2 `bootc upgrade` rc=0 且 staged | **PASS** | `rc=0`,staged digest=`sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a`(`:829`),PASS 行 `:830` |
| **A2B-9** guest2 重启后同 ref、digest 变、marker 生效 | **PASS** | digest `sha256:0d3ed500…` → `sha256:2a3143ff…`,ref=`127.0.0.1:5000/daedalus-verify:latest`,marker=`1798217629`(`:834`),PASS 行 `:836` |

## A2B-1 / A2B-1b · registry 就绪 + 源镜像回读

`probe-a2-boot.log:591-596`:

```
      [registry /v2/ 探测] wget 退出码=0 响应体={}
      [[registry]]
      location = "127.0.0.1:5000"
      insecure = true
   OK 本地 registry 就绪(127.0.0.1:5000,镜像 public.ecr.aws/docker/library/registry:2)
PASS A2B-1 guest1 内 registry 就绪 (127.0.0.1:5000)
```

源镜像 push 到 `127.0.0.1:5000/daedalus-verify:latest` 再 pull 回本地后的 refs(`probe-a2-boot.log:627-631`):

```
      ---refs---
      127.0.0.1:5000/daedalus-verify:latest
      localhost/daedalus-verify:base
      public.ecr.aws/docker/library/registry:2
PASS A2B-1b 本地已回读到 127.0.0.1:5000/daedalus-verify:latest
```

## A2B-2 · install 全文 + 分区表 + ostree admin status + origin

install 输出**全文**(探针整段落日志;本轮 58 行,未触发 >200 行的截断分支,日志里没有 `截断` 标记)——`probe-a2-boot.log:633-692`:

```
== A2B-2 · bootc install to-disk /dev/vdb ==
      Installing image: docker://127.0.0.1:5000/daedalus-verify:latest
      Digest: sha256:0d3ed50091bd8b8a9ad54192316ee4786515cbb795e7528a627bf7c05af910d0
      Wiping /dev/vdb
      Wiping device /dev/vdb
      Block setup: direct
             Size: 21474836480
           Serial: <unknown>
            Model: <unknown>
       Partitions: UUID
      Checking that no-one is using this disk right now ... OK
      
      Disk /dev/vdb: 20 GiB, 21474836480 bytes, 41943040 sectors
      Units: sectors of 1 * 512 = 512 bytes
      Sector size (logical/physical): 512 bytes / 512 bytes
      I/O size (minimum/optimal): 512 bytes / 512 bytes
      
      >>> Script header accepted.
      >>> Script header accepted.
      >>> Created a new GPT disklabel (GUID: 925BE59E-47E5-4AB3-9163-4770D1D46A60).
      /dev/vdb1: Created a new partition 1 of type 'BIOS boot' and of size 1 MiB.
      /dev/vdb2: Created a new partition 2 of type 'EFI System' and of size 512 MiB.
      /dev/vdb3: Created a new partition 3 of type 'Linux root (x86-64)' and of size 19.5 GiB.
      /dev/vdb4: Done.
      
      New situation:
      Disklabel type: gpt
      Disk identifier: 925BE59E-47E5-4AB3-9163-4770D1D46A60
      
      Device       Start      End  Sectors  Size Type
      /dev/vdb1     2048     4095     2048    1M BIOS boot
      /dev/vdb2     4096  1052671  1048576  512M EFI System
      /dev/vdb3  1052672 41940991 40888320 19.5G Linux root (x86-64)
      
      The partition table has been altered.
      Calling ioctl() to re-read partition table.
      Syncing disks.
      Creating root filesystem (xfs) on device /dev/vdb3 (size=20.9 GB)
      > mkfs.xfs -f -m uuid=f1283cbe-5234-482a-9109-6f8afab18d95 -L root /dev/vdb3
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

分区表线索(`:695` 的 `lsblk -ln -o NAME,FSTYPE`;带尺寸的 lsblk 在 `:719-723`):

```
   目标盘分区: vdb   vdb1  vdb2 vfat vdb3 xfs
```

```
      NAME    SIZE TYPE FSTYPE
      vdb      20G disk 
      ├─vdb1    1M part 
      ├─vdb2  512M part vfat
      └─vdb3 19.5G part xfs
```

`ostree admin status --sysroot=<挂载的 vdb3>`、origin 整行、loader entry(`:696-715`):

```
      [候选根分区 vdb3] /mnt/a2bprobe/ostree/deploy
      ---ostree-status---
        default a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d.0
          origin: <unknown origin type>
      ---origin---
      [origin]
      container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
      ---loader-entries---
      title AlmaLinux Kitten 10 (Lion Cub) (ostree:0)
      version 1
      options root=UUID=f1283cbe-5234-482a-9109-6f8afab18d95 rw console=ttyS0,115200n8 splash quiet loglevel=3 ostree=/ostree/boot.1/default/bb85bf89899ef2310a11ede166721a9f0d58e591bf221c83e3f0b46d4d25ffd0/0
      linux /boot/ostree/default-bb85bf89899ef2310a11ede166721a9f0d58e591bf221c83e3f0b46d4d25ffd0/vmlinuz-6.12.0-273.el10.x86_64
      initrd /boot/ostree/default-bb85bf89899ef2310a11ede166721a9f0d58e591bf221c83e3f0b46d4d25ffd0/initramfs-6.12.0-273.el10.x86_64.img
      ---end---
   loader entries 含 console=ttyS0
   loader entries 含 root=UUID=
   A2B_VDB_COMMIT=a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d
   A2B_VDB_ORIGIN=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
PASS A2B-2 install rc=0 且 vdb 根分区(vdb3)上有 ostree 部署(commit=a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d)
PASS A2B-3 vdb 部署 origin 是 registry ref(container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest)
```

## A2B-4 · 正常关机 + 宿主侧 qcow2 落盘

`probe-a2-boot.log:717-733`:

```
== A2B-4 · guest1 正常关机并核对宿主侧 a2-boot-vdb.qcow2 落盘 ==
   A2B-4 step1 · guest1 sync 与关停前 lsblk
      NAME    SIZE TYPE FSTYPE
      vdb      20G disk 
      ├─vdb1    1M part 
      ├─vdb2  512M part vfat
      └─vdb3 19.5G part xfs
   A2B-4 step2 · guest1 内 systemctl poweroff,轮询 qemu 退出(上限 240s)
   A2B-4 guest1 正常关机,qemu 在 2s 内退出(pid=2372143)
      -rw-r--r--. 1 root root 2322137088 Dec 26 00:53 /tmp/a2b-probe/a2-boot-vdb.qcow2
      image: /tmp/a2b-probe/a2-boot-vdb.qcow2
      file format: qcow2
      virtual size: 20 GiB (21474836480 bytes)
      disk size: 2.16 GiB
      cluster_size: 65536
   A2B-4 实测字节数: 2322137088(下限 1073741824, qemu-img info rc=0)
PASS A2B-4 宿主侧盘已落盘 (/tmp/a2b-probe/a2-boot-vdb.qcow2 实测 2322137088 字节, qemu-img info 无错误)
```

Task 1 变量最终值(`:735-738`):

```
== A2B-4 step4 · Task 1 变量最终值 ==
   A2B_VDB_COMMIT=a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d
   A2B_VDB_ORIGIN=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
   A2B_REF=127.0.0.1:5000/daedalus-verify:latest
```

## A2B-5 / A2B-6 · guest2 串口片段 + SSH 比对

`a2-boot-serial.log` 第 1 次引导摘录(行号 = 原文件行号;控制序列已剥除,长度不一的缩进行是原行截断,`…(略)…` 是本次略去的部分):

```
1:   SeaBIOS (version 1.17.0-10.fc44)
8:   Booting from Hard Disk...
10:  Welcome to GRUB!
      …(略:GRUB 菜单框线、条目列表与按键提示)…
12:        before booting or `c' for a command-line.                            *AlmaLinux Kitten 10 (Lion Cub) (ostree:0)
      …(略)…
36:     The highlighted entry will be executed automatically in 0s.                   Booting `AlmaLinux Kitten 10 (Lion Cub) (ostree:0)'
      …(略:内核与服务启动日志)…
284: [  OK  ] Finished daedalus-audit.service - …S Audit Log Initialization Service.
      …(略)…
314: AlmaLinux Kitten 10 (Lion Cub)
315: Kernel 6.12.0-273.el10.x86_64 on x86_64
317: 10 login: [  OK  ] Stopped user@1001.service - User Manager for UID 1001.
```

(第 284 行是本次引导里 `daedalus-audit.service` **正常 Finished**;第二次引导同一 unit 起不来,见「残余风险」第 3 条。)

`probe-a2-boot.log:740-769`:

```
== A2B-5 · 第二个 qemu 引导 a2-boot-vdb.qcow2（串口等 login:） ==
   guest2 SSH 端口: 2224
   guest2 qemu pid=2372664（SeaBIOS）,串口 → /tmp/a2b-probe/a2-boot-serial.log
   OK SeaBIOS 路径引导到 login:
PASS A2B-5 vdb 盘引导到 login:（固件=SeaBIOS）

== A2B-6 · SSH 进 guest2 并比对 booted 部署 commit 与 origin ==
   guest2 SSH 可达(等待 0s)
      --- bootc ---
      bootc 1.16.13
      --- podman ---
      Client:        Podman Engine
      Version:       6.1.0
      API Version:   6.1.0
      Go Version:    go1.26.5 (Red Hat 1.26.5-1.el10.alma.1)
      Git Commit:    cade97a52ebdf9dbf9e81de8009015776837a074
      Built:         Sat Aug 22 00:00:00 2026
      Build Origin:  AlmaLinux Packaging Team <packager@almalinux.org>
      OS/Arch:       linux/amd64
      --- uname ---
      Linux 10.0.2.15 6.12.0-273.el10.x86_64 #1 SMP PREEMPT_DYNAMIC Thu Oct  8 14:07:23 EDT 2026 x86_64 GNU/Linux
        default a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d.0
          origin: <unknown origin type>
      ---origin---
      [origin]
      container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
   guest2 booted commit=a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d 期望=a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d
   guest2 booted origin=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest 期望=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
   A2B_BOOTED_BEFORE=sha256:0d3ed50091bd8b8a9ad54192316ee4786515cbb795e7528a627bf7c05af910d0
PASS A2B-6 guest2 booted 部署与 vdb 部署一致（commit=a774d919925a365d92ec7af13827ebe142b20f58804faeb60c07487ae0ffb59d）
```

guest2 内运行时版本采集段(`:748-760`,与上块同源,单独摘出便于对账):

```
      --- bootc ---
      bootc 1.16.13
      --- podman ---
      Client:        Podman Engine
      Version:       6.1.0
      API Version:   6.1.0
      Go Version:    go1.26.5 (Red Hat 1.26.5-1.el10.alma.1)
      Git Commit:    cade97a52ebdf9dbf9e81de8009015776837a074
      Built:         Sat Aug 22 00:00:00 2026
      Build Origin:  AlmaLinux Packaging Team <packager@almalinux.org>
      OS/Arch:       linux/amd64
      --- uname ---
      Linux 10.0.2.15 6.12.0-273.el10.x86_64 #1 SMP PREEMPT_DYNAMIC Thu Oct  8 14:07:23 EDT 2026 x86_64 GNU/Linux
```

A2B-9 reboot 后同一串口第二次引导(`a2-boot-serial.log:399-411` 与 `:674-714`;两段之间**不连续**,已用 `…(略)…` 分隔):

```
399: [   70.401861] reboot: Restarting system
400: SeaBIOS (version 1.17.0-10.fc44)
407: Booting from Hard Disk...
409: Welcome to GRUB!
      …(略:GRUB 菜单框线、条目列表与按键提示)…
411: *AlmaLinux Kitten 10 (Lion Cub) (ostree:0) … AlmaLinux Kitten 10 (Lion Cub) (ostree:1)
      …(略:两次引导之间的全部内核与服务日志)…
674: [FAILED] Failed to start daedalus-audit.ser…S Audit Log Initialization Service.
675: See 'systemctl status daedalus-audit.service' for details.
      …(略)…
711: AlmaLinux Kitten 10 (Lion Cub)
712: Kernel 6.12.0-273.el10.x86_64 on x86_64
714: 10 login: qemu-system-x86_64: terminating on signal 15 from pid 2360288 (bash)
```

(第二次引导 GRUB 菜单出现两个部署项 `ostree:0` / `ostree:1`,与 A2B-8 的 staged 部署一致。`a2-boot-serial.log:714` 行尾的 `qemu-system-x86_64: terminating on signal 15` 是探针收尾时关 guest2 的 qemu 留下的,属预期。)

## A2B-7 前置 · guest2 内本地 registry + 基底镜像 load

`probe-a2-boot.log:771-776`:

```
== A2B-7 前置 · guest2 内本地 registry（同地址 127.0.0.1:5000） ==
      [guest2 registry /v2/ 探测] wget 退出码=0 响应体={}
      [[registry]]
      location = "127.0.0.1:5000"
      insecure = true
   OK guest2 本地 registry 就绪(127.0.0.1:5000)
```

`probe-a2-boot.log:778-808`(blob 拷贝逐行输出 779-799 已用 `…(略)…` 标出):

```
== A2B-7/8/9 前置 · 基底镜像进 guest2，派生新 digest 推到 127.0.0.1:5000/daedalus-verify:latest ==
      …(略:blob 拷贝逐行输出,共 21 行:779-799)…
      Loaded image: localhost/daedalus-verify:base
   guest2 本地 base 镜像: localhost/daedalus-verify:base
      COMMIT 127.0.0.1:5000/daedalus-verify:latest
      --> eea8ae18a3d0
      Successfully tagged 127.0.0.1:5000/daedalus-verify:latest
      eea8ae18a3d0f32580920c491779bc31f8ef349e4b9d1b2c5099a82dc3091c11
      Copying blob sha256:61f9e096f0bf9724c77f541a1c92b8a36678be85c4940de2825d15e98ca91e4c
      Copying config sha256:eea8ae18a3d0f32580920c491779bc31f8ef349e4b9d1b2c5099a82dc3091c11
      Writing manifest to image destination
```

## A2B-7 · guest2 `bootc upgrade --check` 全文

`probe-a2-boot.log:810-817`:

```
== A2B-7 · guest2 bootc upgrade --check ==
      Update available for: docker://127.0.0.1:5000/daedalus-verify:latest
        Digest: sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a
      Total new layers: 19    Size: 1.4 GB
      Removed layers:   7     Size: 1.4 GB
      Added layers:     8     Size: 1.4 GB
      RC=0
PASS A2B-7 guest2 bootc upgrade --check 报有更新(rc=0)
```

## A2B-8 · upgrade 前后 digest

`probe-a2-boot.log:819-830`:

```
== A2B-8 · guest2 bootc upgrade 并读 staged digest ==
   upgrade 前 booted digest=sha256:0d3ed50091bd8b8a9ad54192316ee4786515cbb795e7528a627bf7c05af910d0（A2B-6 记的=sha256:0d3ed50091bd8b8a9ad54192316ee4786515cbb795e7528a627bf7c05af910d0）
      layers already present: 18; layers needed: 1 (157 bytes)
      Deploying...done (2 seconds)
      Queued for next boot: 127.0.0.1:5000/daedalus-verify:latest
        Digest: sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a
      Total new layers: 19    Size: 1.4 GB
      Removed layers:   7     Size: 1.4 GB
      Added layers:     8     Size: 1.4 GB
      RC=0
   A2B-8 upgrade rc=0 staged digest=sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a
PASS A2B-8 guest2 bootc upgrade rc=0 且 staged digest=sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a
```

## A2B-9 · reboot 后 booted digest / ref / marker 内容

`probe-a2-boot.log:832-836`:

```
== A2B-9 · guest2 reboot 后比对 booted digest / ref / marker ==
   guest2 重启前 boot_id=e7750f01-7cb1-4294-a287-6722f2e4b8a2 重启后=d7230cb3-f036-45dd-bcb5-d2ca921bb06f
   重启后 booted digest=sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a ref=127.0.0.1:5000/daedalus-verify:latest marker=1798217629
   重启后 origin=container-image-reference=ostree-unverified-registry:127.0.0.1:5000/daedalus-verify:latest
PASS A2B-9 重启后 booted digest sha256:0d3ed50091bd8b8a9ad54192316ee4786515cbb795e7528a627bf7c05af910d0 → sha256:2a3143ff85abf06c8f2b0df4ee339f70052b854289bed10e61c8b9c25ed91a7a, ref=127.0.0.1:5000/daedalus-verify:latest, marker=1798217629
```

marker 文件内容:升级镜像由 guest2 内 `podman build` 派生(`RUN printf %s <stamp> > /etc/daedalus-a2-bump`),重启后 guest2 的 `/etc/daedalus-a2-bump` 读出 `1798217629`(上面 A2B-9 判定行 `marker=1798217629`)。

## 耗时与 CI 接线判定

- 脚本自记:`A2B_ELAPSED_SECONDS=300`(`probe-a2-boot.log:843`;本轮起始工作目录为空,含 `driver_init` 派生镜像 + 出 qcow2)。
- **决策规则**:本腿 elapsed ≤ 15 分钟 → 留在 `deploy-verify-guest-probes`,沿用该 job 的 `VERIFY_WORK`;在 `for p in ...` 的 `probe-bootc-install-upgrade` 之后追加 `probe-a2-boot`。新腿用独立盘名 `a2-boot-vdb.qcow2`(不与 A2 探针的 `a2-vdb.qcow2` 冲突),guest2 SSH 端口 2224(不与 guest1 的 2223 冲突)。CI 里共享 `VERIFY_WORK` 时镜像/qcow2 由前面的 probe 复用,耗时只会更短。

## 残余风险 / 下一条要试的方向

1. **OVMF 路径本轮未实跑**:SeaBIOS 一次引导成功,探针里的 OVMF 回退分支没有被走到;若要保证固件二选一都验过,需要制造一次 SeaBIOS 失败(或单独跑 OVMF 分支)。
2. **升级后的状态只在本 qemu 会话内的 `snapshot=on` overlay 上验证**:这是防脏写宿主盘的有意选择;同盘多轮 upgrade / `bootc rollback` 未验。
3. **升级后二次启动串口有一行 `[FAILED] Failed to start daedalus-audit.service`**(`a2-boot-serial.log:674`,下一行 `:675` 提示 `systemctl status`;首次引导同 unit 是 Finished,串口 `:284`)。A2B-9 判据只覆盖 digest/ref/marker,本轮未排查该 unit 失败原因 —— 下一条方向:进 guest2 查 `systemctl status daedalus-audit` / journal,确认是派生 bump 镜像的问题还是产品缺陷。
4. **派生 verify 镜像的 `.Id`/digest 每轮不同**:镜像里烤进了随机 verify 口令(`probe-a2-boot.log:38`),所以 `localhost/daedalus-verify:base` 的 `.Id` 只在本轮内自洽,不能跨轮对比;跨轮可比的是被测**源**镜像 digest(`:577`,本轮与上一轮一致)。
5. 未覆盖:跨大版本 upgrade、`bootc upgrade --apply`(自动重启)语义、多 stateroot。
6. 本轮为单次实跑,没有重复运行统计;`/dev/kvm` 权限位、guest1 系统盘虚拟容量等环境项本轮**未采集**(见环境表)。

## 复现

```bash
# 靶场侧:工作副本 rsync 到 ~/a2b-run,宿主侧 qcow2 每轮重建
rsync -a --delete tests/real-machine/ Masterwet_Server:~/a2b-run/tests/real-machine/
ssh Masterwet_Server 'cd ~/a2b-run && sudo rm -rf /tmp/a2b-probe && sudo VERIFY_WORK=/tmp/a2b-probe \
  VERIFY_IMAGE=ghcr.io/daedalusys/daedalus-os:latest bash tests/real-machine/probe-a2-boot.sh'
```
