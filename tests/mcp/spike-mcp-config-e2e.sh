#!/usr/bin/env bash
# =============================================================================
# spike-mcp-config-e2e.sh —— 量「按生成器配置接入」这条路的端到端事实
# =============================================================================
#
# 与 spike-ai-agent.sh 的分工:
#   spike-ai-agent.sh   用真实 LLM 客户端(opencode)量「agent 住在节点上」的行为事实
#                       ——需要模型 provider,慢且花钱;
#   本脚本              用协议级客户端(纯 MCP stdio,无 LLM)量「配置能不能把人接上」:
#                       配置从哪来、路径对不对、工具列不列得全、诊断能不能跑、
#                       带审计的写能不能落链。
#
# 纪律:配置**只**来自 `daedalus-host mcp-config` 的输出,脚本里不出现任何
# 插件安装路径字面量;env(审计落点)也只取自配置。
#
# 用法(在有 podman + sudo 的构建机上):
#   IMG=ghcr.io/daedalusys/daedalus-os:<tag> bash tests/mcp/spike-mcp-config-e2e.sh
#
# 产物: stdout 即逐条结果(每台服务器一行)+ 末尾汇总;退出码非 0 表示有失败。
# =============================================================================
set -u

IMG="${IMG:-ghcr.io/daedalusys/daedalus-os:latest}"
HOST_BIN="${HOST_BIN:-/tmp/daedalus-host-mcp-config}"
WORK="${WORK:-/tmp/mcp-config-e2e}"

if [ ! -x "$HOST_BIN" ]; then
  echo "缺 $HOST_BIN(daedalus-host 二进制)。先构建:go build -o $HOST_BIN ./cmd/daedalus-host" >&2
  exit 2
fi

rm -rf "$WORK"; mkdir -p "$WORK"
cp "$HOST_BIN" "$WORK/daedalus-host"

# 协议级客户端:读生成器配置 → 逐条 stdio 拉起 → initialize / tools/list / tools/call
cat > "$WORK/mcpc.py" <<'PY'
import json, os, subprocess, sys

cfg = json.load(open(sys.argv[1]))
servers = cfg["mcpServers"]

def env_for(srv):
    e = dict(os.environ)
    e.update(srv.get("env") or {})
    return e

def talk(srv, tool=None, tool_args=None):
    p = subprocess.Popen([srv["command"]] + list(srv.get("args") or []),
                         stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                         stderr=subprocess.PIPE, text=True, bufsize=1,
                         env=env_for(srv))
    def send(o):
        p.stdin.write(json.dumps(o) + "\n"); p.stdin.flush()
    def read():
        line = p.stdout.readline()
        return json.loads(line) if line.strip() else None
    try:
        send({"jsonrpc": "2.0", "id": 1, "method": "initialize",
              "params": {"protocolVersion": "2024-11-05", "capabilities": {},
                         "clientInfo": {"name": "mcp-config-e2e", "version": "0"}}})
        init = read()
        send({"jsonrpc": "2.0", "method": "notifications/initialized"})
        send({"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
        tl = read() or {}
        tools = [t["name"] for t in (tl.get("result") or {}).get("tools", [])]
        out = {"server": (init or {}).get("result", {}).get("serverInfo", {}).get("name"),
               "tools": tools}
        if tool:
            send({"jsonrpc": "2.0", "id": 3, "method": "tools/call",
                  "params": {"name": tool, "arguments": tool_args or {}}})
            r = read() or {}
            res = r.get("result") or {}
            out["call_isError"] = res.get("isError")
            out["call_text"] = (res.get("content") or [{}])[0].get("text", "")[:160].replace("\n", " ")
        return out
    finally:
        try:
            p.stdin.close(); p.wait(timeout=8)
        except Exception:
            p.kill()
        err = p.stderr.read().strip()
        if err:
            print("   stderr:", err[:200].replace("\n", " | "), file=sys.stderr)

total, fails, diag = 0, [], None
for name, s in sorted(servers.items()):
    try:
        info = talk(s)
        total += len(info["tools"])
        print(f"  {name:22s} ok  tools={len(info['tools']):2d}  {','.join(info['tools'])[:70]}")
        if name == "daedalus-sysinfo":
            diag = talk(s, "os_release", {})
    except Exception as e:
        fails.append(name)
        print(f"  {name:22s} FAIL {e!r}")

print(f"\n汇总: {len(servers)} 个服务器, {len(fails)} 个失败, {total} 个工具")
if diag:
    print(f"诊断(os_release): isError={diag['call_isError']} text={diag['call_text'][:90]}")

fs = servers["daedalus-fs"]
w = talk(fs, "write_file", {"path": "/tmp/mcp-config-e2e.txt", "content": "e2e"})
print(f"写(fs.write_file): isError={w['call_isError']} text={w['call_text'][:90]}")
print("落盘核对:", subprocess.run(["ls", "-l", "/tmp/mcp-config-e2e.txt"],
                                 capture_output=True, text=True).stdout.strip())

chain = env_for(fs).get("DAEDALUS_AUDIT_LOG_PATH", "/var/log/daedalus/audit.jsonl")
print(f"审计链(取自配置 env): {chain}")
lines = [l for l in open(chain) if l.strip()]
last = json.loads(lines[-1]) if lines else {}
print(f"  条目数 = {len(lines)}")
print(f"  最后一条 = identity={last.get('identity')} tool={last.get('tool')} outcome={last.get('outcome')}")
v = subprocess.run(["/usr/local/bin/daedalus-audit", "verify", "--log-path", chain],
                   capture_output=True, text=True)
print(f"  verify rc={v.returncode} out={(v.stdout or v.stderr).strip()[:160]}")
sys.exit(1 if fails or w["call_isError"] else 0)
PY

cat > "$WORK/show_cfg.py" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1]))
servers = cfg["mcpServers"]
print("servers:", len(servers))
print("env 样例:", servers["daedalus-fs"].get("env"))
print("command 样例:", servers["daedalus-fs"]["command"])
PY

podman rm -f mcp-e2e >/dev/null 2>&1 || true
podman run -d --name mcp-e2e -v "$WORK":/work:ro,Z -v "$WORK/daedalus-host":/bin/daedalus-host:ro,Z \
  --entrypoint sh "$IMG" -c 'sleep 900' >/dev/null
sleep 2
P="sudo -n podman exec mcp-e2e"

$P sh -c 'useradd -m -s /bin/bash t1 >/dev/null 2>&1; mkdir -p /var/home/t1; chown t1:t1 /var/home/t1; cp /work/mcpc.py /tmp/mcpc.py; chmod 644 /tmp/mcpc.py'

echo "=== 生成配置(低权限账号 t1) ==="
$P sh -c 'su - t1 -c "cd /var/home/t1 && /bin/daedalus-host mcp-config --client claude-code > cfg.json" 2>cfg.err'
echo "--- stderr:"; $P sh -c 'cat /var/home/t1/cfg.err'
$P sh -c 'cp /work/show_cfg.py /tmp/show_cfg.py; su - t1 -c "cd /var/home/t1 && python3 /tmp/show_cfg.py cfg.json"'

echo "=== 逐条拉起 + 诊断 + 带审计的写 ==="
$P sh -c 'su - t1 -c "cd /var/home/t1 && python3 /tmp/mcpc.py cfg.json"'
rc=$?

podman rm -f mcp-e2e >/dev/null 2>&1 || true
exit $rc
