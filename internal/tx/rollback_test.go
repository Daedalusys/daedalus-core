// BuildRollbackPlan tests: reverse order + dropping inverse-less steps + purity,
// plus the applied-state freeze chain.
package tx

import (
	"encoding/json"
	"testing"
)

func TestBuildRollbackPlan_ReversesAndFilters(t *testing.T) {
	// Given: 3 steps — step 1 has no BeforeState (pure probe, no inverse), the rest have snapshots.
	steps := []Step{
		{Index: 0, Adapter: "a", BeforeState: json.RawMessage(`{"s":0}`)},
		{Index: 1, Adapter: "probe-only"},
		{Index: 2, Adapter: "c", BeforeState: json.RawMessage(`{"s":2}`)},
	}

	// When
	plan := BuildRollbackPlan(steps)

	// Then: reverse order (2 before 0), inverse-less steps dropped, payloads preserved verbatim.
	if len(plan.Steps) != 2 {
		t.Fatalf("回滚计划应只剩 2 步,实得 %d", len(plan.Steps))
	}
	if plan.Steps[0].Adapter != "c" || plan.Steps[1].Adapter != "a" {
		t.Fatalf("未逆序: %s, %s", plan.Steps[0].Adapter, plan.Steps[1].Adapter)
	}
	if string(plan.Steps[0].BeforeState) != `{"s":2}` {
		t.Fatalf("BeforeState 载荷漂移: %s", plan.Steps[0].BeforeState)
	}

	// Purity: the input is not mutated (callers can still reuse steps safely).
	if len(steps) != 3 || steps[1].BeforeState != nil {
		t.Fatalf("BuildRollbackPlan 污染了入参: %+v", steps)
	}
}

func TestBuildRollbackPlan_Empty(t *testing.T) {
	if plan := BuildRollbackPlan(nil); len(plan.Steps) != 0 {
		t.Fatalf("空输入应得空计划: %+v", plan.Steps)
	}
	if plan := BuildRollbackPlan([]Step{{Index: 0, Adapter: "no-snap"}}); len(plan.Steps) != 0 {
		t.Fatalf("全无逆输入应得空计划: %+v", plan.Steps)
	}
}

// TestTx_MarkApplied_PersistsRollbackPlan locks the lifecycle-to-generator wiring:
// MarkApplied freezes the plan into the log, and the persisted shape is the same
// reverse-filtered step set.
func TestTx_MarkApplied_PersistsRollbackPlan(t *testing.T) {
	useTxDir(t)
	tx := mustBegin(t)
	if err := tx.Append(Step{Adapter: "a", BeforeState: json.RawMessage(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Append(Step{Adapter: "probe"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Append(Step{Adapter: "b", BeforeState: json.RawMessage(`{"n":3}`)}); err != nil {
		t.Fatal(err)
	}
	if err := tx.MarkApplying(); err != nil {
		t.Fatal(err)
	}
	if err := tx.MarkApplied(); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(tx.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.RollbackPlan.Steps) != 2 ||
		loaded.RollbackPlan.Steps[0].Adapter != "b" ||
		loaded.RollbackPlan.Steps[1].Adapter != "a" {
		t.Fatalf("持久化回滚计划未逆序筛选: %+v", loaded.RollbackPlan.Steps)
	}
	// Forward steps remain intact (the plan is a derived view, not consumed by execution).
	if len(loaded.Steps) != 3 {
		t.Fatalf("正向步骤被破坏: %d", len(loaded.Steps))
	}
}
