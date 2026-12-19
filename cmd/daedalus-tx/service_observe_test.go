package main

// service_observe_test.go -- contract tests for the service-observe subcommand.
//
// Everything goes through the package-level injection seam systemctlUserBinary,
// pointing at a shell fixture under t.TempDir(); the host's real systemd is never
// touched. Load-bearing assertions: stdout is exactly one JSON document with exactly
// six keys; argv queries only two properties; when observation fails (rc non-zero or a
// missing field) it is always known=false with exit code 0 -- the tier decision side
// takes the strictest reading from that; the read-only promise: no transaction is
// created, no audit is written, no unit file is touched.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// fakeSystemctlShow installs a fake systemctl: it records every argv, echoes the fixed
// lines, and always exits with exitCode.
// The echoed lines are given one per line as KEY=VALUE (the observability side only
// recognizes these two keys).
func fakeSystemctlShow(t *testing.T, lines []string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(capture) + "\n"
	for _, line := range lines {
		script += "printf '%s\\n' " + strconv.Quote(line) + "\n"
	}
	script += "exit " + strconv.Itoa(exitCode) + "\n"
	path := filepath.Join(dir, "systemctl")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("写入假 systemctl 失败: %v", err)
	}
	orig := systemctlUserBinary
	systemctlUserBinary = path
	t.Cleanup(func() { systemctlUserBinary = orig })
	return capture
}

// parseObserve decodes service-observe's stdout into the contract document (invalid
// JSON fails immediately), and asserts the key set is exactly six keys (the contract is
// "six keys", one more or one less must fail).
func parseObserve(t *testing.T, out string) serviceObserveDoc {
	t.Helper()
	var doc serviceObserveDoc
	trimmed := strings.TrimSpace(out)
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		t.Fatalf("service-observe stdout 非法 JSON: %v (%q)", err, out)
	}
	// Exactly one document: compact single-line JSON, no second record.
	if strings.Contains(trimmed, "\n") {
		t.Fatalf("service-observe stdout 应是单行 JSON: %q", out)
	}
	assertObserveKeys(t, trimmed)
	return doc
}

// assertObserveKeys asserts that the stdout JSON key set equals the six-key contract verbatim (no more, no less).
func assertObserveKeys(t *testing.T, out string) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		t.Fatalf("service-observe stdout 非法 JSON: %v (%q)", err, out)
	}
	want := []string{"active_state", "enabled", "known", "running", "unit", "unit_file_state"}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("stdout 键集合 = %v, want 恰六键 %v", got, want)
	}
}

func TestServiceObserveShape(t *testing.T) {
	_, rc := harness(t)
	capture := fakeSystemctlShow(t, []string{"ActiveState=active", "UnitFileState=enabled"}, 0)

	code, out, errOut := rc("service-observe", "--unit", "demo.service")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0; stderr: %s", code, errOut)
	}
	want := serviceObserveDoc{
		Unit:          "demo.service",
		ActiveState:   "active",
		UnitFileState: "enabled",
		Enabled:       true,
		Running:       true,
		Known:         true,
	}
	if got := parseObserve(t, out); got != want {
		t.Fatalf("观测文档 = %+v, want %+v", got, want)
	}
	// argv is issued directly and queries only two properties (one systemctl call gathers both the enabled/running dimensions).
	wantCalls := []string{"--user show demo.service --property=ActiveState,UnitFileState"}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v", got, wantCalls)
	}
}

func TestServiceObserveUnknownUnit(t *testing.T) {
	_, rc := harness(t)
	// Unit does not exist: systemctl exits non-zero with no output. A failed observation is still an observation result -> exit code 0.
	fakeSystemctlShow(t, nil, 1)

	code, out, errOut := rc("service-observe", "--unit", "ghost.service")
	if code != exitOK {
		t.Fatalf("系统报错不应是用法/运行期错, 退出码 = %d; stderr: %s", code, errOut)
	}
	want := serviceObserveDoc{
		Unit:          "ghost.service",
		ActiveState:   "unknown",
		UnitFileState: "unknown",
		Enabled:       false,
		Running:       false,
		Known:         false,
	}
	if got := parseObserve(t, out); got != want {
		t.Fatalf("观测文档 = %+v, want %+v", got, want)
	}
	if strings.TrimSpace(errOut) == "" {
		t.Fatal("known=false 时应向 stderr 给出原因(人工可发现性)")
	}
}

func TestServiceObserveMissingPropertyIsUnknown(t *testing.T) {
	_, rc := harness(t)
	// Partial output: ActiveState present but no UnitFileState => attributes incomplete, treated as not found.
	fakeSystemctlShow(t, []string{"ActiveState=active"}, 0)

	code, out, _ := rc("service-observe", "--unit", "demo.service")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0", code)
	}
	got := parseObserve(t, out)
	if got.Known || got.Enabled || !got.Running {
		t.Fatalf("缺字段应 known=false/enabled=false, running 仍可按 active 推出: %+v", got)
	}
	if got.UnitFileState != "unknown" || got.ActiveState != "active" {
		t.Fatalf("已观测到的维度应保留, 缺失维度记 unknown: %+v", got)
	}
}

func TestServiceObserveEmptyUnitFileStateIsUnknown(t *testing.T) {
	_, rc := harness(t)
	// A transient unit's UnitFileState is empty: the key is present but has no value, still counted as not found.
	fakeSystemctlShow(t, []string{"ActiveState=active", "UnitFileState="}, 0)

	code, out, _ := rc("service-observe", "--unit", "transient.service")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0", code)
	}
	if got := parseObserve(t, out); got.Known {
		t.Fatalf("UnitFileState 空值应 known=false: %+v", got)
	}
}

func TestServiceObserveUnitNameVerbatim(t *testing.T) {
	_, rc := harness(t)
	capture := fakeSystemctlShow(t, []string{"ActiveState=inactive", "UnitFileState=disabled"}, 0)

	// A legal .service unit name is echoed verbatim: the observe side never renames (including @ instance names).
	for _, unit := range []string{"nginx.service", "foo@bar.service"} {
		t.Run(unit, func(t *testing.T) {
			code, out, errOut := rc("service-observe", "--unit", unit)
			if code != exitOK {
				t.Fatalf("退出码 = %d, want 0; stderr: %s", code, errOut)
			}
			if got := parseObserve(t, out); got.Unit != unit {
				t.Fatalf("unit 应逐字回显 %q, 实得 %q", unit, got.Unit)
			}
		})
	}
	wantCalls := []string{
		"--user show nginx.service --property=ActiveState,UnitFileState",
		"--user show foo@bar.service --property=ActiveState,UnitFileState",
	}
	if got := captureCalls(t, capture); strings.Join(got, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("argv = %v, want %v", got, wantCalls)
	}
}

func TestServiceObserveRejectsNonServiceUnit(t *testing.T) {
	_, rc := harness(t)
	capture := fakeSystemctlShow(t, []string{"ActiveState=active", "UnitFileState=enabled"}, 0)

	// A non-.service unit is explicitly rejected (usage error exit 2) rather than silently
	// renamed to foo.timer.service -- a silent rename would make the caller think it observed
	// A while actually querying B.
	for _, unit := range []string{"foo.timer", "foo", "foo.socket", "foo.target", "foo.service.timer"} {
		t.Run(unit, func(t *testing.T) {
			code, out, _ := rc("service-observe", "--unit", unit)
			if code != exitUsage {
				t.Fatalf("非 .service 单元退出码 = %d, want 2; out=%s", code, out)
			}
			var e errDoc
			if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
				t.Fatalf("用法错误应回 {\"error\":...}: %q", out)
			}
			if !strings.Contains(e.Error, ".service") {
				t.Fatalf("错误串应点明只观测 .service 单元: %q", e.Error)
			}
		})
	}
	// The rejection happens before argv assembly: the fake systemctl is never invoked.
	if got := captureCalls(t, capture); len(got) != 0 {
		t.Fatalf("非 .service 单元应在拼 argv 之前被拒, 实得调用 %v", got)
	}
}

func TestServiceObserveActiveStateEnum(t *testing.T) {
	// Intermediate states (activating/deactivating/...) are outside the contract enum =>
	// active_state=unknown and running=false; the attributes themselves were observed, so
	// known stays true.
	for _, tc := range []struct{ raw, want string }{
		{"active", "active"},
		{"inactive", "inactive"},
		{"failed", "failed"},
		{"activating", "unknown"},
		{"deactivating", "unknown"},
		{"reloading", "unknown"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			_, rc := harness(t)
			fakeSystemctlShow(t, []string{"ActiveState=" + tc.raw, "UnitFileState=enabled"}, 0)
			code, out, _ := rc("service-observe", "--unit", "demo.service")
			if code != exitOK {
				t.Fatalf("退出码 = %d, want 0", code)
			}
			got := parseObserve(t, out)
			if got.ActiveState != tc.want || !got.Known {
				t.Fatalf("active_state = %q, want %q (known=%v)", got.ActiveState, tc.want, got.Known)
			}
			if wantRunning := tc.raw == "active"; got.Running != wantRunning {
				t.Fatalf("running = %v, want %v", got.Running, wantRunning)
			}
		})
	}
}

func TestServiceObserveEnabledStates(t *testing.T) {
	// enabled semantics: only these five UnitFileStates count as "enabled" (static/indirect/
	// generated have no [Install] section or are generated elsewhere, but the unit is meant
	// to be present; they are not "disabled");
	// all other real systemd values are false.
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{"enabled", true},
		{"enabled-runtime", true},
		{"static", true},
		{"indirect", true},
		{"generated", true},
		{"disabled", false},
		{"masked", false},
		{"linked", false},
		{"linked-runtime", false},
		{"alias", false},
		{"bad", false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			_, rc := harness(t)
			fakeSystemctlShow(t, []string{"ActiveState=inactive", "UnitFileState=" + tc.state}, 0)
			code, out, _ := rc("service-observe", "--unit", "demo.service")
			if code != exitOK {
				t.Fatalf("退出码 = %d, want 0", code)
			}
			got := parseObserve(t, out)
			if !got.Known || got.Enabled != tc.want {
				t.Fatalf("UnitFileState=%s → enabled=%v, want %v (known=%v)", tc.state, got.Enabled, tc.want, got.Known)
			}
			if got.UnitFileState != tc.state {
				t.Fatalf("unit_file_state 应逐字回显, got %q", got.UnitFileState)
			}
		})
	}
}

func TestServiceObserveUsageErrors(t *testing.T) {
	_, rc := harness(t)
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"缺 --unit", []string{"service-observe"}},
		{"--unit 缺值", []string{"service-observe", "--unit"}},
		{"--unit 重复", []string{"service-observe", "--unit", "a.service", "--unit", "b.service"}},
		{"多余位置参数", []string{"service-observe", "--unit", "a.service", "extra"}},
		{"非法单元名", []string{"service-observe", "--unit", "../../etc/passwd"}},
		{"空单元名", []string{"service-observe", "--unit", ""}},
		{"非 .service 单元", []string{"service-observe", "--unit", "demo.timer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, _ := rc(tc.argv...)
			if code != exitUsage {
				t.Fatalf("退出码 = %d, want 2; out=%s", code, out)
			}
			var e errDoc
			if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
				t.Fatalf("用法错误应回 {\"error\":...}: %q", out)
			}
		})
	}
}

func TestServiceObserveProcessFailureExitsRuntime(t *testing.T) {
	_, rc := harness(t)
	// The systemctl process cannot start at all (binary missing) -- a deployment fault, not
	// an observation result for this unit => exit 1.
	orig := systemctlUserBinary
	systemctlUserBinary = filepath.Join(t.TempDir(), "missing-systemctl")
	t.Cleanup(func() { systemctlUserBinary = orig })

	code, out, errOut := rc("service-observe", "--unit", "demo.service")
	if code != exitRuntime {
		t.Fatalf("进程级故障退出码 = %d, want 1; out=%s", code, out)
	}
	var e errDoc
	if json.Unmarshal([]byte(strings.TrimSpace(out)), &e) != nil || e.Error == "" {
		t.Fatalf("进程级故障应回 {\"error\":...}: %q", out)
	}
	if strings.TrimSpace(errOut) == "" {
		t.Fatal("进程级故障应把原因写到 stderr")
	}
}

// TestServiceObserveExitCodeContract pins every clause of the three-way exit code
// contract hardcoded in usage():
// unit-level failure exit 0 + known=false; systemctl process-level failure exit 1;
// usage error exit 2. (Timeout and "cannot start" share the res.Error branch, so they
// share the same assertion surface as "cannot start".)
func TestServiceObserveExitCodeContract(t *testing.T) {
	t.Run("单元级失败 ⇒ 0 + known=false", func(t *testing.T) {
		_, rc := harness(t)
		fakeSystemctlShow(t, nil, 1)
		code, out, _ := rc("service-observe", "--unit", "ghost.service")
		if code != exitOK {
			t.Fatalf("单元级失败退出码 = %d, want 0", code)
		}
		if got := parseObserve(t, out); got.Known {
			t.Fatalf("单元级失败应 known=false: %+v", got)
		}
	})
	t.Run("进程级故障 ⇒ 1", func(t *testing.T) {
		_, rc := harness(t)
		orig := systemctlUserBinary
		systemctlUserBinary = filepath.Join(t.TempDir(), "missing-systemctl")
		t.Cleanup(func() { systemctlUserBinary = orig })
		if code, _, _ := rc("service-observe", "--unit", "demo.service"); code != exitRuntime {
			t.Fatalf("进程级故障退出码 = %d, want 1", code)
		}
	})
	t.Run("用法错 ⇒ 2", func(t *testing.T) {
		_, rc := harness(t)
		if code, _, _ := rc("service-observe"); code != exitUsage {
			t.Fatalf("缺 --unit 退出码 = %d, want 2", code)
		}
	})
}

// TestServiceObserveIsReadOnly pins the read-only promise: one observation creates no transaction, writes no audit, and touches no unit file.
func TestServiceObserveIsReadOnly(t *testing.T) {
	logPath, rc := harness(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeSystemctlShow(t, []string{"ActiveState=active", "UnitFileState=enabled"}, 0)

	if code, out, errOut := rc("service-observe", "--unit", "demo.service"); code != exitOK {
		t.Fatalf("退出码 = %d, want 0; out=%s; stderr: %s", code, out, errOut)
	}
	// No audit write (the evidence layer belongs to the consumer): the audit log file must not even be created.
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("service-observe 不得写审计日志: stat err=%v", err)
	}
	// No transaction is created: the DAEDALUS_TX_DIR directory is never created.
	if _, err := os.Stat(os.Getenv("DAEDALUS_TX_DIR")); !os.IsNotExist(err) {
		t.Fatalf("service-observe 不得创建事务目录: stat err=%v", err)
	}
	// The user unit directory is not touched: no new file should appear under $HOME.
	err := filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path != home {
			t.Errorf("观测不应在 $HOME 下新增文件: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 $HOME 失败: %v", err)
	}
}
