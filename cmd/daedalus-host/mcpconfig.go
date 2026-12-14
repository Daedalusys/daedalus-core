// mcpconfig.go: mcp-config 子命令 —— 按本机插件目录生成外部 AI 客户端的 MCP 配置。
//
// 为什么要有这个命令(而不是只给一份手抄样例):
//   - 路径会漂移:每个 capability 插件的可执行文件在本机的安装位是可变的
//     (镜像内 /opt/daedalus/plugins,开发态任意目录),手抄样例必然对不上;
//   - 手抄 ALLOW_COMMANDS 更危险:policy.toml 的 ALLOW_COMMANDS 是**整体替换**
//     语义(REPLACE 而非并集),样例里写死一份等于让用户复制一份会覆盖生产白名单
//     的配置,policy 一升级样例即过期。本命令因此**不输出白名单类 env**。
//
// 唯一会输出的是 DAEDALUS_AUDIT_LOG_PATH:能力服务器的审计走 SDK audit.LogAudit,
// 只认系统路径、没有 $HOME 回退,客户端用低权限账号直连时每次工具调用都写不进
// 哈希链(见 mcpAuditEnv 的注释与实测)。系统链写得进时不输出任何 env。
//
// 纪律与宿主其它子命令一致:只读 manifest 与目录,不 spawn、不改任何配置;
// 生成的配置由调用方自行重定向/合并(宿主绝不替客户端改配置)。
// 唯一的写动作是判定「审计目录可写吗」时的探针文件(写完即删)与必要的建目录。
//
// 输出面向机器:成功时 stdout 是配置片段(JSON 或 TOML);
// 失败时 stderr 是稳定错误码(unknown_client / unknown_flag / unexpected_arg /
// no_capability_plugin / unreadable_plugin_dir),不含自然语言句子 ——
// 新增 i18n key 要走 SDK 发版 + 跨仓钉版本升级,与本条目的收益不成比例;
// 若将来要自然语言提示,随 SDK 的 locale 表一起补。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// 支持的客户端配置形状。三家差异只在"外壳",服务器条目同构。
const (
	mcpClientClaudeCode = "claude-code" // 通用 mcpServers JSON(Claude Code 的 .mcp.json 同形)
	mcpClientOpencode   = "opencode"    // opencode.json 的 mcp.servers.{type:local,command:[...]}
	mcpClientCodex      = "codex"       // config.toml 的 [mcp_servers.<name>]
)

// mcpClientList 是错误提示里给出的合法客户端名(稳定顺序)。
var mcpClientList = []string{mcpClientClaudeCode, mcpClientCodex, mcpClientOpencode}

// mcpServerEntry 是生成配置时一个 MCP 服务器的最终形态。
type mcpServerEntry struct {
	Name string   // 客户端里的服务器名:插件 id 的 '.' 换成 '-'(daedalus.fs → daedalus-fs)
	Cmd  string   // 绝对可执行路径
	Args []string // 启动参数(manifest entrypoint;native 插件通常为空)
}

// cmdMcpConfig 解析 --client 并输出配置。未知旗标/客户端 → exitUsage;
// 插件目录不可读/无 capability 插件 → exitRuntime。
func cmdMcpConfig(stdout, stderr io.Writer, args []string, root string) int {
	client, err := parseMcpConfigArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: %v\n", err)
		return exitUsage
	}
	entries, skipped, err := collectMcpServers(root)
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: %v\n", err)
		return exitRuntime
	}
	if len(entries) == 0 {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: no_capability_plugin: %s\n", root)
		return exitRuntime
	}
	// degraded 插件不进配置(配置指向跑不起来的二进制比不列更糟),但要在 stderr 留名。
	for _, id := range skipped {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: skip_degraded: %s\n", id)
	}
	text, err := renderMcpConfig(client, entries, mcpAuditEnv(audit.DefaultLogPath()))
	if err != nil {
		fmt.Fprintf(stderr, "daedalus-host: mcp-config: %v\n", err)
		return exitRuntime
	}
	fmt.Fprint(stdout, text)
	return exitOK
}

// mcpAuditEnv 决定要不要给每个服务器配 DAEDALUS_AUDIT_LOG_PATH。
//
// 为什么必须配:能力服务器的审计走 SDK 的 audit.LogAudit,它**只认系统路径**
// (/var/log/daedalus/audit.jsonl),没有 $HOME 回退 —— 那个回退只在 copilot
// 插件里(copilot#189)。客户端用自己的低权限账号直连服务器时,系统目录写不进去,
// 每次工具调用都会 stderr 一行「审计写入失败: permission denied」,**链上一条不留**
// (2026-12-14 容器内实测:root 跑落 1 条,普通用户跑 0 条)。口径与 copilot 的
// resolveAuditPath 对齐:系统链写不进去 → 回退到当前用户的
// ~/.local/share/daedalus/audit.jsonl。
//
// 调用方已显式设了 DAEDALUS_AUDIT_LOG_PATH 时原样继承,不覆盖它的意图。
// 返回空 map 表示"用系统链",此时配置里不出现任何 env。
func mcpAuditEnv(systemPath string) map[string]string {
	if os.Getenv(audit.EnvLogPath) != "" {
		return nil
	}
	if dirWritable(filepath.Dir(systemPath)) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return map[string]string{authEnvLogPath: filepath.Join(home, ".local", "share", "daedalus", "audit.jsonl")}
}

// authEnvLogPath 是 SDK 审计路径覆盖变量名(audit.EnvLogPath 的同值常量,
// 单独列出便于测试注入;两者漂移由单测钉住)。
const authEnvLogPath = "DAEDALUS_AUDIT_LOG_PATH"

// dirWritable 用"写一个探针文件再删掉"判目录可写(与 copilot 的
// directoryWritable 同一手法;探针名带 pid + 纳秒时间戳避免并发互踩)。
// 目录不存在时先按 SDK LogAudit 的同一手法建出来 —— 审计目录是由**写方**
// 创建的(root 首次写审计时建),判定口径必须与实际写入一致,否则会把
// 「root 能写」误判成「不可写」而错误地回退到 $HOME。
func dirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	_ = os.MkdirAll(dir, 0o755)
	probe := filepath.Join(dir, fmt.Sprintf(".daedalus-host-probe-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		return false
	}
	_ = os.Remove(probe)
	return true
}

// parseMcpConfigArgs 解析 --client <name>(缺省 claude-code)。未知旗标、
// 未知客户端、多余位置参数一律拒绝:配置生成器的输入歧义会直接变成错误的
// 客户端配置,比报错贵。
func parseMcpConfigArgs(args []string) (string, error) {
	client := mcpClientClaudeCode
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--client", "-client":
			if i+1 >= len(args) {
				return "", fmt.Errorf("unknown_flag: %s (needs a value)", args[i])
			}
			client = args[i+1]
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return "", fmt.Errorf("unknown_flag: %s", args[i])
			}
			return "", fmt.Errorf("unexpected_arg: %s", args[i])
		}
	}
	for _, c := range mcpClientList {
		if c == client {
			return client, nil
		}
	}
	return "", fmt.Errorf("unknown_client: %s (want %s)", client, strings.Join(mcpClientList, "|"))
}

// collectMcpServers 扫描插件目录,挑出可用的 capability 插件(MCP server)。
// copilot 不是 MCP server(它是 CLI),controller 类型也不是 stdio 能力服务器,一律排除。
// 返回的路径取自 buildStartTokens(与 run-plugin / render-unit 同一构造),
// 保证生成的命令和宿主打印的启动命令逐字一致。
func collectMcpServers(root string) ([]mcpServerEntry, []string, error) {
	states, err := scanPlugins(root)
	if err != nil {
		return nil, nil, fmt.Errorf("unreadable_plugin_dir: %s", root)
	}
	var entries []mcpServerEntry
	var skipped []string
	for _, st := range states {
		if st.manifest == nil || st.status != statusOK {
			skipped = append(skipped, st.id)
			continue
		}
		if st.manifest.Type != plugin.TypeCapability {
			continue
		}
		tokens := buildStartTokens(st.dir, st.manifest)
		if len(tokens) == 0 {
			skipped = append(skipped, st.id)
			continue
		}
		cmd, err := filepath.Abs(tokens[0])
		if err != nil {
			return nil, nil, fmt.Errorf("path_unresolvable: %s", st.id)
		}
		entries = append(entries, mcpServerEntry{
			Name: strings.ReplaceAll(st.id, ".", "-"),
			Cmd:  cmd,
			Args: append([]string{}, tokens[1:]...),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, skipped, nil
}

// renderMcpConfig 按客户端形状渲染配置。JSON 走 map(键序由 encoding/json 排序保证
// 确定性);TOML 手写最小子集(command/args),不引入 TOML 依赖。
// auditEnv 非空时,每个服务器都带上这组环境变量(见 mcpAuditEnv)。
func renderMcpConfig(client string, entries []mcpServerEntry, auditEnv map[string]string) (string, error) {
	switch client {
	case mcpClientClaudeCode:
		servers := map[string]any{}
		for _, e := range entries {
			srv := map[string]any{
				"command": e.Cmd,
				"args":    nonNilArgs(e.Args),
			}
			if len(auditEnv) > 0 {
				srv["env"] = auditEnv
			}
			servers[e.Name] = srv
		}
		return marshalJSON(map[string]any{"mcpServers": servers})
	case mcpClientOpencode:
		servers := map[string]any{}
		for _, e := range entries {
			cmd := append([]string{e.Cmd}, e.Args...)
			srv := map[string]any{
				"type":    "local",
				"command": cmd,
			}
			if len(auditEnv) > 0 {
				srv["environment"] = auditEnv
			}
			servers[e.Name] = srv
		}
		return marshalJSON(map[string]any{
			"$schema": "https://opencode.ai/config.json",
			"mcp":     map[string]any{"servers": servers},
		})
	case mcpClientCodex:
		var sb strings.Builder
		for _, e := range entries {
			fmt.Fprintf(&sb, "[mcp_servers.%s]\n", e.Name)
			fmt.Fprintf(&sb, "command = %s\n", strconv.Quote(e.Cmd))
			if len(e.Args) > 0 {
				quoted := make([]string, 0, len(e.Args))
				for _, a := range e.Args {
					quoted = append(quoted, strconv.Quote(a))
				}
				fmt.Fprintf(&sb, "args = [%s]\n", strings.Join(quoted, ", "))
			}
			if len(auditEnv) > 0 {
				fmt.Fprintf(&sb, "env = { %s }\n", tomlInlineTable(auditEnv))
			}
			sb.WriteString("\n")
		}
		return sb.String(), nil
	default:
		return "", fmt.Errorf("unknown_client: %s", client)
	}
}

// tomlInlineTable 渲染 TOML 内联表(键按字典序,保证输出稳定)。
func tomlInlineTable(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s = %s", k, strconv.Quote(m[k])))
	}
	return strings.Join(parts, ", ")
}

// marshalJSON 渲染稳定缩进的 JSON(键序由 encoding/json 的 map 键排序保证)。
func marshalJSON(v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("json_encode_failed")
	}
	return string(data) + "\n", nil
}

// nonNilArgs 把空参数列表渲染成 [] 而不是 null(客户端 schema 两者都能吃,
// 但 [] 更接近各家文档里的写法)。
func nonNilArgs(args []string) []string {
	if args == nil {
		return []string{}
	}
	return args
}
