package fleet

// This file pins batch splitting: the two implemented strategies count / importance
// and custom's explicit unimplemented error.

import (
	"strings"
	"testing"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// testMachines builds n machines with identical kind/level, ids m0..m{n-1}.
func testMachines(n int) []objectmodel.Machine {
	out := make([]objectmodel.Machine, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, objectmodel.Machine{
			MachineID:    "m" + string(rune('0'+i)),
			Kind:         objectmodel.MachineKindAgent,
			SupportLevel: objectmodel.SupportLevelSupported,
		})
	}
	return out
}

// TestSplitBatches_Count proves the count strategy chunks by Size with a possibly partial last batch.
func TestSplitBatches_Count(t *testing.T) {
	batches, err := SplitBatches(testMachines(3), objectmodel.Batching{Strategy: objectmodel.BatchingCount, Size: 2})
	if err != nil {
		t.Fatalf("SplitBatches: %v", err)
	}
	if len(batches) != 2 {
		t.Fatalf("批数 = %d, want 2", len(batches))
	}
	if batches[0].Index != 0 || strings.Join(batches[0].NodeIDs, ",") != "m0,m1" {
		t.Errorf("批 0 = %+v, want index=0 node_ids=m0,m1", batches[0])
	}
	if batches[1].Index != 1 || strings.Join(batches[1].NodeIDs, ",") != "m2" {
		t.Errorf("批 1 = %+v, want index=1 node_ids=m2", batches[1])
	}
}

// TestSplitBatches_CountRequiresPositiveSize proves Size must be positive under the count strategy.
func TestSplitBatches_CountRequiresPositiveSize(t *testing.T) {
	for _, size := range []int{0, -1} {
		if _, err := SplitBatches(testMachines(2), objectmodel.Batching{Strategy: objectmodel.BatchingCount, Size: size}); err == nil {
			t.Errorf("Size=%d 应被拒", size)
		}
	}
}

// TestSplitBatches_ImportanceSplitsSupportedFirst proves importance puts
// supported first and experimental second (grading honesty in action).
func TestSplitBatches_ImportanceSplitsSupportedFirst(t *testing.T) {
	machines := []objectmodel.Machine{
		{MachineID: "exp-1", Kind: objectmodel.MachineKindAgent, SupportLevel: objectmodel.SupportLevelExperimental},
		{MachineID: "sup-1", Kind: objectmodel.MachineKindAgent, SupportLevel: objectmodel.SupportLevelSupported},
		{MachineID: "exp-2", Kind: objectmodel.MachineKindAgent, SupportLevel: objectmodel.SupportLevelExperimental},
		{MachineID: "sup-2", Kind: objectmodel.MachineKindAgent, SupportLevel: objectmodel.SupportLevelSupported},
	}
	batches, err := SplitBatches(machines, objectmodel.Batching{Strategy: objectmodel.BatchingImportance})
	if err != nil {
		t.Fatalf("SplitBatches: %v", err)
	}
	if len(batches) != 2 {
		t.Fatalf("批数 = %d, want 2", len(batches))
	}
	if got := strings.Join(batches[0].NodeIDs, ","); got != "sup-1,sup-2" {
		t.Errorf("首批 = %q, want %q(supported 在前)", got, "sup-1,sup-2")
	}
	if got := strings.Join(batches[1].NodeIDs, ","); got != "exp-1,exp-2" {
		t.Errorf("次批 = %q, want %q(experimental 在后)", got, "exp-1,exp-2")
	}
}

// TestSplitBatches_ImportanceSkipsEmptyBatch proves an empty group emits no empty batch.
func TestSplitBatches_ImportanceSkipsEmptyBatch(t *testing.T) {
	batches, err := SplitBatches(testMachines(2), objectmodel.Batching{Strategy: objectmodel.BatchingImportance})
	if err != nil {
		t.Fatalf("SplitBatches: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("批数 = %d, want 1(全 supported 不产生空批)", len(batches))
	}
	if batches[0].Index != 0 {
		t.Errorf("Index = %d, want 0(索引连续)", batches[0].Index)
	}
}

// TestSplitBatches_CustomIsUnimplemented proves the custom strategy is
// explicitly unimplemented (rather than silently falling back to another).
func TestSplitBatches_CustomIsUnimplemented(t *testing.T) {
	_, err := SplitBatches(testMachines(2), objectmodel.Batching{Strategy: objectmodel.BatchingCustom})
	if err == nil {
		t.Fatal("custom 策略必须显式报未实现")
	}
	if !strings.Contains(err.Error(), "custom") {
		t.Errorf("报错未点名 custom: %v", err)
	}
}

// TestSplitBatches_UnknownStrategyIsRejected proves off-table strategies are rejected (fail-closed).
func TestSplitBatches_UnknownStrategyIsRejected(t *testing.T) {
	if _, err := SplitBatches(testMachines(2), objectmodel.Batching{Strategy: objectmodel.BatchingStrategy("bogus")}); err == nil {
		t.Fatal("表外策略必须被拒")
	}
}

// TestComputeBlastRadius_CountAndBreakdown proves the blast radius count and per-kind breakdown.
func TestComputeBlastRadius_CountAndBreakdown(t *testing.T) {
	intents := []objectmodel.Intent{
		{Kind: objectmodel.KindPackage, Target: "nginx", RiskClass: objectmodel.RiskClassLow},
		{Kind: objectmodel.KindPackage, Target: "curl", RiskClass: objectmodel.RiskClassLow},
		{Kind: objectmodel.KindService, Target: "nginx.service", RiskClass: objectmodel.RiskClassLow},
	}
	got := ComputeBlastRadius(intents, testMachines(3))
	if got.Count != 3 {
		t.Errorf("Count = %d, want 3", got.Count)
	}
	if got.KindBreakdown["package"] != 2 || got.KindBreakdown["service"] != 1 {
		t.Errorf("KindBreakdown = %v, want package:2 service:1", got.KindBreakdown)
	}
}

// TestComputeBlastRadius_MaxRiskHighWhenAnyHigh proves any high-risk intent makes the overall risk high.
func TestComputeBlastRadius_MaxRiskHighWhenAnyHigh(t *testing.T) {
	intents := []objectmodel.Intent{
		{Kind: objectmodel.KindPackage, Target: "nginx", RiskClass: objectmodel.RiskClassLow},
		{Kind: objectmodel.KindPackage, Target: "kernel-core", RiskClass: objectmodel.RiskClassHigh},
	}
	if got := ComputeBlastRadius(intents, testMachines(2)); got.MaxRisk != objectmodel.RiskClassHigh {
		t.Errorf("MaxRisk = %q, want %q", got.MaxRisk, objectmodel.RiskClassHigh)
	}
}
