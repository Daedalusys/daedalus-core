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

// capabilityManifest derives from nativeManifest with a different id so multiple can be installed at once.
func capabilityManifest(id, name string) *plugin.Manifest {
	m := *nativeManifest()
	m.ID = id
	m.Name = name
	return &m
}

// copilotManifest is a type=copilot fixture: it is not an MCP server and must be absent from config.
func copilotManifest() *plugin.Manifest {
	m := *nativeManifest()
	m.ID = "daedalus.copilot"
	m.Name = "Copilot"
	m.Type = plugin.TypeCopilot
	return &m
}

// TestMcpConfig_ClaudeCodeShape covers the default shape: '.' in plugin ids becomes
// '-', paths are absolute, manifest name/description etc do not leak, and copilot is excluded.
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

// TestMcpConfig_OpencodeShape covers opencode's mcp.servers + command array shape.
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

// TestMcpConfig_CodexShape covers codex's [mcp_servers.<name>] TOML shape.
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

// TestMcpConfig_RejectsUnknownInput covers three input errors: they must be usage
// errors (2) with a stable error code in the message -- ambiguous input to a config
// generator must not silently produce bad config.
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

// TestMcpConfig_SkipsDegraded covers "corrupt plugins stay out of config but are
// named on stderr": pointing config at an unrunnable binary is worse than omitting it.
func TestMcpConfig_SkipsDegraded(t *testing.T) {
	root := t.TempDir()
	installPlugin(t, root, capabilityManifest("daedalus.fs", "Filesystem"))
	// Plugin slot with a directory but no manifest: scan marks it degraded.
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

// TestMcpConfig_NoCapabilityPlugin covers "only copilot, no capability server":
// producing an empty config is meaningless, so it must exit non-zero and name it.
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

// keysOf only displays the actual key names in failure messages.
func keysOf[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestMcpAuditEnv_SystemChainWritable configures no env when the system chain is writable (no env section in config).
func TestMcpAuditEnv_SystemChainWritable(t *testing.T) {
	t.Setenv(audit.EnvLogPath, "")
	dir := t.TempDir()
	if got := mcpAuditEnv(filepath.Join(dir, "audit.jsonl")); len(got) != 0 {
		t.Fatalf("系统链可写时不该配 env,got=%v", got)
	}
}

// TestMcpAuditEnv_FallsBackToHome falls back to the current user's $HOME chain when
// the system chain is not writable, matching copilot's resolveAuditPath -- this is the
// key to whether "MCP calls still enter the hash chain" when a client connects directly
// with an unprivileged account.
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

// TestMcpAuditEnv_CallerOverrideWins inherits as-is when the caller explicitly set the audit path, without overriding.
func TestMcpAuditEnv_CallerOverrideWins(t *testing.T) {
	t.Setenv(audit.EnvLogPath, "/tmp/daedalus-probe/audit.jsonl")
	if got := mcpAuditEnv("/proc/daedalus-nonexistent/audit.jsonl"); len(got) != 0 {
		t.Fatalf("调用方已指定路径时不该配 env,got=%v", got)
	}
}

// TestRenderMcpConfig_EmitsAuditEnv at the render layer: when the audit env is
// non-empty, every server carries this variable set (claude-code/codex use env, opencode
// uses environment). The decision logic itself is covered separately in mcpAuditEnv tests
// (where paths can be injected).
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
