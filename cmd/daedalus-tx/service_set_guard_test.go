package main

// service_set_guard_test.go -- defense line tests for service.set:
// name/argument gates, the UNCONDITIONAL path guard, and reload rejection. All of them
// require "rejection happens before reading files and executing systemctl" -- evidenced
// by the capture file not existing at all.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rejectPropose asserts propose errors and the fake systemctl was never called (capture file absent).
func rejectPropose(t *testing.T, unitDir, args, wantErr string) {
	t.Helper()
	capture := fakeSystemctlUser(t, "ActiveState=inactive", 0)
	_, _, err := (serviceSetAdapter{}).Propose(unitDirCtx(unitDir), json.RawMessage(args))
	if err == nil {
		t.Fatalf("propose 应失败(%s), args=%s", wantErr, args)
	}
	if !strings.Contains(err.Error(), wantErr) {
		t.Errorf("错误 %q 不含 %q", err, wantErr)
	}
	if _, statErr := os.Stat(capture); !os.IsNotExist(statErr) {
		t.Errorf("拒绝必须发生在 systemctl 执行之前(capture 已存在): %v", captureCalls(t, capture))
	}
}

func TestServiceSet_Propose_RejectsBadNames(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ name, why string }{
		{"", "空名"},
		{"../../etc/passwd", "相对逃逸"},
		{"foo;rm", "分号注入"},
		{"foo bar", "空格"},
		{"foo|bar", "管道符"},
		{"$(id)", "命令替换"},
		{"foo\x00bar", "空字节"},
		{"*glob", "glob 星号"},
		{"a/b", "路径分隔符"},
		{`a\b`, "反斜杠"},
		// Leading `-`: systemctl parses `-xxx` as an option flag (argv injection).
		// The first-character class already excludes `-`, so rejection happens before argv assembly.
		{"-foo", "前导中划线"},
		{"--user", "前导双中划线(伪装旗标)"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			args, err := json.Marshal(map[string]string{"name": tc.name, "desired_state": "started"})
			if err != nil {
				t.Fatal(err)
			}
			rejectPropose(t, dir, string(args), "invalid unit name")
		})
	}
}

func TestServiceSet_Propose_RejectsBadArgs(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ args, wantErr string }{
		{`not json`, "service.set"},                                 // invalid JSON
		{`{"name":1,"desired_state":"started"}`, "service.set"},     // wrong type for name
		{`{"name":"a","desired_state":"started","x":1}`, "unknown"}, // unknown key
		{`{"name":"ok"}`, "desired_state"},                          // missing desired_state
	}
	for _, tc := range cases {
		t.Run(tc.args, func(t *testing.T) {
			rejectPropose(t, dir, tc.args, tc.wantErr)
		})
	}
}

func TestServiceSet_Propose_RejectsReload(t *testing.T) {
	rejectPropose(t, t.TempDir(), `{"name":"demo","desired_state":"reload"}`,
		"desired_state reload not supported in v1")
}

// Core defense line: --unit-dir (or its resolved result) falls in a system-scope unit
// directory -> rejected outright with no exec.
// Assertion shape: verbatim error "v1 supports user-scope units only: <path>".
func TestServiceSet_Guard_RefusesSystemScopeDirsWithoutExec(t *testing.T) {
	cases := []struct{ dir, why string }{
		{"/etc/systemd/system", "系统级单元目录"},
		{"/usr/lib/systemd/system", "发行版单元目录"},
		{"/etc/systemd/system/../system", "归一化后仍是系统目录"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			rejectPropose(t, tc.dir, `{"name":"demo","desired_state":"started"}`,
				"v1 supports user-scope units only")
		})
	}
}

// A symlink unit file pointing outside the permitted roots -> rejected after resolution, no exec.
func TestServiceSet_Guard_SymlinkEscapeRefused(t *testing.T) {
	dir := t.TempDir()
	out := t.TempDir()
	outside := filepath.Join(out, "outside")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "demo.service")); err != nil {
		t.Skipf("符号链接不可用: %v", err)
	}
	rejectPropose(t, dir, `{"name":"demo","desired_state":"started"}`,
		"v1 supports user-scope units only")
}

// Positive side of the permitted roots: without --unit-dir the default resolution is $HOME/.config/systemd/user -> allowed.
func TestServiceSet_Guard_AllowedUserRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	guarded := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(guarded, 0o755); err != nil {
		t.Fatal(err)
	}
	capture := fakeSystemctlUser(t, "ActiveState=inactive", 0)
	raw, _, err := (serviceSetAdapter{}).Propose(unitDirCtx(""),
		json.RawMessage(`{"name":"demo","desired_state":"started"}`))
	if err != nil {
		t.Fatalf("默认 HOME 用户根应放行: %v", err)
	}
	var b serviceSetBefore
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(guarded, "demo.service"); b.UnitFile != want {
		t.Errorf("unit_file = %q, want %q", b.UnitFile, want)
	}
	if got := captureCalls(t, capture); len(got) != 2 {
		t.Errorf("propose 应恰两次观测(show + is-enabled): %v", got)
	}
}
