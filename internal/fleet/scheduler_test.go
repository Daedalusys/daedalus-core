package fleet

// This file pins failure bucketing and pause semantics: the pure mapping of
// ApplyIntentResult / gRPC code → N1 (success) / N2 (transient) / N3
// (persistent), the single re-register retry, and the branch between low-risk
// retry limit and high-risk "any failure pauses immediately".
// Dispatch is the injection seam: tests inject fakes to assert "no RPC at all"
// and "how many were sent".

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
)

const (
	snapBtrfs = "SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME"
	snapNone  = "SNAPSHOT_CAPABILITY_NONE"
	// snapUnspecifiedForTest is the proto3 zero-value enum name (agent did not probe / did not set).
	snapUnspecifiedForTest = "SNAPSHOT_CAPABILITY_UNSPECIFIED"
)

// fakeDispatcher responds to Dispatch by script and records each call target;
// fake.reply's n is the zero-based call index for that (node, intent).
type fakeDispatcher struct {
	calls []DispatchTarget
	reply func(d DispatchTarget, n int) (StepResult, error)
}

func (f *fakeDispatcher) dispatch(_ context.Context, d DispatchTarget) (StepResult, error) {
	n := 0
	for _, c := range f.calls {
		// Count by (machine, intent index): node_id rotates after re-register, so
		// keying on it would mistake the second call of one intent for the first.
		if c.Machine.MachineID == d.Machine.MachineID && c.Index == d.Index {
			n++
		}
	}
	f.calls = append(f.calls, d)
	if f.reply == nil {
		return StepResult{
			Outcome: OutcomeN1,
			Result:  agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS,
			TxID:    "tx-ok",
		}, nil
	}
	return f.reply(d, n)
}

// newRegistryWithNodes builds a registry containing only the given nodes (isolated via t.Setenv).
func newRegistryWithNodes(t *testing.T, nodes ...Node) *Registry {
	t.Helper()
	t.Setenv(FleetDirEnv, t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	for _, n := range nodes {
		if err := r.Put(n); err != nil {
			t.Fatalf("Put %s: %v", n.NodeID, err)
		}
	}
	return r
}

// nodeWithSnapshot builds an agent node with the given snapshot capability.
func nodeWithSnapshot(nodeID, snapshotCap string) Node {
	n := testNode(nodeID)
	n.SnapshotCap = snapshotCap
	return n
}

// agentMachine builds an agent-kind target machine.
func agentMachine(nodeID string) objectmodel.Machine {
	return objectmodel.Machine{
		MachineID:    nodeID,
		Kind:         objectmodel.MachineKindAgent,
		SupportLevel: objectmodel.SupportLevelSupported,
	}
}

// lowIntent is an intent the decision table marks low-risk (package.set + non-kernel package).
func lowIntent() objectmodel.Intent {
	return objectmodel.Intent{Kind: objectmodel.KindPackage, Target: "nginx", RiskClass: objectmodel.RiskClassLow}
}

// TestRefusalMessage_NamesActualCapability pins that the refusal message states
// only facts the node actually has: the old message always printed the constant
// SNAPSHOT_CAPABILITY_NONE plus the self-reported value, producing
// "capability=NONE/\"RSYNC_TARGET\"" — operators reading logs would think the
// machine had no rollback point (hit in real-machine acceptance, daedalus-core#131).
func TestRefusalMessage_NamesActualCapability(t *testing.T) {
	agent := Node{NodeID: "n1", Kind: objectmodel.MachineKindAgent, SnapshotCap: "SNAPSHOT_CAPABILITY_RSYNC_TARGET"}
	msg := refusalMessage(agent, objectmodel.KindContainer)
	if !strings.Contains(msg, "SNAPSHOT_CAPABILITY_RSYNC_TARGET") {
		t.Errorf("文案应写出节点自报的能力, got %q", msg)
	}
	if strings.Contains(msg, "SNAPSHOT_CAPABILITY_NONE") {
		t.Errorf("文案不得出现节点没有的常量 NONE(自相矛盾), got %q", msg)
	}
	if !strings.Contains(msg, "无回滚点") {
		t.Errorf("文案仍应点名拒绝原因, got %q", msg)
	}

	atomic := Node{NodeID: "n2", Kind: objectmodel.MachineKindAtomic, SnapshotCap: "SNAPSHOT_CAPABILITY_NONE"}
	amsg := refusalMessage(atomic, objectmodel.KindPackage)
	if strings.Contains(amsg, "SNAPSHOT_CAPABILITY_NONE/") {
		t.Errorf("atomic 文案也不得打印\"常量/自报值\"那种拼接, got %q", amsg)
	}
}

// highContainerIntent is a high-risk intent with "neither a built-in rollback
// point nor executor-produced credentials": container mutates host state, and the
// agent has no executor for it nor promises restore.
func highContainerIntent() objectmodel.Intent {
	return objectmodel.Intent{
		Kind:      objectmodel.KindContainer,
		Target:    "daedalus-demo",
		RiskClass: objectmodel.RiskClassHigh,
	}
}

// highIntent is an intent declared high-risk.
func highIntent() objectmodel.Intent {
	return objectmodel.Intent{
		Kind:      objectmodel.KindPackage,
		Target:    "kernel-core",
		RiskClass: objectmodel.RiskClassHigh,
	}
}

// planOf builds a Plan that passes Validate (batch size given by size).
func planOf(t *testing.T, intents []objectmodel.Intent, machines []objectmodel.Machine, size int) objectmodel.Plan {
	t.Helper()
	intentList := make([]objectmodel.Intent, len(intents))
	copy(intentList, intents)
	machineList := make([]objectmodel.Machine, len(machines))
	copy(machineList, machines)
	p := objectmodel.Plan{
		ID:       "0123456789abcdef",
		Intents:  intentList,
		Machines: machineList,
		Batching: objectmodel.Batching{Strategy: objectmodel.BatchingCount, Size: size},
		BlastRadius: objectmodel.BlastRadius{
			Count:       len(machineList),
			MaxRisk:     objectmodel.Plan{Intents: intentList}.MaxRisk(),
			MaxDowntime: 30 * time.Second,
		},
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("测试夹具 Plan 不合法: %v", err)
	}
	return p
}

// TestScheduler_RefusesDispatchWhenKindHasNoRollbackPoint pins the N1
// pre-dispatch refusal: when the kind has neither a built-in rollback point nor
// executor-produced credentials, a high-risk intent must be refused BEFORE
// dispatch (no RPC at all).
func TestScheduler_RefusesDispatchWhenKindHasNoRollbackPoint(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapNone))
	plan := planOf(t, []objectmodel.Intent{highContainerIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("高危 intent 遇无回滚点节点不得发 RPC,Dispatch 被调 %d 次", len(fake.calls))
	}
	if len(run.Results) != 1 {
		t.Fatalf("Results 数 = %d, want 1", len(run.Results))
	}
	if run.Results[0].Outcome != OutcomeN3 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN3)
	}
	if !strings.Contains(strings.ToLower(run.Results[0].Message), "snapshot") {
		t.Errorf("拒绝文案应点名 snapshot 能力, got %q", run.Results[0].Message)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
}

// TestClassifyApply_Table pins the pure mapping of ApplyIntentResult × gRPC code into the three buckets.
func TestClassifyApply_Table(t *testing.T) {
	results := []struct {
		result agentv1.ApplyIntentResult
		want   Outcome
	}{
		{agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS, OutcomeN1},
		{agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_REFUSED_SNAPSHOT_CAPABILITY_NONE, OutcomeN3},
		{agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_REFUSED_POLICY, OutcomeN3},
		{agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_PERSISTENT_FAILURE, OutcomeN3},
		{agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_TRANSIENT_FAILURE, OutcomeN2},
		{agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_UNSPECIFIED, OutcomeN3},
	}
	for _, tc := range results {
		t.Run("result="+tc.result.String(), func(t *testing.T) {
			if got := ClassifyApply(&agentv1.ApplyIntentResponse{Result: tc.result}, nil); got != tc.want {
				t.Errorf("ClassifyApply(%v, nil) = %v, want %v", tc.result, got, tc.want)
			}
		})
	}

	codesTable := []struct {
		code codes.Code
		want Outcome
	}{
		{codes.Unavailable, OutcomeN2},
		{codes.DeadlineExceeded, OutcomeN2},
		{codes.Aborted, OutcomeN2},
		{codes.FailedPrecondition, OutcomeReRegister},
		{codes.PermissionDenied, OutcomeN3},
		{codes.Internal, OutcomeN3},
		{codes.Unknown, OutcomeN3},
	}
	for _, tc := range codesTable {
		t.Run("code="+tc.code.String(), func(t *testing.T) {
			got := ClassifyApply(nil, status.Error(tc.code, "boom"))
			if got != tc.want {
				t.Errorf("ClassifyApply(nil, %v) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}

	t.Run("无响应且无错误", func(t *testing.T) {
		if got := ClassifyApply(nil, nil); got != OutcomeN3 {
			t.Errorf("响应缺失 = %v, want %v(结果缺失绝不重试)", got, OutcomeN3)
		}
	})
}

// TestClassifyApply_FailedPreconditionNeedsReRegister pins the re-register
// sentinel value and its semantics: node_id rotation is not persistent failure,
// but also must not be blind-retried as transient.
func TestClassifyApply_FailedPreconditionNeedsReRegister(t *testing.T) {
	if OutcomeReRegister != 3 {
		t.Errorf("OutcomeReRegister = %d, want 3", OutcomeReRegister)
	}
	got := ClassifyApply(nil, status.Error(codes.FailedPrecondition, "node_id mismatch"))
	if got != OutcomeReRegister {
		t.Errorf("FailedPrecondition = %v, want %v", got, OutcomeReRegister)
	}
}

// TestScheduler_NodeIDMismatchReRegistersOnce proves node_id rotation triggers
// one re-register plus one retry, and on success only the new node_id remains in
// the registry.
func TestScheduler_NodeIDMismatchReRegistersOnce(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{reply: func(_ DispatchTarget, n int) (StepResult, error) {
		if n == 0 {
			return StepResult{Outcome: OutcomeReRegister, Message: "node_id 轮换"}, nil
		}
		return StepResult{Outcome: OutcomeN1, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS, TxID: "tx-9"}, nil
	}}
	registers := 0
	s := &Scheduler{
		Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch,
		Register: func(_ context.Context, d DispatchTarget) (Node, error) {
			registers++
			fresh := d.Node
			fresh.NodeID = "n1-new"
			fresh.LastSeenUnix = 1700000999
			return fresh, nil
		},
	}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 2 {
		t.Errorf("Dispatch 次数 = %d, want 2(首发 + re-register 后重试一次)", len(fake.calls))
	}
	if registers != 1 {
		t.Errorf("Register 次数 = %d, want 1", registers)
	}
	if run.Results[0].Outcome != OutcomeN1 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN1)
	}
	nodes, err := r.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(nodes) != 1 || nodes[0].NodeID != "n1-new" {
		t.Errorf("registry = %+v, want 只剩 n1-new", nodes)
	}
}

// TestScheduler_NodeIDMismatchTwiceIsPersistent proves two consecutive mismatches are N3.
func TestScheduler_NodeIDMismatchTwiceIsPersistent(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{reply: func(_ DispatchTarget, _ int) (StepResult, error) {
		return StepResult{Outcome: OutcomeReRegister, Message: "node_id 轮换"}, nil
	}}
	s := &Scheduler{
		Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch,
		Register: func(_ context.Context, d DispatchTarget) (Node, error) { return d.Node, nil },
	}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 2 {
		t.Errorf("Dispatch 次数 = %d, want 2(只重试一次)", len(fake.calls))
	}
	if run.Results[0].Outcome != OutcomeN3 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN3)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
}

// TestScheduler_LowRiskTransientRetriesUpToThree proves low-risk transient
// failure retries up to the limit, then becomes N3 + dirty.
func TestScheduler_LowRiskTransientRetriesUpToThree(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{reply: func(_ DispatchTarget, _ int) (StepResult, error) {
		return StepResult{Outcome: OutcomeN2, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_TRANSIENT_FAILURE}, nil
	}}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 4 {
		t.Errorf("Dispatch 次数 = %d, want 4(1 次首发 + 3 次重试)", len(fake.calls))
	}
	if run.Results[0].Outcome != OutcomeN3 {
		t.Errorf("Outcome = %v, want %v(重试用尽)", run.Results[0].Outcome, OutcomeN3)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
}

// TestScheduler_LowRiskTransientThenSuccess proves a transient failure followed by success continues without dirty.
func TestScheduler_LowRiskTransientThenSuccess(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{reply: func(_ DispatchTarget, n int) (StepResult, error) {
		if n < 2 {
			return StepResult{Outcome: OutcomeN2, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_TRANSIENT_FAILURE}, nil
		}
		return StepResult{Outcome: OutcomeN1, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS, TxID: "tx-3"}, nil
	}}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 3 {
		t.Errorf("Dispatch 次数 = %d, want 3", len(fake.calls))
	}
	if run.Results[0].Outcome != OutcomeN1 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN1)
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusComplete)
	}
}

// TestScheduler_HighRiskAnyFailurePausesImmediately pins G9: ANY high-risk
// failure pauses immediately with no retry at all.
//
// Uses high-risk file rather than package: on an agent node only file has a
// committable rollback point, and high-risk package is blocked by admission
// before the RPC, so it cannot exercise this pause semantics.
func TestScheduler_HighRiskAnyFailurePausesImmediately(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{highFileIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{reply: func(_ DispatchTarget, _ int) (StepResult, error) {
		return StepResult{Outcome: OutcomeN2, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_TRANSIENT_FAILURE}, nil
	}}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("高危不得重试,Dispatch 次数 = %d, want 1", len(fake.calls))
	}
	if run.Results[0].Outcome != OutcomeN3 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN3)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
}

// TestScheduler_HighRiskSuccessDoesNotPause proves high-risk success continues normally.
// Same as the previous test: uses high-risk file because high-risk package cannot
// pass admission on an agent node.
func TestScheduler_HighRiskSuccessDoesNotPause(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{highFileIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("Dispatch 次数 = %d, want 1", len(fake.calls))
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusComplete)
	}
}

// TestScheduler_BatchBoundaryStopsOnDirty proves that after a batch hits N3, later batches send no RPC.
func TestScheduler_BatchBoundaryStopsOnDirty(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs), nodeWithSnapshot("n2", snapBtrfs))
	machines := []objectmodel.Machine{agentMachine("n1"), agentMachine("n2")}
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, machines, 1)
	fake := &fakeDispatcher{reply: func(d DispatchTarget, _ int) (StepResult, error) {
		if d.Node.NodeID == "n1" {
			return StepResult{Outcome: OutcomeN3, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_PERSISTENT_FAILURE}, nil
		}
		return StepResult{Outcome: OutcomeN1, Result: agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS, TxID: "tx-n2"}, nil
	}}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("dirty 后不得前进,Dispatch 次数 = %d, want 1", len(fake.calls))
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
	if run.StoppedAt == nil || run.StoppedAt.Index != 1 {
		t.Errorf("StoppedAt = %+v, want 指向批 1", run.StoppedAt)
	}
}

// TestScheduler_IntentIDIsStable pins intent_id's format:
// <plan_id>/<machine_id>/<intent index>. The agent writes it back into audit
// verbatim, so changing the format breaks reconciliation.
func TestScheduler_IntentIDIsStable(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := "0123456789abcdef/n1/0"; run.Results[0].IntentID != want {
		t.Errorf("IntentID = %q, want %q", run.Results[0].IntentID, want)
	}
}

// TestScheduler_StepResultCarriesNodeAndIntentKind pins the run record's two
// added fields: recovery clues branch by node shape (agent and atomic restore
// differently), so the record must carry node kind and intent kind or the read
// side cannot recompute them.
func TestScheduler_StepResultCarriesNodeAndIntentKind(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	res := run.Results[0]
	if res.NodeKind != objectmodel.MachineKindAgent {
		t.Errorf("NodeKind = %q, want %q(取注册节点的 Kind)", res.NodeKind, objectmodel.MachineKindAgent)
	}
	if res.IntentKind != string(objectmodel.KindPackage) {
		t.Errorf("IntentKind = %q, want %q", res.IntentKind, objectmodel.KindPackage)
	}
}

// TestScheduler_UnregisteredNodeFailsClosed proves a target machine missing from the registry prevents the batch from starting.
func TestScheduler_UnregisteredNodeFailsClosed(t *testing.T) {
	r := newRegistryWithNodes(t)
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("ghost")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	if _, err := s.Run(context.Background(), plan); err == nil {
		t.Fatal("未注册节点必须拒绝整批")
	}
	if len(fake.calls) != 0 {
		t.Errorf("未注册节点不得发 RPC,Dispatch 次数 = %d", len(fake.calls))
	}
}

// TestScheduler_MarksSeenAroundDispatch proves last_seen is refreshed around each dispatch.
func TestScheduler_MarksSeenAroundDispatch(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	s := &Scheduler{
		Registry: r, RetryMax: 3, Policy: policy.Default(), Dispatch: (&fakeDispatcher{}).dispatch,
		Now: func() time.Time { return time.Unix(1700000123, 0) },
	}
	if _, err := s.Run(context.Background(), plan); err != nil {
		t.Fatalf("Run: %v", err)
	}
	n, ok, err := r.Get("n1")
	if err != nil || !ok {
		t.Fatalf("Get n1: ok=%v err=%v", ok, err)
	}
	if n.LastSeenUnix != 1700000123 {
		t.Errorf("LastSeenUnix = %d, want 1700000123", n.LastSeenUnix)
	}
}

// TestScheduler_RefusesHighRiskWhenSnapshotCapabilityUnknown pins RF1's
// fail-closed boundary: when the node is not CONFIRMED to have a rollback point
// (empty / proto zero UNSPECIFIED / NONE), high-risk intents send no RPC —
// "unknown whether there is a rollback point" must be treated as none.
func TestScheduler_RefusesHighRiskWhenSnapshotCapabilityUnknown(t *testing.T) {
	for _, cap := range []string{"", snapUnspecifiedForTest, snapNone} {
		t.Run("cap="+cap, func(t *testing.T) {
			r := newRegistryWithNodes(t, nodeWithSnapshot("n1", cap))
			plan := planOf(t, []objectmodel.Intent{highContainerIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
			fake := &fakeDispatcher{}
			s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

			run, err := s.Run(context.Background(), plan)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(fake.calls) != 0 {
				t.Errorf("回滚点未确证不得发 RPC,Dispatch 被调 %d 次", len(fake.calls))
			}
			if run.Status != objectmodel.PlanStatusDirty {
				t.Errorf("Status = %q, want dirty", run.Status)
			}
		})
	}
}

// TestScheduler_LowRiskStillRunsOnUnknownSnapshotCapability counter-controls the
// previous test: unknown capability blocks only high-risk, not low-risk (or the
// whole Plan could not progress).
func TestScheduler_LowRiskStillRunsOnUnknownSnapshotCapability(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapUnspecifiedForTest))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("低危 intent 应正常下发,Dispatch 次数 = %d, want 1", len(fake.calls))
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Errorf("Status = %q, want complete", run.Status)
	}
}

// TestIntentHasRollbackPoint pins the split of the two rollback dimensions on
// agent nodes: decide by kind only — file has a built-in single-file copy, others
// have none. Host snapshot capability answers "how to restore", not "is there a
// rollback point"; counting it would admit high-risk package on LVM hosts even
// though lvconvert --merge only takes effect after unmount/reboot and cannot be
// promised.
//
// Measured 2026-11-12: after the agent side resumed reporting host snapshot
// mechanisms, this was tightened from "count capability too" to "kind only". The
// atomic node decision is unchanged (still by host capability).
func TestIntentHasRollbackPoint(t *testing.T) {
	for _, cap := range []string{
		"SNAPSHOT_CAPABILITY_NONE",
		"SNAPSHOT_CAPABILITY_BTRFS_SUBVOLUME",
		"SNAPSHOT_CAPABILITY_LVM_SNAP",
		"SNAPSHOT_CAPABILITY_SNAPSHOT_SNAPPER",
		"SNAPSHOT_CAPABILITY_RSYNC_TARGET",
	} {
		n := Node{Kind: objectmodel.MachineKindAgent, SnapshotCap: cap}
		if !intentHasRollbackPoint(n, objectmodel.KindFile) {
			t.Errorf("agent 节点(cap=%s)的 file intent 有内建 copy 回滚点", cap)
		}
		// package / service rollback points are credentials the executor produces AFTER
		// apply (dnf history undo / apt before-state), independent of host snapshot capability.
		if !intentHasRollbackPoint(n, objectmodel.KindPackage) {
			t.Errorf("agent 节点(cap=%s)的 package intent 有执行器回滚凭据", cap)
		}
		if !intentHasRollbackPoint(n, objectmodel.KindService) {
			t.Errorf("agent 节点(cap=%s)的 service intent 有执行器回滚凭据", cap)
		}
		if intentHasRollbackPoint(n, objectmodel.KindContainer) {
			t.Errorf("agent 节点(cap=%s)的 container intent 既无内建点也无凭据", cap)
		}
	}

	atomicLVM := Node{Kind: objectmodel.MachineKindAtomic, SnapshotCap: "SNAPSHOT_CAPABILITY_LVM_SNAP"}
	if !intentHasRollbackPoint(atomicLVM, objectmodel.KindPackage) {
		t.Error("atomic 节点仍按宿主快照能力判(package + LVM 快照应为有回滚点)")
	}
	atomicNone := Node{Kind: objectmodel.MachineKindAtomic, SnapshotCap: "SNAPSHOT_CAPABILITY_NONE"}
	if intentHasRollbackPoint(atomicNone, objectmodel.KindFile) {
		t.Error("atomic 节点不能借 agent 的内建 copy 承诺回滚")
	}
}

// TestScheduler_AdmitsHighRiskPackageOnAgentNode pins admission matching the
// execution side: high-risk package MUST be dispatched on agent nodes (the
// executor restores via dnf/apt credentials), and the self-reported host snapshot
// capability does not participate — it answers "how to restore files/volumes",
// not "can we undo a package install".
func TestScheduler_AdmitsHighRiskPackageOnAgentNode(t *testing.T) {
	for _, cap := range []string{
		snapNone,
		"SNAPSHOT_CAPABILITY_RSYNC_TARGET",
		"SNAPSHOT_CAPABILITY_LVM_SNAP",
	} {
		t.Run("cap="+cap, func(t *testing.T) {
			r := newRegistryWithNodes(t, nodeWithSnapshot("n1", cap))
			plan := planOf(t, []objectmodel.Intent{highIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
			fake := &fakeDispatcher{}
			s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

			run, err := s.Run(context.Background(), plan)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(fake.calls) != 1 {
				t.Errorf("package 高危应下发,Dispatch 次数 = %d, want 1", len(fake.calls))
			}
			if run.Status != objectmodel.PlanStatusComplete {
				t.Errorf("Status = %q, want complete", run.Status)
			}
		})
	}
}

// highFileIntent is a file intent declared high-risk: the target is under /etc,
// so both the decision table and the explicit declaration mark high.
func highFileIntent() objectmodel.Intent {
	return objectmodel.Intent{
		Kind:      objectmodel.KindFile,
		Target:    "/etc/nginx/nginx.conf",
		RiskClass: objectmodel.RiskClassHigh,
	}
}

// atomicMachine builds an atomic-kind target machine.
func atomicMachine(nodeID string) objectmodel.Machine {
	return objectmodel.Machine{
		MachineID:    nodeID,
		Kind:         objectmodel.MachineKindAtomic,
		SupportLevel: objectmodel.SupportLevelSupported,
	}
}

// TestScheduler_HighRiskFileIntentRunsOnAgentWithoutSnapshot is the end-to-end
// half: a high-risk file intent toward an agent node reporting NONE must not be
// swallowed early by the control plane — the agent's single-file copy is its
// rollback point, so the intent must actually be dispatched.
func TestScheduler_HighRiskFileIntentRunsOnAgentWithoutSnapshot(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapNone))
	plan := planOf(t, []objectmodel.Intent{highFileIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("高危 file intent 有 agent 内建 copy 回滚点,应下发一次,Dispatch 次数 = %d", len(fake.calls))
	}
	if len(run.Results) != 1 {
		t.Fatalf("Results 数 = %d, want 1", len(run.Results))
	}
	if run.Results[0].Outcome != OutcomeN1 {
		t.Errorf("Outcome = %v, want %v(不得被 snapshot 分支拒成 N3)", run.Results[0].Outcome, OutcomeN1)
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusComplete)
	}
}

// TestScheduler_HighRiskFileIntentRefusedOnAtomicWithoutSnapshot is the opposite
// of the previous test: an atomic node goes through daedalus-tx, has no file
// adapter, and cannot promise rollback, so it must still be refused before dispatch.
func TestScheduler_HighRiskFileIntentRefusedOnAtomicWithoutSnapshot(t *testing.T) {
	n := testNode("n1")
	n.Kind = objectmodel.MachineKindAtomic
	n.SnapshotCap = snapNone
	r := newRegistryWithNodes(t, n)
	plan := planOf(t, []objectmodel.Intent{highFileIntent()}, []objectmodel.Machine{atomicMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("atomic 节点无宿主快照时高危 file intent 不得下发,Dispatch 被调 %d 次", len(fake.calls))
	}
	if run.Results[0].Outcome != OutcomeN3 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN3)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
}

// TestScheduler_HeartbeatTimeoutComesFromPolicy pins the SINGLE source of the
// heartbeat timeout: policy.toml [fleet].heartbeat_timeout_seconds. It was
// previously parsed only in the SDK and never read in core (issue #166); the
// fixed 60s defaultCallTimeout is the work RPC fallback and must not serve as the
// liveness criterion.
func TestScheduler_HeartbeatTimeoutComesFromPolicy(t *testing.T) {
	pol := policy.Default()
	pol.Fleet.HeartbeatTimeoutSeconds = 7
	s := NewScheduler(newRegistryWithNodes(t), pol)
	if s.HeartbeatTimeout != 7*time.Second {
		t.Fatalf("HeartbeatTimeout = %v, want 7s(策略里的 heartbeat_timeout_seconds 必须被读)", s.HeartbeatTimeout)
	}
	if s.Probe == nil {
		t.Fatal("NewScheduler 必须装配生产预检通道(dialHeartbeat)")
	}
}

// TestScheduler_HeartbeatFailureSkipsDispatch pins the benefit of the pre-check:
// a node failing the heartbeat pre-check must receive no work RPC. The criterion
// is Dispatch call count 0 — Status=dirty alone cannot prove the control plane
// did not send the RPC first.
func TestScheduler_HeartbeatFailureSkipsDispatch(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	probes := 0
	s := &Scheduler{
		Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(),
		HeartbeatTimeout: 30 * time.Second,
		Dispatch:         fake.dispatch,
		Probe: func(context.Context, DispatchTarget) error {
			probes++
			return errors.New("deadline exceeded")
		},
	}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if probes != 1 {
		t.Errorf("预检次数 = %d, want 1(每条 intent 一次)", probes)
	}
	if len(fake.calls) != 0 {
		t.Errorf("预检失败后不得下发工作 RPC,Dispatch 被调 %d 次", len(fake.calls))
	}
	if len(run.Results) != 1 {
		t.Fatalf("Results 数 = %d, want 1", len(run.Results))
	}
	res := run.Results[0]
	if res.Outcome != OutcomeN3 {
		t.Errorf("Outcome = %v, want %v(预检失败按持久失败)", res.Outcome, OutcomeN3)
	}
	if !strings.Contains(res.Message, "心跳预检") {
		t.Errorf("失败原因应点名心跳预检, got %q", res.Message)
	}
	if !strings.Contains(res.Message, "n1") {
		t.Errorf("失败原因应点名节点, got %q", res.Message)
	}
	if run.Status != objectmodel.PlanStatusDirty {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusDirty)
	}
}

// TestScheduler_HeartbeatOKDispatchesOnce is the positive control for pre-check
// passing: a live node dispatches once as usual, and the pre-check must not count
// against the retry budget.
func TestScheduler_HeartbeatOKDispatchesOnce(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	probes := 0
	s := &Scheduler{
		Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(),
		HeartbeatTimeout: 30 * time.Second,
		Dispatch:         fake.dispatch,
		Probe: func(context.Context, DispatchTarget) error {
			probes++
			return nil
		},
	}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if probes != 1 {
		t.Errorf("预检次数 = %d, want 1", probes)
	}
	if len(fake.calls) != 1 {
		t.Errorf("预检通过后应正常下发一次,Dispatch 次数 = %d", len(fake.calls))
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusComplete)
	}
	if run.Results[0].Outcome != OutcomeN1 {
		t.Errorf("Outcome = %v, want %v", run.Results[0].Outcome, OutcomeN1)
	}
}

// TestScheduler_RefusalSkipsHeartbeatProbe pins the ordering: the no-rollback-point
// refusal path sends no RPC, so the pre-check must come AFTER the refusal
// decision. Otherwise a dead node would first spend a heartbeat timeout being
// probed and then be judged "no rollback point", masking the reason and wasting a timeout.
func TestScheduler_RefusalSkipsHeartbeatProbe(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapNone))
	plan := planOf(t, []objectmodel.Intent{highContainerIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	probes := 0
	s := &Scheduler{
		Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(),
		HeartbeatTimeout: 30 * time.Second,
		Dispatch:         fake.dispatch,
		Probe: func(context.Context, DispatchTarget) error {
			probes++
			return errors.New("节点已死")
		},
	}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if probes != 0 {
		t.Fatalf("无回滚点的拒绝路径不得做心跳预检,Probe 被调 %d 次", probes)
	}
	if len(fake.calls) != 0 {
		t.Errorf("拒绝路径不得下发,Dispatch 被调 %d 次", len(fake.calls))
	}
	if len(run.Results) != 1 || !strings.Contains(run.Results[0].Message, "无回滚点") {
		t.Errorf("拒绝原因必须仍是「无回滚点」, got %+v", run.Results)
	}
}

// TestScheduler_NilProbeDispatchesNormally pins the compatibility seam:
// Probe==nil means "no probe channel, skip". Many existing tests directly
// construct &Scheduler{...}; this keeps their behavior unchanged.
func TestScheduler_NilProbeDispatchesNormally(t *testing.T) {
	r := newRegistryWithNodes(t, nodeWithSnapshot("n1", snapBtrfs))
	plan := planOf(t, []objectmodel.Intent{lowIntent()}, []objectmodel.Machine{agentMachine("n1")}, 1)
	fake := &fakeDispatcher{}
	s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}

	run, err := s.Run(context.Background(), plan)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("Probe==nil 时不得改变旧行为,Dispatch 次数 = %d, want 1", len(fake.calls))
	}
	if run.Status != objectmodel.PlanStatusComplete {
		t.Errorf("Status = %q, want %q", run.Status, objectmodel.PlanStatusComplete)
	}
}

// scaleMachineID is a stable machine id for scale cases (zero-padded for sort checks).
func scaleMachineID(i int) string {
	return fmt.Sprintf("m%03d", i)
}

// scaleNodes builds n registered nodes (uniform kind so scale cases care only about scale).
func scaleNodes(n int) []Node {
	nodes := make([]Node, n)
	for i := range nodes {
		nodes[i] = nodeWithSnapshot(scaleMachineID(i), snapBtrfs)
	}
	return nodes
}

// scaleMachines builds n target machines.
func scaleMachines(n int) []objectmodel.Machine {
	machines := make([]objectmodel.Machine, n)
	for i := range machines {
		machines[i] = agentMachine(scaleMachineID(i))
	}
	return machines
}

// TestScheduler_RunReadsRegistryOnce pins Run's data path: the whole batch reads
// the registry once (one List), and the read path must not write the identity
// table — the pre-dispatch node snapshot is read-only fact, and writing it back
// would mix observations into identity.
//
// "How many reads" is not externally observable (no test-only hooks), so this
// pins the observable half: the missing-node error text is verbatim unchanged,
// and nodes.jsonl content and mtime are unchanged before and after Run.
func TestScheduler_RunReadsRegistryOnce(t *testing.T) {
	t.Run("Run 不写身份表", func(t *testing.T) {
		const n = 200
		r := newRegistryWithNodes(t, scaleNodes(n)...)
		plan := planOf(t, []objectmodel.Intent{lowIntent()}, scaleMachines(n), 50)
		before := snapshotFile(t, r.path())

		fake := &fakeDispatcher{}
		s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}
		start := time.Now()
		run, err := s.Run(context.Background(), plan)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if run.Status != objectmodel.PlanStatusComplete {
			t.Fatalf("Status = %q, want %q", run.Status, objectmodel.PlanStatusComplete)
		}
		if len(fake.calls) != n {
			t.Errorf("Dispatch 次数 = %d, want %d", len(fake.calls), n)
		}
		// A Run sending no RPC leaves only registry-side cost: the reproducible
		// measurement for the residual O(n²) pure reads.
		t.Logf("%d 节点 1 条 intent:Run 耗时 %s(fake dispatch)", n, elapsed.Round(time.Millisecond))

		after := snapshotFile(t, r.path())
		if before.sum != after.sum {
			t.Errorf("Run 改写了身份表内容:\n before %x\n after  %x", before.sum, after.sum)
		}
		if !before.mod.Equal(after.mod) {
			t.Errorf("Run 重写了身份表(mtime 变了): %s → %s", before.mod, after.mod)
		}
	})

	t.Run("缺节点文案逐字不变", func(t *testing.T) {
		const n = 200
		// Leave the last machine unregistered: the missing one is m199.
		r := newRegistryWithNodes(t, scaleNodes(n-1)...)
		plan := planOf(t, []objectmodel.Intent{lowIntent()}, scaleMachines(n), 50)

		fake := &fakeDispatcher{}
		s := &Scheduler{Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(), Dispatch: fake.dispatch}
		_, err := s.Run(context.Background(), plan)
		if err == nil {
			t.Fatal("缺一台未注册机器时必须整批拒绝")
		}
		want := "fleet: 节点 m199 未注册"
		if err.Error() != want {
			t.Errorf("错误文案 = %q, want %q(逐字不变)", err.Error(), want)
		}
		if len(fake.calls) != 0 {
			t.Errorf("缺节点时不得发 RPC,Dispatch 次数 = %d", len(fake.calls))
		}
	})
}
