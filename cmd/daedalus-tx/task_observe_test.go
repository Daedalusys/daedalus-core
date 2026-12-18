package main

// task_observe_test.go —— task-observe 子命令的契约测试。
//
// 夹具一律复用 service_observe_test.go 的 fakeSystemctlShow(覆写包级注入缝
// systemctlUserBinary), 绝不触碰宿主真实 systemd。承重断言: stdout 恰一份 JSON
// 且恰五键、单元不存在与进程级故障分开(前者 exit 0 + known=false, 后者 exit 1)、
// 只收 .timer 且绝不隐式补后缀、只读承诺(只发 is-enabled、不写审计、不落盘)。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// taskObserveResult 是测试侧镜像 taskObserveDoc 的期望视图(独立定义: 测试在实现
// 落地前即可编译, 红灯落在行为上而非编译期)。
type taskObserveResult struct {
	Timer          string `json:"timer"`
	EnabledState   string `json:"enabled_state"`
	UnitFileExists bool   `json:"unit_file_exists"`
	Enabled        bool   `json:"enabled"`
	Known          bool   `json:"known"`
}

// parseTaskObserve 解析 task-observe stdout 为契约文档, 并断言键集合恰为五键
// (不多不少)且只有一份单行文档。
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

// dirEntryNames 列目录条目名(排序后拼接): 用于断言「调用前后工作目录文件集合不变」。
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
	// 单元不存在: systemctl 退出码非 0 且无输出。这是合法观测结果 → 退出码 0。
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
	// systemctl 进程根本起不来(二进制缺失)是部署故障, 不是该单元的观测结果 ⇒ exit 1。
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

	// 裸名(无 .timer)显式拒绝(用法错 exit 2), 不静默补成 foo.timer ——
	// 静默补后缀会让调用方以为观测 A、实际查 B。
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
	// 拒绝发生在拼 argv 之前: 假 systemctl 一次都没被调起。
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
	// 不写审计(证据层归消费侧): 审计日志文件根本不该被创建。
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("task-observe 不得写审计日志: stat err=%v", err)
	}
	// 不建事务: DAEDALUS_TX_DIR 目录从未被创建。
	if _, err := os.Stat(os.Getenv("DAEDALUS_TX_DIR")); !os.IsNotExist(err) {
		t.Fatalf("task-observe 不得创建事务目录: stat err=%v", err)
	}
	// 只发只读子命令: argv 里只有 is-enabled 一条调用。
	wantCalls := []string{"--user is-enabled demo.timer"}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v(只读子命令)", got, wantCalls)
	}
}
