package main

// policy_set_immutable_test.go -- fail-closed defense line tests for policy.set on
// immutable (bootc) nodes.
//
// Decision rules, two:
//   - bootc node: all three segments (Propose/Apply/Rollback) reject before side
//     effects, with identical rejection strings; even if Apply/Rollback are called
//     directly on a hand-edited journal, they must not modify the policy file;
//   - normal node: zero behavior change (covered by the existing policy_set_test.go /
//     policy_set_cli_test.go).
//
// The bootc decision reuses TestMain and the stubBootcMarker / bootcMarkerFile
// injection seams from package_set_immutable_test.go, with no duplicated fixtures.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// TestPolicySet_Propose_RejectsImmutableNode pins rejection on a bootc node +
// verbatim identical rejection string, and that the rejection happens before
// euid/snapshot/ref resolution (bootc semantics are independent of the caller).
func TestPolicySet_Propose_RejectsImmutableNode(t *testing.T) {
	stubBootcMarker(t, bootcMarkerFile(t))

	policyFilePath = filepath.Join(t.TempDir(), "policy.toml")
	t.Cleanup(func() { policyFilePath = "/opt/daedalus/shared/policy.toml" })

	_, _, err := policySetAdapter{}.Propose(context.Background(),
		json.RawMessage(`{"name":"system-policy","desired_state":"absent"}`))
	if err == nil {
		t.Fatal("immutable(bootc)节点上的 Propose 必须被拒")
	}
	if err.Error() != policyImmutableNodeRejectMsg {
		t.Errorf("拒绝串 = %q, want %q", err.Error(), policyImmutableNodeRejectMsg)
	}
}

// TestPolicySet_Apply_RejectsImmutableNodeBeforeWrite pins Apply-side defense in depth:
// a hand-edited journal bypassing Propose must still not write to disk (rejection string
// identical to Propose), and the target file's content is byte-for-byte unchanged.
func TestPolicySet_Apply_RejectsImmutableNodeBeforeWrite(t *testing.T) {
	stubBootcMarker(t, bootcMarkerFile(t))

	targetPath := filepath.Join(t.TempDir(), "policy.toml")
	original := []byte("enabled_kinds = [\"service\"]\n")
	if err := os.WriteFile(targetPath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	policyFilePath = targetPath
	t.Cleanup(func() { policyFilePath = "/opt/daedalus/shared/policy.toml" })

	res := (policySetAdapter{}).Apply(context.Background(),
		tx.Step{Adapter: "policy.set", Index: 0,
			Args: json.RawMessage(`{"name":"system-policy","desired_state":"absent"}`)})
	if res.Returncode == 0 {
		t.Fatal("immutable(bootc)节点上的 Apply 必须被拒")
	}
	if res.Error != policyImmutableNodeRejectMsg {
		t.Errorf("拒绝串 = %q, want %q", res.Error, policyImmutableNodeRejectMsg)
	}
	after, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("读取目标文件失败: %v", err)
	}
	if !bytes.Equal(after, original) {
		t.Errorf("Apply 被拒后文件内容被改动: got %q want %q", after, original)
	}
}

// TestPolicySet_Rollback_RejectsImmutableNodeBeforeWrite pins the Rollback side: even
// with a complete before_state, an immutable node must reject before writing back, and
// the file is unchanged.
func TestPolicySet_Rollback_RejectsImmutableNodeBeforeWrite(t *testing.T) {
	stubBootcMarker(t, bootcMarkerFile(t))

	targetPath := filepath.Join(t.TempDir(), "policy.toml")
	original := []byte("# daedalus:disabled\n")
	if err := os.WriteFile(targetPath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	policyFilePath = targetPath
	t.Cleanup(func() { policyFilePath = "/opt/daedalus/shared/policy.toml" })

	before, err := json.Marshal(policySetBefore{
		PolicyPath:      targetPath,
		PreviousContent: "enabled_kinds = [\"service\"]\n",
		PreviousSha256:  "deadbeef",
	})
	if err != nil {
		t.Fatal(err)
	}

	res := (policySetAdapter{}).Rollback(context.Background(),
		tx.Step{Adapter: "policy.set", Index: 0,
			Args:        json.RawMessage(`{"name":"system-policy","desired_state":"absent"}`),
			BeforeState: before})
	if res.Returncode == 0 {
		t.Fatal("immutable(bootc)节点上的 Rollback 必须被拒")
	}
	if res.Error != policyImmutableNodeRejectMsg {
		t.Errorf("拒绝串 = %q, want %q", res.Error, policyImmutableNodeRejectMsg)
	}
	after, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("读取目标文件失败: %v", err)
	}
	if !bytes.Equal(after, original) {
		t.Errorf("Rollback 被拒后文件内容被改动: got %q want %q", after, original)
	}
}
