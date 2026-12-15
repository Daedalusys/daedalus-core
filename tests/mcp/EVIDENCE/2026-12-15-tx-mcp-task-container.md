# 2026-12-15 —— tx MCP 接入 task 与 container 两种 kind 的实测证据(#242)

> 判据:**命令原文 + 退出码**,不是结论转述。
> 本文件记录的是**镜像内的 `daedalus.tx` 二进制**(即 plugins v0.9.3 打进镜像的那个)
> 经协议级 MCP stdio 客户端调用 `tx_preview` / `tx_apply` 的实测。

## 环境

| 项 | 值 |
|---|---|
| 镜像 | `ghcr.io/daedalusys/daedalus-os:e826a33e43dc03509bc1c097de2eb27bb938bc57`(core main:plugins v0.9.4 = #255 的 tx kind 接入 + #257 的失败分支 tx id 修复) |
| 镜像内二进制 | `/opt/daedalus/plugins/daedalus.tx/bin/daedalus-tx-mcp`(从镜像抽出后直接在宿主跑) |
| 宿主 | 本机(`Intel Core i7-3632QM`,**不支持 x86-64-v3**) |
| 形态 | 宿主进程;配置与落点全部用环境变量指到临时目录 |
| 客户端 | 协议级 MCP stdio 客户端(纯 JSON-RPC,无 LLM) |
| 档位表 | 缺省(镜像不带 `/etc/daedalus/agent-autonomy.toml`)⇒ 走出厂预设 |

> **形态说明(重要,别当已覆盖)**:镜像的 glibc 要求 x86-64-v3,本机 CPU 不满足,
> 容器内 `/bin/sh` 与 tx 插件都起不来(`Fatal glibc error: CPU does not support x86-64-v3`)。
> 因此本轮把**镜像里那个二进制原样抽出**(`podman cp`,逐字同一份文件)在宿主上跑。
> 验的是「镜像内二进制对 MCP 调用作何反应」,**不覆盖** systemd user bus / podman 的真实落地。

## 命令原文

```bash
# 1) 取镜像(需 ghcr 登录)
GH_TOKEN=$(gh auth token) | podman login ghcr.io -u "$(gh api user --jq .login)" --password-stdin
podman pull ghcr.io/daedalusys/daedalus-os:e826a33e43dc03509bc1c097de2eb27bb938bc57

# 2) 抽出镜像内二进制与策略文件
podman create --name tmpx2 ghcr.io/daedalusys/daedalus-os:45e6c14...
podman cp tmpx2:/opt/daedalus/plugins/daedalus.tx/bin/daedalus-tx-mcp   imgextract/daedalus-tx-mcp
podman cp tmpx2:/opt/daedalus/shared/policy.toml                      imgextract/policy.toml
podman cp tmpx2:/usr/local/bin/daedalus-audit                         imgextract/daedalus-audit
podman rm -f tmpx2

# 3) 铺隔离落点(策略/审计/事务/待办/批准/消费全部指到临时目录)
mkdir -p txrun2/{tx,pending,consumed,audit}
chmod 1777 txrun2/pending txrun2/consumed
export DAEDALUS_POLICY_PATH=$PWD/imgextract/policy.toml
export DAEDALUS_AUDIT_LOG_PATH=$PWD/txrun2/audit/audit.jsonl
export DAEDALUS_TX_DIR=$PWD/txrun2/tx
export DAEDALUS_PENDING_DIR=$PWD/txrun2/pending
export DAEDALUS_APPROVALS_DIR=$PWD/txrun2/approvals
export DAEDALUS_CONSUMED_DIR=$PWD/txrun2/consumed
unset DAEDALUS_AUTONOMY_PATH

# 4) 协议级调用(initialize → tools/list → 逐条 tools/call)
python3 tx-kinds-e2e.py $PWD/imgextract/daedalus-tx-mcp

# 5) 审计链核对
./imgextract/daedalus-audit verify --log-path $PWD/txrun2/audit/audit.jsonl
```

## 输出原文

### initialize / tools/list

```
== initialize ==
{"jsonrpc": "2.0", "id": 1, "result": {"capabilities": {"logging": {}, "tools": {"listChanged": true}}, "protocolVersion": "2024-11-05", "serverInfo": {"name": "daedalus.tx", "version": "0.5.1"}}}
== tools/list ==
["tx_apply", "tx_grants", "tx_list", "tx_pending", "tx_preview", "tx_rollback", "tx_status"]
```

### tx_preview:task

```
== tools/call tx_preview {"kind": "task", "name": "backup.timer", "desired_state": "enabled"} ==
isError = None
{
  "kind": "task",
  "name": "backup.timer",
  "desired_state": "enabled",
  "adapter": "task.set",
  "scope": "systemd:user:enable:backup.timer",
  "tier": "human",
  "reason": "fallback",
  "required_scope": [],
  "argv": [
    "systemctl",
    "--user",
    "enable",
    "backup.timer"
  ],
  "attributes": {
    "domain": "user",
    "high_risk": false,
    "enabled": false,
    "running": false,
    "known": false
  }
}
```

### tx_preview:task + absent(本批不接)

```
== tools/call tx_preview {"kind": "task", "name": "backup.timer", "desired_state": "absent"} ==
isError = True
{
  "error": "unsupported_desired_state",
  "detail": "kind=task 的期望状态词表为 [disabled enabled],收到 \"absent\""
}
```

### tx_preview:container

```
== tools/call tx_preview {"kind": "container", "name": "web", "desired_state": "started"} ==
isError = None
{
  "kind": "container",
  "name": "web",
  "desired_state": "started",
  "adapter": "container.set",
  "scope": "podman:start:web",
  "tier": "human",
  "reason": "fallback",
  "required_scope": [],
  "argv": [
    "podman",
    "start",
    "web"
  ],
  "attributes": {
    "domain": "user",
    "high_risk": false,
    "enabled": false,
    "running": false,
    "known": false
  }
}
```

### tx_preview:container + absent(本批接)

```
== tools/call tx_preview {"kind": "container", "name": "web", "desired_state": "absent"} ==
isError = None
{
  "kind": "container",
  "name": "web",
  "desired_state": "absent",
  "adapter": "container.set",
  "scope": "podman:remove:web",
  "tier": "human",
  "reason": "fallback",
  "required_scope": [],
  "argv": [
    "podman",
    "rm",
    "--force",
    "web"
  ],
  "attributes": { "domain": "user", "high_risk": false, "enabled": false, "running": false, "known": false }
}
```

### tx_preview:container + present(本批不接)与 kind=package

```
== tools/call tx_preview {"kind": "container", "name": "web", "desired_state": "present"} ==
isError = True
{
  "error": "unsupported_desired_state",
  "detail": "kind=container 的期望状态词表为 [absent started stopped],收到 \"present\""
}
== tools/call tx_preview {"kind": "package", "name": "nginx", "desired_state": "started"} ==
isError = True
{
  "error": "unsupported_kind",
  "detail": "本批只接 kind=service/task/container,收到 \"package\""
}
```

### tx_apply:task / container(恒出待办,恒 human)

```
== tools/call tx_apply {"kind": "task", "name": "backup.timer", "desired_state": "enabled"} ==
isError = True
{
  "error": "human_approval_required",
  "tier": "human",
  "pending_id": "p-d2bcda8764b34eaa",
  "argv": [
    "systemctl",
    "--user",
    "enable",
    "backup.timer"
  ],
  "argv_sha256": "4fb06edcc89a8a70f42aac13fb3240a1d73cad207493ed36ebd10c53eaefc11d",
  "reason": "需要人批准",
  "detail": "待办 p-d2bcda8764b34eaa 已生成;人执行 daedalus-tx approve p-d2bcda8764b34eaa --expect-sha256 4fb06edcc89a8a70f42aac13fb3240a1d73cad207493ed36ebd10c53eaefc11d 后重新调用本工具"
}
== tools/call tx_apply {"kind": "container", "name": "web", "desired_state": "started"} ==
isError = True
{
  "error": "human_approval_required",
  "tier": "human",
  "pending_id": "p-3bf748b7aac95616",
  "argv": [
    "podman",
    "start",
    "web"
  ],
  "argv_sha256": "d421caa48bc8bce9630f4a6601fde27a2b12e3286b8888cbdc22a0ab8a29645d",
  "reason": "需要人批准",
  "detail": "待办 p-3bf748b7aac95616 已生成;人执行 daedalus-tx approve p-3bf748b7aac95616 --expect-sha256 d421caa48bc8bce9630f4a6601fde27a2b12e3286b8888cbdc22a0ab8a29645d 后重新调用本工具"
}
```

### tx_pending:两份待办都在,argv 与指纹逐字对上

```
== tools/call tx_pending {} ==
isError = None
{
  "items": [
    {
      "id": "p-3bf748b7aac95616",
      "kind": "container",
      "name": "web",
      "desired_state": "started",
      "scope": "podman:start:web",
      "argv": ["podman", "start", "web"],
      "argv_sha256": "d421caa48bc8bce9630f4a6601fde27a2b12e3286b8888cbdc22a0ab8a29645d",
      "reason": "tier=human (fallback)",
      "created_at": "2026-12-15T01:53:39Z",
      "expires_at": "2026-12-15T02:53:39Z"
    },
    {
      "id": "p-d2bcda8764b34eaa",
      "kind": "task",
      "name": "backup.timer",
      "desired_state": "enabled",
      "scope": "systemd:user:enable:backup.timer",
      "argv": ["systemctl", "--user", "enable", "backup.timer"],
      "argv_sha256": "4fb06edcc89a8a70f42aac13fb3240a1d73cad207493ed36ebd10c53eaefc11d",
      "reason": "tier=human (fallback)",
      "created_at": "2026-12-15T01:53:39Z",
      "expires_at": "2026-12-15T02:53:39Z"
    }
  ]
}
```

待办文件落盘(按执行者 uid 分目录,0700):

```
$ find txrun2/pending -type f
txrun2/pending/1000/p-d2bcda8764b34eaa.json
txrun2/pending/1000/p-3bf748b7aac95616.json

$ cat txrun2/pending/1000/p-d2bcda8764b34eaa.json
{"id":"p-d2bcda8764b34eaa","kind":"task","name":"backup.timer","desired_state":"enabled","argv":["systemctl","--user","enable","backup.timer"],"scope":"systemd:user:enable:backup.timer","reason":"tier=human (fallback)","created_at":"2026-12-15T01:53:39Z","expires_at":"2026-12-15T02:53:39Z"}
```

### 审计链

```
$ ./imgextract/daedalus-audit verify --log-path $PWD/txrun2/audit/audit.jsonl
verified 2 entries; hash chain intact
rc=0
```

链上两条(逐字段):

```
daedalus.tx tx_apply proposed | kind=task      name=backup.timer tier=human scope=systemd:user:enable:backup.timer
daedalus.tx tx_apply proposed | kind=container name=web           tier=human scope=podman:start:web
```

## 量到的事实

1. **`task` 与 `container` 真的接上了**:两者都能出 `tx_preview` 判定,`adapter` 分别是
   `task.set` / `container.set`,作用域分别是 `systemd:user:enable:backup.timer`(四段)与
   `podman:start:web`(**三段、不带域**),argv 分别是 `systemctl --user enable <timer>` 与
   `podman start <name>`。镜像内的二进制逐字如此。
2. **两种 kind 恒落 human 档**:两次 `tx_preview` 的 `tier` 都是 `human`、`reason=fallback`
   (属性未知闸门),`attributes.known=false`。档位表缺省(镜像不带该文件)时已如此;
   即便带上档位表,该闸门也在用户规则与出厂预设之前,任何配置都放宽不了。
3. **`tx_apply` 不执行,只出待办**:两次都返回 `human_approval_required` + `pending_id` + `argv`,
   且 `tx_pending` 能列出这两份待办,argv 与 `argv_sha256` 与拒绝体里的逐字一致
   (人批准的正是这一条命令)。
4. **本批不接的两种状态结构化拒绝**:`task.absent` 与 `container.present` 都返
   `unsupported_desired_state`,`kind=package` 返 `unsupported_kind` —— 拒绝面仍是机器可读码,
   没被 schema 的 enum 提前拦掉。
5. **审计链落了两条 `tx_apply` 的 `proposed`**,`daedalus-audit verify` 报
   `verified 2 entries; hash chain intact`。链上同时带着 kind / name / tier / scope,
   可以离线复核「为什么是这个档位」。
6. **`tx_preview` 零副作用**:调用前后除了两条 `tx_apply` 审计,没有别的落盘
   (preview 不建事务、不写待办)。

## 没验到的(别当已覆盖)

- **真实落地**:`systemctl --user enable` 与 `podman start` 的实际执行效果没验 ——
  本轮没有 systemd user bus、没有 podman 容器,且这两种 kind 恒第三档,
  真正执行必然发生在「人批准同一份 argv 之后」。真实节点的受控变更留待 KVM 演练。
- **人批准后的执行**:批准目录生产为 root:root(只有 root 能批),本轮以普通用户跑,
  批准路径不可信 ⇒ 那一段(`approval_untrusted`)没法在本轮验。
- **MCP 回滚对 task/container 的整笔拒绝**:该路径要读事务 journal(core CLI 的 `status` 子命令),
  本轮宿主上没有 `daedalus-tx` CLI ⇒ `tx_rollback` 返回 `tx_failed`(读 journal 失败),
  不是被测目标。该不变量由插件仓的单元测试钉死
  (`TestRollbackTaskDeniedAsHumanTier` / `TestRollbackContainerDeniedAsHumanTier`)。
- **容器内形态**:镜像的 glibc 要 x86-64-v3,本机 CPU 不满足 ⇒ 容器内起不来,
  本轮是「抽出镜像内二进制在宿主跑」。镜像在 x86-64-v3 机器上的容器内行为不在本轮覆盖内。
- **真 KVM 节点**:本轮不覆盖 bootc/ostree 层面的行为。

## 关联

- 设计稿:`docs/superpowers/specs/2026-12-15-tx-mcp-task-container-design.md`
- 实施计划:`docs/superpowers/plans/2026-12-15-tx-mcp-task-container-kinds.md`
- 插件仓 PR:Daedalusys/daedalus-plugins#104(release v0.9.3,tx kind 接入)/ #105(release v0.9.4,失败分支保留 tx id)
- core PR:Daedalusys/daedalus-core#255(升 pin 到 plugins 0.9.3 + 文档订正)/ #257(升 pin 到 plugins 0.9.4)
