package main

// policy_set_cli_test.go -- full CLI loop tests for policy.set.
// Through run(argv...) the full begin->propose->apply->rollback->status loop is exercised.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/policy"
)

// setPolicyFilePathForTest temporarily changes the package var policyFilePath to path
// (simulating a manager that moves the target policy.toml into a test directory) and
// restores it when the test ends. The CLI flag is --policy-dir, but the harness's
// run() does not yet forward policy_dir; changing the package var directly is the
// simplest v1 test path.
func setPolicyFilePathForTest(t *testing.T, path string) {
	t.Helper()
	orig := policyFilePath
	policyFilePath = path
	t.Cleanup(func() { policyFilePath = orig })
}

func TestPolicySet_CLI_RoundTrip_Loaded(t *testing.T) {
	euidOverride(t, 0)
	logPath, rc := harness(t)
	dir := t.TempDir()

	// ref + target
	refPath := filepath.Join(dir, "policy.ref.toml")
	targetPath := filepath.Join(dir, "policy.toml")
	origContent := []byte("enabled_kinds = [\"service\"]\n")
	newContent := []byte("enabled_kinds = [\"service\", \"package\"]\n")
	if err := os.WriteFile(refPath, newContent, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetPath, origContent, 0o644); err != nil {
		t.Fatal(err)
	}
	setPolicyFilePathForTest(t, targetPath)

	id := doBegin(t, rc)
	if c, _, e := rc("propose", id, "policy.set",
		`{"name":"system-policy","desired_state":"loaded","content_ref":"policy.ref.toml"}`,
		"--policy-dir", dir); c != exitOK {
		t.Fatalf("propose 退出码 = %d; stderr: %s", c, e)
	}
	if c, out, e := rc("apply", id, "--policy-dir", dir); c != exitOK {
		t.Fatalf("apply 退出码 = %d; stderr: %s out=%s", c, e, out)
	}
	if c, out, e := rc("rollback", id, "--policy-dir", dir); c != exitOK {
		t.Fatalf("rollback 退出码 = %d; stderr: %s out=%s", c, e, out)
	}
	c, statusOut, e := rc("status", id)
	if c != exitOK {
		t.Fatalf("status 退出码 = %d; stderr: %s", c, e)
	}
	st := parseStatus(t, statusOut)
	if st.Status != "rolled_back" {
		t.Fatalf("终态异常: %+v", st)
	}
	// The file is restored by apply + rollback and should equal origContent
	got, _ := os.ReadFile(targetPath)
	if string(got) != string(origContent) {
		t.Errorf("rollback 后文件未恢复, got %q", got)
	}
	// Stamping: begin + apply + rollback = 3 records with the same tx_id
	recs := readAudit(t, logPath)
	if got := inTxCount(recs, id); got != 3 {
		t.Fatalf("in-tx 记录数 = %d, want 3", got)
	}
	mustVerify(t, logPath)
}

func TestPolicySet_CLI_RoundTrip_AbsentReversible(t *testing.T) {
	euidOverride(t, 0)
	logPath, rc := harness(t)
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "policy.toml")
	origContent := []byte("enabled_kinds = [\"service\"]\n")
	if err := os.WriteFile(targetPath, origContent, 0o644); err != nil {
		t.Fatal(err)
	}
	setPolicyFilePathForTest(t, targetPath)

	id := doBegin(t, rc)
	if c, _, e := rc("propose", id, "policy.set",
		`{"name":"system-policy","desired_state":"absent"}`); c != exitOK {
		t.Fatalf("propose 退出码 = %d; stderr: %s", c, e)
	}
	if c, out, e := rc("apply", id); c != exitOK {
		t.Fatalf("apply 退出码 = %d; stderr: %s out=%s", c, e, out)
	}
	// After apply the file should be the sentinel
	got, _ := os.ReadFile(targetPath)
	if string(got) != policy.DisabledSentinel {
		t.Fatalf("absent apply 后文件应为 sentinel, got %q", got)
	}
	// rollback
	if c, out, e := rc("rollback", id); c != exitOK {
		t.Fatalf("rollback 退出码 = %d; stderr: %s out=%s", c, e, out)
	}
	got, _ = os.ReadFile(targetPath)
	if string(got) != string(origContent) {
		t.Errorf("absent rollback 应恢复原内容(kill switch 可逆), got %q", got)
	}
	// Chain + stamping
	recs := readAudit(t, logPath)
	if got := inTxCount(recs, id); got != 3 {
		t.Fatalf("in-tx 记录数 = %d, want 3", got)
	}
	mustVerify(t, logPath)
}

func TestPolicySet_CLI_RejectsEuidNonZero(t *testing.T) {
	euidOverride(t, 1000)
	_, rc := harness(t)
	id := doBegin(t, rc)
	c, out, _ := rc("propose", id, "policy.set",
		`{"name":"system-policy","desired_state":"absent"}`)
	if c != exitRuntime {
		t.Fatalf("propose(euid!=0) 应 exit1, got %d out=%s", c, out)
	}
	if !strings.Contains(out, "requires root") {
		t.Errorf("error JSON 应点名 root, got %s", out)
	}
}
