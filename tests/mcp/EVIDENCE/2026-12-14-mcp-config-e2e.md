# 2026-12-14 —— 「按生成器配置接入」的端到端事实(#215)

> 判据:**命令原文 + 退出码**,不是结论转述。
> 本文件记录的是**协议级**客户端(纯 MCP stdio,无 LLM)按 `daedalus-host mcp-config`
> 的输出接入能力层的实测;带 LLM 的客户端演练见 `2026-11-20-ai-agent-on-node.md`。

## 环境

| 项 | 值 |
|---|---|
| 镜像 | `ghcr.io/daedalusys/daedalus-os:9fdb4148b7a3bb7d31d3671f533646d41de6d9f4` |
| 宿主 | 自托管构建机 `Masterwet_Server`(podman,无 KVM) |
| 形态 | 容器内(未启 systemd),宿主二进制 `daedalus-host` 以只读卷挂进 `/bin/daedalus-host` |
| 身份 | 低权限用户 `t1`(uid 1001,家目录 `/var/home/t1`) |
| 脚本 | `tests/mcp/spike-mcp-config-e2e.sh`(仓内可复现) |

## 命令原文

```bash
# 构建机上
HOST_BIN=/tmp/daedalus-host-new \
IMG=ghcr.io/daedalusys/daedalus-os:9fdb4148b7a3bb7d31d3671f533646d41de6d9f4 \
  bash tests/mcp/spike-mcp-config-e2e.sh
```

脚本内部关键三步(原文见仓内脚本):

```bash
# 1. 以低权限账号生成配置(路径与 env 只从这里来)
su - t1 -c "cd /var/home/t1 && /bin/daedalus-host mcp-config --client claude-code > cfg.json"
# 2. 按配置逐条 stdio 拉起能力服务器:initialize → tools/list → tools/call
python3 /tmp/mcpc.py cfg.json
# 3. 核对哈希链(落点取自配置里的 env)
daedalus-audit verify --log-path "$DAEDALUS_AUDIT_LOG_PATH"
```

## 输出原文

```
--- stderr:
cat: /var/home/t1/cfg.err: No such file or directory
servers: 14
env 样例: {'DAEDALUS_AUDIT_LOG_PATH': '/var/home/t1/.local/share/daedalus/audit.jsonl'}
command 样例: /opt/daedalus/plugins/daedalus.fs/bin/daedalus-fs
=== 逐条拉起 + 诊断 + 带审计的写 ===
   stderr: daedalus.tx: 条子用量折叠失败(第二档将 fail-closed): 用量账本 /var/home/t1/.local/share/daedalus/tx/usage-1001.jsonl 落在用户 HOME(/var/home/t1)之下:用量账本不得落在用户 HOME(可被自行截断),拒绝执行
  daedalus-blueprint     ok  tools= 6  blueprint_apply,blueprint_inspect,blueprint_list,blueprint_remove,blue
  daedalus-diskclean     ok  tools= 4  disk_clean,disk_estimate,disk_explain,disk_scan
  daedalus-dupe          ok  tools= 2  scan_dupes,scan_large
  daedalus-fs            ok  tools= 4  list_dir,move_file,read_file,write_file
  daedalus-organize      ok  tools= 3  organize_apply,organize_plan,organize_preview
  daedalus-osstate       ok  tools= 2  filesystem_info,os_state
  daedalus-pkg           ok  tools= 2  dnf_list_installed,dnf_query
  daedalus-proc          ok  tools= 5  proc_cgroup,proc_fds,proc_list,proc_listen,proc_tree
  daedalus-service       ok  tools= 5  service.list,service.query,systemd_dependencies,systemd_failed,systemd
  daedalus-shell         ok  tools= 1  shell_exec
  daedalus-snapshot      ok  tools= 2  snapshot_backends,snapshot_list
  daedalus-sysinfo       ok  tools= 3  hardware_info,network_status,os_release
  daedalus-trace         ok  tools= 4  trace_session,trace_summary,trace_tool,trace_tx
  daedalus-tx            ok  tools= 7  tx_apply,tx_grants,tx_list,tx_pending,tx_preview,tx_rollback,tx_status

汇总: 14 个服务器, 0 个失败, 50 个工具
诊断(os_release): isError=None text={   "ALMALINUX_MANTISBT_PROJECT": "AlmaLinux-10",   "ALMALINUX_MANTISBT_PROJECT_VERSION":
写(fs.write_file): isError=None text=Successfully wrote 3 characters to /tmp/mcp-config-e2e.txt
落盘核对: -rw-r--r--. 1 t1 t1 3 Dec 14 06:50 /tmp/mcp-config-e2e.txt
审计链(取自配置 env): /var/home/t1/.local/share/daedalus/audit.jsonl
  条目数 = 2
  最后一条 = identity=daedalus-fs tool=write_file outcome=success
  verify rc=0 out=verified 2 entries; hash chain intact
```

脚本退出码:`0`。

## 量到的事实

1. **生成器给出的配置能直接被客户端消费**:14 台服务器全部 `initialize` + `tools/list` 成功,
   工具总数 **50**(与 15 个 manifest 的声明数逐条对上:6+4+2+4+3+2+2+5+5+1+2+3+4+7)。
   路径是镜像内安装位的绝对路径,脚本里没有任何手抄路径。
2. **非 root 客户端的审计落点由生成器兜住**:生成器在系统审计目录不可写时给每台服务器配
   `DAEDALUS_AUDIT_LOG_PATH=/var/home/t1/.local/share/daedalus/audit.jsonl`;
   带审计的写因此**落进链里**(`identity=daedalus-fs tool=write_file outcome=success`),
   `daedalus-audit verify` 报 `verified 2 entries; hash chain intact`。
   没有这一步时,同样形态的调用是「工具成功、链上 0 条」(见 `docs/ai-client-integration.md` §4.2)。
3. **写型工具在落链正常时行为正常**:`fs.write_file` 返回成功、文件确实落盘(属主 = 调用者)。
4. **`daedalus.tx` 在没有 `systemd-tmpfiles` 的环境里不可写**(启动即告警):
   条子用量账本解析到 `~/.local/share/daedalus/tx/...` → 落在用户 HOME 下 →
   插件按设计 **fail-closed 拒绝**(`rejectUsageUnderHome`)。
   真实节点上 `/var/lib/daedalus/tx` 由 `tmpfiles.d/daedalus.conf` 建成 `1777`,不受影响;
   容器里需显式 `DAEDALUS_TX_DIR=<非 HOME 的可写绝对路径>`。

## 没验到的(别当已覆盖)

- **带 LLM 的客户端**:本次是协议级客户端(不烧模型、不需要 provider)。真客户端
  (opencode v2.3.2)的接入事实见 `2026-11-20-ai-agent-on-node.md`(那时 13 个服务器,
  `daedalus.tx` 还没接 MCP)。
- **tx 通道的一次真实写**:容器里没有 systemd 用户会话,`service.set` 走
  `systemctl --user` 不可用;真实节点上的受控变更留待下一次 KVM 演练。
- **真 KVM 节点**:本轮在容器内(无 KVM),不覆盖 bootc/ostree 层面的行为。
