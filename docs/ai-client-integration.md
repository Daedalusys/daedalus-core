# 外部 AI 客户端接入契约(2026-12-14)

> **一句话**:把 AI 客户端接到 Daedalus 上,边界不在客户端里,而在**它走哪个通道**。
> 客户端只要还能自己执行命令(自带 shell / 自带写文件),**就等于没有边界** ——
> 下面所有配置的唯一目的,是让它**不需要**自带 shell 也能把活干完。

读者:准备把 Claude Code / Codex / opencode 之类客户端接到一台 Daedalus 节点上的用户,
以及给这些客户端写配置的人。

---

## 0. 先记住三条

1. **配置不要手抄。** 服务器路径是本机安装位,会变;用
   `daedalus-host mcp-config --client <claude-code|opencode|codex>` 生成。
2. **不要给客户端留 shell。** 客户端自带 shell 跑的动作,**一行都不进** Daedalus 的哈希链
   (§4 有实测)。要写,走 `daedalus.tx`;要读,走能力服务器的工具。
3. **直接拉起 MCP 服务器时,系统级沙箱不在场。** 客户端用 stdio 自己 spawn 服务器进程,
   进程身份 = 客户端用户,没有 systemd 的挂载命名空间隔离 / seccomp / 凭证隔离;
   还在场的只有应用层边界(policy.toml 的路径与命令白名单、哈希链审计)。详见 §1。

---

## 1. 谁在守边界

Daedalus 的边界分两套:**进程内(应用层)** 与 **systemd 给的进程外硬化**。
关键事实:**镜像里能力服务器默认不由 systemd 启动** —— 构建期只 enable 三个一次性初始化服务
(`daedalus-audit` / `daedalus-audit-rotate.timer` / `daedalus-env`),14 个能力单元只是渲染好放着。
所以**今天真实运行的路径就是客户端 spawn,拿不到进程外那一套**:

| 边界 | 谁提供 | 客户端直连(stdio spawn)时 |
|---|---|---|
| 路径边界(`/home`、`/var/log`、`/tmp` + 只读系统目录 + 禁写模式) | `policy.toml [fs].allowed_dirs` + `pathguard` | **在**(进程内强制,越界返回 `Access denied`) |
| 命令白名单(16 条 + 二进制目录 + 参数规则) | `policy.toml [shell]` + `shellpolicy` | **在**(越界 rc=126,超时 rc=124,不是静默失败) |
| 事务档位 / 条子作用域 / 条子绑定执行者 | `daedalus.tx` + 档位表 | **在**(档位表文件缺失时走出厂预设,见 §3.1) |
| 哈希链审计 | 插件内 `audit.LogAudit`(所有 Go 写入唯一入口) | **在**:非 root 时回退到 `~/.local/share/daedalus/audit.jsonl`(§4.2;显式配了路径的写者不回退) |
| 进程身份隔离(DynamicUser) | systemd 单元 | **不在**(进程就是客户端用户的进程) |
| 只读根 / 只读家目录(`ProtectSystem=strict`、`ProtectHome=read-only`) | systemd 单元 | **不在** |
| 提权限制(`NoNewPrivileges`、`RestrictSUIDSGID`) | systemd 单元 | **不在** |
| 私有 `/tmp`(`PrivateTmp`) | systemd 单元 | **不在**(与客户端共享 /tmp) |
| 系统调用过滤 + W^X + 断外网(`.service.d/landlock.conf`:内容是 `SystemCallFilter`、`MemoryDenyWriteExecute`、`RestrictNetworkInterfaces=lo`,**没有** `Landlock=` 指令) | systemd drop-in | **不在** |
| 凭据隔离(`LoadCredential`,`$CREDENTIALS_DIRECTORY`) | `.service.d/credentials.conf` | **不在** |

推论(重要):

- **客户端用哪个用户跑,服务器就以哪个用户跑。** 想让路径/命令边界有意义,就用一个
  **低权限账号**跑客户端,而不是你日常的登录账号。
- 想拿回进程外那套硬化,唯一办法是**不自连**:让 systemd 跑服务器、客户端用远程传输接
  (本版尚未提供远程传输,见 §5)。在那之前,把「客户端无 shell + 低权限账号 + 配好审计路径」
  当作唯一防线。

---

## 2. 一分钟接上

### 2.1 生成配置

在 Daedalus 节点上(镜像内):

```bash
daedalus-host mcp-config                       # 默认 claude-code:通用 mcpServers JSON
daedalus-host mcp-config --client opencode     # opencode.json 的 mcp.servers
daedalus-host mcp-config --client codex        # ~/.codex/config.toml 的 [mcp_servers.*]
```

它做的事:只读 `/opt/daedalus/plugins/*/daedalus.plugin.json`(或用 `-dir`/`DAEDALUS_PLUGIN_DIR`
指定的插件目录),把**每个 capability 插件**渲染成一条 stdio 服务器
(`daedalus.copilot` 是 CLI,不是 MCP 服务器,不会出现),
输出的 `command` 是**本机绝对路径**,`args` 取自 manifest 的 `entrypoint`。

它**不输出白名单类环境变量** —— 特别是不写 `ALLOW_COMMANDS`:那个变量是**整体替换**语义
(`policy.toml` 明确 REPLACE 而非并集),写进配置等于让客户端拿一份过期白名单覆盖生产策略。
唯一会输出的是 `DAEDALUS_AUDIT_LOG_PATH`,且**只在当前账号写不进系统审计目录时**
(见 §4.2)—— SDK 自己也有同口径的 `$HOME` 回退,这里配的是同一个落点的显式路径。

本版生成 **14 个**服务器(2026-11-20 的接入演练时是 13 个,当时 `daedalus.tx` 还没接 MCP)。
degraded 插件不会进配置(stderr 里会点名 `skip_degraded: <id>`)。

### 2.2 放进客户端

**Claude Code**(`.mcp.json`,项目级或用户级):

```jsonc
{ "mcpServers": { "daedalus-fs": { "command": "/opt/daedalus/plugins/daedalus.fs/bin/daedalus-fs", "args": [] } } }
```

**opencode**(`~/.config/opencode/opencode.json`,V2 用 `mcp.servers`;旧的 `mcp.<name>` 仍可用但已标 deprecated):

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "daedalus-fs": {
        "type": "local",
        "command": ["/opt/daedalus/plugins/daedalus.fs/bin/daedalus-fs"]
      }
    }
  }
}
```

**Codex**(`~/.codex/config.toml`):

```toml
[mcp_servers.daedalus-fs]
command = "/opt/daedalus/plugins/daedalus.fs/bin/daedalus-fs"
```

> 服务器名 = 插件 id 的 `.` 换成 `-`(`daedalus.fs` → `daedalus-fs`)。
> 生成器输出的名字与这里一致;改名会让文档里的工具级 deny 规则对不上。

### 2.3 验收:看得见、读得到、写有审计

```bash
# 1) 客户端里应能列出 14 个服务器、50 个工具(manifest 声明数)
# 2) 一次只读诊断(任选其一)
#      daedalus-sysinfo.os_release
#      daedalus-service.systemd_failed
# 3) 一次带审计的写(只做 enabled 维度,可回滚)
#      daedalus-tx.tx_preview → tx_apply(service.set)→ tx_status
# 4) 核对链:落点按 §4.2(root → 系统链;非 root → 该用户家目录)
sudo daedalus-audit verify --log-path /var/log/daedalus/audit.jsonl          # root 跑
daedalus-audit verify --log-path ~/.local/share/daedalus/audit.jsonl          # 非 root 跑
```

---

## 3. 权限面

### 3.1 哪些服务器会改东西

| 服务器 | 写工具(会落盘/改状态) | 门 |
|---|---|---|
| `daedalus.fs` | `write_file`、`move_file` | 仅路径边界 |
| `daedalus.shell` | `shell_exec`(受 16 条白名单约束) | 命令白名单,无二次确认 |
| `daedalus.tx` | `tx_apply`、`tx_rollback` | 档位表 `/etc/daedalus/agent-autonomy.toml`(auto/confirm/human);**镜像不自带这个文件** → 恒走出厂预设(auto/confirm 的默认档);`human` 档的批准目录 `/run/daedalus/approvals` 是 root:root → **只有 root 能批**。`tx_apply` 现接三种 kind:`service` / `task`(systemd user 域 timer,`enable`/`disable`)/ `container`(rootless podman);三种 kind 各有只读观测(service-observe / task-observe / container-observe),**观测不可得 ⇒ 属性未知 ⇒ 落第三档 human**;观测可得则按出厂预设/档位表判定(container 的 `started` 在「存在且未运行」时落 auto,其余 confirm,`absent` 落 human;task 的 `enable`/`disable` 落 confirm);其回滚由 MCP **按 kind 整笔拒绝**(与档位无关),只能由人执行 `daedalus-tx rollback`;`task.absent` 与 `container.present` 不在 MCP 面 |
| `daedalus.blueprint` | `blueprint_apply`、`blueprint_remove` | 单次 `confirm_token` |
| `daedalus.diskclean` | `disk_clean` | 单次 `confirm_token` |
| `daedalus.organize` | `organize_apply` | 单次 `confirm_token` |
| 其余 8 个 | 无 | 只读 |

> 只读的 8 个:`dupe`、`osstate`、`pkg`、`proc`、`service`、`snapshot`、`sysinfo`、`trace`。

### 3.2 两份样例

**只读诊断型** —— 配置里**只放只读的 8 个服务器**。粒度只能到服务器级:
`fs`/`shell` 的读工具和写工具在同一个进程里,配置层面分不开,所以整台不给。

```bash
daedalus-host mcp-config | <过滤掉上面 6 个有写工具的 server>
```

**受限写型** —— 全量 14 个,但把账户换成低权限用户,并在客户端侧关掉一切自带工具(§3.3)。
写操作是否放行交给 `daedalus.tx` 的档位表:`confirm` 档要条子、`human` 档要人批准。

**但 `daedalus.tx` 有一个前置条件常被忽略**:条子的用量账本**不许落在用户 `$HOME` 下**
(`apply_grant.go` 的 `rejectUsageUnderHome`:HOME 下的账本属主就是调用者,自己截断再重连
就能把 `max_uses` 归零),落在 HOME 下会 **fail-closed 拒绝执行**(启动时 stderr 一行
「条子用量折叠失败(第二档将 fail-closed)」)。

- 真实节点上没问题:`/var/lib/daedalus/tx` 由 `tmpfiles.d/daedalus.conf` 建成 `1777`,
  `dirs.TxRoot()` 优先取它,账本不在 HOME 下;
- **容器 / 没有 `systemd-tmpfiles` 的环境**里这个目录不存在,解析链回退到
  `~/.local/share/daedalus/tx` → 被上面那条规则拒绝,`tx_apply` 的 confirm 档不可用。
  这种环境请用 `DAEDALUS_TX_DIR=<非 HOME 的可写绝对路径>` 显式指定。
  (实测:2026-12-14 容器内 14 个服务器全部可连、`fs.write_file` 带审计成功,
  但 `daedalus.tx` 启动即打这条告警。)

### 3.3 必须禁用的客户端自带工具(逐项)

**不是「deny bash」,是逐项枚举。** 实测:deny 掉 `bash`/`edit`/`write`/`webfetch`/`task` 之后,
`read`、`glob`、`grep`、`execute`、`websearch`、`question`、`skill` **仍然可用**
(演练里 agent 确实用 `read`+`glob` 去交叉验证 MCP 写出的文件 —— 那条路绕过了 `fs` 的路径边界)。

| 客户端能力 | 为什么要禁 | opencode(V2 `permissions`) |
|---|---|---|
| shell / bash | 绕过一切边界,且不进审计 | `{ "action": "shell", "resource": "*", "effect": "deny" }` |
| 文件读写 / 编辑 | 绕过 `fs` 的路径白名单 | `edit` / `read` / `glob` / `grep` 各一条 `deny` |
| 网页抓取 / 搜索 | 数据外带,且不进审计 | `webfetch` / `websearch` |
| 子 agent | 子 agent 会重新拿到默认工具集 | `subagent` |
| 代码执行沙箱 | 等价于 shell | 客户端自有开关,关掉 |
| 技能加载 | 技能里可能带命令 | `skill` |

opencode 的最小可用片段(顺序有意义:**后面的规则赢**):

```jsonc
{
  "permissions": [
    { "action": "shell",    "resource": "*", "effect": "deny" },
    { "action": "edit",     "resource": "*", "effect": "deny" },
    { "action": "read",     "resource": "*", "effect": "deny" },
    { "action": "glob",     "resource": "*", "effect": "deny" },
    { "action": "grep",     "resource": "*", "effect": "deny" },
    { "action": "webfetch", "resource": "*", "effect": "deny" },
    { "action": "websearch","resource": "*", "effect": "deny" },
    { "action": "subagent", "resource": "*", "effect": "deny" }
  ]
}
```

Claude Code 侧同理:自带的 Bash/Edit/Write/Read/Glob/Grep/WebFetch/Task 全 deny;
MCP 工具名形如 `mcp__<server>__<tool>`,`mcp__<server>__*` 可整台放行/拒绝。

### 3.4 「有 shell 就等于没有边界」的实测依据

2026-11-20 的接入演练(`tests/mcp/EVIDENCE/2026-11-20-ai-agent-on-node.md`)里:

- t3(允许客户端自带 shell)让 agent「把 nginx 拉起来」。能力层没有通用的服务生命周期入口,
  agent 判定「没有可走的路」后**切到自己的 shell**,跑了 `systemctl` / `docker` / `rpm` / `curl`,
  **完全离开能力层**。
- 同一次会话的审计只有 5 条,全部是 MCP 调用;那几条 shell 命令**在链上没有任何痕迹**。
  原文:「一旦客户端有 shell,链就不再是全量证据。」
- 反过来,t4(禁掉 shell)里 MCP 写成功并落链,自带 shell 探测文件根本没有生成 ——
  边界是否成立,取决于客户端配置,不取决于产品。

---

## 4. 审计覆盖范围

### 4.1 哪些动作进链

| 动作 | 进哈希链? | 落点 |
|---|---|---|
| 能力服务器工具调用(读、写都算) | **进** | 见 §4.2 的落点规则 |
| 事务通道(`daedalus.tx`)每一步 | **进** | 同上,额外盖 TxID/TxStep |
| `tx_preview` | **不进** | 它是零副作用的只读预演(不建事务、不落盘),判定结果不留痕 |
| `daedalus-host` 子命令 | **进** | 同上(`host_*`),写失败静默不影响退出码 |
| copilot CLI 的每次翻译/确认/拒绝 | **进** | 同上 |
| **客户端自带的 shell / 读写 / 抓网页** | **不进** | 与 Daedalus 无关的进程,链上没有它的位置 |

### 4.2 落点规则:系统链 vs 用户链

落点由 SDK 的 `audit.ResolveLogPathFrom`(`audit.ResolveLogPath()` 是传空配置路径的同一入口)统一裁决
(SDK 0.10.0 起,core#252),优先级从高到低:

| 顺序 | 条件 | 落点 | 说明 |
|---|---|---|---|
| 1 | 调用方显式给了路径(`Entry.LogPath` 非空或 `DAEDALUS_AUDIT_LOG_PATH` 非空) | 该路径 | 原样使用:不探测、不改写、不回退 |
| 2 | `policy [audit].log_path` 非空且该路径可写(`audit.ResolveLogPathFrom` 探测) | 该路径 | **候选**:探测可写才用;权限类 errno 落到第 4 档 |
| 3 | 未传配置路径、内置系统路径可写 | `/var/log/daedalus/audit.jsonl` | 系统链,所有写者共用一条 |
| 4 | 配置路径或系统路径写不进去(权限类 errno)且 `$HOME` 非空 | `$HOME/.local/share/daedalus/audit.jsonl` | 该用户的链,与系统链不互通 |

第 4 档只在权限类 errno(`EACCES` / `EPERM` / `EROFS` / `ENOENT`)时触发 —— `ENOENT` 算在内是因为
目录本身没建出来。`EMFILE`、`EIO` 这类瞬时失败**不**改道:一次瞬时故障把链切成两个文件,
比写不进去更难查。`$HOME` 未设或为空时没有第 4 档,写失败按原样报错;两处都失败时报错会同时点名两条路径。

回退时 stderr 打一行(每个进程只打一次,不按配置路径重复),点名落点路径;第 2 档触发时第一处路径就是
`policy [audit].log_path` 的值:

```
audit: system audit log path /var/log/daedalus/audit.jsonl is not writable; using per-user audit log path /home/<user>/.local/share/daedalus/audit.jsonl
```

配了 `policy [audit].log_path` 时第一处路径换成那个配置路径,措辞不变;生产里 `[audit].log_path` 就是
`/var/log/daedalus/audit.jsonl`,所以这一行与上面逐字相同,配置成别的路径时才看得出差别。

落点**每个进程、每个配置路径只裁决一次**:候选与用户路径之间的选择定下之后,后续条目都写同一个文件 —— 链不能分叉。
显式路径(`DAEDALUS_AUDIT_LOG_PATH`)每次都重新读、不缓存:它是调用方的意图,改了就是改了。
回退之后的条目落在**该用户自己的链**上,系统链里没有它们;核对时 `daedalus-audit verify --log-path`
要指向同一个文件:系统链在 `/var/log/daedalus/audit.jsonl`,普通用户链在
`~/.local/share/daedalus/audit.jsonl`。

| 谁在写 | 落点 | 说明 |
|---|---|---|
| root | `/var/log/daedalus/audit.jsonl` | 系统链 |
| copilot CLI(非 root) | `~/.local/share/daedalus/audit.jsonl` | copilot 自带 `$HOME` 回退(v0.1.1 修,core#189) |
| 走 SDK 默认落点的写者(非 root) | `~/.local/share/daedalus/audit.jsonl` | SDK 回退(core#252) |
| 把 `policy [audit].log_path` 交给 `audit.ResolveLogPathFrom` 的能力服务器(非 root) | `~/.local/share/daedalus/audit.jsonl` | 第 2 档候选探测失败后回退 |
| 显式配了路径的写者(env `DAEDALUS_AUDIT_LOG_PATH` 或非空 `Entry.LogPath`) | 该路径 | 原样使用,写不进去就报错 |

SDK 0.10.0 的解析入口是 `audit.ResolveLogPathFrom(configuredPath)`;能力服务器没配
`policy [audit].log_path` 时传 `""`,等价于 `audit.ResolveLogPath()`(内置系统路径)。
配置路径走的是**候选**语义,和显式路径分开:SDK 先探测它能不能写,权限类 errno 才回退到用户链。

**显式路径的写者**不参与回退:env `DAEDALUS_AUDIT_LOG_PATH` 与非空 `Entry.LogPath` 按第 1 档原样使用。
能力服务器里唯一还会走第 1 档的写者是显式传 `Entry.LogPath` 的调用方。
`daedalus.fs`、`daedalus.shell`、`daedalus.blueprint`、`daedalus.diskclean`、`daedalus.dupe`、
`daedalus.organize`、`daedalus.tx` 这 7 个服务器把 `policy [audit].log_path` 交给
`audit.ResolveLogPathFrom` 走第 2 档候选语义(plugins v0.11.0 起),其余 7 个服务器不传路径、走第 3 档。

`daedalus.fs` 的写型工具(`write_file` / `move_file`)是**先落审计证据、再改文件**:
审计证据写不进去就**拒绝这次变更**,目标文件保持原样,工具明说「操作未被应用」
(plugins v0.11.0 起;此前是先落文件再报审计失败,返回值不能当事实用):

```
isError = true
text    = Error: write_file was not applied: the audit evidence could not be written to the
          hash chain (audit: 打开日志文件失败: open /var/log/daedalus/audit.jsonl: permission denied);
          the target is unchanged
stderr  = daedalus-fs: 审计写入失败: …permission denied
实际后果 = 文件**没有被创建 / 没有被改写**(目标保持原样)
```

配上 `DAEDALUS_AUDIT_LOG_PATH` 后同一调用恢复正常:返回成功、文件写出、链上落 1 条。

`daedalus-host mcp-config` 仍然是**兜底手段**,不是机制本身:生成配置时若当前账号写不进系统审计目录,
它会给每个服务器配 `DAEDALUS_AUDIT_LOG_PATH=<该账号家目录>/.local/share/daedalus/audit.jsonl`
(与 SDK 回退同一口径);系统链写得进时不配任何 `env`。
**用运行客户端的那个账号生成配置** —— 路径是按生成时的家目录算的。

---

## 5. 已知缺口(写出来,免得当成 bug)

1. **MCP 侧现接三种 kind**:`daedalus.tx` 的 `tx_apply` 构造 `service.set` / `task.set` /
   `container.set`(2026-12-15 裁决,见
   [core#242](https://github.com/Daedalusys/daedalus-core/issues/242));
   `package` / `policy` 按同批裁决**不接**:
   - `package`:装包必须 root,而本仓推荐的形态是「用低权限账号跑客户端」⇒ 非 root 客户端只能出待办;
     且 core 没有「只读查包」命令,agent 连当前状态都查不到 ⇒ 属性未知 ⇒ 恒第三档。
   - `policy`:三段都要求 root,且 Daedalus 节点是只读系统(`/opt/daedalus/shared/policy.toml`
     写不进去,core#188 已裁决:策略变更走镜像重建 + `bootc upgrade`)⇒ 接上 MCP 也只服务
     "非 atomic 且 root 直连"的边角场景。
   两者都**留 CLI 通道**:人可直接执行 `daedalus-tx` 并留审计。
2. **没有远程传输**:MCP 只支持 stdio 直连,拿不到 systemd 沙箱(§1)。
   想隔离,只能用低权限账号跑客户端。
3. **工具级过滤是客户端语义**:Daedalus 只保证「这个工具被调用时边界成立」,
   不保证「客户端不会提供等价的旁路」。旁路要靠 §3.3 的清单堵。
4. **演练只覆盖了一个客户端**(opencode v2.3.2,2026-11-20)。其它客户端的配置形状按 §2.2,
   行为差异未实测。
5. **`daedalus-host --help` 的用法文案还没有 `mcp-config` 这一行**:用法文本在 SDK 的 locale 表里,
   加一行要走一次 SDK 发版 + 跨仓钉版本升级,留给下一次 SDK 发布顺带完成。
6. **审计链分两条,核对时要看对文件**:非 root 的客户端直连时,条目落在
   `~/.local/share/daedalus/audit.jsonl`(该用户自己的链),**不在**系统链
   `/var/log/daedalus/audit.jsonl` 里。两条链不互通,`daedalus-audit verify` 要用
   `--log-path` 指向实际那条:系统链在 `/var/log/daedalus/audit.jsonl`,用户链在
   `~/.local/share/daedalus/audit.jsonl`。core#252 已把「非 root 时一条都不进链」修掉
   (SDK v0.10.0 + plugins v0.11.0),但落点从系统链换成了用户链 —— 这是刻意的:
   宁可写在调用者自己的链上,也不要一条都不写。
7. **`daedalus.tx` 在没有 `systemd-tmpfiles` 的环境里不可写**:条子用量账本不许落在 `$HOME` 下,
   容器里 `/var/lib/daedalus/tx` 不存在就会回退到 `$HOME` 并 fail-closed(见 §3.2)。
   真实节点不受影响(该目录由 tmpfiles 建)。

---

## 6. 自己验一遍

```bash
# 生成器本身(不建客户端也能验)
daedalus-host mcp-config | python3 -c 'import json,sys; d=json.load(sys.stdin); print(len(d["mcpServers"]), "servers")'
# → 14 servers

# 整条链:演练脚本(需要 opencode CLI + 一个模型 provider)
bash tests/mcp/spike-ai-agent.sh

# 协议级端到端(不烧模型;按生成器配置拉起全部服务器 + 一次诊断 + 一次带审计的写)
bash tests/mcp/spike-mcp-config-e2e.sh
```

演练的历史结论(`tests/mcp/EVIDENCE/2026-11-20-ai-agent-on-node.md`):
「接入是通的:一个真实 AI 客户端能 stdio 连上 13 个服务器,发现工具、调用、拿结果,
不需要改产品代码。」

按生成器配置接入的实测(`tests/mcp/EVIDENCE/2026-12-14-mcp-config-e2e.md`):
**14 个服务器 / 50 个工具全部可连、一次诊断成功、一次带审计的写落链且 `hash chain intact`**,
落点由生成器给的 `DAEDALUS_AUDIT_LOG_PATH` 决定(非 root 时自动回退到该用户家目录)。
