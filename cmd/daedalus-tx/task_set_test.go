package main

// task_set_test.go -- tests for the task.set adapter.
//
// systemctl always goes through the package-level injection seam systemctlUserBinary,
// pointing at a shell fixture under t.TempDir() (mirroring fakeSystemctlUser from
// service_set_test.go): every call appends "$*" to the capture file (one line per call),
// and when "$2"==is-enabled it echoes the fixture enabled_state.
// The host's real systemd is never touched -- determinism and isolation in one.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// installFakeSystemctl installs a fake systemctl and injects it into the package-level
// variable (restored automatically when the test ends).
// enabledOut is the fixed echo of the `is-enabled` subcommand (e.g. "disabled" / "enabled");
// enabledExit is `is-enabled`'s own exit code -- on a real machine, legal disabled/masked
// states return rc=1, so that must be reproducible;
// disableExit is `disable`'s own exit code (0 = success / non-zero for exercising apply
// negative paths);
// other subcommands return 0. Returns the capture path.
func installFakeSystemctl(t *testing.T, enabledOut string, enabledExit, disableExit int) string {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(capture) + "\n"
	script += "case \"$2\" in\n"
	script += "  is-enabled) printf '%s\\n' " + strconv.Quote(enabledOut) + " ; exit " + strconv.Itoa(enabledExit) + " ;;\n"
	script += "  disable)    exit " + strconv.Itoa(disableExit) + " ;;\n"
	script += "esac\nexit 0\n"
	path := filepath.Join(dir, "systemctl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写入假 systemctl 失败: %v", err)
	}
	orig := systemctlUserBinary
	systemctlUserBinary = path
	t.Cleanup(func() { systemctlUserBinary = orig })
	return capture
}

// readCaptured reads the capture into a slice of "one argv line per call"; missing file -> nil (never executed).
func readCaptured(t *testing.T, capture string) []string {
	t.Helper()
	data, err := os.ReadFile(capture)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("读 capture 失败: %v", err)
	}
	s := strings.TrimSuffix(string(data), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// mustBuildTaskSetBefore builds the step.BeforeState JSON, filling only the UnitFile
// needed by Propose/Apply.
// Apply/Rollback tests use this helper to produce before_state: the content and
// enabled_state for Rollback to check.
func mustBuildTaskSetBefore(t *testing.T, unitDir, stem, content, enabledState string) json.RawMessage {
	t.Helper()
	unitFile, err := filepath.Abs(filepath.Join(unitDir, stem))
	if err != nil {
		t.Fatalf("计算 unitFile 路径失败: %v", err)
	}
	if content == "" {
		b, err := json.Marshal(taskSetBefore{TimerName: stem, UnitFile: unitFile, EnabledState: enabledState})
		if err != nil {
			t.Fatalf("序列化 before_state 失败: %v", err)
		}
		return b
	}
	b, err := json.Marshal(taskSetBefore{TimerName: stem, UnitFile: unitFile, FileContent: &content, EnabledState: enabledState})
	if err != nil {
		t.Fatalf("序列化 before_state 失败: %v", err)
	}
	return b
}

// writeTimerFile writes a timer unit file under unitDir.
func writeTimerFile(t *testing.T, unitDir, stem, content string) {
	t.Helper()
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatalf("建 unitDir 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, stem), []byte(content), 0o644); err != nil {
		t.Fatalf("写 timer 文件失败: %v", err)
	}
}

func TestTaskSet_Propose_EnabledHappyPath(t *testing.T) {
	dir := t.TempDir()
	unitDir := filepath.Join(dir, "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	installFakeSystemctl(t, "disabled", 0, 0)

	a := taskSetAdapter{}
	before, after, err := a.Propose(unitDirCtx(unitDir),
		json.RawMessage(`{"name":"backup","desired_state":"enabled"}`))
	if err != nil {
		t.Fatalf("propose 意外失败: %v", err)
	}

	var b taskSetBefore
	if err := json.Unmarshal(before, &b); err != nil {
		t.Fatalf("before_state 非法 JSON(%v): %s", err, before)
	}
	if b.TimerName != "backup.timer" {
		t.Errorf("timer_name got %q want %q", b.TimerName, "backup.timer")
	}
	if b.EnabledState != "disabled" {
		t.Errorf("enabled_state got %q want %q", b.EnabledState, "disabled")
	}
	if b.FileContent == nil || *b.FileContent != "[Timer]\n" {
		t.Errorf("file_content 快照不符: %v", b.FileContent)
	}
	if b.UnitFile != filepath.Join(unitDir, "backup.timer") {
		t.Errorf("unit_file got %q want %q", b.UnitFile, filepath.Join(unitDir, "backup.timer"))
	}

	var af taskSetAfter
	if err := json.Unmarshal(after, &af); err != nil {
		t.Fatalf("after_state 非法 JSON(%v): %s", err, after)
	}
	if af.Timer != "backup.timer" {
		t.Errorf("timer got %q want %q", af.Timer, "backup.timer")
	}
	if af.DesiredState != "enabled" {
		t.Errorf("desired_state got %q want %q", af.DesiredState, "enabled")
	}
	if af.Verb != "enable" {
		t.Errorf("verb got %q want %q", af.Verb, "enable")
	}
}

func TestTaskSet_Propose_RejectsUnknownDesiredState(t *testing.T) {
	a := taskSetAdapter{}
	_, _, err := a.Propose(unitDirCtx(t.TempDir()),
		json.RawMessage(`{"name":"backup","desired_state":"started"}`))
	if err == nil {
		t.Fatal("表外 desired_state 竟然 Propose 成功")
	}
	msg := err.Error()
	if !strings.Contains(msg, `unknown desired_state "started"`) {
		t.Errorf("报错未包含表外值逐字标识: %s", msg)
	}
	if !strings.Contains(msg, "enabled|disabled|absent") {
		t.Errorf("报错未点名 v1 词表: %s", msg)
	}
}

func TestTaskSet_Propose_RejectsMissingFile_AllStates(t *testing.T) {
	unitDir := t.TempDir() // empty: no timer files at all
	for _, state := range []string{"enabled", "disabled", "absent"} {
		t.Run(state, func(t *testing.T) {
			a := taskSetAdapter{}
			_, _, err := a.Propose(unitDirCtx(unitDir),
				json.RawMessage(fmt.Sprintf(`{"name":"backup","desired_state":%q}`, state)))
			if err == nil {
				t.Fatalf("missing-file + desired_state=%q 竟然 Propose 成功", state)
			}
			if !strings.Contains(err.Error(), "task file not found:") {
				t.Errorf("[%s] 报错未逐字点名 task file not found: %s", state, err.Error())
			}
		})
	}
}

func TestTaskSet_Propose_RejectsMissingDesiredState(t *testing.T) {
	a := taskSetAdapter{}
	_, _, err := a.Propose(unitDirCtx(t.TempDir()),
		json.RawMessage(`{"name":"backup"}`))
	if err == nil {
		t.Fatal("缺 desired_state 竟然 Propose 成功")
	}
	if !strings.Contains(err.Error(), `缺 "desired_state"`) {
		t.Errorf("报错未点名 missing field: %s", err.Error())
	}
}

func TestTaskSet_Propose_RejectsTrailingJSON(t *testing.T) {
	a := taskSetAdapter{}
	_, _, err := a.Propose(unitDirCtx(t.TempDir()),
		json.RawMessage(`{"name":"backup","desired_state":"enabled"}x`))
	if err == nil {
		t.Fatal("尾随 JSON 竟然 Propose 成功")
	}
	if !strings.Contains(err.Error(), "尾随数据") {
		t.Errorf("报错未点名 trailing data: %s", err.Error())
	}
}

// ===== Apply =====

func TestTaskSet_Apply_Enabled(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	capture := installFakeSystemctl(t, "disabled", 0, 0)

	a := taskSetAdapter{}
	res := a.Apply(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"enabled"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "disabled"),
	})
	if res.Returncode != 0 {
		t.Fatalf("apply 意外失败: %+v", res)
	}
	want := []string{"--user enable backup.timer"}
	if got := readCaptured(t, capture); !reflect.DeepEqual(got, want) {
		t.Errorf("systemctl 调用序列 got %v want %v", got, want)
	}
}

func TestTaskSet_Apply_Disabled(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	capture := installFakeSystemctl(t, "enabled", 0, 0)

	a := taskSetAdapter{}
	res := a.Apply(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"disabled"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "enabled"),
	})
	if res.Returncode != 0 {
		t.Fatalf("apply 意外失败: %+v", res)
	}
	want := []string{"--user disable backup.timer"}
	if got := readCaptured(t, capture); !reflect.DeepEqual(got, want) {
		t.Errorf("systemctl 调用序列 got %v want %v", got, want)
	}
}

func TestTaskSet_Apply_Absent_DisablesRemovesReloads(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	capture := installFakeSystemctl(t, "enabled", 0, 0)

	a := taskSetAdapter{}
	res := a.Apply(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"absent"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "enabled"),
	})
	if res.Returncode != 0 {
		t.Fatalf("apply 意外失败: %+v", res)
	}
	want := []string{
		"--user is-enabled backup.timer",
		"--user disable backup.timer",
		"--user daemon-reload",
	}
	if got := readCaptured(t, capture); !reflect.DeepEqual(got, want) {
		t.Errorf("systemctl 调用序列 got %v want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "backup.timer")); !os.IsNotExist(err) {
		t.Errorf("absent 后 timer 文件应被删除, stat err = %v", err)
	}
}

func TestTaskSet_Apply_Absent_DisableFails_DoesNotRemove(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	_ = installFakeSystemctl(t, "enabled", 0, 1) // disable returns non-zero

	a := taskSetAdapter{}
	res := a.Apply(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"absent"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "enabled"),
	})
	if res.Returncode == 0 {
		t.Fatal("disable 失败时 apply 应返回 rc!=0")
	}
	if _, err := os.Stat(filepath.Join(unitDir, "backup.timer")); err != nil {
		t.Errorf("disable 失败后 timer 文件必须保留, stat err = %v", err)
	}
}

// ===== Rollback =====

func TestTaskSet_Rollback_RestoresFileContent(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatalf("建 unitDir 失败: %v", err)
	}
	// The file does not exist (already removed via absent)
	capture := installFakeSystemctl(t, "disabled", 0, 0)

	a := taskSetAdapter{}
	res := a.Rollback(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"absent"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "enabled"),
	})
	if res.Returncode != 0 {
		t.Fatalf("rollback 意外失败: %+v", res)
	}
	want := []string{"--user daemon-reload", "--user enable backup.timer"}
	if got := readCaptured(t, capture); !reflect.DeepEqual(got, want) {
		t.Errorf("systemctl 调用序列 got %v want %v", got, want)
	}
	got, err := os.ReadFile(filepath.Join(unitDir, "backup.timer"))
	if err != nil {
		t.Fatalf("文件应已恢复, 读错误: %v", err)
	}
	if string(got) != "[Timer]\n" {
		t.Errorf("文件内容 got %q want %q", got, "[Timer]\n")
	}
}

func TestTaskSet_Rollback_RestoresEnabledState(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	capture := installFakeSystemctl(t, "disabled", 0, 0)

	a := taskSetAdapter{}
	res := a.Rollback(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"enabled"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "enabled"),
	})
	if res.Returncode != 0 {
		t.Fatalf("rollback 意外失败: %+v", res)
	}
	want := []string{"--user enable backup.timer"}
	if got := readCaptured(t, capture); !reflect.DeepEqual(got, want) {
		t.Errorf("systemctl 调用序列 got %v want %v", got, want)
	}
}

func TestTaskSet_Rollback_DoesNotDeleteUnmanagedFile(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatalf("建 unitDir 失败: %v", err)
	}
	writeTimerFile(t, unitDir, "backup.timer", "UNRELATED")
	capture := installFakeSystemctl(t, "static", 0, 0) // is-enabled returns static (out-of-table) -> no verb issued

	a := taskSetAdapter{}
	res := a.Rollback(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"absent"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "", "static"),
	})
	if res.Returncode != 0 {
		t.Fatalf("rollback 意外失败: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(unitDir, "backup.timer"))
	if err != nil {
		t.Fatalf("文件应保留, 读错误: %v", err)
	}
	if string(got) != "UNRELATED" {
		t.Errorf("文件内容被误改 got %q want %q", got, "UNRELATED")
	}
	if calls := readCaptured(t, capture); calls != nil {
		t.Errorf("非恢复动词表外值不应发动词, got %v", calls)
	}
}

func TestTaskSet_Rollback_SkipsUnknownEnabledState(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	capture := installFakeSystemctl(t, "static", 0, 0) // is-enabled returns static

	a := taskSetAdapter{}
	res := a.Rollback(unitDirCtx(unitDir), tx.Step{
		Args:        json.RawMessage(`{"name":"backup","desired_state":"enabled"}`),
		BeforeState: mustBuildTaskSetBefore(t, unitDir, "backup.timer", "[Timer]\n", "static"),
	})
	if res.Returncode != 0 {
		t.Fatalf("rollback 意外失败: %+v", res)
	}
	if !strings.Contains(res.Stdout, "static") {
		t.Errorf("stdout 应点名 enabled_state=\"static\", got %q", res.Stdout)
	}
	if calls := readCaptured(t, capture); calls != nil {
		t.Errorf("static 不应发动词, got 调用序列 %v", calls)
	}
}

// Real-machine semantics: `is-enabled` answers stdout="disabled" and rc=1 for a disabled
// timer.
// Propose must treat that as a legal observation, not an error -- that is exactly the
// "enable it" scenario.
func TestTaskSet_Propose_DisabledTimerRc1IsValidObservation(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	installFakeSystemctl(t, "disabled", 1, 0) // enabledOut=disabled, enabledExit=1

	before, _, err := (taskSetAdapter{}).Propose(unitDirCtx(unitDir),
		json.RawMessage(`{"name":"backup","desired_state":"enabled"}`))
	if err != nil {
		t.Fatalf("rc=1 + stdout=disabled 应视为合法观测, got error: %v", err)
	}
	var b taskSetBefore
	if err := json.Unmarshal(before, &b); err != nil {
		t.Fatalf("before_state 非法 JSON(%v): %s", err, before)
	}
	if b.EnabledState != "disabled" {
		t.Errorf("enabled_state got %q want %q", b.EnabledState, "disabled")
	}
}

// The unit does not exist: `is-enabled` has empty stdout, something on stderr, rc=1.
// It must fail closed and error, never be treated as some state.
func TestTaskSet_Propose_MissingUnitIsError(t *testing.T) {
	unitDir := filepath.Join(t.TempDir(), "units")
	writeTimerFile(t, unitDir, "backup.timer", "[Timer]\n")
	installFakeSystemctl(t, "", 1, 0) // empty stdout

	_, _, err := (taskSetAdapter{}).Propose(unitDirCtx(unitDir),
		json.RawMessage(`{"name":"backup","desired_state":"enabled"}`))
	if err == nil {
		t.Fatal("stdout 为空时必须报错(fail-closed)")
	}
	if !strings.Contains(err.Error(), "is-enabled 观测失败") {
		t.Errorf("报错未点名 is-enabled 观测失败: %s", err.Error())
	}
}
