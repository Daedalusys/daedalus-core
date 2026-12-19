package main

// task_set_guard_test.go -- negative tests for task.set's path guard and unit name gate.
//
// These tests mainly pin the rejection strings of unitguard.go + normalizeTimerName;
// the task.set adapter is the consumer using them across all three Propose segments. Any
// change that requires editing unitguard.go to make these tests pass counts as a spec §7
// framework-verification failure (reject and return to the spec for review).
//
// Note: ".." as a unit name is not rejected by the name gate. `normalizeTimerName`
// accepts .. and multiple dots per the unit-name charset, and the result is a legal unit
// name (e.g. `..timer`). Path traversal protection is still implicit: `..` as a path
// (e.g. spec.resources[].name=".") is picked up by guardUnitPath + ReadFile as a
// nonexistent file and rejected with "task file not found", which is a different
// semantic. To reduce single-point-of-concern, the name gate only covers the charset
// and the .timer suffix rewrite; path semantics belong to the later guards.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTaskSet_Guard_RejectsSystemScope(t *testing.T) {
	a := taskSetAdapter{}
	_, _, err := a.Propose(unitDirCtx("/etc/systemd/system"),
		json.RawMessage(`{"name":"backup","desired_state":"enabled"}`))
	if err == nil {
		t.Fatal("系统域 unitDir 必须被拒")
	}
	want := "v1 supports user-scope units only: /etc/systemd/system/backup.timer"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("reject 串漂移, got %q want substring %q", err.Error(), want)
	}
}

func TestTaskSet_Guard_RejectsInvalidName(t *testing.T) {
	for _, name := range []string{
		"a b",    // space
		"a/b",    // path separator
		"-x",     // leading hyphen (argv injection)
		"a\x00b", // NUL byte
	} {
		t.Run(name, func(t *testing.T) {
			// normalizeTimerName is the name gate's only exit -- anything that fails before reaching it was already rejected, proving the gate works.
			if _, err := normalizeTimerName(name); err == nil {
				t.Fatalf("%q 应被名称门拒", name)
			} else if !strings.Contains(err.Error(), "invalid unit name:") {
				t.Errorf("%q 报错未逐字点名 invalid unit name:, got %q", name, err.Error())
			}
		})
	}
}

func TestTaskSet_Guard_RejectsPathTraversalViaSymlink(t *testing.T) {
	// unitDir is a symlink pointing at /etc/systemd/system: the requested --unit-dir
	// superficially looks like a path under a user-writable temp dir; resolveSymlinks
	// must see through to the system domain and reject.
	tmp := t.TempDir()
	userLink := filepath.Join(tmp, "user-link")
	if err := os.Symlink("/etc/systemd/system", userLink); err != nil {
		t.Fatalf("建符号链接失败: %v", err)
	}

	a := taskSetAdapter{}
	_, _, err := a.Propose(unitDirCtx(userLink),
		json.RawMessage(`{"name":"backup","desired_state":"enabled"}`))
	if err == nil {
		t.Fatal("通过符号链接换址进入系统域必须被拒")
	}
	if !strings.Contains(err.Error(), "v1 supports user-scope units only:") {
		t.Errorf("符号链接换址 拒串漂移, got %q", err.Error())
	}
}
