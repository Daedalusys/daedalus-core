package main

// service_set_gated_test.go -- end-to-end gated test of service.set against the real
// systemd user manager (the Go form of the positive path). Gating protocol: probe
// `systemctl --user show-environment` through the injection seam systemctlUserBinary,
// skipping with t.Skip("no user manager") on failure -- always green on CI without a
// user session (headless runner).
// When it passes, a disposable oneshot fixture is written into the real
// ~/.config/systemd/user and the full CLI loop runs begin->propose(started)->apply->
// observe active->rollback->observe back to inactive->status; t.Cleanup forces stop +
// removes the fixture + daemon-reload.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// showActiveState reads a unit's ActiveState with the real systemctl (for the gated test only).
func showActiveState(t *testing.T, unit string) string {
	t.Helper()
	data, err := exec.Command(systemctlUserBinary, "--user", "show", unit, "--property=ActiveState").Output()
	if err != nil {
		t.Fatalf("真实 systemctl show 失败: %v", err)
	}
	return strings.TrimPrefix(strings.TrimSpace(string(data)), "ActiveState=")
}

// TestServiceSet_Gated_UserManagerRoundtrip is the Go form of the positive path:
// first probe `systemctl --user show-environment` through the injection seam, t.Skip on
// failure -- always green on CI without a user session. When it passes, a disposable
// fixture unit goes into the real ~/.config/systemd/user, then
// begin->propose(started)->apply->(observe active)->rollback->(observe back to inactive),
// with t.Cleanup responsible for stop + fixture removal + daemon-reload.
func TestServiceSet_Gated_UserManagerRoundtrip(t *testing.T) {
	if err := exec.Command(systemctlUserBinary, "--user", "show-environment").Run(); err != nil {
		t.Skip("no user manager")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("无 $HOME: %v", err)
	}
	userDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Skipf("无法建用户单元目录: %v", err)
	}
	var rb [4]byte
	if _, err := rand.Read(rb[:]); err != nil {
		t.Skipf("无熵源: %v", err)
	}
	name := "daedalus-tx-gated-" + hex.EncodeToString(rb[:])
	unit := name + ".service"
	path := filepath.Join(userDir, unit)
	fixture := "[Unit]\nDescription=daedalus-tx gated fixture\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/true\n"
	if err := os.WriteFile(path, []byte(fixture), 0o644); err != nil {
		t.Fatalf("写 fixture 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = exec.Command(systemctlUserBinary, "--user", "stop", unit).Run()
		_ = os.Remove(path)
		_ = exec.Command(systemctlUserBinary, "--user", "daemon-reload").Run()
	})
	if out, err := exec.Command(systemctlUserBinary, "--user", "daemon-reload").CombinedOutput(); err != nil {
		t.Fatalf("daemon-reload 失败: %v(%s)", err, out)
	}

	logPath, rc := harness(t)
	id := doBegin(t, rc)
	args := fmt.Sprintf(`{"name":%q,"desired_state":"started"}`, name)
	if c, out, e := rc("propose", id, "service.set", args); c != exitOK {
		t.Fatalf("真实 propose 失败: %d %s %s", c, out, e)
	}
	if got := showActiveState(t, unit); got != "inactive" {
		t.Fatalf("前置状态应为 inactive, 实得 %q", got)
	}
	if c, out, e := rc("apply", id); c != exitOK {
		t.Fatalf("真实 apply 失败: %d %s %s", c, out, e)
	}
	if got := showActiveState(t, unit); got != "active" {
		t.Fatalf("apply 后 ActiveState 应变 active, 实得 %q", got)
	}
	if c, out, e := rc("rollback", id); c != exitOK {
		t.Fatalf("真实 rollback 失败: %d %s %s", c, out, e)
	}
	if got := showActiveState(t, unit); got != "inactive" {
		t.Fatalf("rollback 应恢复到 inactive, 实得 %q", got)
	}
	if c, so, _ := rc("status", id); c != exitOK || parseStatus(t, so).Status != "rolled_back" {
		t.Fatalf("status 终态异常: %d %s", c, so)
	}
	if got := inTxCount(readAudit(t, logPath), id); got != 3 {
		t.Fatalf("in-tx 记录数 = %d, want 3", got)
	}
	mustVerify(t, logPath)
}
