package fleet

// This file pins the node registry's read/write semantics: one Node per line in
// <fleet root>/nodes.jsonl, same-node_id overwrite, list sorted stably by
// node_id, unknown node is not an error, and a relative root fails closed.
// The root is always isolated via DAEDALUS_FLEET_DIR to t.TempDir().

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/dirs"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// testNode builds a fully populated node (varying only node_id).
func testNode(nodeID string) Node {
	return Node{
		NodeID:           nodeID,
		AgentID:          "agent-" + nodeID,
		Kind:             objectmodel.MachineKindAgent,
		Addr:             "10.0.0.5:9443",
		Distro:           "ubuntu",
		DistroVersion:    "24.04",
		Kernel:           "6.8.0-45-generic",
		Arch:             "amd64",
		Hostname:         "host-" + nodeID,
		AgentVersion:     "0.2.1",
		SnapshotCap:      "SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME",
		SupportLevel:     objectmodel.SupportLevelSupported,
		CertFingerprint:  "sha256:" + nodeID,
		RegisteredAtUnix: 1700000000,
		LastSeenUnix:     1700000001,
	}
}

// TestRegistry_PutGetRoundTrip proves all fields read back unchanged after writing.
func TestRegistry_PutGetRoundTrip(t *testing.T) {
	t.Setenv(FleetDirEnv, t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	want := testNode("n1")
	if err := r.Put(want); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, ok, err := r.Get("n1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !ok {
		t.Fatal("刚写入的节点应可查到")
	}
	if got != want {
		t.Errorf("round-trip 不一致:\n got %+v\nwant %+v", got, want)
	}
}

// TestRegistry_PutReplacesSameNodeID proves a second Put with the same node_id
// wins and only one line remains in the file (overwrite, not append).
func TestRegistry_PutReplacesSameNodeID(t *testing.T) {
	root := t.TempDir()
	t.Setenv(FleetDirEnv, root)
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	first := testNode("n1")
	if err := r.Put(first); err != nil {
		t.Fatalf("首次 Put: %v", err)
	}
	second := testNode("n1")
	second.Hostname = "host-n1-replaced"
	second.SupportLevel = objectmodel.SupportLevelExperimental
	if err := r.Put(second); err != nil {
		t.Fatalf("二次 Put: %v", err)
	}

	got, ok, err := r.Get("n1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !ok {
		t.Fatal("节点应仍存在")
	}
	if got != second {
		t.Errorf("二次 Put 未覆盖:\n got %+v\nwant %+v", got, second)
	}

	raw, err := os.ReadFile(filepath.Join(root, "nodes.jsonl"))
	if err != nil {
		t.Fatalf("读注册表: %v", err)
	}
	if lines := nonEmptyLines(string(raw)); lines != 1 {
		t.Errorf("注册表行数 = %d, want 1(同 node_id 必须覆盖)", lines)
	}
}

// TestRegistry_ListStableOrder proves List sorts by node_id ascending regardless of write order.
func TestRegistry_ListStableOrder(t *testing.T) {
	t.Setenv(FleetDirEnv, t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	for _, id := range []string{"n3", "n1", "n2"} {
		if err := r.Put(testNode(id)); err != nil {
			t.Fatalf("Put %s: %v", id, err)
		}
	}
	list, err := r.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := make([]string, 0, len(list))
	for _, n := range list {
		got = append(got, n.NodeID)
	}
	want := []string{"n1", "n2", "n3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("List 顺序 = %v, want %v", got, want)
	}
}

// TestRegistry_GetUnknownNode proves an unknown node_id is "not found" rather
// than an error (callers distinguish via ok, not err).
func TestRegistry_GetUnknownNode(t *testing.T) {
	t.Setenv(FleetDirEnv, t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	_, ok, err := r.Get("nope")
	if err != nil {
		t.Fatalf("未知节点不得报错, got %v", err)
	}
	if ok {
		t.Fatal("未知节点 ok 必须为 false")
	}
}

// TestRegistry_RejectsRelativeFleetDir proves a relative fleet root fails closed
// and the error is identifiable via errors.Is (matching dirs' sentinel convention).
func TestRegistry_RejectsRelativeFleetDir(t *testing.T) {
	t.Setenv(FleetDirEnv, "relative/fleet")
	_, err := OpenRegistry()
	if !errors.Is(err, dirs.ErrEnvNotAbsolute) {
		t.Fatalf("相对根目录应报 ErrEnvNotAbsolute, got %v", err)
	}
}

// nonEmptyLines counts non-empty lines (registry writes produce none; this is only for robustness).
func nonEmptyLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
