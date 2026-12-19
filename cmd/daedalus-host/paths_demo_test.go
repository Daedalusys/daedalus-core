//go:build demo

// paths_demo_test.go: compiled only with `-tags demo`, covering dev path config
// loading and buildStartTokens image-path rewrite semantics (rewrite only hits the
// /opt/daedalus and /usr/local/bin prefixes; ordinary paths are preserved).
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/plugin"
)

// writeDevToml writes a minimal daedalus-dev.toml at path for reuse by cases.
func writeDevToml(t *testing.T, path, prefix, deno string) {
	t.Helper()
	content := "Prefix = \"" + prefix + "\"\n"
	if deno != "" {
		content += "deno = \"" + deno + "\"\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入 %s 失败: %v", path, err)
	}
}

// TestLoadDevPaths_FromEnv verifies that when $DAEDALUS_DEV_PATHS points to an
// absolute config file, loadDevPaths succeeds and returns Prefix/Deno unchanged.
func TestLoadDevPaths_FromEnv(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "daedalus-dev.toml")
	writeDevToml(t, cfgFile, "/tmp/devroot", "/tmp/devroot/usr/local/bin/deno")
	t.Setenv("DAEDALUS_DEV_PATHS", cfgFile)

	cfg, err := loadDevPaths()
	if err != nil {
		t.Fatalf("loadDevPaths 失败: %v", err)
	}
	if cfg.Prefix != "/tmp/devroot" {
		t.Errorf("Prefix = %q, 期望 /tmp/devroot", cfg.Prefix)
	}
	if cfg.Deno != "/tmp/devroot/usr/local/bin/deno" {
		t.Errorf("Deno = %q, 期望 /tmp/devroot/usr/local/bin/deno", cfg.Deno)
	}
}

// TestLoadDevPaths_CwdSearch verifies that without the env var, loadDevPaths
// searches upwards from cwd for daedalus-dev.toml (config in parent dir, subdir as cwd hits).
func TestLoadDevPaths_CwdSearch(t *testing.T) {
	root := t.TempDir()
	writeDevToml(t, filepath.Join(root, devPathsFileName), "/tmp/cwdroot", "")
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("创建子目录失败: %v", err)
	}
	t.Setenv("DAEDALUS_DEV_PATHS", "")
	t.Chdir(sub)

	cfg, err := loadDevPaths()
	if err != nil {
		t.Fatalf("loadDevPaths 失败: %v", err)
	}
	if cfg.Prefix != "/tmp/cwdroot" {
		t.Errorf("Prefix = %q, 期望 /tmp/cwdroot", cfg.Prefix)
	}
}

// TestLoadDevPaths_NotFound verifies that when the env var is empty and no ancestor
// has the config file, loadDevPaths returns a non-nil error (fail-closed, never
// silently degrades to prod behavior).
func TestLoadDevPaths_NotFound(t *testing.T) {
	t.Setenv("DAEDALUS_DEV_PATHS", "")
	t.Chdir(t.TempDir())

	if cfg, err := loadDevPaths(); err == nil {
		t.Fatalf("期望返回 error,实际得到 cfg=%+v", cfg)
	}
}

// TestBuildStartTokens_DemoRewritesEntrypoint verifies that image paths in a deno
// plugin's entrypoint are rewritten under devPrefix: deno binary, /opt/daedalus, and
// /usr/local/bin/daedalus-audit all land under /tmp/devroot; the bare path form is gone;
// ordinary path /home is unaffected.
func TestBuildStartTokens_DemoRewritesEntrypoint(t *testing.T) {
	devPrefix = "/tmp/devroot"
	denoBinary = "/tmp/devroot/usr/local/bin/deno"
	t.Cleanup(func() { devPrefix, denoBinary = "", "" })

	m := plugin.Manifest{
		Runtime:    plugin.RuntimeDeno,
		Executable: "main.ts",
		Entrypoint: []string{
			"--allow-env",
			"--allow-read=/opt/daedalus,/home",
			"--allow-run=/usr/local/bin/daedalus-audit",
		},
	}
	tokens := buildStartTokens("/plugdir", &m)
	cmdLine := strings.Join(tokens, " ")

	for _, want := range []string{
		"/tmp/devroot/opt/daedalus",
		"/tmp/devroot/usr/local/bin/daedalus-audit",
		"/tmp/devroot/usr/local/bin/deno",
	} {
		if !strings.Contains(cmdLine, want) {
			t.Errorf("cmdLine 缺少 %q:\n%s", want, cmdLine)
		}
	}
	// The rewritten token is /tmp/devroot/opt/daedalus,/home; the bare form
	// "=/opt/daedalus" must disappear (note "/opt/daedalus," itself is a substring of the
	// replacement result and cannot be the criterion), and ordinary path /home stays as-is.
	if strings.Contains(cmdLine, "=/opt/daedalus") {
		t.Errorf("cmdLine 仍含未改写的裸 /opt/daedalus 形态:\n%s", cmdLine)
	}
	if !strings.Contains(cmdLine, ",/home") {
		t.Errorf("普通路径 /home 应原样保留:\n%s", cmdLine)
	}
}

// TestBuildStartTokens_DemoNativeEntrypoint verifies native plugin entrypoints go
// through the same rewrite pipeline; with no image paths the rewrite is a no-op and
// tokens are element-wise unchanged.
func TestBuildStartTokens_DemoNativeEntrypoint(t *testing.T) {
	devPrefix = "/tmp/devroot"
	t.Cleanup(func() { devPrefix = "" })

	m := plugin.Manifest{
		Runtime:    plugin.RuntimeNative,
		Executable: "bin/main",
		Entrypoint: []string{"--stdio", "--log-level=info"},
	}
	tokens := buildStartTokens("/plugdir", &m)
	want := []string{"/plugdir/bin/main", "--stdio", "--log-level=info"}
	if len(tokens) != len(want) {
		t.Fatalf("tokens = %v, 期望 %v", tokens, want)
	}
	for i := range want {
		if tokens[i] != want[i] {
			t.Errorf("tokens[%d] = %q, 期望 %q", i, tokens[i], want[i])
		}
	}
}
