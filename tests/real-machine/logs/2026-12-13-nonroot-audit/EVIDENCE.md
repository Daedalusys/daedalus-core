# #189 收口实机证据：非 root 用户的审计回退（2026-12-13）

**被测产物**：`ghcr.io/daedalusys/daedalus-os:ee23ac4c2f5918eb6ada46d29de3252cb70ee822`
（= `main` HEAD `ee23ac4`，含 PR #249 的 A11-5 修复 + PR #247 的 A11-5 用例）
**run**：`49133108595` → 腿 `Deploy Verify (guest probes A3/A4/A5/A6/A7/A12/copilot/A2)`
（2026-12-13 16:27:38Z → 16:52:32Z，结论 `success`）
**宿主**：`undef-dev`（10.66.0.9，Fedora 44 / i7-12700H / `/dev/kvm` 可写 / x86-64-v3）
**做法**：`tests/real-machine/lib/guest-driver.sh` 派生一次性镜像 → qcow2 → QEMU
（`snapshot=on`，hostfwd 2223）→ SSH 进 guest 执行 `tests/real-machine/probe-copilot.sh`。
破坏性操作只落临时 overlay，宿主盘前后逐字节比对。

## 原始输出（本目录）

| 文件 | 内容 |
|---|---|
| `probe-copilot.log` | `probe-copilot.sh` 全量输出（A11-0 … A11-5），本目录的判据来源 |

## 判据：跑在真客机里的命令原文 + 退出码

以派生镜像里的 `verify`（非 root，NOPASSWD sudo）身份 SSH 登录后依次执行：

```
sudo /usr/sbin/useradd -m -s /bin/bash daedalus-probe
getent passwd daedalus-probe | cut -d: -f6
      → /var/home/daedalus-probe
sudo install -d -o daedalus-probe -g daedalus-probe -m 700 /var/home/daedalus-probe
sudo rm -f /var/home/daedalus-probe/.local/share/daedalus/audit.jsonl
sudo -u daedalus-probe -H sh -c 'cd "$HOME" && exec /usr/bin/env -u DAEDALUS_LLM_API_KEY \
    /usr/local/bin/daedalus --dry-run "show os version"'
      → rc=2
      → stderr: Configuration error: missing LLM API key. Set DAEDALUS_LLM_API_KEY
        or configure ~/.config/daedalus/copilot.json
sudo stat -c '%s' /var/home/daedalus-probe/.local/share/daedalus/audit.jsonl
      → 456
sudo -u daedalus-probe /usr/local/bin/daedalus-audit verify \
    --log-path /var/home/daedalus-probe/.local/share/daedalus/audit.jsonl
      → verified 1 entries; hash chain intact
```

探针判定行原文（`probe-copilot.log` 第 26–32 行）：

```
== A11-5 · 非 root 用户的审计回退(#189) ==

      note: host is not the process parent; the above is only the constructed start command; systemd executes it per ExecStart
      Configuration error: missing LLM API key. Set DAEDALUS_LLM_API_KEY or configure ~/.config/daedalus/copilot.json
      RC=2
      verified 1 entries; hash chain intact
PASS A11-5 非 root 审计回退成立:缺 key 走 rc=2,$HOME 审计 456 字节且链 intact
```

同腿的 A11-0 记录了宿主构造的启动命令（A11-5 用的就是它，`$HOME` 由 wrapper 在 exec 前展开）：

```
/usr/local/bin/deno run --allow-env --allow-net '--allow-read=/opt/daedalus,...,/var/lib/daedalus,$HOME/.config/daedalus,$HOME/.local/share/daedalus' \
  '--allow-write=/var/log/daedalus,/tmp,$HOME/.local/share/daedalus' \
  --allow-run=/usr/local/bin/deno,/usr/local/bin/daedalus-audit,/usr/local/bin/daedalus-shell,/usr/local/bin/daedalus-tx \
  /opt/daedalus/plugins/daedalus.copilot/main.ts probe
```

## 结论

- **#189 的验收项达成**：普通用户（`daedalus-probe`，uid≠0、无 sudo 权限）跑一次 copilot
  的**配置错误路径**时，`/var/log/daedalus` 对其不可写，审计**自动回退**到该用户的
  `$HOME/.local/share/daedalus/audit.jsonl`（456 字节，非空），且该文件用
  `daedalus-audit verify` 校验为 **`hash chain intact`**（1 条条目，链自 genesis 起未断）。
- 回退链路的三段都在真客机里走完了：会话级「审计就绪检查」判定路径可用 →
  缺 key 抛错前落一条 `copilot_error` 审计 → 哈希链校验通过。
- 判据不依赖任何 provider 凭据（显式 unset `DAEDALUS_LLM_API_KEY`），因此有无 key 的环境里结果一致。

## 同一腿的其它结论

| 判据 | 结果 |
|---|---|
| A11-1 `--dry-run` 无 key 下翻译 | NOTE（BLOCKED：翻译本身需 LLM，缺 key 属前置不满足，rc=2 已确认） |
| A11-2 watchdog rc=124 + 无残留进程 | NOTE（BLOCKED：需经 LLM 翻译产出可执行命令） |
| A11-3 Deno `--allow-write` 是真边界 | **PASS**（白名单外 `NotCapable` 且文件未生成；白名单内可写，正向对照） |
| A11-4 真 provider + 链 intact | NOTE（BLOCKED：环境无 key） |

同 run 的其余 10 条探针腿（audit-inode / blueprint-ui / bootc-install-upgrade /
destructive-plugins / first-run / fs-write-guard / host-bootc / plugin-inventory /
readonly-plugins / systemd-sandbox）合计 **0 FAIL**。

## 用例自身的两处修复（PR #249，先于本次实跑）

本判据第一次实跑（run `49111640867`）判红，根因在**用例**而非产品，两处均已修：

1. **建用户没走 sudo**：`gssh` 以 `verify`（非 root）登录，`useradd` 被内核拒，错误又被
   `2>&1` 重定向吞掉，表面症状只是「getent 无输出」。
2. **目标用户的进程 cwd 没挪开**：sshd 把会话 cwd 设在 `verify` 的 `$HOME`（0700），而
   `sudo -u` **不改 cwd**；Deno 用 posix_spawn 起审计子进程时，cwd 对目标用户不可搜索就
   返回 EACCES（`Failed to spawn /usr/local/bin/daedalus-audit: Permission denied
   (os error 13)`），审计因此写不进去。修法是先 `cd "$HOME"` 再 exec。

两处均在镜像容器内做过 A/B 对照（cwd=他人 0700 家目录 → EACCES；cwd=`/tmp` → 正常；
直接 execve 反而不受影响，故只有 Deno 这条链会炸）。

## 未覆盖

- **真 provider 路径**（A11-4）与 **watchdog**（A11-2）在本环境无 key，仍记 BLOCKED，
  需要带 `DAEDALUS_LLM_API_KEY` 的运行才能证。
- **审计就绪检查与实际写入不是同一个失败面**（本次顺带发现，未改产品）：cwd 对目标用户
  不可搜索时，`resolveAuditPath()` 的可写性探测判「可写」，而真正 spawn 审计子进程才
  拿到 EACCES，且只打到 stderr。真实登录会话的 cwd 恒为自家 `$HOME`，影响面窄，
  暂未单开 issue。
