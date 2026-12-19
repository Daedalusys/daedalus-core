package main

// package_set_immutable_test.go -- fail-closed defense line tests for package.set on
// immutable (bootc) nodes.
//
// Decision rules, two:
//   - bootc node: Propose rejects immediately, with **zero rpm queries / zero dnf
//     processes** (the rejection must precede any side effect, otherwise "clean
//     rejection" is only an illusion after the side effect);
//   - normal node: zero behavior change (queries rpm and produces the dual snapshot as
//     before).
//
// The bootc decision goes through the bootcMarkerPath injection seam (mirroring the
// podmanExecutable contract), so this test suite can pin bootc semantics on an
// ordinary host without a real ostree deployment.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// TestMain uniformly points the bootc probe seam at a path that cannot exist: if the
// host happens to be an ostree deployment, a real marker file would make the new guard
// reject every existing Propose/Apply case.
// Cases needing bootc semantics override it themselves (see stubBootcMarker).
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "daedalus-tx-bootc-marker-")
	if err != nil {
		panic("无法创建 bootc 标记夹具目录: " + err.Error())
	}
	bootcMarkerPath = filepath.Join(dir, "ostree-booted")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// stubBootcMarker overrides the bootc probe path (the consumer of the injection contract).
func stubBootcMarker(t *testing.T, path string) {
	t.Helper()
	orig := bootcMarkerPath
	t.Cleanup(func() { bootcMarkerPath = orig })
	bootcMarkerPath = path
}

// bootcMarkerFile creates a real existing bootc marker file and returns its path.
func bootcMarkerFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ostree-booted")
	if err := os.WriteFile(p, []byte("1"), 0o644); err != nil {
		t.Fatalf("写 bootc 标记失败: %v", err)
	}
	return p
}

// TestPackageSet_Propose_RejectsImmutableNode pins that Propose is rejected on a bootc
// node + the rejection string matches verbatim + zero rpm query calls (rejection
// precedes any query side effect).
func TestPackageSet_Propose_RejectsImmutableNode(t *testing.T) {
	stubBootcMarker(t, bootcMarkerFile(t))
	rpmCalls := 0
	stubRpmQuery(t, func(context.Context, string) (bool, string, error) {
		rpmCalls++
		return true, "2.4.1-1.fc40", nil
	})

	_, _, err := packageSetAdapter{}.Propose(context.Background(),
		json.RawMessage(`{"name":"htop","desired_state":"present"}`))
	if err == nil {
		t.Fatal("immutable(bootc)节点上的 Propose 必须被拒")
	}
	if err.Error() != immutableNodeRejectMsg {
		t.Errorf("拒绝串 = %q, want %q", err.Error(), immutableNodeRejectMsg)
	}
	if rpmCalls != 0 {
		t.Errorf("拒绝必须发生在 rpm 查询之前(rpm 查询次数 = %d, want 0)", rpmCalls)
	}
}

// TestPackageSet_Propose_NormalNodeUnchanged pins zero behavior change on a normal node:
// it still issues one rpm query and produces the dual snapshot (the new guard must not
// hit non-bootc nodes).
func TestPackageSet_Propose_NormalNodeUnchanged(t *testing.T) {
	stubBootcMarker(t, filepath.Join(t.TempDir(), "no-such-marker"))
	rpmCalls := 0
	stubRpmQuery(t, func(_ context.Context, name string) (bool, string, error) {
		rpmCalls++
		if name != "htop" {
			t.Errorf("查询的包名 = %q, want %q", name, "htop")
		}
		return true, "2.4.1-1.fc40", nil
	})

	before, after, err := packageSetAdapter{}.Propose(context.Background(),
		json.RawMessage(`{"name":"htop","desired_state":"present"}`))
	if err != nil {
		t.Fatalf("普通节点上的 Propose 不应失败: %v", err)
	}
	if rpmCalls != 1 {
		t.Errorf("rpm 查询调用次数 = %d, want 1", rpmCalls)
	}
	if len(before) == 0 || len(after) == 0 {
		t.Errorf("双快照不得为空: before=%s after=%s", before, after)
	}
}

// TestPackageSet_Apply_RejectsImmutableNodeBeforeDnf pins Apply-side defense in depth:
// a hand-edited journal bypassing Propose must still not let dnf run (rejection string
// identical to Propose).
func TestPackageSet_Apply_RejectsImmutableNodeBeforeDnf(t *testing.T) {
	stubBootcMarker(t, bootcMarkerFile(t))
	dnfCalls := 0
	orig := dnfExecFn
	t.Cleanup(func() { dnfExecFn = orig })
	dnfExecFn = func(context.Context, ...string) tx.OpResult {
		dnfCalls++
		return tx.OpResult{}
	}
	origEuid := geteuid
	t.Cleanup(func() { geteuid = origEuid })
	geteuid = func() int { return 0 }

	res := (packageSetAdapter{}).Apply(withTxID(context.Background(), "0123456789abcdef"),
		tx.Step{Adapter: "package.set", Index: 0,
			Args: json.RawMessage(`{"name":"htop","desired_state":"present"}`)})
	if res.Returncode == 0 {
		t.Fatal("immutable(bootc)节点上的 Apply 必须被拒")
	}
	if res.Error != immutableNodeRejectMsg {
		t.Errorf("拒绝串 = %q, want %q", res.Error, immutableNodeRejectMsg)
	}
	if dnfCalls != 0 {
		t.Errorf("拒绝必须发生在 dnf 之前(dnf 调用次数 = %d, want 0)", dnfCalls)
	}
}
