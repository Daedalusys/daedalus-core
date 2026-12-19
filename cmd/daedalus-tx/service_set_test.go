package main

// service_set_test.go -- positive behavior tests for the service.set adapter.
//
// systemctl always goes through the package-level injection seam systemctlUserBinary,
// pointing at a shell fixture under t.TempDir() (mirroring the fakeSystemctl pattern of
// cmd/daedalus-service): every call appends "$*" to the capture file (one line per
// call), and when "$2"==show it echoes the fixture ActiveState.
// The host's real systemd is never touched -- determinism and isolation in one.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// fakeSystemctlUser installs a fake systemctl and injects it into the package-level
// variable (restored automatically when the test ends).
// showOut is the fixed echo of the `show` subcommand (e.g. "ActiveState=inactive");
// exitCode is the constant exit code (0 = all succeed; non-zero for observation failure
// paths). Returns the capture path.
// `is-enabled` echoes nothing -- equivalent to "the enabled dimension is unobservable"
// (missing unit / no user manager).
func fakeSystemctlUser(t *testing.T, showOut string, exitCode int) string {
	t.Helper()
	return fakeSystemctlUserStates(t, showOut, "", exitCode)
}

// fakeSystemctlUserStates is the variant that also echoes the enabled dimension: when
// enabledOut is non-empty, `is-enabled` echoes that value (real-world values
// enabled|disabled|static|masked|...).
// An empty string = no echo -> the is-enabled observation failure path.
func fakeSystemctlUserStates(t *testing.T, showOut, enabledOut string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "argv.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(capture) + "\n"
	if showOut != "" {
		script += "if [ \"$2\" = show ]; then printf '%s\\n' " + strconv.Quote(showOut) + "; fi\n"
	}
	if enabledOut != "" {
		script += "if [ \"$2\" = is-enabled ]; then printf '%s\\n' " + strconv.Quote(enabledOut) + "; fi\n"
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

// captureCalls reads the capture into a slice of "one argv line per call"; missing file -> nil (never executed).
func captureCalls(t *testing.T, capture string) []string {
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

// unitDirCtx builds a context carrying the --unit-dir override (commands.go injects the same value on the CLI side).
func unitDirCtx(dir string) context.Context {
	return withUnitDir(context.Background(), dir)
}

// mustPropose runs propose, requiring success, and returns the parsed before/after snapshots.
func mustPropose(t *testing.T, ctx context.Context, args string) (serviceSetBefore, serviceSetAfter) {
	t.Helper()
	a := serviceSetAdapter{}
	rawBefore, rawAfter, err := a.Propose(ctx, json.RawMessage(args))
	if err != nil {
		t.Fatalf("propose 意外失败: %v", err)
	}
	var b serviceSetBefore
	if err := json.Unmarshal(rawBefore, &b); err != nil {
		t.Fatalf("before_state 非法 JSON(%v): %s", err, rawBefore)
	}
	var af serviceSetAfter
	if err := json.Unmarshal(rawAfter, &af); err != nil {
		t.Fatalf("after_state 非法 JSON(%v): %s", err, rawAfter)
	}
	return b, af
}

// stepFor assembles a tx.Step that can be fed to Apply/Rollback from the real propose output.
func stepFor(t *testing.T, ctx context.Context, args string) tx.Step {
	t.Helper()
	b, _ := mustPropose(t, ctx, args)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return tx.Step{Adapter: "service.set", Args: json.RawMessage(args), BeforeState: raw}
}

func TestServiceSet_Propose_SnapshotAndArgv(t *testing.T) {
	dir := t.TempDir()
	content := "[Unit]\nDescription=demo\n[Service]\nType=oneshot\nExecStart=/bin/true\n"
	if err := os.WriteFile(filepath.Join(dir, "demo.service"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	capture := fakeSystemctlUserStates(t, "ActiveState=inactive", "disabled", 0)

	before, after := mustPropose(t, unitDirCtx(dir), `{"name":"demo","desired_state":"started"}`)

	if want := filepath.Join(dir, "demo.service"); before.UnitFile != want {
		t.Errorf("unit_file = %q, want %q", before.UnitFile, want)
	}
	if before.FileContent == nil || *before.FileContent != content {
		t.Errorf("file_content 未逐字快照: %+v", before.FileContent)
	}
	if before.ActiveState != "inactive" {
		t.Errorf("active_state = %q, want inactive", before.ActiveState)
	}
	if before.EnabledState != "disabled" {
		t.Errorf("enabled_state = %q, want disabled(回滚目标值必须进快照)", before.EnabledState)
	}
	if after.Unit != "demo.service" || after.DesiredState != "started" || after.Verb != "start" {
		t.Errorf("after_state 不符: %+v", after)
	}
	// argv pinned verbatim: show (running state) -> is-enabled (enabled dimension); both dimensions must enter the snapshot.
	got := captureCalls(t, capture)
	want := []string{
		"--user show demo.service --property=ActiveState",
		"--user is-enabled demo.service",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("capture argv =\n%v\nwant\n%v", got, want)
	}
}

func TestServiceSet_Propose_AbsentFileContentOmitted(t *testing.T) {
	dir := t.TempDir()
	fakeSystemctlUser(t, "ActiveState=inactive", 0)

	// The unit file does not exist yet: the file_content key must be absent altogether (not an empty string).
	raw, _, err := (serviceSetAdapter{}).Propose(unitDirCtx(dir),
		json.RawMessage(`{"name":"ghost","desired_state":"enabled"}`))
	if err != nil {
		t.Fatalf("propose 意外失败: %v", err)
	}
	var b map[string]any
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	if _, ok := b["file_content"]; ok {
		t.Errorf("缺失单元不应带 file_content 键: %s", raw)
	}
	if _, ok := b["enabled_state"]; ok {
		t.Errorf("缺失单元的 enabled 维度观测不到, 不应带 enabled_state 键: %s", raw)
	}
	// Implicit .service suffix: even when name already carries the suffix it must not be appended twice (checked directly on the serialized bytes).
	if strings.Contains(string(raw), "ghost.service.service") {
		t.Errorf("重复追加了 .service 后缀: %s", raw)
	}
}

func TestServiceSet_Propose_EmptyFileIsNotAbsent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "zero.service"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	fakeSystemctlUser(t, "ActiveState=inactive", 0)
	before, _ := mustPropose(t, unitDirCtx(dir), `{"name":"zero","desired_state":"started"}`)
	if before.FileContent == nil || *before.FileContent != "" {
		t.Errorf("空文件应快照为空串而非缺席: %+v", before.FileContent)
	}
}

func TestServiceSet_Apply_VerbMap(t *testing.T) {
	cases := []struct{ desired, verb string }{
		{"started", "start"},
		{"stopped", "stop"},
		{"restarted", "restart"},
		{"enabled", "enable"},
		{"disabled", "disable"},
	}
	for _, tc := range cases {
		t.Run(tc.desired, func(t *testing.T) {
			dir := t.TempDir()
			capture := fakeSystemctlUserStates(t, "ActiveState=inactive", "disabled", 0)
			ctx := unitDirCtx(dir)
			args := `{"name":"demo","desired_state":"` + tc.desired + `"}`
			step := stepFor(t, ctx, args)

			res := serviceSetAdapter{}.Apply(ctx, step)
			if res.Returncode != 0 || res.Error != "" {
				t.Fatalf("apply 结果异常: %+v", res)
			}
			got := captureCalls(t, capture)
			wantLast := "--user " + tc.verb + " demo.service"
			// The first two are the Propose-time observations (show + is-enabled); only the last is apply's verb.
			if len(got) != 3 || got[2] != wantLast {
				t.Errorf("capture = %v, want [show, is-enabled, %q]", got, wantLast)
			}
		})
	}
}

func TestServiceSet_Apply_UnknownDesiredFails(t *testing.T) {
	// propose accepts any desired_state (except reload), and unknown verbs are rejected at apply
	// (apply exit 1 + the reason lands in OpResult).
	dir := t.TempDir()
	capture := fakeSystemctlUser(t, "ActiveState=inactive", 0)
	ctx := unitDirCtx(dir)
	step := stepFor(t, ctx, `{"name":"demo","desired_state":"invalid"}`)
	before := len(captureCalls(t, capture))

	res := serviceSetAdapter{}.Apply(ctx, step)
	if res.Returncode == 0 {
		t.Fatalf("未知 desired_state 必须失败: %+v", res)
	}
	if !strings.Contains(res.Error, "desired_state") {
		t.Errorf("拒绝原因应点名 desired_state: %q", res.Error)
	}
	if len(captureCalls(t, capture)) != before {
		t.Errorf("未知动词绝不执行 systemctl: %v", captureCalls(t, capture))
	}
}
