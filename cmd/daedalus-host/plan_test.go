package main

// Tests for the plan subcommand: submit input validation and persistence, status
// stdout contract (empty sets are [], local recovery commands when dirty), advance
// human-in-the-loop recovery semantics and usage gates.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// TestPlanSubmit_ReadsJSONFile proves submit reads file -> validates -> executes ->
// persists -> prints status. The test env has no reachable agent, so dispatch must
// fail and status is dirty -- that is exactly the bucketing being asserted.
func TestPlanSubmit_ReadsJSONFile(t *testing.T) {
	root := setupFleetCLI(t)
	seedNode(t, testNodeRow("n1", objectmodel.SupportLevelSupported))
	plan := testPlan(t, "p-1", []objectmodel.Machine{testMachine("n1")}, []objectmodel.Intent{lowIntent()}, 1)

	code, out, errOut := runCapture(t, "plan", "submit", planFile(t, plan))
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
	}
	got := decodePlanStatus(t, out)
	if got.PlanID != "p-1" {
		t.Errorf("plan_id = %q, want p-1", got.PlanID)
	}
	if got.MaxRisk != string(objectmodel.RiskClassLow) {
		t.Errorf("max_risk = %q, want low", got.MaxRisk)
	}
	if got.Status != string(objectmodel.PlanStatusDirty) {
		t.Errorf("status = %q, want dirty(无可连 agent,下发必然失败)", got.Status)
	}
	if len(got.Results) != 1 {
		t.Fatalf("results 数 = %d, want 1", len(got.Results))
	}
	if got.Results[0].IntentID != "p-1/n1/0" {
		t.Errorf("intent_id = %q, want p-1/n1/0", got.Results[0].IntentID)
	}
	if _, found, err := lastPlanRecord(root, "p-1"); err != nil || !found {
		t.Errorf("运行记录未落盘: found=%v err=%v", found, err)
	}
}

// TestPlanSubmit_RejectsMissingFile proves a missing file is a usage error (2) and names the path.
func TestPlanSubmit_RejectsMissingFile(t *testing.T) {
	setupFleetCLI(t)
	missing := filepath.Join(t.TempDir(), "nope.json")
	code, _, errOut := runCapture(t, "plan", "submit", missing)
	if code != exitUsage {
		t.Errorf("退出码 = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errOut, "nope.json") {
		t.Errorf("stderr 应点名路径: %s", errOut)
	}
}

// TestPlanSubmit_RejectsInvalidPlan proves Plan.Validate errors pass through verbatim as a usage error.
func TestPlanSubmit_RejectsInvalidPlan(t *testing.T) {
	setupFleetCLI(t)
	// max_risk declares low, but the intent is high: violates Plan's equality.
	body := []byte(`{"id":"p-2","intents":[{"kind":"package","target":"nginx","risk_class":"high"}],` +
		`"machines":[{"machine_id":"n1","kind":"agent","support_level":"supported"}],` +
		`"batching":{"strategy":"count","size":1},"blast_radius":{"count":1,"max_risk":"low"}}`)
	code, _, errOut := runCapture(t, "plan", "submit", writeTempFile(t, "bad.json", body))
	if code != exitUsage {
		t.Errorf("退出码 = %d, want %d(stderr=%s)", code, exitUsage, errOut)
	}
	if !strings.Contains(errOut, "blast_radius.max_risk") {
		t.Errorf("报错应原样透出 Validate 的字段名: %s", errOut)
	}
}

// TestPlanStatus_UnknownID proves an unknown plan-id is a runtime failure (1), not a usage error (2).
func TestPlanStatus_UnknownID(t *testing.T) {
	setupFleetCLI(t)
	code, _, errOut := runCapture(t, "plan", "status", "no-such-plan")
	if code != exitRuntime {
		t.Errorf("退出码 = %d, want %d", code, exitRuntime)
	}
	if !strings.Contains(errOut, "no-such-plan") {
		t.Errorf("stderr 应点名 plan-id: %s", errOut)
	}
}

// TestPlanStatus_RendersEmptyArraysNotNull pins that batches / results / recovery must
// be [] rather than null when empty (downstream jq and shell scripts consume arrays).
func TestPlanStatus_RendersEmptyArraysNotNull(t *testing.T) {
	root := setupFleetCLI(t)
	plan := testPlan(t, "p-3", []objectmodel.Machine{testMachine("n1")}, []objectmodel.Intent{lowIntent()}, 1)
	seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
		PlanID: "p-3", Status: string(objectmodel.PlanStatusComplete), MaxRisk: string(objectmodel.RiskClassLow),
	}})

	code, out, errOut := runCapture(t, "plan", "status", "p-3")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
	}
	for _, want := range []string{`"batches":[]`, `"results":[]`, `"recovery":[]`} {
		if !strings.Contains(out, want) {
			t.Errorf("空集必须是 %s, got %s", want, out)
		}
	}
}

// TestPlanStatus_RendersRecoveryCommandsOnDirty proves that when dirty with landed
// successful nodes, each such node gets a **local** recovery command; non-dirty is always empty.
func TestPlanStatus_RendersRecoveryCommandsOnDirty(t *testing.T) {
	results := []planResult{
		{NodeID: "n1", IntentID: "p-4/n1/0", Outcome: "success", Result: "success", TxID: "tx-abc"},
		{NodeID: "n2", IntentID: "p-4/n2/0", Outcome: "persistent", Result: "persistent_failure", Message: "boom"},
	}
	cases := []struct {
		status   objectmodel.PlanStatus
		wantReco int
	}{
		{objectmodel.PlanStatusDirty, 1},
		{objectmodel.PlanStatusComplete, 0},
		{objectmodel.PlanStatusPaused, 0},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			root := setupFleetCLI(t)
			plan := testPlan(t, "p-4", []objectmodel.Machine{testMachine("n1"), testMachine("n2")},
				[]objectmodel.Intent{lowIntent()}, 1)
			seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
				PlanID: "p-4", Status: string(tc.status), MaxRisk: string(objectmodel.RiskClassLow),
				Results: results,
			}})

			code, out, errOut := runCapture(t, "plan", "status", "p-4")
			if code != exitOK {
				t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
			}
			got := decodePlanStatus(t, out)
			if len(got.Recovery) != tc.wantReco {
				t.Fatalf("recovery 数 = %d, want %d(%+v)", len(got.Recovery), tc.wantReco, got.Recovery)
			}
			if tc.wantReco == 1 {
				if got.Recovery[0].NodeID != "n1" || got.Recovery[0].TxID != "tx-abc" {
					t.Errorf("恢复线索应指向成功落地的 n1/tx-abc: %+v", got.Recovery[0])
				}
				if got.Recovery[0].Command != "daedalus-tx rollback tx-abc" {
					t.Errorf("command = %q, want 逐字的本地命令", got.Recovery[0].Command)
				}
			}
		})
	}
}

// TestPlanStatus_ResultsCarryNodeKind proves node_kind / intent_kind in the run record
// pass through to the stdout contract: recovery hints are derived fields recomputed on
// read, so node shape must be readable from the record.
func TestPlanStatus_ResultsCarryNodeKind(t *testing.T) {
	root := setupFleetCLI(t)
	plan := testPlan(t, "p-5", []objectmodel.Machine{testMachine("n1")}, []objectmodel.Intent{lowIntent()}, 1)
	seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
		PlanID: "p-5", Status: string(objectmodel.PlanStatusDirty), MaxRisk: string(objectmodel.RiskClassLow),
		Results: []planResult{{NodeID: "n1", IntentID: "p-5/n1/0", Outcome: "success", Result: "success", TxID: "tx-1", NodeKind: "agent", IntentKind: "package"}},
	}})
	code, out, errOut := runCapture(t, "plan", "status", "p-5")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
	}
	for _, want := range []string{`"node_kind":"agent"`, `"intent_kind":"package"`} {
		if !strings.Contains(out, want) {
			t.Errorf("输出应含 %s, got %s", want, out)
		}
	}
}

// TestRecoveryFor_AgentNodeDoesNotOfferAtomicCommand pins that recovery instructions
// are generated by the control plane and must respect node shape. An agent node has no
// daedalus-tx at all, so giving it that command points at a nonexistent executable.
func TestRecoveryFor_AgentNodeDoesNotOfferAtomicCommand(t *testing.T) {
	results := []planResult{
		{NodeID: "n1", IntentID: "p-6/n1/0", Outcome: "success", Result: "success", TxID: "tx-abc", NodeKind: "agent", IntentKind: "package"},
	}
	got := recoveryFor(string(objectmodel.PlanStatusDirty), results)
	if len(got) != 1 {
		t.Fatalf("recovery 数 = %d, want 1", len(got))
	}
	if strings.Contains(got[0].Command, "daedalus-tx") {
		t.Errorf("agent 节点不应给出 daedalus-tx 命令: %q", got[0].Command)
	}
	if !strings.Contains(got[0].Command, "包管理器") {
		t.Errorf("package 的恢复线索应指向包管理器: %q", got[0].Command)
	}
}

// TestRecoveryFor_AgentNodeCluesPerIntentKind pins the four agent-node clue kinds:
// package / service give manual actions, file explains the snapshot kept before apply,
// and out-of-table kinds explicitly say there is no automatic restore (no pretending).
func TestRecoveryFor_AgentNodeCluesPerIntentKind(t *testing.T) {
	cases := []struct {
		intentKind string
		want       string
	}{
		{"package", "包管理器"},
		{"service", "systemctl 停掉对应单元"},
		{"file", "把快照拷回原路径"},
		{"container", "没有自动还原手段"},
	}
	for _, tc := range cases {
		t.Run(tc.intentKind, func(t *testing.T) {
			results := []planResult{
				{NodeID: "n1", IntentID: "p-6/n1/0", Outcome: "success", Result: "success", TxID: "tx-abc", NodeKind: "agent", IntentKind: tc.intentKind},
			}
			got := recoveryFor(string(objectmodel.PlanStatusDirty), results)
			if len(got) != 1 {
				t.Fatalf("recovery 数 = %d, want 1", len(got))
			}
			if strings.Contains(got[0].Command, "daedalus-tx") {
				t.Errorf("agent 节点不应给出 daedalus-tx 命令: %q", got[0].Command)
			}
			if !strings.Contains(got[0].Command, tc.want) {
				t.Errorf("intent kind %q 的线索应含 %q, got %q", tc.intentKind, tc.want, got[0].Command)
			}
		})
	}
}

// TestRecoveryFor_NonAgentKeepsAtomicCommand pins backward compatibility: old run
// records without node_kind (read as empty string) and explicit atomic nodes must keep
// the command byte-identical -- `daedalus-tx rollback <txid>` is the existing contract.
func TestRecoveryFor_NonAgentKeepsAtomicCommand(t *testing.T) {
	for _, nodeKind := range []string{"", "atomic"} {
		t.Run("kind="+nodeKind, func(t *testing.T) {
			results := []planResult{
				{NodeID: "n1", IntentID: "p-6/n1/0", Outcome: "success", Result: "success", TxID: "tx-abc", NodeKind: nodeKind, IntentKind: "package"},
			}
			got := recoveryFor(string(objectmodel.PlanStatusDirty), results)
			if len(got) != 1 {
				t.Fatalf("recovery 数 = %d, want 1", len(got))
			}
			if got[0].Command != "daedalus-tx rollback tx-abc" {
				t.Errorf("command = %q, want 逐字不变", got[0].Command)
			}
			if got[0].NodeID != "n1" || got[0].TxID != "tx-abc" {
				t.Errorf("恢复线索字段漂移: %+v", got[0])
			}
		})
	}
}

// TestPlanAdvance_SkipNodeRemovesItFromPendingBatch proves --skip removes a
// human-accepted node from pending batches, marks its results skipped-by-human, and
// persists a new record line.
func TestPlanAdvance_SkipNodeRemovesItFromPendingBatch(t *testing.T) {
	root := setupFleetCLI(t)
	plan := testPlan(t, "p-6", []objectmodel.Machine{testMachine("n1"), testMachine("n2")},
		[]objectmodel.Intent{lowIntent()}, 1)
	seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
		PlanID: "p-6", Status: string(objectmodel.PlanStatusDirty), MaxRisk: string(objectmodel.RiskClassLow),
		Batches: []fleet.Batch{{Index: 0, NodeIDs: []string{"n1"}}, {Index: 1, NodeIDs: []string{"n2"}}},
		Results: []planResult{
			{NodeID: "n1", IntentID: "p-6/n1/0", Outcome: "success", Result: "success", TxID: "tx-1"},
			{NodeID: "n2", IntentID: "p-6/n2/0", Outcome: "persistent", Result: "persistent_failure", Message: "boom"},
		},
	}})

	code, out, errOut := runCapture(t, "plan", "advance", "p-6", "--skip", "n2")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
	}
	got := decodePlanStatus(t, out)
	for _, b := range got.Batches {
		for _, id := range b.NodeIDs {
			if id == "n2" {
				t.Errorf("被 skip 的节点仍留在待跑批次里: %+v", got.Batches)
			}
		}
	}
	skipped := false
	for _, r := range got.Results {
		if r.NodeID != "n2" {
			continue
		}
		skipped = true
		if !strings.HasPrefix(r.Message, "skipped-by-human:") {
			t.Errorf("n2 的结果未标成人已接受: %q", r.Message)
		}
	}
	if !skipped {
		t.Error("人已接受不等于抹掉记录:n2 的结果必须仍在")
	}
	if got.Status != string(objectmodel.PlanStatusComplete) {
		t.Errorf("status = %q, want complete(没有待跑节点了)", got.Status)
	}

	// append-only: each human intervention adds one record line.
	rec, found, err := lastPlanRecord(root, "p-6")
	if err != nil || !found {
		t.Fatalf("续跑记录未落盘: found=%v err=%v", found, err)
	}
	if rec.Run.Status != got.Status {
		t.Errorf("落盘状态 = %q, want %q", rec.Run.Status, got.Status)
	}
}

// TestPlanAdvance_ForceWithoutDirtyIsUsageError proves only dirty/paused Plans need
// human intervention; the two recovery arguments cannot be given together or omitted.
func TestPlanAdvance_ForceWithoutDirtyIsUsageError(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"complete 的 Plan 不许 force", []string{"p-5", "--force"}},
		{"complete 的 Plan 不许 skip", []string{"p-5", "--skip", "n1"}},
		{"两种恢复参数同时给", []string{"p-5", "--force", "--skip", "n1"}},
		{"两种恢复参数都不给", []string{"p-5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := setupFleetCLI(t)
			plan := testPlan(t, "p-5", []objectmodel.Machine{testMachine("n1")}, []objectmodel.Intent{lowIntent()}, 1)
			seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
				PlanID: "p-5", Status: string(objectmodel.PlanStatusComplete), MaxRisk: string(objectmodel.RiskClassLow),
			}})
			code, _, _ := runCapture(t, append([]string{"plan", "advance"}, tc.args...)...)
			if code != exitUsage {
				t.Errorf("退出码 = %d, want %d", code, exitUsage)
			}
		})
	}
}

// TestPlanRunPersistenceRoundTrip proves the record submit persists is the same one status reads.
func TestPlanRunPersistenceRoundTrip(t *testing.T) {
	setupFleetCLI(t)
	seedNode(t, testNodeRow("n1", objectmodel.SupportLevelSupported))
	plan := testPlan(t, "p-7", []objectmodel.Machine{testMachine("n1")}, []objectmodel.Intent{lowIntent()}, 1)

	code, out, errOut := runCapture(t, "plan", "submit", planFile(t, plan))
	if code != exitOK {
		t.Fatalf("submit 退出码 = %d(stderr=%s)", code, errOut)
	}
	submitted := decodePlanStatus(t, out)

	code, out, errOut = runCapture(t, "plan", "status", "p-7")
	if code != exitOK {
		t.Fatalf("status 退出码 = %d(stderr=%s)", code, errOut)
	}
	fromDisk := decodePlanStatus(t, out)

	if fromDisk.PlanID != submitted.PlanID || fromDisk.Status != submitted.Status ||
		len(fromDisk.Results) != len(submitted.Results) {
		t.Errorf("落盘/读回不一致:\n submitted %+v\n from disk %+v", submitted, fromDisk)
	}
}

// TestPlanAdvance_RotationTolerantPending pins continuation decisions after node_id
// rotation: a result's node_id may already have been changed to a new value by
// re-register, so machine identity must come from machine_id in intent_id; otherwise an
// already successful machine is treated as pending and rerun, and because the old
// node_id was removed from the registry the whole advance fails (exit 1).
func TestPlanAdvance_RotationTolerantPending(t *testing.T) {
	root := setupFleetCLI(t)
	// The pending machine must be in the registry (registered in the real flow); rotated n1 is no longer there.
	seedNode(t, testNodeRow("n2", objectmodel.SupportLevelSupported))
	plan := testPlan(t, "p-8", []objectmodel.Machine{testMachine("n1"), testMachine("n2")},
		[]objectmodel.Intent{lowIntent()}, 1)
	seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
		PlanID: "p-8", Status: string(objectmodel.PlanStatusDirty), MaxRisk: string(objectmodel.RiskClassLow),
		Results: []planResult{
			// n1 succeeded, but node_id is the post-rotation new value.
			{NodeID: "n1-new", IntentID: "p-8/n1/0", Outcome: "success", Result: "success", TxID: "tx-1"},
			// n2 never succeeded -> pending (no reachable agent in test env, so it necessarily fails).
			{NodeID: "n2", IntentID: "p-8/n2/0", Outcome: "persistent", Result: "persistent_failure", Message: "boom"},
		},
	}})

	code, out, errOut := runCapture(t, "plan", "advance", "p-8", "--force")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
	}
	got := decodePlanStatus(t, out)
	seen := 0
	for _, r := range got.Results {
		if strings.HasSuffix(r.IntentID, "/n1/0") {
			seen++
		}
	}
	if seen != 1 {
		t.Errorf("n1 的结果数 = %d, want 1(轮换后不得被当成待跑而重跑)", seen)
	}
}

// TestPlanAdvance_DoesNotRerunPartiallySucceededMachine pins "no duplicate apply":
// when a machine is partially successful it is not rerun as a whole (objectmodel.Plan's
// intents apply to all target machines; a whole-machine rerun reapplies succeeded intents
// and produces duplicate intent_ids); it stays dirty until a human explicitly skips it in
// the control plane or rolls back locally.
func TestPlanAdvance_DoesNotRerunPartiallySucceededMachine(t *testing.T) {
	root := setupFleetCLI(t)
	intents := []objectmodel.Intent{
		lowIntent(),
		{Kind: objectmodel.KindService, Target: "nginx.service", RiskClass: objectmodel.RiskClassLow},
	}
	plan := testPlan(t, "p-9", []objectmodel.Machine{testMachine("n1")}, intents, 1)
	seedPlanRecord(t, root, planRecord{Plan: plan, Run: planStatusOutput{
		PlanID: "p-9", Status: string(objectmodel.PlanStatusDirty), MaxRisk: string(objectmodel.RiskClassLow),
		Results: []planResult{
			{NodeID: "n1", IntentID: "p-9/n1/0", Outcome: "success", Result: "success", TxID: "tx-a"},
			{NodeID: "n1", IntentID: "p-9/n1/1", Outcome: "persistent", Result: "persistent_failure", Message: "boom"},
		},
	}})

	code, out, errOut := runCapture(t, "plan", "advance", "p-9", "--force")
	if code != exitOK {
		t.Fatalf("退出码 = %d, want 0(stderr=%s)", code, errOut)
	}
	got := decodePlanStatus(t, out)
	first := 0
	for _, r := range got.Results {
		if r.IntentID == "p-9/n1/0" {
			first++
		}
	}
	if first != 1 {
		t.Errorf("p-9/n1/0 的结果数 = %d, want 1(已成功的 intent 不得被再应用一次)", first)
	}
	if got.Status != string(objectmodel.PlanStatusDirty) {
		t.Errorf("status = %q, want dirty(半成功未被接受,不能报 complete)", got.Status)
	}
}
