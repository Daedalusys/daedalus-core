package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/audit"
	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// capabilityManifest 派生 nativeManifest,换 id 以便同时装多个。
func capabilityManifest(id, name string) *plugin.Manifest {
	m := *nativeManifest()
	m.ID = id
	m.Name = name
	return &m
}

// copilotManifest 是 type=copilot 的夹具:它不是 MCP server,配置里必须缺席。
func copilotManifest() *plugin.Manifest {
	m := *nativeManifest()
	m.ID = "daedalus.copilot"
	m.Name = "Copilot"
	m.Type = plugin.TypeCopilot
	return &m
}

// TestMcpConfig_ClaudeCodeShape 覆盖默认形状:插件 id 的 '.' 换成 '-',
// 路径是绝对路径,manifest name/description 之类不额外外泄,copilot 被排除。
func TestMcpConfig_ClaudeCodeShape(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, capabilityManifest("daedalus.fs", "Filesystem"))
	installPlugin(t, root, capabilityManifest("daedalus.sysinfo", "System Info"))
	installPlugin(t, root, copilotManifest())

	code, out, errOut := runCapture(t, "mcp-config", "-dir", root)
	if code != exitOK {
		t.Fatalf("exit=%d, want 0; stderr=%s", code, errOut)
	}
	var got struct {
		McpServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("输出不是合法 JSON: %v\n%s", err, out)
	}
	if len(got.McpServers) != 2 {
		t.Fatalf("服务器数=%d, want 2(copilot 不算 MCP server): %v", len(got.McpServers), keysOf(got.McpServers))
	}
	for _, name := range []string{"daedalus-fs", "daedalus-sysinfo"} {
		srv, ok := got.McpServers[name]
		if !ok {
			t.Fatalf("缺服务器 %q: %v", name, keysOf(got.McpServers))
		}
		if !strings.HasPrefix(srv.Command, "/") {
			t.Errorf("%s 的 command 不是绝对路径: %q", name, srv.Command)
		}
		if !strings.Contains(srv.Command, "/bin/main") {
			t.Errorf("%s 的 command 未指向 manifest executable: %q", name, srv.Command)
		}
		if srv.Args == nil {
			t.Errorf("%s 的 args 渲染成了 null,期望 []", name)
		}
	}
}

// TestMcpConfig_OpencodeShape 覆盖 opencode 的 mcp.servers + command 数组形状。
func TestMcpConfig_OpencodeShape(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, capabilityManifest("daedalus.fs", "Filesystem"))

	code, out, errOut := runCapture(t, "mcp-config", "--client", "opencode", "-dir", root)
	if code != exitOK {
		t.Fatalf("exit=%d, want 0; stderr=%s", code, errOut)
	}
	var got struct {
		Schema string `json:"$schema"`
		Mcp    struct {
			Servers map[string]struct {
				Type    string   `json:"type"`
				Command []string `json:"command"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("输出不是合法 JSON: %v\n%s", err, out)
	}
	if got.Schema != "https://opencode.ai/config.json" {
		t.Errorf("$schema=%q", got.Schema)
	}
	srv, ok := got.Mcp.Servers["daedalus-fs"]
	if !ok {
		t.Fatalf("缺 daedalus-fs: %v", got.Mcp.Servers)
	}
	if srv.Type != "local" {
		t.Errorf("type=%q, want local", srv.Type)
	}
	if len(srv.Command) == 0 || !strings.HasPrefix(srv.Command[0], "/") {
		t.Errorf("command 数组首个元素应是绝对可执行路径: %v", srv.Command)
	}
}

// TestMcpConfig_CodexShape 覆盖 codex 的 [mcp_servers.<name>] TOML 形状。
func TestMcpConfig_CodexShape(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, capabilityManifest("daedalus.fs", "Filesystem"))

	code, out, errOut := runCapture(t, "mcp-config", "--client", "codex", "-dir", root)
	if code != exitOK {
		t.Fatalf("exit=%d, want 0; stderr=%s", code, errOut)
	}
	if !strings.Contains(out, "[mcp_servers.daedalus-fs]") {
		t.Errorf("缺 TOML 段头:\n%s", out)
	}
	if !strings.Contains(out, `command = "/`) {
		t.Errorf("缺 command 行:\n%s", out)
	}
}

// TestMcpConfig_RejectsUnknownInput 覆盖三类输入错误:必须是用法错误(2),
// 且提示里带稳定错误码 —— 配置生成器的歧义输入不能静默产出错误配置。
func TestMcpConfig_RejectsUnknownInput(t *testing.T) {
	cases := []struct {
		name     string
		argv     []string
		wantCode string
	}{
		{"未知客户端", []string{"mcp-config", "--client", "nope"}, "unknown_client"},
		{"未知旗标", []string{"mcp-config", "--nope"}, "unknown_flag"},
		{"多余位置参数", []string{"mcp-config", "extra"}, "unexpected_arg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runCapture(t, tc.argv...)
			if code != exitUsage {
				t.Fatalf("exit=%d, want %d", code, exitUsage)
			}
			if !strings.Contains(errOut, tc.wantCode) {
				t.Errorf("stderr 缺错误码 %q: %s", tc.wantCode, errOut)
			}
		})
	}
}

// TestMcpConfig_SkipsDegraded 覆盖"损坏插件不进配置但要在 stderr 留名":
// 配置指向跑不起来的二进制比不列更糟。
func TestMcpConfig_SkipsDegraded(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, capabilityManifest("daedalus.fs", "Filesystem"))
	// 只有目录、没有 manifest 的插件位:扫描会标 degraded。
	if err := os.MkdirAll(filepath.Join(root, "daedalus.broken"), 0o755); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCapture(t, "mcp-config", "-dir", root)
	if code != exitOK {
		t.Fatalf("exit=%d, want 0(损坏插件不阻断生成); stderr=%s", code, errOut)
	}
	if !strings.Contains(errOut, "skip_degraded: daedalus.broken") {
		t.Errorf("stderr 未点名被跳过的插件: %s", errOut)
	}
	if strings.Contains(out, "daedalus-broken") {
		t.Errorf("损坏插件不应进配置:\n%s", out)
	}
	if !strings.Contains(out, "daedalus-fs") {
		t.Errorf("健康插件应进配置:\n%s", out)
	}
}

// TestMcpConfig_NoCapabilityPlugin 覆盖"只有 copilot、没有能力服务器":
// 产出空配置没有意义,必须非零退出并点名。
func TestMcpConfig_NoCapabilityPlugin(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, copilotManifest())

	code, out, errOut := runCapture(t, "mcp-config", "-dir", root)
	if code != exitRuntime {
		t.Fatalf("exit=%d, want %d", code, exitRuntime)
	}
	if !strings.Contains(errOut, "no_capability_plugin") {
		t.Errorf("stderr 缺错误码: %s", errOut)
	}
	if out != "" {
		t.Errorf("失败时 stdout 应为空: %q", out)
	}
}

// keysOf 仅用于失败信息里展示实际键名。
func keysOf[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestMcpAuditEnv_SystemChainWritable 系统链可写时不配任何 env(配置里不出现 env 段)。
func TestMcpAuditEnv_SystemChainWritable(t *testing.T) {
	t.Setenv(audit.EnvLogPath, "")
	dir := t.TempDir()
	if got := mcpAuditEnv(filepath.Join(dir, "audit.jsonl")); len(got) != 0 {
		t.Fatalf("系统链可写时不该配 env,got=%v", got)
	}
}

// TestMcpAuditEnv_FallsBackToHome 系统链写不进去时回退到当前用户的 $HOME 链,
// 与 copilot 的 resolveAuditPath 同口径 —— 这是客户端以低权限账号直连时
// 「MCP 调用还进不进哈希链」的关键。
func TestMcpAuditEnv_FallsBackToHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 能写任何目录,构造不出不可写场景")
	}
	t.Setenv(audit.EnvLogPath, "")
	locked := t.TempDir()
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	home := t.TempDir()
	t.Setenv("HOME", home)

	got := mcpAuditEnv(filepath.Join(locked, "audit.jsonl"))
	want := filepath.Join(home, ".local", "share", "daedalus", "audit.jsonl")
	if got[authEnvLogPath] != want {
		t.Fatalf("回退路径=%q, want %q", got[authEnvLogPath], want)
	}
	if authEnvLogPath != audit.EnvLogPath {
		t.Fatalf("常量与 SDK 的变量名漂移: %q != %q", authEnvLogPath, audit.EnvLogPath)
	}
}

// TestMcpAuditEnv_CallerOverrideWins 调用方已显式指定审计路径时原样继承,不覆盖。
func TestMcpAuditEnv_CallerOverrideWins(t *testing.T) {
	t.Setenv(audit.EnvLogPath, "/tmp/daedalus-probe/audit.jsonl")
	if got := mcpAuditEnv("/proc/daedalus-nonexistent/audit.jsonl"); len(got) != 0 {
		t.Fatalf("调用方已指定路径时不该配 env,got=%v", got)
	}
}

// TestRenderMcpConfig_EmitsAuditEnv 渲染层:审计 env 非空时,每个服务器都带上
// 这组变量(claude-code/codex 用 env,opencode 用 environment)。
// 决策逻辑本身在 mcpAuditEnv 的用例里单独覆盖(那里能注入路径)。
func TestRenderMcpConfig_EmitsAuditEnv(t *testing.T) {
	entries := []mcpServerEntry{{Name: "daedalus-fs", Cmd: "/opt/x/daedalus-fs"}}
	env := map[string]string{authEnvLogPath: "/var/home/u/.local/share/daedalus/audit.jsonl"}

	claude, err := renderMcpConfig(mcpClientClaudeCode, entries, env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(claude, `"env"`) || !strings.Contains(claude, "DAEDALUS_AUDIT_LOG_PATH") {
		t.Errorf("claude-code 形状缺 env:\n%s", claude)
	}
	oc, err := renderMcpConfig(mcpClientOpencode, entries, env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(oc, `"environment"`) || !strings.Contains(oc, "DAEDALUS_AUDIT_LOG_PATH") {
		t.Errorf("opencode 形状缺 environment:\n%s", oc)
	}
	codex, err := renderMcpConfig(mcpClientCodex, entries, env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(codex, "env = { DAEDALUS_AUDIT_LOG_PATH = ") {
		t.Errorf("codex 形状缺 env 行:\n%s", codex)
	}
}
