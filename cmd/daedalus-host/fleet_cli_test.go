package main

// Shared fixtures for control-plane subcommand (plan / node) tests: fleet root
// and policy isolation, Plan JSON fixtures, run record persistence, stdout JSON parsing.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// setupFleetCLI isolates the control plane's two roots: DAEDALUS_FLEET_DIR points
// to a temp dir; policy uses the development fallback (independent of whether the dev
// machine has a production policy.toml); mTLS credential env vars are cleared so
// dispatch fails before connecting -- tests never touch the real network.
func setupFleetCLI(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("DAEDALUS_FLEET_DIR", root)
	t.Setenv("DAEDALUS_POLICY_MODE", "development")
	t.Setenv("DAEDALUS_POLICY_PATH", "")
	t.Setenv(fleet.EnvClientCert, "")
	t.Setenv(fleet.EnvClientKey, "")
	t.Setenv(fleet.EnvCA, "")
	return root
}

// testMachine builds one target machine.
func testMachine(nodeID string) objectmodel.Machine {
	return objectmodel.Machine{
		MachineID:    nodeID,
		Kind:         objectmodel.MachineKindAgent,
		SupportLevel: objectmodel.SupportLevelSupported,
	}
}

// testNodeRow builds one node membership row.
func testNodeRow(nodeID string, level objectmodel.SupportLevel) fleet.Node {
	return fleet.Node{
		NodeID:           nodeID,
		AgentID:          "agent-" + nodeID,
		Kind:             objectmodel.MachineKindAgent,
		Addr:             "10.0.0.11:9443",
		Distro:           "ubuntu",
		DistroVersion:    "24.04",
		SnapshotCap:      "SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME",
		SupportLevel:     level,
		RegisteredAtUnix: 1700000000,
		LastSeenUnix:     1700000000,
	}
}

// lowIntent is an intent judged low-risk by the decision table (package.set + non-kernel package).
func lowIntent() objectmodel.Intent {
	return objectmodel.Intent{
		Kind:      objectmodel.KindPackage,
		Target:    "nginx",
		RiskClass: objectmodel.RiskClassLow,
	}
}

// testPlan builds a Plan that passes Validate.
func testPlan(t *testing.T, planID string, machines []objectmodel.Machine, intents []objectmodel.Intent, size int) objectmodel.Plan {
	t.Helper()
	plan := objectmodel.Plan{
		ID:       planID,
		Intents:  intents,
		Machines: machines,
		Batching: objectmodel.Batching{Strategy: objectmodel.BatchingCount, Size: size},
		BlastRadius: objectmodel.BlastRadius{
			Count:       len(machines),
			MaxRisk:     objectmodel.Plan{Intents: intents}.MaxRisk(),
			MaxDowntime: 30 * time.Second,
		},
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("夹具 Plan 不合法: %v", err)
	}
	return plan
}

// writeTempFile writes a temp file and returns its path.
func writeTempFile(t *testing.T, name string, body []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// planFile serializes the Plan to a temp file and returns its path.
func planFile(t *testing.T, plan objectmodel.Plan) string {
	t.Helper()
	b, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return writeTempFile(t, "plan.json", b)
}

// seedNode writes one node row into the fleet root.
func seedNode(t *testing.T, node fleet.Node) {
	t.Helper()
	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	if err := reg.Put(node); err != nil {
		t.Fatalf("Put %s: %v", node.NodeID, err)
	}
}

// seedPlanRecord appends one run record line in the plans.jsonl wire shape.
func seedPlanRecord(t *testing.T, root string, rec planRecord) {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(root, planRecordFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

// decodePlanStatus parses the single-line JSON from stdout.
func decodePlanStatus(t *testing.T, out string) planStatusOutput {
	t.Helper()
	var got planStatusOutput
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &got); err != nil {
		t.Fatalf("stdout 不是合法 JSON(%v): %s", err, out)
	}
	return got
}
