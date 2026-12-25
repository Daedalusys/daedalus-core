// Package integration_test fleet demo leg (daedalus-core#294): the local leg of
// `just demo-fleet --selftest`.
//
// The demo needs ONE summary format for both legs: this local leg (in-process
// mutual-TLS + fake agent, no KVM / no network) and the real-machine leg (four
// heterogeneous guests). This file runs the fixed 3-node fixture
// (tests/fleet/fixtures/demo-fleet-low.json: one node lands, one node is
// unreachable, one node must never be called) through the very same
// fleet.NewScheduler(...).Run the product uses, then prints one machine-readable
// summary line; tests/fleet/demo-fleet.sh renders it.
//
// No product code changes: the demo only observes the scheduler.
package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/fleet"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
	"github.com/Daedalusys/daedalus-sdk/version"
)

// demoNodeRow is one row of the demo summary. The real-machine leg builds the
// same JSON shape with jq, so a single renderer prints both legs.
type demoNodeRow struct {
	Machine  string `json:"machine"`
	NodeID   string `json:"node_id"`
	Kind     string `json:"kind"`
	OS       string `json:"os"`
	State    string `json:"state"`
	Outcome  string `json:"outcome"`
	Result   string `json:"result"`
	TxID     string `json:"tx_id"`
	Detail   string `json:"detail"`
	Evidence string `json:"evidence"`
}

// demoSummary is the summary contract shared by both demo legs. Every field is
// filled from the run that just happened -- never from a constant.
type demoSummary struct {
	Leg             string        `json:"leg"`
	Version         string        `json:"version"`
	Fixture         string        `json:"fixture"`
	PlanID          string        `json:"plan_id"`
	Status          string        `json:"status"`
	MaxRisk         string        `json:"max_risk"`
	BatchPlan       string        `json:"batch_plan"`
	Batches         []fleet.Batch `json:"batches"`
	Matrix          []demoNodeRow `json:"matrix"`
	FailedNode      string        `json:"failed_node"`
	StoppedAtBatch  *int          `json:"stopped_at_batch"`
	NotRun          []string      `json:"not_run"`
	AfterFailedRuns int           `json:"after_failed_calls"`
	Landing         string        `json:"landing"`
}

// demoResultWord maps a proto result enum to the control plane's word
// (same trimming the daedalus-host CLI does, so both legs print one vocabulary).
func demoResultWord(name interface{ String() string }) string {
	return strings.ToLower(strings.TrimPrefix(name.String(), "APPLY_INTENT_RESULT_"))
}

// TestFleetDemo_SelfStop is the local leg of the demo.
//
// The fixture holds three machines and count batching puts the first two in one
// batch: demo-ok lands, demo-fail is unreachable (persistent failure), and
// demo-pending sits alone in the next batch. The demo promise is the criterion:
// after the failing node, NO machine runs again -- demo-pending must receive
// zero ApplyIntent calls, and the run must stop dirty at the batch that never
// ran.
func TestFleetDemo_SelfStop(t *testing.T) {
	plan := loadFixture(t, "demo-fleet-low.json")
	if len(plan.Machines) != 3 {
		t.Fatalf("demo 夹具机器数 = %d, want 3", len(plan.Machines))
	}
	pki := newScalePKI(t)

	agents := make([]*scaleAgent, len(plan.Machines))
	addrs := make([]string, len(plan.Machines))
	for i := range agents {
		agents[i] = &scaleAgent{}
		addrs[i] = startScaleAgent(t, pki, agents[i])
	}
	// The failing node gets a closed port: the liveness pre-check fails fast
	// (connection refused) and the node is judged persistently failed without
	// any work RPC -- the same shape as an unreachable machine on a real range.
	const failIdx = 1
	addrs[failIdx] = deadAddr(t)

	reg, err := fleet.OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	for i, m := range plan.Machines {
		node := fleet.Node{
			NodeID:           m.MachineID,
			AgentID:          m.MachineID,
			Kind:             m.Kind,
			Addr:             addrs[i],
			Distro:           "ubuntu",
			DistroVersion:    "24.04",
			SnapshotCap:      "SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME",
			SupportLevel:     m.SupportLevel,
			RegisteredAtUnix: time.Now().Unix(),
		}
		if err := reg.Put(node); err != nil {
			t.Fatalf("Put %s: %v", m.MachineID, err)
		}
	}

	run, err := fleet.NewScheduler(reg, policy.Default()).Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if run.Status != objectmodel.PlanStatusDirty {
		t.Fatalf("status = %q, want dirty(%+v)", run.Status, run.Results)
	}
	if run.StoppedAt == nil {
		t.Fatal("StoppedAt 为空:整批 dirty 时必须指向没跑的那一批")
	}
	if len(run.Results) != 2 {
		t.Fatalf("结果数 = %d, want 2(只跑到失败节点为止)", len(run.Results))
	}

	okRes, hasOK := resultFor(run, plan.Machines[0].MachineID)
	if !hasOK || okRes.Outcome != fleet.OutcomeN1 || okRes.TxID == "" {
		t.Fatalf("正常节点的结果不对: %+v", okRes)
	}
	failRes, hasFail := resultFor(run, plan.Machines[failIdx].MachineID)
	if !hasFail || failRes.Outcome != fleet.OutcomeN3 {
		t.Fatalf("失败节点的结果不对: %+v", failRes)
	}
	if _, hasPending := resultFor(run, plan.Machines[2].MachineID); hasPending {
		t.Fatal("待跑节点不该有结果记录")
	}

	// The demo promise, measured on the agents themselves: nothing ran after the
	// failing node -- the pending node got zero calls, the failing node got zero
	// work RPCs (the pre-check refused before dispatch).
	if got := agents[0].calls.Load(); got != 1 {
		t.Fatalf("正常节点收到 %d 次 ApplyIntent, want 1", got)
	}
	if got := agents[failIdx].calls.Load(); got != 0 {
		t.Fatalf("失败节点收到 %d 次 ApplyIntent, want 0(预检就该拦下)", got)
	}
	if got := agents[2].calls.Load(); got != 0 {
		t.Fatalf("待跑节点收到 %d 次 ApplyIntent, want 0(失败节点之后不再有任何机器继续执行)", got)
	}
	if run.StoppedAt.Index != 1 || len(run.StoppedAt.NodeIDs) != 1 ||
		run.StoppedAt.NodeIDs[0] != plan.Machines[2].MachineID {
		t.Fatalf("StoppedAt = %+v, want 第 2 批且只含 %s", run.StoppedAt, plan.Machines[2].MachineID)
	}

	rows := make([]demoNodeRow, 0, len(plan.Machines))
	notRun := []string{}
	failed := ""
	afterFailed := 0
	for i, m := range plan.Machines {
		row := demoNodeRow{
			Machine:  m.MachineID,
			NodeID:   m.MachineID,
			Kind:     string(m.Kind),
			OS:       "loopback 假 agent",
			Evidence: fmt.Sprintf("ApplyIntent %d 次", agents[i].calls.Load()),
		}
		res, has := resultFor(run, m.MachineID)
		switch {
		case !has:
			row.State = "not_run"
			row.Detail = "整批 dirty 停手(未下发)"
			notRun = append(notRun, m.MachineID)
		case res.Outcome == fleet.OutcomeN1:
			row.State = "success"
			row.Outcome = res.Outcome.String()
			row.Result = demoResultWord(res.Result)
			row.TxID = res.TxID
		default:
			row.State = "failed"
			row.Outcome = res.Outcome.String()
			row.Result = demoResultWord(res.Result)
			row.Detail = res.Message
			failed = m.MachineID
		}
		if i > failIdx {
			afterFailed += int(agents[i].calls.Load())
		}
		rows = append(rows, row)
	}
	if failed == "" {
		t.Fatal("没有失败节点:demo 必须展示一条真实的失败")
	}
	if afterFailed != 0 {
		t.Fatalf("失败节点之后仍有 %d 次调用:demo 承诺是 0", afterFailed)
	}

	stoppedAt := run.StoppedAt.Index
	summary := demoSummary{
		Leg:             "selftest",
		Version:         version.Version,
		Fixture:         "tests/fleet/fixtures/demo-fleet-low.json",
		PlanID:          run.Plan.ID,
		Status:          string(run.Status),
		MaxRisk:         string(run.Plan.MaxRisk()),
		BatchPlan:       fmt.Sprintf("%s/size=%d", run.Plan.Batching.Strategy, run.Plan.Batching.Size),
		Batches:         run.Batches,
		Matrix:          rows,
		FailedNode:      failed,
		StoppedAtBatch:  &stoppedAt,
		NotRun:          notRun,
		AfterFailedRuns: afterFailed,
		Landing: fmt.Sprintf("%s 上 tx_id=%s(假 agent:tx_id 由 harness 生成,不代表真机变化)",
			plan.Machines[0].MachineID, okRes.TxID),
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("序列化摘要: %v", err)
	}
	t.Logf("DEMO_FLEET_SUMMARY=%s", raw)
}
