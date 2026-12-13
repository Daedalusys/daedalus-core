# #188 收口实机证据：`policy.set` 在 atomic 节点上清晰 fail-closed（2026-12-13）

**被测产物**：`ghcr.io/daedalusys/daedalus-os:2a76c3b4fed03a75309f58243328e74943bb034f`
（= 当时 `main` HEAD `2a76c3b`，run `48537037674` 的 `Build & Publish Daedalus Image` 产出）
**宿主**：`undef-dev`（10.66.0.9，Fedora 44 / i7-12700H / `/dev/kvm` 可写 / x86-64-v3）
**run**：`48537037674`（re-run：只重跑被 GitHub 24h 排队超时取消的三条实机腿；镜像与 qcow2 沿用原 run 的产物）
**做法**：`tests/real-machine/lib/guest-driver.sh` 派生一次性镜像 → qcow2 → QEMU
（`snapshot=on`，hostfwd 2223）→ SSH 进 guest 执行 `tests/real-machine/probe-first-run.sh`。
破坏性操作只落临时 overlay，宿主盘前后逐字节比对。

## 原始输出（本目录）

| 文件 | 内容 |
|---|---|
| `probe-first-run.log` | `probe-first-run.sh` 全量输出（T0–T5b），本目录的判据来源 |

## 判据：T5b 原文（命令 + 退出码形态）

```
== T5b · policy.set 在 immutable 节点上的失败形态(propose 即拒) ==
      {"error":"propose 失败: policy.set 在 immutable(bootc)节点上不可用:atomic 节点的 / 是 composefs 只读,策略真源在镜像内(只读副本);改策略走镜像重建 + bootc upgrade(新部署 + bootc rollback)"}
      daedalus-tx: propose 失败: policy.set 在 immutable(bootc)节点上不可用:atomic 节点的 / 是 composefs 只读,策略真源在镜像内(只读副本);改策略走镜像重建 + bootc upgrade(新部署 + bootc rollback)
PASS T5b policy.set 在 immutable 节点上 propose 即清晰 fail-closed
```

同类判据 T5（`package.set`）同批通过：

```
PASS T5 package.set 在 immutable 节点上 propose 即清晰 fail-closed
```

## 结论

- **#188 的剩余验收项达成**：在真 atomic guest 上，`policy.set` 在 **propose 阶段**给出清晰拒绝 —— 不是 Python traceback，也不是「Propose 通过、Apply 报 EROFS」的半截事务；文案点明原因（composefs 只读）与正确通道（镜像重建 + `bootc upgrade` / `bootc rollback`）。
- **本次只覆盖这一条判据**：方案 1（策略真源迁 `/etc`）不在范围内 —— 它是一次安全姿态变更，需要先在实机上钉住「`/etc` 写入在同部署重启 / `bootc upgrade` / `bootc rollback` 三种情形下的持久性」，另行立项。

## 同一 run 的其它实机结论（顺带留档，原始证据在各腿的 artifact）

| 腿 | 结论 |
|---|---|
| guest 探针（A3/A4/A5/A6/A7/A12 + A2-2d/e/f + A13/A14） | 全 PASS；`A2-2f` 记 `bootc upgrade` 后 booted digest 由 `sha256:4c70b776…` 变为 `sha256:af826e4c…` |
| bootc switch + rollback | 两个 Phase 均 OK（切到目标部署 + marker 出现 → 回滚回基线） |
| 真 KVM 引导 | 串口出现 `login:` 提示符；`lsblk` 前后一致（宿主盘未被写入）；qcow2 digest 前后一致（交付产物字节未变） |

## 未覆盖（留给下一条腿）

- **#189**：非 root 用户的审计回退（`$HOME/.local/share/daedalus/audit.jsonl` + 链 intact）—— 判据已写进 `tests/real-machine/probe-copilot.sh` 的 A11-5（PR #247），首次实跑在带该改动的新一轮出货档。
