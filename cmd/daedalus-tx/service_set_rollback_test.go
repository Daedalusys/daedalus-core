package main

// service_set_rollback_test.go -- tests for the service.set rollback surface:
// derivation of restore verbs, drift restore + daemon-reload-before-verb ordering,
// zero writes when there is no drift, and a direct test of the restoreUnitFile kernel.
// Fixture mechanics are described in the service_set_test.go header comment.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// TestServiceSet_Rollback_InverseVerbFromPriorState pins "restore to the pre-transaction
// ActiveState":
// before=active -> start; before=inactive -> stop; other states -> no verb (best-effort
// restore, recording the reason).
// Restore semantics (rather than inverting the verb) are explained in the service_set.go header.
func TestServiceSet_Rollback_InverseVerbFromPriorState(t *testing.T) {
	cases := []struct {
		prior  string
		wants  []string
		skipIt bool
	}{
		{prior: "active", wants: []string{"--user start demo.service"}},
		{prior: "inactive", wants: []string{"--user stop demo.service"}},
		{prior: "activating", wants: nil, skipIt: true},
	}
	for _, tc := range cases {
		t.Run(tc.prior, func(t *testing.T) {
			dir := t.TempDir()
			capture := fakeSystemctlUserStates(t, "ActiveState="+tc.prior, "static", 0)
			ctx := unitDirCtx(dir)
			step := stepFor(t, ctx, `{"name":"demo","desired_state":"restarted"}`)

			res := serviceSetAdapter{}.Rollback(ctx, step)
			if res.Returncode != 0 || res.Error != "" {
				t.Fatalf("rollback 结果异常: %+v", res)
			}
			got := captureCalls(t, capture)
			// The first two rows are the Propose-time observations (show + is-enabled); what follows are the rollback verbs (if any).
			rest := got
			if len(rest) >= 2 {
				rest = rest[2:]
			}
			if strings.Join(rest, "\n") != strings.Join(tc.wants, "\n") {
				t.Errorf("回滚 argv = %v, want %v", rest, tc.wants)
			}
			if tc.skipIt && !strings.Contains(res.Stdout, "activating") {
				t.Errorf("跳过动词时 OpResult 应记录原因: %q", res.Stdout)
			}
		})
	}
}

// TestServiceSet_Rollback_DriftRestoreReloadBeforeVerb pins drift restore and reload
// ordering together:
// the unit file is modified outside the transaction (content drift) -> rollback must
// restore the snapshot content, and `systemctl --user daemon-reload` runs exactly after
// the restore write and before the inverse verb, recorded in OpResult.
func TestServiceSet_Rollback_DriftRestoreReloadBeforeVerb(t *testing.T) {
	dir := t.TempDir()
	unitPath := filepath.Join(dir, "demo.service")
	orig := "[Unit]\nDescription=original\n"
	drifted := "[Unit]\nDescription=hand-edited-drift\n"
	if err := os.WriteFile(unitPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	capture := fakeSystemctlUserStates(t, "ActiveState=active", "static", 0)
	ctx := unitDirCtx(dir)
	step := stepFor(t, ctx, `{"name":"demo","desired_state":"stopped"}`)

	// Simulate a change "outside the adapter": the unit content drifts after apply.
	if err := os.WriteFile(unitPath, []byte(drifted), 0o644); err != nil {
		t.Fatal(err)
	}

	res := serviceSetAdapter{}.Rollback(ctx, step)
	if res.Returncode != 0 || res.Error != "" {
		t.Fatalf("回滚异常: %+v", res)
	}
	got := captureCalls(t, capture)
	want := []string{
		"--user show demo.service --property=ActiveState",
		"--user is-enabled demo.service",
		"--user daemon-reload",
		"--user start demo.service", // before=active -> restore start
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("argv 序列(含 daemon-reload-before-verb) =\n%v\nwant\n%v", got, want)
	}
	if !strings.Contains(res.Stdout, "daemon-reload") {
		t.Errorf("daemon-reload 已执行但没记入 OpResult: %q", res.Stdout)
	}
	data, err := os.ReadFile(unitPath)
	if err != nil || string(data) != orig {
		t.Errorf("单元内容未恢复: %q err=%v", data, err)
	}
}

// TestServiceSet_Rollback_NoDriftNoWrite pins that "v1 lifecycle operations never modify
// files -> a normal rollback performs neither a write nor a daemon-reload".
func TestServiceSet_Rollback_NoDriftNoWrite(t *testing.T) {
	dir := t.TempDir()
	content := "[Service]\nExecStart=/bin/true\n"
	unitPath := filepath.Join(dir, "demo.service")
	if err := os.WriteFile(unitPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	capture := fakeSystemctlUserStates(t, "ActiveState=inactive", "static", 0)
	ctx := unitDirCtx(dir)
	step := stepFor(t, ctx, `{"name":"demo","desired_state":"started"}`)

	res := serviceSetAdapter{}.Rollback(ctx, step)
	if res.Returncode != 0 || res.Error != "" {
		t.Fatalf("回滚异常: %+v", res)
	}
	got := captureCalls(t, capture)
	want := []string{
		"--user show demo.service --property=ActiveState",
		"--user is-enabled demo.service",
		"--user stop demo.service",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("无漂移时不应有 daemon-reload: %v", got)
	}
	if data, _ := os.ReadFile(unitPath); string(data) != content {
		t.Errorf("无漂移时绝不改文件: %q", data)
	}
}

// TestRestoreUnitFile_Internal tests the restore kernel directly: differs -> write and
// report true; same -> untouched false; file missing -> recreate true (proof the
// mechanism exists; the v1 lifecycle path never triggers it).
func TestRestoreUnitFile_Internal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "u.service")

	// Missing -> create
	wrote, err := restoreUnitFile(path, "AAA\n")
	if err != nil || !wrote {
		t.Fatalf("缺失应重建: wrote=%v err=%v", wrote, err)
	}
	// Same -> untouched
	if wrote, err := restoreUnitFile(path, "AAA\n"); err != nil || wrote {
		t.Fatalf("同内容不应写: wrote=%v err=%v", wrote, err)
	}
	// Different -> overwrite
	if wrote, err := restoreUnitFile(path, "BBB\n"); err != nil || !wrote {
		t.Fatalf("异内容应覆写: wrote=%v err=%v", wrote, err)
	}
	if data, _ := os.ReadFile(path); string(data) != "BBB\n" {
		t.Errorf("覆写内容错误: %q", data)
	}
}

// TestServiceSet_Rollback_EnabledDimensionRestored pins the #195 fix:
// desired_state=enabled/disabled only touches the enabled dimension (enable/disable
// symlinks), so rollback must emit a restore verb based on before.enabled_state. The old
// implementation looked only at active_state -- when the unit was originally inactive,
// rollback emitted stop (a no-op) and the enable symlink stayed in place, yet the
// transaction still reported rolled_back: claiming rollback without actually rolling back.
func TestServiceSet_Rollback_EnabledDimensionRestored(t *testing.T) {
	cases := []struct {
		name       string
		snapshot   string // the Propose-time is-enabled observation value
		desired    string
		wantVerbs  []string // the argv right after [show, is-enabled]
		wantStdout []string
	}{
		{
			name:     "disabled → enabled,回滚必须 disable",
			snapshot: "disabled", desired: "enabled",
			wantVerbs:  []string{"--user disable demo.service", "--user stop demo.service"},
			wantStdout: []string{"[systemctl --user disable demo.service] rc=0"},
		},
		{
			name:     "enabled → disabled,回滚必须 enable",
			snapshot: "enabled", desired: "disabled",
			wantVerbs:  []string{"--user enable demo.service", "--user stop demo.service"},
			wantStdout: []string{"[systemctl --user enable demo.service] rc=0"},
		},
		{
			name:     "static(表外)不发 enabled 动词,但必须记原因",
			snapshot: "static", desired: "enabled",
			wantVerbs:  []string{"--user stop demo.service"},
			wantStdout: []string{`enabled_state="static" 无恢复动词映射`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "demo.service"),
				[]byte("[Unit]\nDescription=demo\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			capture := fakeSystemctlUserStates(t, "ActiveState=inactive", tc.snapshot, 0)
			ctx := unitDirCtx(dir)
			step := stepFor(t, ctx, `{"name":"demo","desired_state":"`+tc.desired+`"}`)

			res := serviceSetAdapter{}.Rollback(ctx, step)
			if res.Returncode != 0 || res.Error != "" {
				t.Fatalf("rollback 结果异常: %+v", res)
			}
			got := captureCalls(t, capture)
			if len(got) < 2 {
				t.Fatalf("抓到的 argv 太少: %v", got)
			}
			if tail := got[2:]; strings.Join(tail, "|") != strings.Join(tc.wantVerbs, "|") {
				t.Errorf("回滚 argv(去掉 propose 期观测) = %v, want %v", tail, tc.wantVerbs)
			}
			for _, want := range tc.wantStdout {
				if !strings.Contains(res.Stdout, want) {
					t.Errorf("OpResult.Stdout 缺 %q: %q", want, res.Stdout)
				}
			}
		})
	}
}

// TestServiceSet_Rollback_LegacyJournalWithoutEnabledState pins backward compatibility:
// transaction logs written before this fix carry no enabled_state key -- rollback must
// not guess a verb out of thin air, but it must record "dimension skipped" in OpResult
// (silently skipping is just another form of false success).
func TestServiceSet_Rollback_LegacyJournalWithoutEnabledState(t *testing.T) {
	dir := t.TempDir()
	unitPath := filepath.Join(dir, "demo.service")
	if err := os.WriteFile(unitPath, []byte("[Unit]\nDescription=demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	capture := fakeSystemctlUser(t, "", 0) // rollback does not observe: read-only snapshot
	ctx := unitDirCtx(dir)
	raw, err := json.Marshal(map[string]any{
		"unit_file":    unitPath,
		"active_state": "inactive",
	})
	if err != nil {
		t.Fatal(err)
	}
	step := tx.Step{
		Adapter:     "service.set",
		Args:        json.RawMessage(`{"name":"demo","desired_state":"enabled"}`),
		BeforeState: raw,
	}

	res := serviceSetAdapter{}.Rollback(ctx, step)
	if res.Returncode != 0 || res.Error != "" {
		t.Fatalf("旧日志回滚应尽力完成: %+v", res)
	}
	got := captureCalls(t, capture)
	want := []string{"--user stop demo.service"} // running dimension only, no enabled verb
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("旧日志回滚 argv = %v, want %v(不得凭空发 enable/disable)", got, want)
	}
	if !strings.Contains(res.Stdout, `enabled_state="" 无恢复动词映射`) {
		t.Errorf("跳过 enabled 维度必须记进 OpResult: %q", res.Stdout)
	}
}
