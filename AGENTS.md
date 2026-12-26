# Daedalus: AI-Native Operating System Knowledge Base

**Generated:** 2026-09-21
**Repo:** `github.com/Daedalusys/daedalus-core` (Go module root + image build)
**Siblings:** `../daedalus-sdk/` (安全核心包 + Provider/Slot 契约包)、`../daedalus-plugins/` (14 Go 能力插件 monorepo,含 MCP 侧唯一写通道 `daedalus.tx`)

## OVERVIEW
Immutable, atomic, AI-native fleet control-plane: hub-spoke
(daedalus-atomic 控制面 + daedalus-agent 异构被控) running on
AlmaLinux Bootc headless variant. Product framing: see VISION.md §1
(2026-10-17 fleet 改造版). Adds a Model Context Protocol (MCP) capability-middleware layer with three security boundaries (model/capability, enforcement/sandboxing, evidence/verification), tamper-evident audit logging, systemd credential isolation, and atomic rollback.

**本仓职责**: 镜像编排 (`Containerfile` + `files/` 构建树) + 5 个 core runtime 二进制 (`cmd/daedalus-{host,audit,tx,smoke,plugin-pack}`) + copilot 插件源码 (`plugin/copilot/`) + 契约包 (`internal/{controller,tx}`)。**SDK 与 14 个 Go 能力插件已迁出独立仓**(见兄弟仓)。

> 愿景与设计层总览见 [VISION.md](VISION.md);本文件是操作知识库,两层互补不重叠。

## STRUCTURE
```
Daedalusys/                    # 本仓 = daedalus-core (镜像编排 + 5 个 core runtime + copilot 源码)
├── Containerfile              # ACTIVE root build recipe (2-stage, bootc lint; COPY 白名单 = base_image/files/{system,scripts} + *.pub)
├── justfile                   # Unified orchestrator (sync/build/test/go-build/go-test/plugin-pack/copilot-plugin/verify-image/iso/qemu)
├── go.work                    # 三仓平级 dev 桥 (use .  ../daedalus-sdk  ../daedalus-plugins/{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc,osstate,snapshot,tx})
├── scripts/                   # 仓库级辅助脚本 (镜像外)
│   ├── sync-daedalus.sh           # Syncs tracked files/ source tree into base_image vendor tree
│   ├── pack-copilot-plugin.sh     # Copilot Pack→Verify 安装态生成
│   ├── verify-dev-layout.sh       # 三仓平级布局守门 (兄弟仓就位 + go.mod module 路径匹配)
│   ├── plugin-i18n-sync.sh        # 双向校验 i18n 声明 ↔ locale 文件
│   ├── fetch-plugins.sh           # 三仓平级 clone 后校验兄弟仓
│   └── justfile.demo              # demo/dev recipe (go-build-demo/dev-copilot),经 justfile `import` 合入
├── cmd/                       # ★ 5 个 core runtime 二进制入口
│   ├── daedalus-host/          #   插件 list/inspect/verify/run-plugin/render-unit (决策 16:非父进程,零 spawn)
│   ├── daedalus-audit/         #   哈希链审计 CLI (--identity/--tool/--args/--outcome/--log-path, verify 子命令)
│   ├── daedalus-tx/            #   事务通道 CLI (begin→propose→apply→rollback; service/package/task/container 适配器)
│   ├── daedalus-smoke/         #   镜像内端到端 smoke (CI 每次镜像构建后执行)
│   └── daedalus-plugin-pack/   #   zip 打包器 (checksums 注入 + manifest 规范化自摘要 + zip-slip 防线)
├── internal/                  # ★ 契约包 (核心 runtime 共享;其余安全包已迁 daedalus-sdk)
│   ├── controller/             #   controller 共享包 (决策 25 契约缝锁定)
│   ├── tx/                     #   tx 共享包 (D-1 裁决的 ctx 侧路透传;适配器注册表)
│   └── fleet/                  #   控制面 fleet 客户端 / node registry / 失败分桶调度器
├── plugin/                    # ★ 官方预置插件层 (源码侧; 仅 copilot 留本仓)
│   ├── copilot/                #   Deno 源码 + daedalus.plugin.json (命令顾问 CLI)
│   └── fs/ shell/ pkg/ sysinfo/ service/ blueprint/ dupe/   # ★ 迁移期残留占位 (主源在 ../daedalus-plugins/<cap>/)
├── daedalus-plugins/          # ★ 迁移期残留: go.work + blueprints 复制产物 (//go:embed 用;主源在 ../daedalus-plugins/blueprint/)
├── files/                     # 镜像构建层: rootfs 落位 (构建产物,非源码)
│   ├── scripts/                # Daedalus build steps (60-ai-middleware, 65-ai-safety, 70-daedalus-mcp-servers, 75-daedalus-copilot, 76-daedalus-plugin-gen)
│   └── system/                 # Rootfs-mirror overlay
│       ├── opt/daedalus/plugins/      # 插件安装态 (构建产物: daedalus.copilot + 14 能力 = 15 个,含 checksums manifest;勿手改)
│       ├── opt/daedalus/shared/policy.toml  # 安全策略单一事实源 (shell/fs/audit/objectmodel/blueprints 节)
│       ├── usr/lib/systemd/system/   # daedalus-*.service + .service.d drop-ins (landlock/credentials)
│       ├── usr/lib/{sysusers,tmpfiles}.d/  # daedalus-signers 组 + /run/daedalus/{grants,pending,approvals}
│       ├── usr/local/bin/            # daedalus CLI wrapper + daedalus-{host,audit,shell} 二进制
│       └── etc/credstore/            # systemd LoadCredential placeholders
├── examples/                  # mcp_client_config.json(14 个能力服务器条目;由 daedalus-host mcp-config 生成,勿手改)
├── tests/deno/                # 镜像外 Deno 测试: copilot 5 组 .test.ts + shellpolicy_contract.test.ts (Go↔Deno 跨语言契约)
├── tests/mcp/                 # 外部 AI 客户端接入演练: spike-ai-agent.sh + 报告器 + EVIDENCE/(量「agent 住在节点上」的事实)
├── base_image/                # VENDORED AlmaLinux/atomic-desktop fork (gitignored, own .git) — sync-daedalus.sh 落位目标
└── .github/workflows/         # build-daedalus.yml (runs `just build` from repo root + go-test/test 门 + 镜像零残留断言)
```

## WHERE TO LOOK
| Task | Location | Notes |
|------|----------|-------|
| Go MCP 能力服务器实现 | `../daedalus-plugins/{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc,osstate,snapshot,tx}/cmd/` | go-sdk stdio 服务器;唯一实现 (Python/Deno 双实现已删除);`tx` 的二进制是 `daedalus-tx-mcp` |
| 主机运行时共享 SDK 包 | `../daedalus-sdk/{pathguard,shellpolicy,pkgquery,sysinfo,policy,audit,plugin,objectmodel,i18n,blueprint,confirmation,proto,version,state,dirs,sandbox}/` | 公开 contract 仓;威胁面见 `../daedalus-sdk/AGENTS.md` |
| Provider/Slot 契约(sdk#2) | `../daedalus-sdk/{slot,secretprovider,memoryprovider}/` + `../daedalus-sdk/docs/provider-slot.md` | 契约缝·零运行时;实现与接线归装配构造期;swappability L0–L3;blueprint `secret://` resolver 是第一个未来消费者 |
| Modify Daedalus Copilot CLI | `plugin/copilot/` (源码) + `files/system/opt/daedalus/plugins/daedalus.copilot/` (镜像安装态) | policy, audit, llm, exec, main orchestration;安装态是构建产物勿手改 |
| core runtime 二进制 | `cmd/daedalus-{host,audit,tx,smoke,plugin-pack}/` | 宿主 / 审计 / 事务 / smoke / 打包器 |
| 契约包(仅 host/tx 共享) | `internal/{controller,tx}/` | 决策 25 契约缝锁定;其余安全包已迁 SDK |
| 插件格式 / 宿主 | `cmd/daedalus-{host,plugin-pack}/` + `../daedalus-sdk/plugin/` + `../daedalus-plugins/<cap>/daedalus.plugin.json` | manifest schema + zip 打包 + sha256 + zip-slip 防护;宿主仅安装/发现/校验(非父进程) |
| 安全白名单 / 策略 | `files/system/opt/daedalus/shared/policy.toml` + `../daedalus-sdk/policy/` | 单一事实源,Go 运行时读取;ALLOW_COMMANDS env 整体 REPLACE;损坏或缺失均 fail-closed 拒启(回退 Default 需 development opt-in) |
| Copilot 侧冻结副本 | `plugin/copilot/policy.ts` | 与 `../daedalus-sdk/shellpolicy` 同步义务;契约由 `tests/deno/shellpolicy_contract.test.ts` 钉 |
| Audit hash chain | `../daedalus-sdk/audit/` + `cmd/daedalus-audit/` | genesis `0`*64, syscall.Flock, sha256 链, Python 金样字节级兼容 (`../daedalus-sdk/audit/testdata/golden.jsonl`) |
| 事务通道(service/package/task/container) | `cmd/daedalus-tx/` + `internal/tx/` | begin→propose→apply→rollback;service/package/task/container 适配器;euid 守门;sidecar 落盘必捕获 |
| 事务 MCP 服务器(`daedalus.tx` 插件) | `../daedalus-plugins/tx/cmd/daedalus-tx-mcp/` + `files/system/usr/lib/systemd/system/daedalus-tx.service` | MCP 侧唯一写通道;二进制 `bin/daedalus-tx-mcp`(**不是** core 的 `daedalus-tx` CLI);7 工具;档位表见 §4 |
| 档位表 / 条子 / 批准 | `/etc/daedalus/agent-autonomy.toml`(运行时,root 可改) + `files/system/usr/lib/{sysusers,tmpfiles}.d/daedalus.conf` | 三档 auto/confirm/human;`daedalus-signers` 只决定 grants 目录写权,签发权在 `[[signer]]` 名单 |
| 控制面 fleet 调度 / 心跳口径 | `internal/fleet/{scheduler,liveness,risk}.go` | 批→机→intent **串行**下发 + 风险×N1/N2/N3 分桶;下发前一次活性预检(`Scheduler.Probe`,时限 = `[fleet].heartbeat_timeout_seconds`)**只判心跳,不套 ApplyIntent**;工作 RPC 兜底仍是 `defaultCallTimeout`(60s);`Probe==nil` = 跳过预检;`Run` 整批只读一次注册表(一次 `List`) |
| 节点注册表(身份 / 观测分家) | `internal/fleet/registry.go` + `internal/fleet/seen.go` | **身份**在 `nodes.jsonl`(整表原子替换:临时文件 → fsync → rename,`node_id` 唯一键后者胜);**观测**在 `seen.log`(append-only、**不** fsync,崩溃只丢最近的 last_seen,节点身份不受影响);读时折叠(同节点**最后一条**胜),`node list` 的 `last_seen_unix` 是折叠后的值;`MarkSeen` 对未注册节点仍报错。残余 O(n) 纯读:`MarkSeen` 为未注册校验读一遍身份表,`List`/`Get` 仍整表读 —— 单批 ≈ 400 台起(2n 次整表读,本机口径已 4.8 s,二次曲线)或注册表落网络盘时再上内存索引 / write-behind(那要重新回答「崩溃丢什么」) |
| 期望视图投影(sdk#4) | `internal/desiredview/` + `docs/desired-state-projection.md` | journal→Current Desired View 纯函数全量 replay;applied 唯一提交点;封闭映射 fail-closed;`[ownership]` 归 P4 落 policy |
| Add systemd sandbox rule | `files/system/usr/lib/systemd/system/daedalus-*.service.d/*.conf` | landlock.conf = seccomp/network (文件名是历史名:**没有** `Landlock=` 指令);credentials.conf = LoadCredential |
| Reorder / add image build step | `files/scripts/NN-name.sh` | 60-ai-middleware, 65-ai-safety, 70-daedalus-mcp-servers, 75-daedalus-copilot, 76-daedalus-plugin-gen |
| Add a new plugin/server | `../daedalus-plugins/<id>/` (manifest + bin) → `just plugin-pack` → `76-daedalus-plugin-gen.sh` 渲染 systemd ExecStart | 宿主 `run-plugin`/`render-unit` 消费 manifest; sync via `just sync` |
| 蓝图数据(参数化模板) | `../daedalus-plugins/blueprint/blueprints/<id>/` | 6 蓝图 × 6 文件;`just blueprint-embed` rsync 到 `cmd/daedalus-blueprint/blueprints/` 供 `//go:embed` |
| CI / image build | `just build` / `.github/workflows/build-daedalus.yml` | repo root context, runs `just build` (sync + podman build) + `just go-test`/`just test` + 零残留断言 |

## CODE MAP
CodeGraph indexes `tests/` and tracked root files (`base_image/` is gitignored). Source paths under `cmd/` `internal/` `plugin/` `files/` (本仓), `../daedalus-sdk/` (SDK 包) 与 `../daedalus-plugins/` (14 能力插件) are authoritative.

| Symbol / Component | Type | Location | Role |
|--------------------|------|----------|------|
| `daedalus` CLI | wrapper script | `files/system/usr/local/bin/daedalus` | 询问宿主构造启动命令 (不自己声明 Deno 权限), `$HOME` 占位展开后 exec |
| `daedalus-host` | Go binary | `cmd/daedalus-host/` (镜像态 `usr/local/bin/daedalus-host`) | 插件 list/inspect/verify/run-plugin/render-unit;**非父进程,零 spawn**;`paths.go` / `paths_demo.go` build-tag 互斥(dev 路径重写仅 demo 编译期常驻) |
| `daedalus-audit` | Go binary | `cmd/daedalus-audit/` (镜像态 `usr/local/bin/`) | 哈希链审计 CLI;所有审计写入唯一入口 |
| `daedalus-tx` | Go binary | `cmd/daedalus-tx/` | 事务 CLI;`begin`→`propose`→`apply`→`rollback`;service/package/task/container 适配器;user-scope-only (service/task/container-rootless) / root-only (package) euid 守门;**与插件 `daedalus.tx` 的 `bin/daedalus-tx-mcp` 是两回事** |
| `daedalus.tx` | Go binary (插件) | `../daedalus-plugins/tx/cmd/daedalus-tx-mcp/` (镜像态 `opt/daedalus/plugins/daedalus.tx/bin/daedalus-tx-mcp`) | MCP 侧唯一写通道;7 工具 `tx_preview`/`tx_apply`/`tx_status`/`tx_list`/`tx_pending`/`tx_grants`/`tx_rollback`;`tx_apply` 接 `service.set`/`task.set`/`container.set` 三种 kind(档位见 §4;task/container 的回滚由 MCP 按 kind 整笔拒绝,只能由人走 CLI);`package`/`policy` 不接(core#242) |
| `daedalus-smoke` | Go binary | `cmd/daedalus-smoke/` | 镜像内端到端 smoke;CI 每次镜像构建后执行 |
| `daedalus-plugin-pack` | Go binary | `cmd/daedalus-plugin-pack/` | zip 打包器;checksums 注入 + manifest 规范化自摘要 + zip-slip 防线 |
| `controller` | Go pkg | `internal/controller/` | 决策 25 契约缝锁定包;host/tx 共享 |
| `tx` | Go pkg | `internal/tx/` | 事务通道共享包;`tx.Step` 六键线上契约;D-1 裁决 ctx 侧路透传;`tx.List()` 回放序(created_at↑,id↑) |
| `desiredview` | Go pkg | `internal/desiredview/` | 期望视图投影(纯函数 replay,零副作用);`Entry.source_tx` 为 P4 generation 前置 |
| `fleet` | Go pkg | `internal/fleet/` | 控制面下发:`Scheduler.Run` 批→机→intent 串行,风险×N1/N2/N3 分桶;`Probe` 是下发前活性预检(时限取 `[fleet].heartbeat_timeout_seconds`),心跳口径**只**作用于 `Heartbeat`,工作 RPC 兜底恒为 `defaultCallTimeout`;节点注册表身份(`nodes.jsonl`)/观测(`seen.log`)分家,`MarkSeen` 只追加不 fsync |
| `plugin` | Go pkg | `../daedalus-sdk/plugin/` | manifest schema 校验 + Pack/Extract/Verify/VerifyDir |
| `policy` | Go pkg | `../daedalus-sdk/policy/` | policy.toml 严格加载 (ErrNotFound 哨兵 / LoadOrDefault / ALLOW_COMMANDS REPLACE) |
| `shellpolicy` | Go pkg | `../daedalus-sdk/shellpolicy/` | 16 命令 / 4 bin 目录 / 路径规则权威实现 (CLEAN_ENV, 30s, rc 126/124) |
| `pathguard` | Go pkg | `../daedalus-sdk/pathguard/` | fs 路径校验 (ALLOWED_DIRS 前缀边界, 空字节, realpath) |
| `audit` | Go pkg | `../daedalus-sdk/audit/` | 哈希链审计库, Python 金样字节级兼容 (三种序列化模式) |
| `objectmodel` | Go pkg | `../daedalus-sdk/objectmodel/` | 对象模型 schema 单一事实源;Kind 封闭枚举 7 类 + spec/status 信封 `Object` |
| `cmd/daedalus-{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc,osstate,snapshot,tx}` | Go binaries | `../daedalus-plugins/{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc,osstate,snapshot,tx}/cmd/` | 14 个 MCP stdio 能力服务器 (镜像态 = 插件内 `bin/`;`tx` 的二进制叫 `daedalus-tx-mcp`) |
| `policy.toml` | TOML | `files/system/opt/daedalus/shared/policy.toml` | 安全策略单一事实源 ([shell]/[fs]/[audit]/[objectmodel]/[blueprints]/[confirmation]/[diskclean]/[ownership]/[fleet]) |
| `daedalus.plugin.json` | manifest | `plugin/copilot/` + `../daedalus-plugins/<cap>/` | 插件声明 (id/type/runtime/executable/entrypoint/permissions/tools/resources/i18n) |
| `policy.ts` | TS module | `plugin/copilot/policy.ts` | Proposal schema validation & frozen shellpolicy copy |
| `audit.ts` | TS module | `plugin/copilot/audit.ts` | Hash-chained audit logging via daedalus-audit Go CLI |
| `llm.ts` | TS module | `plugin/copilot/llm.ts` | OpenAI & Anthropic cloud LLM adapters with revision support |
| `exec.ts` | TS module | `plugin/copilot/exec.ts` | JSON-RPC bridge spawning daedalus-shell Go MCP server with 40s watchdog |
| `main.ts` | TS entry | `plugin/copilot/main.ts` | Command advisor (命令顾问) flow: L0 y/n sandboxed execution, L1/L2 display-only + manual-execution hint, opt-in interactive loop, edit/revise, REPL |
| `76-daedalus-plugin-gen.sh` | build script | `files/scripts/76-daedalus-plugin-gen.sh` | 构建期从 manifest+policy.toml 渲染/自校验 systemd ExecStart + tools 交叉核对 + `resources[].kind` ⊆ `[objectmodel].enabled_kinds` |
| `75-daedalus-copilot.sh` | build script | `files/scripts/75-daedalus-copilot.sh` | Sets directory and executable permissions for Copilot |

---

## 1. Architecture Overview & Three Security Boundaries

Traditional systems grant AI agents or LLM clients unrestricted shell access, posing high risks of accidental corruption, prompt injection exploitation, or privilege escalation. Daedalus replaces raw shell access with structured, typed, and isolated capability servers across three distinct security layers:

```
+-------------------------------------------------------------------------+
|                  LLM / AI Agent Client / Daedalus Copilot                   |
|         (e.g., Claude Desktop, VS Code Agent, `daedalus` CLI)               |
+-------------------------------------------------------------------------+
                                    │
                         JSON-RPC via stdio (MCP)
                                    ▼
┌─────────────────────────────────────────────────────────────────────────┐
│ Layer 1: Capability & Model Interface (Model <-> Capability Boundary)   │
│  - Standard Model Context Protocol (MCP)                                │
│  - Strict JSON schemas & typed parameters                               │
│  - Declarative read-only annotations vs mutating operations             │
│  - Zero raw shell string interpolation                                  │
│  - Copilot proposal validation & opt-in human confirmation              │
│  - plugin manifest 声明请求能力 ⊆ policy.toml 强制执行值                 │
└─────────────────────────────────────────────────────────────────────────┘
                                    │
                                    ▼
┌─────────────────────────────────────────────────────────────────────────┐
│ Layer 2: Enforcement & Sandboxing Boundary (Enforcement Boundary)       │
│  - Go 静态二进制能力服务器 (CGO_ENABLED=0), systemd 直接执行             │
│  - Deno 细粒度权限仅用于 copilot 插件 (manifest entrypoint 旗标)         │
│  - systemd Hardening (DynamicUser=yes, ProtectSystem=strict)            │
│  - systemd mount namespace isolation (ProtectSystem/ProtectHome)        │
│  - Seccomp System Call Filters (@system-service ~@privileged)           │
│  - policy.toml 单一事实源 (Go ../daedalus-sdk/policy 运行时读取, fail-closed;含 [confirmation] 全局 confirm_token 参数 + [diskclean] 插件写白名单)│
│  - systemd LoadCredential= (Secrets never stored in container image)    │
└─────────────────────────────────────────────────────────────────────────┘
                                    │
                                    ▼
┌─────────────────────────────────────────────────────────────────────────┐
│ Layer 3: Evidence & Verification Boundary (Evidence Boundary)           │
│  - Cryptographic append-only audit trail (/var/log/daedalus/audit.jsonl)    │
│  - SHA-256 hash chaining + file locking (Go syscall.Flock)              │
│  - Plugin sha256 checksums + manifest 规范化自摘要 (宿主 verify)         │
│  - AlmaLinux bootc immutable rootfs (composefs)                         │
│  - Atomic OS updates and one-click rollback (`bootc rollback`)          │
└─────────────────────────────────────────────────────────────────────────┘
```

---

## Object Model

> 本段由 plan `aios-object-model-alignment` W7/T31 增量追加 (决策 25 落地;完整决策与执行模型细节见 `.omo/plans/aios-object-model-alignment.md`,此处不重复)。

- **单一事实源**: 对象模型 schema 只有 `../daedalus-sdk/objectmodel/` 一处定义。`Resource` 是 manifest 声明类型,三字段元组 `kind` + `name` + `desired_state` (JSON 键 `kind`/`name`/`desired_state`),绝不掺入 systemctl 字段;`ServiceState` 是查询/状态载荷共用类型 (`kind`/`name`/`desired_state`/`properties`/`conditions`,Properties 键为 systemctl 属性名原文、Conditions 是其上的派生语义层,两层并存不互替)。信封 `Object`(`api_version`/`kind`/`metadata{name,labels,annotations,generation}`/`spec`/`status{observed_generation,conditions,properties}`)同在 `objectmodel/envelope.go`,两类载荷都投影进它;`internal/controller` 的同名类型是它的**别名**,不得出现第二份形状。labels/annotations/generation 目前只有读侧 API(`MatchLabels`/`GetCondition`/`UpsertCondition`)无填充方,填充归调和循环;uid/resourceVersion/ownerRef/finalizers 未落地(出现真实消费者再谈),id 也未进入 v1 声明模式。
- **资源种类**: `Kind` 封闭枚举共 7 类 (service / package / container / capability / task / transaction / policy),v1 现 `service`、`package`、`task`、`container`、`policy` 全部有 provider(issue #1 三 plan 全部落地);其余两类(capability / transaction)是保留枚举位,校验器接受、策略网关 fail-closed 拒绝(2026-10-13 issue #1 架构收敛: capability 收编于 VISION §4 / #45 闭环;transaction 等 use case 证明)。**新增资源种类必须先在 `../daedalus-sdk/objectmodel/` 加 Kind 常量 + `kindRegistry` 登记 + 校验分支**,再经 `policy.toml [objectmodel].enabled_kinds` 放行(三点漂移测试钉死)。
- **package kind (plan `daedalus-pkg-kind` 增量追加)**: `package` 自此有 provider — 只读观测走 `../daedalus-plugins/pkg/` 的 `dnf_query`/`dnf_list_installed` (`../daedalus-sdk/pkgquery`),状态变更一律经 `daedalus-tx` 的 `package.set` 适配器(事务通道, begin→propose→apply→rollback);`desired_state` 为 `present`/`absent`/`latest` 三值冻结三元组,映射 dnf `install`/`remove`/`upgrade` (`packageSetVerbs`,表外值拒绝);适配器 euid==0 守门(错串 `package.set requires root (euid=0); re-run via sudo`,与 `service.set` 的 user-scope-only 强制镜像对称 — package 强制 root,service 拒绝 root 单元);回滚依托 `dnf history undo`,Apply 以"捕获 dnf history id + sidecar 落盘 (`<txID>-<step.Index>.dnf_history_id`,tx-id 经 D-1 裁决的 ctx 侧路透传给适配器,`tx.Step` 六键线上契约不动)"为**成功必要条件** — 捕获或落盘任一失败都整体判 Apply 失败,杜绝"Apply 成功但 Rollback 不可用" (fail-closed 哲学);Rollback 读侧 sidecar 缺失/不可读→严格 error,不兜底、绝不猜 history id,history 已清理时 `present`/`latest` best-effort `remove` 兜底、`absent` 严格 error 且 dnf 物理零调用(不可逆)。
- **task kind (plan `daedalus-task-kind` 增量追加, issue #1 第一刀)**: `task` 自此有 provider (`daedalus-tx task.set` 适配器),仅生命周期管理形式(2026-10-13 架构裁决:cron 替代形态独立 plan,不在本 plan 范围)。`desired_state` 为 `enabled`/`disabled`/`absent` 三值冻结(同 `package` 同款, 同表即守, Propose 提前拒)。映射 `systemctl --user enable|disable` 以及 absent 的复合路径 (observe is-enabled → 必要时 disable → rm → daemon-reload, disable 失败即整体失败不继续 rm)。适配器复用 `unitguard.go` 与 `service_set_exec.go` 的全部助手(单元名正则同款);任务验证为 Adapter 接口跨域验证后不需新增抽象(spec §7)。资源位置 `~/.config/systemd/user/<stem>.timer` 与 service.set 同域同守卫。没有独立的 `daedalus-task` MCP server (L0 query/drift 缺口— drift 看 task 为空集合, 后续 plan 排队)。
- **container kind (plan `daedalus-container-kind` 增量追加, issue #1 第二刀)**: `container` 自此有 provider (`daedalus-tx container.set` 适配器),**A-form 严格生命周期管理**(2026-10-13 架构裁决:只管理已存在的 podman 容器;B-form "从 spec 拉起 image + 创建容器"独立 plan)。**rootless-only** — `euid==0` 拒,错误串 `container.set requires rootless (euid=0 indicates rootful path; use quadlet + service.set for rootful containers)`。`desired_state` 四值冻结 `present`/`absent`/`started`/`stopped`:`present`=存在即可(no-op assert);`started`/`stopped`=运行态维度(`podman start`/`podman stop`,已到位则 no-op);`absent`=容器存在时 `podman rm --force`;容器不存在时 Apply 判已在目标态 ⇒ no-op rc=0(#259 修:原先无条件 rm,容器不在时 rm 失败 rc≠0)。`present`/`started`/`stopped` 在容器不存在时 Propose 拒(`create out of v1 scope`)。**`absent` 的 Rollback 单向不可逆**——`podman rm` 后无 run-spec 无法 recreate,Rollback 返 rc=0 + stdout note `container %q was removed; recreation requires run-spec not in v1 scope`,不调 podman(B-form 重建工具)。进程助手是 `podmanExec` + `podmanExecutable` 注入缝(新写,不复用 `systemctlUser`);名称门 `podmanNamePattern`;**复用** `firstNonEmpty`(同包函数)。无独立 `daedalus-container` MCP server(`Daedalusys/daedalus-plugins#17` 2026-10-13 close 为 out-of-scope lock —— L0 query/drift 缺口,drift 看 container 为空集合)。**shared 容器 / rootful 容器 / low-numbered port** 走 quadlet + `kind=service`,不属本 kind。
- **policy kind (plan `daedalus-policy-kind` 增量追加, issue #1 第三刀 / 收尾)**: `policy` 自此有 provider (`daedalus-tx policy.set` 适配器)。**immutable(bootc/atomic) 节点 fail-closed**(issue #188):`/` 是 composefs 只读 overlay,`/opt/daedalus/shared/policy.toml` 写不进去(实机证据 `tests/real-machine/logs/2026-11-19-first-run/EVIDENCE.md`);适配器三段(Propose/Apply/Rollback)在副作用前用与 `package.set` 同一个 `immutableNode()`(`/run/ostree-booted`)拒绝,错误串点明正确通道 =「改镜像内 policy.toml → `bootc upgrade` → 重启」。**euid==0 要求**(写 `/opt/daedalus/shared/policy.toml` 是 root 域,错误串 `policy.set requires root (euid=0) to write /opt/daedalus/shared/policy.toml`)。⇒ 标准 1+N 部署里 manager 节点本身就是 `daedalus-atomic`,所以 **policy.set 在标准形态上不可用**:策略变更走镜像重建(可自助改策略需把真源迁到 `/etc`,是安全姿态变更,未做 —— issue #188 方案 1)。agent 侧不实现本 kind,policy 由 fleet push 分发。`desired_state` 两值冻结 `loaded`/`absent`:`loaded`=把 `content_ref`(相对路径,只能引用允许根内文件;拒绝对路径/`..`/逃逸)指向的内容 atomic write 到 policy.toml,drift-zero(当前 sha256 必须 == Propose 快照);`absent`=写 `policy.DisabledSentinel`(`# daedalus:disabled\n`),`policy.Load` 首行严格匹配即返 `ErrDisabled`,daedalus 服务 fail-closed 拒启(kill switch)。**`absent` 可逆**——Rollback 把 BeforeState 旧内容写回(policy.toml 是文件,不是容器)。SDK 侧新增 `policy.ErrDisabled` 与导出的 `policy.DisabledSentinel`(core 导入同一份,避免跨仓字面量漂移)。**manager 的 policy 变更经 tx;agent 的 policy 经 fleet control plane push(归 fleet spec)**。的状态变更走 `daedalus-tx` (begin→propose→apply→rollback) 通道;未启用 / 无 tx 适配器的非事务性资源被策略网关与适配器注册表拒绝,连 begin→propose→apply 序列都无法发起。v1 执行模型: `daedalus-tx` 是用户态调用的 CLI,无 systemd 单元(决策 25)。
- **状态字段**: `ActiveState`/`SubState` 等观测态不在声明 schema 里,由 `../daedalus-sdk/state/` 包提供 — `state.jsonl` 追加式观测缓存,行形 `StateEntry{kind, name, observed_at, payload}`,payload 为序列化的 `objectmodel.ServiceState`。state 是派生缓存,与哈希链审计(证据层)分离;v1 状态记忆按上下文隔离 (DynamicUser 命名空间,决策 25 补充条款)。
- **安装态 vs 源码侧**: 镜像安装态 `files/system/opt/daedalus/plugins/daedalus.*/daedalus.plugin.json` 的 `resources` 字段(含 `desired_state` 补全与 checksums 注入)是 `just plugin-pack` 的构建期产物;源码侧仅 `../daedalus-plugins/service/` 与 `../daedalus-plugins/pkg/` 声明 `resources`,其余 4 个既有能力与 copilot manifest 暂不写。`76-daedalus-plugin-gen.sh` 构建期交叉核对 `resources[].kind` ⊆ `[objectmodel].enabled_kinds`,漂移即拒构建。

---

## 2. OS Capability MCP Servers & Copilot CLI

Daedalus implements OS capability servers adhering to the Model Context Protocol specification. All servers are **Go static binaries** (`../daedalus-plugins/<cap>/cmd/daedalus-<cap>/`, official `modelcontextprotocol/go-sdk` stdio servers), packaged as `daedalus-plugin` (type=capability, runtime=native) under `/opt/daedalus/plugins/daedalus.<cap>/bin/`. The systemd units' ExecStart is rendered and self-verified at build time from the plugin manifests + `policy.toml` (`76-daedalus-plugin-gen.sh`), preserving per-service DynamicUser/seccomp drop-ins.

### 1. Filesystem Server (`daedalus.fs` plugin / `cmd/daedalus-fs`)
- **Purpose**: Safe, path-scoped file inspection and modifications.
- **Allowed Directory Model**: paths validated by `../daedalus-sdk/pathguard` against `policy.toml [fs].allowed_dirs` (e.g., `/home`, `/tmp`, `/var/log`).
- **Path Traversal Protection**: Rejects relative paths, null bytes, `..`, and realpath results escaping the allowlist (prefix-boundary check prevents `/home` matching `/home2`).
- **Tools**: `read_file`, `write_file`, `list_dir`, `move_file`.

### 2. Shell Server (`daedalus.shell` plugin / `cmd/daedalus-shell`)
- **Purpose**: Controlled execution of safe, read-only and diagnostic system commands.
- **Argv Whitelisting**: 16-command `allowed_commands`, 4 binary dirs (`/usr/bin /bin /usr/sbin /sbin`), path-like arg rules (`../daedalus-sdk/shellpolicy`, policy.toml `[shell]` section; `ALLOW_COMMANDS` env = whole-set REPLACE).
- **No Raw Shell Interpretation**: Direct `os/exec` argv execution without `/bin/sh` or `/bin/bash` wrapper.
- **Execution Limits**: 30s timeout, CLEAN_ENV, returncode 126 (denied) / 124 (timeout).
- **Tools**: `shell_exec`.

### 3. Package Management Server (`daedalus.pkg` plugin / `cmd/daedalus-pkg`)
- **Purpose**: Read-only package inspection (`../daedalus-sdk/pkgquery`);regex pattern guards against injection.
- **Read-Only Inspection**: `rpm -q --info` with `dnf repoquery --info` fallback.
- **Tools**: `dnf_query`, `dnf_list_installed`.

### 4. System Information Server (`daedalus.sysinfo` plugin / `cmd/daedalus-sysinfo`)
- **Purpose**: Read-only OS and environment state discovery (`../daedalus-sdk/sysinfo`: `/etc/os-release`, `/proc/cpuinfo`, `/proc/meminfo`, `ip -j addr`).
- **Tools**: `os_release`, `hardware_info`, `network_status`.

### 4b. Service Server (`daedalus.service` plugin / `cmd/daedalus-service`)
- **Purpose**: systemd 单元只读状态查询(状态变更一律经 `daedalus-tx` `service.set`,不允许本插件直接改状态)。
- **Tools**: `service.query`, `service.list`;观测结果走 `../daedalus-sdk/state/` 追加缓存。
- **Kind 声明**: manifest `resources: [{ kind: "service", name: "*" }]` — 唯一声明 `service` kind 的官方插件。

### 4c. Blueprint Server (`daedalus.blueprint` plugin / `cmd/daedalus-blueprint`)
- **Purpose**: 可复用的参数化配置模板(蓝图)渲染与安全应用:nginx 站点/反代、postgres 库/用户、redis ACL、haproxy 后端。数据经 `//go:embed` 编入二进制(`../daedalus-plugins/blueprint/cmd/daedalus-blueprint/blueprints/`,构建期由 `just blueprint-embed` 从 `../daedalus-plugins/blueprint/blueprints/` 复制,源码侧为唯一事实源),渲染走 Go `text/template`,schema 校验经 `../daedalus-sdk/blueprint` + `jsonschema-go` 预编译。
- **6 Tools**: `blueprint_list` / `blueprint_inspect`(只读)/ `blueprint_render`(渲染预览 + 确认令牌)/ `blueprint_apply` / `blueprint_status` / `blueprint_remove`(写型,经确认令牌消费)。
- **执行模型 v1-direct**: render 产生单次有效 confirm_token(15 分钟过期,成功即消费),apply 以令牌为前提,自己读旧文件快照 → 写入渲染结果 → post_check → reload(白名单服务),失败逆序回滚。**不经 daedalus-tx**(`tx_id` 恒为 `(v1-direct)`;`blueprint.write` 适配器从未落地,tx 注册表里没有它),审计由 `handleApply` 单点经 `recordAudit` 落链。secret 引用只接受 `secret://` 形态,明文 fail-closed 拒绝(v1 恒返 `ErrSecretSourceUnavailable`,KWallet/credstore 接入位预留)。
- **6 蓝图**: `nginx-vhost` / `nginx-reverse-proxy` / `postgres-db` / `postgres-user` / `redis-acl` / `haproxy-backend`(每目录 manifest.json + schema.json + template.tmpl + pre_check.sh + post_check.sh + README.md)。
- **Policy**: `policy.toml [blueprints]` 节(输出目录白名单 `output_dirs` / post_check 命令白名单 `post_check_commands` / reload 服务白名单 `reload_services` / secret 来源 `secret_sources`);post_check 白名单经 `../daedalus-sdk/shellpolicy` 的 `RegisterBlueprintsPostCheckSource` 钩子注入(严格子集,独立于主白名单,与 policy.toml 三点漂移测试钉死)。
- **Systemd**: `daedalus-blueprint.service` 参照 shell/fs 模式(DynamicUser/seccomp drop-in),`ReadWritePaths` 放行 output_dirs 落盘;ExecStart 由 76 脚本 render-unit 渲染自校验。构建期打包走暂存目录排除 `blueprints/` 数据(zip 只含 manifest + bin/,蓝图数据不重复进 rootfs,plan §4 line 121)。

### 4d. Transaction Server (`daedalus.tx` plugin / `bin/daedalus-tx-mcp`)
- **Purpose**: MCP 侧唯一的写入口。`tx_preview` 只读回答「能不能改、会跑哪条 argv」;真正的变更由 core 的 `daedalus-tx` CLI 事务落地(`begin`→`propose`→`apply`→`rollback`)。**二进制名是 `bin/daedalus-tx-mcp`**,与 core 的事务 CLI `daedalus-tx`(镜像态 `/usr/local/bin/daedalus-tx`)不是一回事。
- **Tools (7)**: `tx_preview` / `tx_apply` / `tx_status` / `tx_list` / `tx_pending` / `tx_grants` / `tx_rollback`。`tx_preview` 零副作用(只读观测,按 kind 选 service-observe / task-observe / container-observe;不建事务、不落盘,故不写审计链);其余六个可执行,`tx_apply` 接 `service.set`/`task.set`/`container.set` 三种 kind —— 三种 kind 各有自己的只读观测,查不到 ⇒ 属性未知 ⇒ 落第三档;查得到 ⇒ 档位由档位表/出厂预设决定(container 的 start 在「存在且未运行」时落 auto,其余落 confirm/remove 落 human),其回滚由 MCP **按 kind 整笔拒绝**(与档位无关:task/container 的回滚只由人执行 `daedalus-tx rollback`);`task.absent` 与 `container.present` 不在 MCP 面;`package`/`policy` 不接(core#242)。
- **档位判定**: 启动时读 `/etc/daedalus/agent-autonomy.toml`(缺失用内置保守预设;读坏拒绝启动),三档与危险名单见 §4「Agent Autonomy Tiers」。
- **Systemd**: `daedalus-tx.service` + `.service.d/{landlock,credentials}.conf`,沙箱基线与其他能力服务器一致;`/run/daedalus` 的放行在 landlock drop-in。

### 5. Daedalus Copilot CLI (`daedalus` / plugin `daedalus.copilot`, runtime=deno)
- **Purpose**: Command advisor (命令顾问, 非 agent): translates user intent into a proposed shell command with a risk label (L0 safe / L1 cautious / L2 danger, judged by a local static classifier — the LLM never self-labels risk). L0 (safe + within the 16-command allowlist) may run in the `daedalus-shell` sandbox after y/n confirmation; L1/L2 are display-only with a manual-execution hint. Out-of-allowlist commands are never auto-executed.
- **Risk-Tiered Flow**: Proposals are validated against the schema and re-checked against the 16-command allowlist plus path rules before execution. L0 asks y/n then runs sandboxed; L1/L2 never enter the execution channel. `-i/--interactive` displays the proposal and prompts for `[y]es / [e]dit / [n]o (feedback) / [q]uit`. `-v/--verbose` shows the translated command, `--dry-run` shows without executing, `-y/--yes` is a backward-compat alias, and `-V` prints the version. Every decision still lands in the hash-chained audit log.
- **Zero Raw Execution**: The Copilot process never executes shell commands directly. It spawns the sandboxed `daedalus-shell` Go MCP server over stdio JSON-RPC.
- **Plugin Host Launch**: Copilot is installed as plugin `daedalus.copilot` (runtime=deno) under `/opt/daedalus/plugins/`; source lives in `plugin/copilot/`. The `/usr/local/bin/daedalus` wrapper asks `daedalus-host run-plugin daedalus.copilot` to construct (not spawn) the launch command from the manifest, expands `$HOME` placeholders, then execs it:
  ```sh
  argv=$(/usr/local/bin/daedalus-host run-plugin daedalus.copilot -dir /opt/daedalus/plugins -- "$@")
  eval "set -- $argv"; # $HOME token expansion; then
  exec "$@"   # = deno run --allow-env --allow-net --allow-read=... --allow-write=... --allow-run=... main.ts
  ```
- **Configuration**: Resolves keys/models via CLI flags > Environment (`DAEDALUS_LLM_API_KEY`, etc.) > User config (`~/.config/daedalus/copilot.json`).

---

## 3. Plugin Format (`daedalus-plugin`) & Host

- **Manifest** `daedalus.plugin.json`: `id` (`^[a-z0-9]+(\.[a-z0-9]+)*$`), `name`, `version`, `type` (`copilot`|`capability`), `runtime` (`native`|`deno`), `executable` (相对路径,需可执行位), `entrypoint` (宿主生成启动命令旗标; deno runtime 由宿主自动前置 `deno run`, manifest 不写 `run`), `permissions` (声明式), `tools` (能力插件暴露的 MCP 工具), `resources` (service / package 插件声明, `{ kind, name }`), `i18n` (locale 数组), `checksums` (Pack 注入的逐条目 sha256 + manifest 规范化自摘要)。
- **Packing**: `daedalus-plugin-pack -in <dir> -out x.zip` 可复现打包(Fixed 1980-01-01 timestamps,字典序); `-verify zip --keep <dest>` 解压即校验。zip-slip 九道防线(`..` 段/绝对路径/符号链接/O_EXCL|O_NOFOLLOW/重复条目/zip-bomb LimitReader 等)。
- **Host** (`daedalus-host`): `list` / `inspect` / `verify` / `run-plugin <id>` (仅打印启动命令) / `render-unit <id>` (生成 systemd ExecStart 供构建期消费)。**宿主不是 MCP 服务器的父进程** — systemd 直接执行渲染出的 ExecStart,保留每服务沙箱 drop-ins; degraded 插件被 run-plugin/render-unit 拒绝。所有宿主操作写 `host_*` 审计条目。
- **Build-time install only**: 插件随镜像内建;无运行时联网下载安装。

---

## 4. Sandboxing & Defense-in-Depth Hardening

### systemd Service Sandboxing Profiles
All Daedalus service profiles (`/usr/lib/systemd/system/daedalus-*.service`) enforce zero-privilege defaults:
- `DynamicUser=yes`, `ProtectSystem=strict`, `ProtectHome=read-only`, `PrivateTmp=yes`.
- `NoNewPrivileges=yes`, `RestrictSUIDSGID=yes`, `ProtectKernelModules=yes`, `ProtectKernelTunables=yes`, `ProtectControlGroups=yes`.
- Resource constraints: `CPUQuota=50%`, `MemoryMax=256M`, `IOWeight=100`.

### Linux Seccomp & systemd Mount Namespace
- **Mount namespace isolation**: `ProtectSystem=strict` / `ProtectHome` / `ReadOnlyPaths` / `InaccessiblePaths` / `PrivateTmp`. The `.service.d/landlock.conf` drop-in name is historical — it carries **no** `Landlock=` directive (systemd has none). Landlock LSM is **not** in use; the self-applied Landlock path is experiment-only (`tests/landlock/`, 不进任何发布物).
- **Seccomp (`SystemCallFilter`)**: Whitelists only safe system service calls (`@system-service`), explicitly denying `@privileged`, `@resources`, and `@obsolete`.
- **Memory Protection**: `MemoryDenyWriteExecute=yes`.

### Deno Runtime Permissions (copilot only)
Only the copilot plugin runs on Deno; its permission flags are manifest entrypoint constants (read `/opt/daedalus/plugins/daedalus.copilot`, audit/shell/deno binaries under `/usr/local/bin`, `$HOME` config/state paths), constructed and printed by the host, exec'd by the wrapper.

### Policy Single Source of Truth
`/opt/daedalus/shared/policy.toml` is the enforced runtime policy. Go servers load it at startup via `../daedalus-sdk/policy`: missing → fail-closed refusal to start (生产默认;回退 built-in `Default()` 需 `DAEDALUS_POLICY_MODE=development` 显式 opt-in,回退值与 constants 逐项一致、drift-tested); corrupted → fail-closed refusal to start. `76-daedalus-plugin-gen.sh` performs a build-time `DAEDALUS_POLICY_PATH` handshake check against the installed binaries and rejects unit/manifest drift.

### Agent Autonomy Tiers (`daedalus.tx`)
受控变更的档位表在 `/etc/daedalus/agent-autonomy.toml`:root 可改,**AI 改不了**(`/etc` 在 pathguard 的禁止写目录里);服务启动时读一次,改完需重启 `daedalus-tx.service` 才生效。三档:

- **auto** —— AI 自己执行;
- **confirm** —— 需要一张匹配作用域的预授权条子(grant);
- **human** —— 需要人批准一条待办,AI 只拿到提案与将执行的 argv。

危险名单复用 `policy.toml [fleet].high_risk_services`(裸名前缀语义,**对所有 kind 生效**);`high_risk_tasks` / `high_risk_containers` 是**可选**的 kind 维度列表(按 kind 生效:timer 名不牵连 service/container,反之亦然;kind 维度是加法,不收窄扁平名单);**名单读不到或损坏 ⇒ 服务器拒绝启动**(fail-closed,不按「名单为空」继续跑)。镜像不带档位表 ⇒ 走出厂预设:`systemd:user:start:*` = auto,`systemd:user:stop/restart/enable/disable:*` = confirm,`podman:start:*` = auto(降级条件 = 已启用 + 未运行 + 属性已知),`podman:stop:*` = confirm,`podman:remove:*` = human,`systemd:system:*` = human;auto 只在降级条件成立时成立,否则落 confirm。条子/待办/批准记录在 `/run/daedalus/{grants,pending,approvals}`(`files/system/usr/lib/tmpfiles.d/daedalus.conf` 建,重启即清);组 `daedalus-signers`(`usr/lib/sysusers.d/daedalus.conf`)只决定「谁能往 grants 目录写文件」,签发权限仍由档位表的 `[[signer]]` 名单决定。

---

## 5. Tamper-Evident Audit Logging

Every MCP tool invocation, Copilot translation, security rejection, confirmation, user edit, and host operation is logged with a cryptographic hash chain. Implementation: `../daedalus-sdk/audit/` (Go), exposed as the `daedalus-audit` CLI (`--identity/--tool/--args/--outcome/--log-path`, `verify` subcommand).

**落点与回退不是全局一致的**(2026-12-14 实测,详见 `docs/ai-client-integration.md` §4.2):

- 14 个能力服务器(Go)直接调 SDK `audit.LogAudit`(不经 CLI),落点 = `DAEDALUS_AUDIT_LOG_PATH` → 策略 `[audit].log_path` → `/var/log/daedalus/audit.jsonl`。**没有 `$HOME` 回退** —— 非 root 且未配该变量时写不进去:fs 的写型工具 fail-closed 返回错误(但副作用已发生),其余插件只 stderr 告警、工具照常成功。缺口跟踪见 core#252。
- copilot(`plugin/copilot/audit.ts`)是唯一有 `$HOME` 回退的写者(经 `daedalus-audit` CLI,core#189)。
- `daedalus-host` 子命令(`host_*`)同样走 SDK 写入,写失败静默不影响退出码。

### Hash Chaining Specification
- `timestamp`, `identity`, `tool`, `args`, `policy_version`, `outcome`, `prev_hash`, `entry_hash`.
- Genesis hash is `0` * 64.
- `entry_hash = SHA256(timestamp + identity + tool + args_str + outcome + prev_hash)` — implementation in `../daedalus-sdk/audit/hashtx.go`; golden vectors pin every field order.
- `args_str` serialization is byte-identical to the deleted Python reference (`sort_keys` + `(",",":")` + ensure_ascii `\uXXXX` escaping, incl. microsecond==0 isoformat quirk) — pinned by golden vectors in `../daedalus-sdk/audit/testdata/golden.jsonl`.
- Concurrency: exclusive flock on append (Go `syscall.Flock`, LOCK_UN before Close via defer LIFO).

---

## 6. Secrets Isolation (`systemd LoadCredential`)

Daedalus strictly forbids hardcoding API tokens, private keys, or passwords inside container images.
- System services receive secrets at runtime via `LoadCredential=daedalus_token:/etc/credstore/daedalus_token`.
- User-level tools (Copilot) read credentials from environment variables or secure user configuration (`~/.config/daedalus/copilot.json`).

---

## 7. Atomic OS Foundation & Rollback Guarantee

- **Atomic Image Construction (`bootc`)**: Root filesystem built as OCI container image (`Containerfile`), validated with `bootc container lint`.
- **Composefs & Read-Only Immutability**: `/usr` is mounted as read-only composefs; state limited to `/etc` and `/var`.
- **One-Click Rollback**: `bootc rollback` restores previous booted deployment atomically.

---

## CONVENTIONS
- **注释语言规范(强制)**: 四仓(`daedalus-core` / `daedalus-sdk` / `daedalus-plugins` / `daedalus-agent`)所有源代码、配置文件、构建脚本中的注释**必须使用英文**(文档 `.md` 保持中文)。由 `tests/ci/comment-language.sh` 守门(扫四仓 `.go`/`.sh`/`.ts`/`.yml` 的注释行;允许清单 `tests/ci/comment-language-allowlist.txt` 已清零(0 条、`BASELINE_MAX=0`),四仓任一处出现中文注释即红;heredoc 体、跨行引号字符串与字符串字面量内的文本不算注释、不受约束;指令性注释 `//go:`、`// +build`、`//nolint`、`// Deprecated:`、`# shellcheck`、`// @ts-`、`// @ts-expect-error`、`/// <reference` 原样保留、不受约束)。门禁支持 `--only <repo>` 单仓模式(只扫该仓、允许清单键空间不变),兄弟仓 CI 用钉住的 core 提交跑本仓自查用;`--only` 与 `--write-allowlist` 不可同时用(单仓重建会抹掉其它仓的条目)。包括但不限于:
  - Go 源码(`//` 与 `/* */`)注释与 godoc 注释
  - TypeScript / Deno 源码(`//` 与 `/* */`)注释
  - Shell / Bash 脚本(`#`)注释
  - systemd unit 文件(`#`)注释
  - justfile / Makefile 文件(`#`)注释
  - Docker / Containerfile(`#`)注释
  - YAML / JSON / TOML 配置文件中的注释字段(含 `policy.toml`、`daedalus.plugin.json` 的注释字段)
  - 现有代码文件中残留的中文注释按批次翻译为英文,新提交一律英文
  - 标识符、字符串字面量、API 协议字段(如 JSON 键、HTTP 头、协议名)、系统命令、URL、日志中可被外部解析的 token 等**不视为注释**,保留英文以保证互操作性
- **注释尺子(该留 / 该删)**:
  - **该留**: why(为什么这么做 / 为什么不能那么做)、证据型 why(实测日期、run id、issue 号、错误原文)、不变量(invariant)
  - **该删**: 只写 what(复述代码)、现状陈述(描述「现在是什么」而非「为什么」)、进度痕迹(计划编号 / 轮次 / 阶段)、精确行号引用(`foo.go:123`)、与代码矛盾或与相邻文件重复
- **文件行数上限(结构门禁)**: `tests/ci/structure-hygiene.sh` 守四仓文件行数(Go 非测试 600 / Go 测试 1000 / shell 600 / TypeScript 1000,`wc -l` 口径);豁免清单 `tests/ci/structure-hygiene-allowlist.txt` 只剩经拍板的 3 项(`plugin/copilot/main.ts` / `tests/deno/main.test.ts` / `tests/fleet/provision-kvm-hosts.sh`,每项在清单内附豁免理由),`BASELINE_MAX=3`,只许减不许增(其余文件超限即红;拆分大文件即可裁剪条目)。
- **代码文件清单**:本项目涉及的主要代码文件包括:
  - **Go (core)**: `cmd/daedalus-{audit,host,plugin-pack,smoke,tx}/` + `internal/{controller,tx}/` + `../daedalus-sdk/{pathguard,shellpolicy,pkgquery,sysinfo,policy,audit,plugin,objectmodel,i18n,blueprint,confirmation,proto,version,state,dirs}/` + `../daedalus-plugins/{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc,osstate,snapshot,tx}/cmd/`
  - **TS / Deno (copilot 源码)**: `plugin/copilot/{policy,audit,exec,llm,main}.ts` + `daedalus.plugin.json`
  - **TS 测试 (镜像外)**: `tests/deno/{policy,audit,exec,llm,main}.test.ts` + `tests/deno/shellpolicy_contract.test.ts`
  - **Shell scripts**: `files/scripts/{60-ai-middleware,65-ai-safety,70-daedalus-mcp-servers,75-daedalus-copilot,76-daedalus-plugin-gen}.sh`, `usr/local/bin/daedalus` wrapper, `scripts/sync-daedalus.sh`, `scripts/pack-copilot-plugin.sh`, `scripts/justfile.demo`, `scripts/copilot-prep.sh`
  - **systemd units**: `daedalus-audit.service`, `daedalus-env.service`, `daedalus-{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc,osstate,snapshot,tx}.service`, and each capability's `.service.d/{landlock,credentials}.conf` drop-ins
  - **Policy / manifests**: `files/system/opt/daedalus/shared/policy.toml`, `plugin/copilot/daedalus.plugin.json`, `../daedalus-plugins/<cap>/daedalus.plugin.json`
- **三仓平级布局(决策 23/24 + 25 + 迁移至 issue-migration-to-3-repos)**: 本仓 = 代码逻辑层 + copilot 插件源码 + 镜像构建落位 + 5 个 core runtime; `../daedalus-sdk/` = SDK 公开仓(安全核心包 + 3 个 Provider/Slot 占位(modelprovider/agentprovider/transportprovider)+ state/dirs); `../daedalus-plugins/` = 插件仓(14 Go 能力插件 monorepo)。镜像内 `opt/daedalus/plugins/` 是**构建产物(安装态)**, `plugin/` 与 `../daedalus-plugins/<cap>/` 是**源码侧定义** — 两者绝不同步混用。**三仓须平级 clone**(仓名必须为 `daedalus-core` / `daedalus-sdk` / `daedalus-plugins`,与本仓 `go.work` 路径对应),由 `just verify-dev-layout` 守门。
- **插件命名语义(目录名 ≠ 系统组件,是"能力提供者")**: 插件目录名/id(`shell/`、`daedalus.shell` 等)是**稳定技术标识符** — 被 systemd 单元、CI、import 路径、copilot 硬编码引用锁定,永不改; manifest `name` 是**人类可读显示名**,按"XX 能力"语义命名,只影响展示层。`shell` = 受控命令执行能力(不是 shell 解释器); `service` = 只读服务状态查询能力(不是 systemd 服务,状态变更走 `daedalus-tx`); `pkg` = dnf/rpm 只读包查询能力; `fs` = 路径作用域文件读写能力。完整对照表见 `../daedalus-plugins/README.md`「命名语义」段。
- **Vendor tree = `base_image/`**: Vendored upstream fork (gitignored). Updated from `files/` (及 `plugin/` → `base_image/plugin/`, 在 COPY 白名单外) via `scripts/sync-daedalus.sh` before container builds.
- **Go 依赖策略**: 仅入库 `go.mod` + `go.sum`(版本与完整性锁); `vendor/` 不入库,构建期 `go build` 自动从 module proxy 下载到 `GOMODCACHE`,首次构建需联网; `go mod verify` 校验 go.sum 完整性。`go.work` 不入库,模板 `go.work.example` 入库 — clone 后 `cp go.work.example go.work`。
- **镜像安装态策略**: `files/system/opt/daedalus/plugins/daedalus.*/bin/` 与 `files/system/usr/local/bin/daedalus-{audit,host,shell}` 是 `just plugin-pack` 的 Go 编译产物副本,均**不入库**(同 `cmd/../bin/` 性质);开发者 clone 后必须 `just plugin-pack` 才能 build,与 `just sync` 一起完成 vendor 树重建。
- **Justfile workflow**: Use `just sync`, `just build`, `just test`, `just plugin-pack`, `just verify-image`, `just iso`, `just qemu`, `just verify-dev-layout` for all lifecycle actions.
- **Build step order**: Numbered scripts in `files/scripts/` run in `sort --sort=human-numeric` order (`10-base` → … → `60-ai-middleware` → `65-ai-safety` → `70-daedalus-mcp-servers` → `75-daedalus-copilot` → `76-daedalus-plugin-gen` → `91-image-info` → `cleanup.sh`)。
- **Go 唯一实现(取代旧 Python+Deno parity 条款)**: fs/shell/pkg/sysinfo/service/blueprint 与审计仅有 Go 实现(能力服务器在 `../daedalus-plugins/<cap>/`,审计库在 `../daedalus-sdk/audit/`),不得恢复 Python/Deno 服务器。Copilot 的 `policy.ts` 内联 16 命令/9 前缀/5 blocked **冻结副本**,与 `../daedalus-sdk/shellpolicy` 存在**双向同步义务**(改一侧必改另一侧);该契约由 `tests/deno/shellpolicy_contract.test.ts`(ALLOW_COMMANDS REPLACE 语义 Go↔Deno 一致)与 Go 侧钉子测试共同钉住。policy.toml ↔ `policy.Default()` ↔ shellpolicy/pathguard 常量的三点防漂移链见 `../daedalus-sdk/policy` 测试。
- **测试布局**: Deno 测试住仓库根 `tests/deno/`(镜像外),相对导入指向 `plugin/copilot/` 源码;Go 测试随包住本仓 `cmd/`、`internal/` 及兄弟仓各包。镜像 rootfs 内零测试文件。
- **Single Containerfile**: `Containerfile` at repository root is the sole build entry point. All `*.daedalus` aliases have been removed.
- **i18n 多语言(强制)**: 所有插件的 UI 字符串必须经 `i18n.ts` 的 `t(key, ...args)` 走,不在源码里硬编码。locale 文件在 `<plugin>/i18n/<locale>.json`(POSIX 下划线命名,`en_US` / `zh_CN` / `ja_JP` / `ko_KR` 等); manifest 声明 `"i18n": ["en_US", "zh_CN"]` 数组形式,en_US 必定位兜底。声明 ↔ 实物用 `scripts/plugin-i18n-sync.sh` 双向校验,CI 走严模式(exit 1 拒漂移),开发者加新 locale 走 `--autofix` 自动改写 manifest。locale 探测: `LC_ALL` > `LANG` > `en_US`,支持精确匹配 → 语言级回退(精确 `zh_CN` → 语言级 `zh` → 兜底 `en_US`)。命名: `<key>` 风格 + `{0}` `{1}` printf 占位符。Go 侧 MCP server 的字符串翻译在 P1 单独做(共享同一份 JSON 文件,经 `embed.FS` 嵌入二进制)。
- **本仓库边界**: 本仓装的是 daedalus 运行时(本仓 Go 静态二进制 + `cmd/` 5 个 core runtime) + 官方自带 copilot 插件(`plugin/copilot/`) + 14 个能力插件(主源在 `../daedalus-plugins/<cap>/`,本仓只持 `bin/` 构建产物) + 这些官方插件的运维工具(`scripts/plugin-i18n-sync.sh` 等)。**插件开发脚手架**(生成新插件骨架、`daedalus-plugin-scaffold new` 之类)属另一个仓库,本仓库不实现; **外部作者的插件**各自维护在各自仓库,通过 `daedalus-host` 加载(后续 plan)。
- **禁止注释引用计划编号**: `todo N` / `决策 N` / `oracle review` / `round-N` 等进度信息写 commit message 或 `.omo/plans/`,不进源码注释。
- **注释只写 why,不写 what**: 代码可自解释处不加注释。
- **单文件注释密度软上限 ~15%**: 后续可接 CI 门禁。
- **跨仓/跨语言对齐注释不写精确行号**: `py:43-53` 这类行号会腐烂,只写行为语义。
- **文件头 ≤8 行**: 一句 what + 关键 invariant + 指回 README/AGENTS 的链接。

## ANTI-PATTERNS (THIS PROJECT)
- **NEVER** `shell=True` / `bash -c` / `sh -c` in subprocess.
- **NEVER** run a command outside the 16-entry `allowed_commands`, nor from a binary dir other than `/usr/bin /bin /usr/sbin /sbin`.
- **NEVER** accept relative paths, null bytes, or paths resolving outside allowlist.
- **NEVER** hardcode secrets in the image — credentials flow via `LoadCredential` or user-scoped config.
- **NEVER** directly execute arbitrary shell commands inside Copilot (`daedalus`) — always route through the sandboxed `daedalus-shell` MCP bridge.
- **NEVER** modify/insert/delete audit log lines or break the hash chain; NEVER write the audit file directly — always via the `daedalus-audit` CLI.
- **NEVER** let `daedalus-host` spawn or become the parent process of any MCP server (决策 16): the host only installs/discovers/verifies and *prints* the launch command; systemd executes it. Never add exec/spawn to `run-plugin`/`render-unit`.
- **NEVER** introduce a second policy source of truth: whitelist changes go through `shared/policy.toml` (runtime) with `policy.Default()` and the `shellpolicy`/`pathguard` constants updated in lockstep (drift tests fail otherwise); units must not carry a drifted `Environment=ALLOW_COMMANDS=`.
- **NEVER** leak source into the image rootfs: 本仓 `cmd/` `internal/` `plugin/` 源码与任何 `*.test.ts`/`*.py`/`__pycache__`/`vendor` must never be rsync/COPY'd into `/opt` — only build products(`plugins/` 安装态, `usr/local/bin` binaries, `shared/policy.toml`) land there(`just verify-image` asserts this)。
- **NEVER** hand-edit `files/system/opt/daedalus/plugins/`(构建产物)— regenerate via `just plugin-pack` / `./scripts/pack-copilot-plugin.sh`。
- **NEVER** modify/commit changes to `base_image/` directly; modify 本仓 `files/` `plugin/` 与兄弟仓 SDK/plugins 源码,跑 `just sync` / `./scripts/sync-daedalus.sh`。
- **禁止绕开 daedalus-tx 直接改 service 状态**: 所有 service 状态变更必须经 `daedalus-tx service.set` 通道,绕过即破坏审计链。
- **禁止在 main.ts 写硬编码 UI 字符串**: 所有 i18n 字符串必须经 `t(key, ...args)`,新加 key 必须同时写 `i18n/{en_US,zh_CN}.json` + manifest `i18n` 数组。
- **禁止把镜像内安装态 `files/system/opt/daedalus/plugins/` 手改**: 必须 `just plugin-pack` / `./scripts/pack-copilot-plugin.sh` 重新生成。
- **禁止跨仓 SDK 自给**: 本仓不实现 `policy` `shellpolicy` `pathguard` `audit` 等包 — 全在 `../daedalus-sdk/`,需要时 `import` 而非内联。
- **禁止独立 release 本仓**: 镜像即发布物,本仓 tag 由镜像版本驱动,不独立发 Go module 版本。

## COMMANDS
```bash
# Justfile orchestration (Recommended)
just sync                  # Sync files/{,plugin} into base_image/ vendor tree
just build                 # sync + podman build Daedalus image (需 x86-64-v3 构建机;本机 BLOCKED, 见 NOTES)
just test                  # 全量测试: 本仓 cmd/ + internal/ + ../daedalus-sdk/ + ../daedalus-plugins/<cap>/ + deno test --allow-all tests/deno/
just go-build              # CGO_ENABLED=0 GOTOOLCHAIN=local go build -trimpath -o cmd/../bin/ ./cmd/... (5 个 core runtime 二进制)
just go-test               # 本仓 cmd/ + internal/ + ../daedalus-sdk/ + ../daedalus-plugins/<cap>/ 全量 go test
just go-build-demo         # 同 go-build + -tags demo,触发 cmd/daedalus-host/{paths.go,paths_demo.go} build-tag 互斥路径重写
just dev-copilot *args     # 0 安装端到端跑 copilot:rebuild demo 二进制 → 解包 5 插件到临时目录 → eval 拼好的 argv
just plugin-pack           # 构建 Go 二进制 → 同步到 ../daedalus-plugins/<cap>/bin/ → 打 6 zip (checksums 注入) → 解压到 files/system/opt/daedalus/plugins/ + host/audit/shell 进 usr/local/bin
just copilot-plugin        # 打包 copilot 插件安装态 (./scripts/pack-copilot-plugin.sh)
just blueprint-embed       # rsync ../daedalus-plugins/blueprint/blueprints/* → cmd/.../blueprints/ (//go:embed 源)
just i18n-sync [plugin-dir]            # 双向校验,严格,不一致 exit 1(CI 守门用)
just i18n-sync-autofix [plugin-dir]    # 以 i18n/ 目录为准,改写 manifest 的 i18n 字段
just verify-dev-layout     # 三仓平级布局守门 (兄弟仓就位 + go.mod module 路径匹配)
just verify-image          # 镜像零残留断言 (find /opt 无 *.py/*.pyc/__pycache__/*.test.ts/go.mod/vendor;需已构建镜像)
just iso                   # ISO 全流程(与 CI 同源:tests/real-machine/iso-verify.sh,需 KVM+root,约 30~40 min)
just qemu                  # Build qcow2 and test-boot in QEMU

# Go 直接命令 (本仓 cmd/ + internal/)
go build ./... && go vet ./... && go test ./...

# 兄弟仓测试 (走 go.work 桥接)
cd ../daedalus-sdk && go test ./...
cd ../daedalus-plugins && go test ./...

# Deno 测试(源码在 plugin/copilot/,测试在仓库根 tests/deno/;相对导入跨目录指向源码)
deno test --allow-all tests/deno/
deno test --allow-all tests/deno/policy.test.ts
deno test --allow-all tests/deno/audit.test.ts
deno test --allow-all tests/deno/llm.test.ts
deno test --allow-all tests/deno/exec.test.ts
deno test --allow-all tests/deno/main.test.ts
deno test --allow-all tests/deno/shellpolicy_contract.test.ts  # Go↔Deno 跨语言契约(替代旧 py parity)

# 审计链验证 (金样向量重放)
go run ./cmd/daedalus-audit verify --log-path ../daedalus-sdk/audit/testdata/golden.jsonl

# Validate image manually (v3 构建机)
bootc container lint
podman run --rm localhost/daedalus-os:latest /usr/local/bin/daedalus-host list   # 期望 15 插件 (copilot + 14 能力)
podman run --rm localhost/daedalus-os:latest cat /usr/lib/os-release

# CI 门禁(本地等价入口;CI 里跑在 core test job)
# workflow 凭据与缓存不变式由 tests/ci/workflow-hygiene.sh 在 core test job 集中守门(四仓 workflow 文件)
bash tests/ci/workflow-hygiene.sh          # 显式 persist-credentials / 显式 cache / uses 钉 40 位 SHA / 无 pull_request_target
bash tests/ci/credential-surface-check.sh  # 凭据留存面取证(发布产物的 .git/ 与凭据载体、Actions cache 条目形状)
bash tests/ci/cross-repo-pin.sh            # SDK / plugins 版本钉死:事实源、go.mod、go.work.example、build.yml、fetch-plugins.sh 五处一致
bash tests/ci/comment-language.sh --selftest && bash tests/ci/comment-language.sh   # 四仓注释语言门禁:注释必须英文(清单 0 条 / BASELINE_MAX=0;--selftest 证伪自身;--only <repo> 只扫单仓)
bash tests/ci/structure-hygiene.sh --selftest && bash tests/ci/structure-hygiene.sh # 四仓文件行数门禁:Go 600 / Go 测试 1000 / shell 600 / TS 1000(豁免 3 条 / BASELINE_MAX=3)
bash tests/build/image-lint.sh             # 镜像最终态断言(bootc lint + VARIANT + 宿主 CLI + daedalus-smoke;需 podman + 已构建镜像)
```

## NOTES
- 本仓(`daedalus-core`)、`../daedalus-sdk/`、`../daedalus-plugins/` 平级 clone 是 dev 桥的唯一拓扑;`go.work` 不入库,模板 `go.work.example` 入库 — clone 后 `cp go.work.example go.work`,跑 `just verify-dev-layout` 守门。
- 模板除 `use` 全部 cap 外,还对 SDK 当前钉版与 `v0.0.0-00010101000000-000000000000`(旧 checkout 兼容)各钉一行 `replace => ../daedalus-sdk`:workspace 级 replace 覆盖各 cap `go.mod` 里面向插件仓 CI 的 `../daedalus-sdk`,否则 `just go-test` 撞 "conflicting replacements"。**每条 replace 的版本必须跟着 workspace 内某个模块的实际 require 走**(core 与 plugins 的 SDK 钉版可以不同步,漏掉哪一侧那一侧就解析不到 SDK)。本地跑插件测试走该 workspace(`go test github.com/Daedalusys/daedalus-plugins/<cap>/...`),不需要符号链接桥。
- `scripts/sync-daedalus.sh` copies safely: systemd leg uses targeted stale-delete (only `daedalus-*`, upstream assets untouched); plugin leg uses `--delete --delete-excluded` (vendor mirrors source exactly); `base_image/plugin/` sits outside the Containerfile COPY whitelist so it never reaches rootfs.
- `base_image/` carries upstream dormant CI targeting upstream repos — do NOT mistake for Daedalus CI.
- Deno 版本与校验和的事实源是 `files/scripts/deno-version.env`(镜像与 CI 同读);`65-ai-safety.sh` 直接下载 `dl.deno.land` 的 release 资产并按该 sha256 校验,不再走 `install.sh`。抬版本必须同时改版本与校验和,并重跑 `just verify-deno-pin` —— 仅由 copilot 插件使用。
- **跨仓制品边的事实源是 `files/scripts/cross-repo-pins.env`**(`SDK_VERSION` / `PLUGINS_VERSION`)。消费点:go.mod 的 require、`go.work.example` 的 workspace replace、`build.yml` 的 SDK checkout ref 与插件 `gh release download --tag`、`scripts/fetch-plugins.sh`。五处任一漂移由 `just verify-pins` 拒。**不存在「回退默认分支 / 取 latest」的路径** —— 2026-11-17 之前两条边都是浮动的,同一个 commit 隔天重建会得到不同依赖。
- **构建机限制 (todo 5/10/13 记录)**: `just build` 在本机不可执行 — `almalinux-bootc:10` 要求 x86-64-v3 而本机 CPU 不支持; 镜像内断言(`just verify-image`, in-image `daedalus-host list`, bootc lint, 76 脚本真实执行, copilot wrapper 全链路)在 v3 构建机/CI 上补跑(plan todo 18)。本机等价断言: `find files/system base_image/files/system \( -name "*.py" -o -name "*.test.ts" -o -name "__pycache__" -o -name "go.mod" \) | wc -l` == 0。
- 镜像内 `/usr/local/bin/daedalus-{audit,shell}`(audit.ts/exec.ts 的生产默认路径)已由 `just plugin-pack` 构建期安装(task 21 修复断链缺口; 与 wrapper `--allow-run` 放行路径一致); `daedalus-host list` 等镜像内端到端断言由 CI 的镜像构建腿执行(`tests/build/plugin-inventory-image.sh` 与 `tests/build/image-lint.sh`)。copilot 内向上回溯 dev 路径的回退链仅作开发态兜底。
- **mid-migration 残留说明**: `daedalus-plugins/blueprint/{cmd,bin,blueprints}/`(本仓下)是迁移期产物 — cmd 与 bin 仅供历史回溯,主源在 `../daedalus-plugins/blueprint/`; `daedalus-plugins/go.work` 是迁移桥,迁移完成后会清空。`plugin/{fs,shell,pkg,sysinfo,service}/` 5 个子目录是占位 README,主源在 `../daedalus-plugins/<cap>/`。

## 源码树内调试(dev-install 替代形态 — 0 安装)

> 本段由 plan `daedalus-dev-mode`(todo 2)增量追加: 记录如何不安装、不触碰镜像安装态 `/opt/daedalus/plugins`,直接用宿主二进制对插件做检视/校验/打印启动命令。以下命令均已实际执行验证。

### 用途与已验证用法

`daedalus-host` 支持用 `-dir` 旗标指向任意插件目录(优先级: `-dir` 旗标 > `DAEDALUS_PLUGIN_DIR` 环境变量 > 镜像默认 `/opt/daedalus/plugins`),五个子命令 `list` / `inspect` / `verify` / `run-plugin` / `render-unit` 全部适用。两侧形态:

- 镜像内(安装态): 宿主在 `/usr/local/bin/daedalus-host`,插件在 `/opt/daedalus/plugins`,直接 `daedalus-host list` 即可(期望 15 插件全 ok = daedalus.copilot + 14 个能力插件)。
- 仓库侧(源码树,0 安装): 源码侧 `../daedalus-plugins/<cap>/` 的目录名与 manifest id(`daedalus.<cap>` 等)一致,但源码 manifest 不含 checksums。因此直接 `-dir ../daedalus-plugins` 时 `list` 能运行但全部标 degraded,`inspect`/`verify`/`run-plugin`/`render-unit` 会被 id 一致性防线拒绝。完整可用的源码树形态是先打包再解包(打包会注入 checksums),从仓库根执行:

```bash
# 1) 解包构建产物(zip 内 checksums 与内容自洽;改源码后需重跑 just plugin-pack 刷新 zip)
plugdir=$(mktemp -d)
for p in fs shell pkg sysinfo service blueprint; do
  cmd/daedalus-plugin-pack -in "../daedalus-plugins/$p" -out "$plugdir/daedalus.$p.zip"
  cmd/daedalus-plugin-pack -verify "$plugdir/daedalus.$p.zip" --keep "$plugdir/daedalus.$p"
done
# 2) 五个子命令全部可用(以 daedalus.fs 为例,其余插件同理)
cmd/daedalus-host -dir "$plugdir" list                   # 6 插件全 ok
cmd/daedalus-host -dir "$plugdir" inspect daedalus.fs    # manifest 详情 + 完整性
cmd/daedalus-host -dir "$plugdir" verify daedalus.fs     # sha256 校验
cmd/daedalus-host -dir "$plugdir" run-plugin daedalus.fs   # 仅打印启动命令
cmd/daedalus-host -dir "$plugdir" render-unit daedalus.fs  # 仅输出 systemd 片段
```

### 与 `just dev-install` 的关系

- 只需检视 manifest、校验完整性或打印启动命令: 用上面的 0 安装形态,不落任何东西到系统路径。
- 需要一套可运行的安装(binaries + 解包插件,例如装到 `~/.local` 免 sudo): 用 `just dev-install <prefix>`; 装好后可用 `just host-list` 一键列插件。这两个 recipe 由同一 plan(`daedalus-dev-mode`,todo 1)提供,以 `justfile` 实际内容为准。

### 安全约束(恒成立,与运行形态无关)

- 宿主绝不 spawn,也绝不是任何 MCP 服务器的父进程;`run-plugin` 只把构造好的启动命令**打印**到 stdout,真正执行者是 systemd(按 ExecStart)或用户自己。
- `render-unit` 只输出 `[Service]` + `ExecStart=` 单元片段文本,不落盘、不启停任何单元。
- degraded 插件(sha256 不匹配、id 与目录名不一致、manifest 损坏)会被 `run-plugin`/`render-unit` 拒绝(退出码 1),不产出启动命令。
- 宿主每次子命令执行都会经 `daedalus-audit` 写一条 `host_*` 哈希链审计条目(`host_list` / `host_inspect` / `host_verify` / `host_run_plugin` / `host_render_unit`),写失败静默忽略(尽力而为)。

## Demo 构建模式(计划 todo 3 增量)

> 解决"无 KVM 镜像也能端到端跑 copilot CLI"的需求: 补一个 build-tag-gated 路径重写层,让 `-tags demo` 编译的宿主二进制能从本地 `daedalus-dev.toml` 读 dev 路径,把 entrypoint 字符串里写死的 `/opt/daedalus` 与 `/usr/local/bin` 重写到 dev 树对应位置,deno 二进制走 `$PATH` 或显式指定。**生产构建(默认 tag)行为完全不变** — 没有 dev 配置读代码,没有运行时 flag,编译期常量折叠消掉重写分支。

### 设计要点

- **编译期门控**: `cmd/daedalus-host/{paths.go,paths_demo.go}` 通过 `//go:build !demo` / `//go:build demo` 互斥编译;`paths.go` 只放 prod 字面量(`var denoBinary = "/usr/local/bin/deno"`、`var devPrefix = ""`、`const devMode = false`),`paths_demo.go` 才接 `init()` + `loadDevPaths()`。发行版二进制里**不存在**任何读 dev 配置的代码路径,零攻击面。
- **fail-closed**: `paths_demo.go` 的 `init()` 在 `loadDevPaths()` 失败时 `os.Exit(2)` 拒启,绝不静默退化为 prod 行为;`go test` 运行期间 `testing.Testing()` 为真则跳过强校验,让单测直接覆写包级变量。
- **重写范围**: `buildStartTokens` 在 `devMode==true`(编译期 const 折叠)时对每个 entrypoint token 做 `strings.ReplaceAll`: `/opt/daedalus` → `devPrefix+"/opt/daedalus"`、`/usr/local/bin` → `devPrefix+"/usr/local/bin"`。`/home` `/var/log` `/tmp` `/proc` `/etc/...` `$HOME/...` 等普通路径**不受改写**(不是镜像根)。`denoBinary` 与 `devPrefix` 来自 `daedalus-dev.toml`。
- **现有 prod 断言零回归**: `cmd/daedalus-host/main_test.go:TestRunPlugin_Deno` 在两种 tag 下都通过 — prod 模式 `denoBinary = "/usr/local/bin/deno"`;demo 模式 `init()` 因 `testing.Testing()` 跳过强校验,`denoBinary` 保留 demo 文件的 `var denoBinary = "/usr/local/bin/deno"` 缺省值。`buildStartTokens` 在 `devPrefix==""` 时重写是恒等替换,输出与 prod 逐字节一致。

### 配置文件

`daedalus-dev.toml`(仓库根,`.gitignore`,仅 `daedalus-dev.toml.example` 入库):

```toml
# dev 树里"镜像布局"的根目录;entrypoint 里的 /opt/daedalus 改写为
# {prefix}/opt/daedalus,/usr/local/bin 同理。从仓库根跑就用默认。
prefix = "./files/system"

# Deno 二进制绝对路径;留空走 $PATH (exec.LookPath)。
# deno = "/home/user/.asdf/installs/deno/2.1.4/bin/deno"
```

解析优先级: `$DAEDALUS_DEV_PATHS`(必须绝对路径)> 自 cwd 向上找 `daedalus-dev.toml` > 报错 exit 2。

### 已验证用法(端到端跑通)

```bash
# 一次性: cp 模板
cp daedalus-dev.toml.example daedalus-dev.toml

# 一次性: 确保 plugin zip 已就位(之前跑过 just plugin-pack / just copilot-plugin)
# cmd/daedalus-plugin-pack 输出的 <plugdir>/daedalus.{fs,shell,pkg,sysinfo,service,blueprint,dupe,diskclean,organize,trace,proc}.plugin.zip 必须存在

# 1) 构建 demo 二进制(覆盖 cmd/daedalus-host)
just go-build-demo

# 2) 单独验证 argv 重写
plugdir=$(mktemp -d)
for p in fs shell pkg sysinfo service blueprint; do
  cmd/daedalus-plugin-pack -in "../daedalus-plugins/$p" -out "$plugdir/daedalus.$p.zip"
  cmd/daedalus-plugin-pack -verify "$plugdir/daedalus.$p.zip" --keep "$plugdir/daedalus.$p"
done
cmd/daedalus-host -dir "$plugdir" run-plugin daedalus.copilot -- "show os version"
#   期望输出:
#     <deno> run --allow-env --allow-net
#     '--allow-read=./files/system/opt/daedalus,/home,/var/log,...'
#     '--allow-write=/var/log/daedalus,/tmp,$HOME/.local/share/daedalus'
#     --allow-run=./files/system/usr/local/bin/deno,
#                  ./files/system/usr/local/bin/daedalus-audit,
#                  ./files/system/usr/local/bin/daedalus-shell
#     $plugdir/daedalus.copilot/main.ts 'show os version'
# 注意: /home /var/log /tmp /proc /etc/... $HOME/... 不被改写(不是镜像根)

# 3) 端到端跑 copilot(包含 LLM 调用或 --dry-run)
just dev-copilot --dry-run "show os version"
#   等价于: rebuild demo 二进制 → 安装 daedalus-{audit,shell} 到镜像布局位
#           files/system/usr/local/bin/(deno --allow-run 旗标放行的路径)
#         → 解包 5 个插件(fs/shell/pkg/sysinfo/copilot,见 scripts/copilot-prep.sh:33)→ 拼 argv
#           与布局位同步 → eval 执行
#   无 LLM key 也能跑(走 --dry-run);有 key 自动翻译自然语言指令
#   镜像布局位已 .gitignore,不会污染版本控制

# 4) prod 模式输出对照(同一命令,just go-build 切回 prod)
just go-build
cmd/daedalus-host -dir "$plugdir" run-plugin daedalus.copilot -- "x"
#   期望输出: /usr/local/bin/deno run ... --allow-read=/opt/daedalus,...
#   镜像路径字面量,与 demo 模式对比一目了然
```

### 与其他 dev 路径的关系

| 路径 | recipe | 行为 | 何时用 |
|------|--------|------|--------|
| 镜像内(生产) | (无,systemd 跑) | 全部路径硬编码 | `just build` 出来的 podman/ISO |
| 装到 `~/.local` | `just dev-install <prefix>` | 镜像路径(装出镜像布局的目录结构) | 装一套可用安装到前缀 |
| 检视 / 打印启动命令 | 0 安装(`mktemp -d` + `daedalus-host -dir`) | 镜像路径(仅 capability server 可跑,copilot 路径错误) | 只想 inspect/verify/render-unit |
| **Demo 跑 copilot** | `just go-build-demo` + `just dev-copilot` | **dev 路径重写**(path-aware) | **dev 树里端到端跑 copilot** |

### 安全性质(与运行时 flag 方案的对比)

- 发行版二进制: 根本没有读 `daedalus-dev.toml` 的代码,攻击者无法通过 env、文件、CLI flag 让 prod 二进制走 dev 路径。
- demo 二进制误进生产环境: 缺 `daedalus-dev.toml` 即 exit 2,不产出任何 argv;即便配置存在也只影响本机 dev 用户的 argv 构造,不影响镜像内任何东西。
- 与运行时 flag 方案相比: build tag 让"dev 能力"在 prod 二进制里**字面上不存在**,不是"加了 flag 但默认关闭"。
## 文档 / 计划 / 证据的归档约定

- **实施计划**写在本仓 `docs/superpowers/plans/`（**本地协作产物，`.gitignore` 排除，不入库**）。
  计划头部第一行写 `- status: …`；归档时改成
  `- status: archived（证据：<commit / PR / CI run id>）`。
- **复选框不要求逐条维护**：历史计划大量存在「计划写完即归档、复选框未勾」的状态，
  以头部 status 行 + 证据为准。**不要**回头逐条勾历史计划，也不要把「未勾」当成「没做」。
- **需要长期留存的文档进 `docs/archive/`**（受版本控制），文件名带日期：
  `YYYY-MM-DD-<主题>.md`。搬进去时必须改掉指向已删除路径的相对引用（否则变成死链）。
- **实机证据**进 `tests/real-machine/logs/` 与 `tests/fleet/EVIDENCE/`，
  形如 `<日期>-<主题>/EVIDENCE.md`；判据是**命令原文 + 退出码**，不是结论转述。
- **手工实机验证别占死 CI runner 的内存（踩坑 2026-12-26）**：靶场 `Masterwet_Server`（hostname `undef-dev`，15 GiB RAM）
  同时是自托管 CI runner（label `daedalus-kvm`，三条 `deploy-verify-*` 真机腿串行共用），且 **`/tmp` 是 tmpfs（记进 RAM）**。
  手工跑 `tests/real-machine/probe-*.sh` / `iso-verify.sh` 时 `VERIFY_WORK` 不要放 `/tmp`（放磁盘路径，如 `~/…`），
  跑完删 scratch；残留会挤掉 8 GiB guest 的内存 → guest 内 `podman load` 挂起 → CI 腿撞 `timeout-minutes: 180` 被 cancelled。
  CI 腿被取消/超时后 `sudo` 子进程（qemu/ssh/podman）可能成 PPID=1 孤儿继续占内存，重跑前要手工清理
  （`pgrep -af "qemu-system|probe-.*sh"`）；清场后 `gh run rerun --failed` 重跑即绿（2026-12-26 run 51879359485 实测）。
- **工作区根目录不放协作产物**：多仓工作区（`../Daedalus`）根目录曾有 `.plans/`、
  `deploy-test/`、`~udefine-dev/` 三处游离物，全都不在任何 git 仓里 —— 2026-11-17 已全部迁入受版本控制的位置。
