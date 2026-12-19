// batching.go splits a Plan's target machines into sub-batches and recomputes
// the blast radius.
//
// count chunks by machine count; importance splits into two batches by
// support_level (supported first, experimental second; an empty group emits no
// batch); custom is explicitly unimplemented and errors instead of silently
// falling back to another strategy.
package fleet

import (
	"fmt"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// Batch is a pending sub-batch: Index runs contiguously from 0 and NodeIDs
// holds the batch's node_id list.
type Batch struct {
	Index   int      `json:"index"`
	NodeIDs []string `json:"node_ids"`
}

// SplitBatches splits machines into sub-batches according to b.
func SplitBatches(machines []objectmodel.Machine, b objectmodel.Batching) ([]Batch, error) {
	switch b.Strategy {
	case objectmodel.BatchingCount:
		if b.Size <= 0 {
			return nil, fmt.Errorf("fleet: batching.strategy=count 需 size>0, got %d", b.Size)
		}
		return chunkBySize(machines, b.Size), nil
	case objectmodel.BatchingImportance:
		return chunkByImportance(machines), nil
	case objectmodel.BatchingCustom:
		return nil, fmt.Errorf("fleet: batching.strategy=custom 未实现(P0.5 只做 count/importance)")
	}
	return nil, fmt.Errorf("fleet: batching.strategy 表外值 %q(P0.5 只做 count/importance)", b.Strategy)
}

// chunkBySize chunks sequentially by machine count.
func chunkBySize(machines []objectmodel.Machine, size int) []Batch {
	out := []Batch{}
	for start := 0; start < len(machines); start += size {
		end := start + size
		if end > len(machines) {
			end = len(machines)
		}
		out = append(out, Batch{Index: len(out), NodeIDs: machineIDs(machines[start:end])})
	}
	return out
}

// chunkByImportance puts supported before experimental; an empty group emits no batch.
func chunkByImportance(machines []objectmodel.Machine) []Batch {
	var supported, experimental []objectmodel.Machine
	for _, m := range machines {
		if m.SupportLevel == objectmodel.SupportLevelSupported {
			supported = append(supported, m)
		} else {
			experimental = append(experimental, m)
		}
	}
	out := []Batch{}
	for _, group := range [][]objectmodel.Machine{supported, experimental} {
		if len(group) == 0 {
			continue
		}
		out = append(out, Batch{Index: len(out), NodeIDs: machineIDs(group)})
	}
	return out
}

// machineIDs returns the node_id list of one group of machines.
func machineIDs(machines []objectmodel.Machine) []string {
	out := make([]string, 0, len(machines))
	for _, m := range machines {
		out = append(out, m.MachineID)
	}
	return out
}

// ComputeBlastRadius recomputes the declared blast radius: count = number of
// target machines, breakdown counts intents by resource kind, and max risk is
// the maximum risk across intents. MaxDowntime is not inferred here (human
// review supplies it at submission), so it stays zero.
func ComputeBlastRadius(intents []objectmodel.Intent, machines []objectmodel.Machine) objectmodel.BlastRadius {
	breakdown := make(map[string]int, len(intents))
	for _, in := range intents {
		breakdown[string(in.Kind)]++
	}
	return objectmodel.BlastRadius{
		Count:         len(machines),
		KindBreakdown: breakdown,
		MaxRisk:       objectmodel.Plan{Intents: intents}.MaxRisk(),
	}
}
