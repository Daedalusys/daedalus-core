package main

// task_observe_test.go -- contract tests for the task-observe subcommand.
//
// Fixtures always reuse fakeSystemctlShow from service_observe_test.go (overriding the
// package-level injection seam systemctlUserBinary); the host's real systemd is never
// touched. Load-bearing assertions: stdout is exactly one JSON document with exactly five
// keys; a missing unit is distinct from a process-level failure (former exit 0 +
// known=false, latter exit 1); only .timer is accepted and no suffix is ever appended
// implicitly; the read-only promise (only is-enabled is issued, no audit written, nothing
// persisted).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// taskObserveResult is the test-side mirror of taskObserveDoc (defined independently so
// tests compile before the implementation lands, red landing on behavior rather than
// compile time).
type taskObserveResult struct {
	Timer          string `json:"timer"`
	EnabledState   string `json:"enabled_state"`
	UnitFileExists bool   `json:"unit_file_exists"`
	Enabled        bool   `json:"enabled"`
	Known          bool   `json:"known"`
}

// parseTaskObserve decodes task-observe stdout into the contract document, asserting the
// key set is exactly five keys (no more, no less) and there is exactly one single-line
// document.
func parseTaskObserve(t *testing.T, out string) taskObserveResult {
	t.Helper()
	trimmed := strings.TrimSpace(out)
	if strings.Contains(trimmed, "\n") {
		t.Fatalf("task-observe stdout 应是单行 JSON: %q", out)
	}
	var doc taskObserveResult
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		t.Fatalf("task-observe stdout 非法 JSON: %v (%q)", err, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		t.Fatalf("task-observe stdout 非法 JSON: %v (%q)", err, out)
	}
	want := []string{"enabled", "enabled_state", "known", "timer", "unit_file_exists"}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("stdout 键集合 = %v, want 恰五键 %v", got, want)
	}
	return doc
}

// dirEntryNames lists directory entry names (sorted and joined): used to assert "the set of files in the working directory is unchanged before and after the call".
func dirEntryNames(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return strings.Join(names, ","), nil
}

func TestTaskObserve_DocShape(t *testing.T) {
	_, rc := harness(t)
	unitDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unitDir, "demo.timer"), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatalf("写入 demo.timer 夹具失败: %v", err)
	}
	capture := fakeSystemctlShow(t, []string{"enabled"}, 0)

	code, out, errOut := rc("task-observe", "--unit-dir", unitDir, "--name", "demo.timer")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	want := taskObserveResult{
		Timer:          "demo.timer",
		EnabledState:   "enabled",
		UnitFileExists: true,
		Enabled:        true,
		Known:          true,
	}
	if got := parseTaskObserve(t, out); got != want {
		t.Fatalf("观测文档 = %+v, want %+v", got, want)
	}
	wantCalls := []string{"--user is-enabled demo.timer"}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v", got, wantCalls)
	}
}

func TestTaskObserve_UnitNotFound_KnownFalseExitZero(t *testing.T) {
	_, rc := harness(t)
	unitDir := t.TempDir()
	// Unit does not exist: systemctl exits non-zero with no output. This is a legal observation result -> exit code 0.
	fakeSystemctlShow(t, nil, 1)

	code, out, errOut := rc("task-observe", "--unit-dir", unitDir, "--name", "ghost.timer")
	if code != exitOK {
		t.Fatalf("单元不存在不应是用法/运行期错, 退出码 = %d; stderr: %s", code, errOut)
	}
	want := taskObserveResult{
		Timer:          "ghost.timer",
		EnabledState:   "unknown",
		UnitFileExists: false,
		Enabled:        false,
		Known:          false,
	}
	if got := parseTaskObserve(t, out); got != want {
		t.Fatalf("观测文档 = %+v, want %+v", got, want)
	}
	if strings.TrimSpace(errOut) == "" {
		t.Fatal("known=false 时应向 stderr 给出原因(人工可发现性)")
	}
}

func TestTaskObserve_ProcFailure_ExitOne(t *testing.T) {
	_, rc := harness(t)
	unitDir := t.TempDir()
	// The systemctl process cannot start at all (binary missing) -- a deployment fault, not an observation result for this unit => exit 1.
	orig := systemctlUserBinary
	systemctlUserBinary = filepath.Join(t.TempDir(), "missing-systemctl")
	t.Cleanup(func() { systemctlUserBinary = orig })

	code, out, errOut := rc("task-observe", "--unit-dir", unitDir, "--name", "demo.timer")
	if code != exitRuntime {
		t.Fatalf("进程级故障退出码 = %d, want 1; out=%s", code, out)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
		t.Fatalf("进程级故障应回 {\"error\":...}, 不是成功文档: %q", out)
	}
	if !strings.Contains(errOut, "观测失败") {
		t.Fatalf("stderr 应含观测失败说明: %q", errOut)
	}
}

func TestTaskObserve_RejectsBareName(t *testing.T) {
	_, rc := harness(t)
	capture := fakeSystemctlShow(t, []string{"enabled"}, 0)

	// A bare name (no .timer) is explicitly rejected (usage error exit 2) rather than
	// silently suffixed to foo.timer -- a silent suffix would make the caller think it observed
	// A while actually querying B.
	code, out, errOut := rc("task-observe", "--name", "foo")
	if code != exitUsage {
		t.Fatalf("裸名退出码 = %d, want 2; out=%s", code, out)
	}
	if !strings.Contains(errOut, "task-observe 只观测 .timer 单元") {
		t.Fatalf("stderr 应点明只观测 .timer 单元: %q", errOut)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
		t.Fatalf("用法错误应回 {\"error\":...}: %q", out)
	}
	// The rejection happens before argv assembly: the fake systemctl is never invoked.
	if got := captureCalls(t, capture); len(got) != 0 {
		t.Fatalf("裸名应在拼 argv 之前被拒, 实得调用 %v", got)
	}
}

func TestTaskObserve_RejectsInvalidName(t *testing.T) {
	_, rc := harness(t)
	capture := fakeSystemctlShow(t, []string{"enabled"}, 0)

	code, out, errOut := rc("task-observe", "--name", "a b")
	if code != exitUsage {
		t.Fatalf("非法名退出码 = %d, want 2; out=%s", code, out)
	}
	if !strings.Contains(errOut, "invalid timer name:") {
		t.Fatalf("stderr 应含名称门错误串: %q", errOut)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
		t.Fatalf("用法错误应回 {\"error\":...}: %q", out)
	}
	if got := captureCalls(t, capture); len(got) != 0 {
		t.Fatalf("非法名应在拼 argv 之前被拒, 实得调用 %v", got)
	}
}

func TestTaskObserve_ZeroSideEffect(t *testing.T) {
	logPath, rc := harness(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	unitDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unitDir, "demo.timer"), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatalf("写入 demo.timer 夹具失败: %v", err)
	}
	capture := fakeSystemctlShow(t, []string{"enabled"}, 0)

	before, err := dirEntryNames(".")
	if err != nil {
		t.Fatalf("读取工作目录失败: %v", err)
	}
	if code, out, errOut := rc("task-observe", "--unit-dir", unitDir, "--name", "demo.timer"); code != exitOK {
		t.Fatalf("退出码 = %d, want 0; out=%s; stderr: %s", code, out, errOut)
	}
	after, err := dirEntryNames(".")
	if err != nil {
		t.Fatalf("读取工作目录失败: %v", err)
	}
	if after != before {
		t.Fatalf("观测前后工作目录文件集合变了:\nbefore=%s\nafter =%s", before, after)
	}
	// No audit write (the evidence layer belongs to the consumer): the audit log file must not even be created.
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("task-observe 不得写审计日志: stat err=%v", err)
	}
	// No transaction is created: the DAEDALUS_TX_DIR directory is never created.
	if _, err := os.Stat(os.Getenv("DAEDALUS_TX_DIR")); !os.IsNotExist(err) {
		t.Fatalf("task-observe 不得创建事务目录: stat err=%v", err)
	}
	// Only a read-only subcommand is issued: the only argv call is is-enabled.
	wantCalls := []string{"--user is-enabled demo.timer"}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v(只读子命令)", got, wantCalls)
	}
}
