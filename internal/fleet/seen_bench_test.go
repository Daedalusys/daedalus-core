package fleet

// This file measures issue #184's metric: the registry's pure-read cost. MarkSeen
// replays the whole identity table for its "unregistered check" (400 machines =
// 400 decodes), while Run already read it once before the batch and verified each
// machine; markSeenKnown uses the "caller verified" contract and does not read
// the table on the hot path.
//
// All three benchmarks share the same 400-machine fixture so before/after can be
// compared item by item (metric in the report).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
)

// benchNodeCount is the scale benchmark's node count: issue #184's quadratic curve is already steep at 400.
const benchNodeCount = 400

// benchNodeID is a stable node id for scale benchmarks.
func benchNodeID(i int) string {
	return fmt.Sprintf("m%03d", i)
}

// newBenchRegistry builds a registry with n registered nodes and returns the id list (index-aligned).
func newBenchRegistry(b *testing.B, n int) (*Registry, []string) {
	b.Helper()
	b.Setenv(FleetDirEnv, b.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		b.Fatalf("OpenRegistry: %v", err)
	}
	ids := make([]string, n)
	for i := range ids {
		ids[i] = benchNodeID(i)
		if err := r.Put(testNode(ids[i])); err != nil {
			b.Fatalf("Put %s: %v", ids[i], err)
		}
	}
	return r, ids
}

// BenchmarkRegistry_MarkSeen_400 measures MarkSeen's per-call cost (with the
// unregistered check): each call replays 400 identity rows.
func BenchmarkRegistry_MarkSeen_400(b *testing.B) {
	r, ids := newBenchRegistry(b, benchNodeCount)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.MarkSeen(ids[i%len(ids)], 1700000000+int64(i)); err != nil {
			b.Fatalf("MarkSeen: %v", err)
		}
	}
}

// BenchmarkRegistry_MarkSeenKnown_400 is the hot-path metric on the same fixture:
// the caller already holds the identity snapshot and verified registration, so
// markSeenKnown just appends + one stat.
func BenchmarkRegistry_MarkSeenKnown_400(b *testing.B) {
	r, ids := newBenchRegistry(b, benchNodeCount)
	all, err := r.List()
	if err != nil {
		b.Fatalf("List: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.markSeenKnown(ids[i%len(ids)], 1700000000+int64(i), all); err != nil {
			b.Fatalf("markSeenKnown: %v", err)
		}
	}
}

// benchPlan builds a valid Plan shaped like planOf's (planOf takes *testing.T, unusable in benchmarks).
func benchPlan(b *testing.B, n int) objectmodel.Plan {
	b.Helper()
	machines := make([]objectmodel.Machine, n)
	for i := range machines {
		machines[i] = agentMachine(benchNodeID(i))
	}
	p := objectmodel.Plan{
		ID:       "0123456789abcdef",
		Intents:  []objectmodel.Intent{lowIntent()},
		Machines: machines,
		Batching: objectmodel.Batching{Strategy: objectmodel.BatchingCount, Size: 50},
		BlastRadius: objectmodel.BlastRadius{
			Count:       n,
			MaxRisk:     objectmodel.Plan{Intents: []objectmodel.Intent{lowIntent()}}.MaxRisk(),
			MaxDowntime: 30 * time.Second,
		},
	}
	if err := p.Validate(); err != nil {
		b.Fatalf("基准 Plan 不合法: %v", err)
	}
	return p
}

// benchDispatch is the minimal dispatch implementation for benchmarks: no RPC and no bookkeeping.
//
// It avoids scheduler_test.go's fakeDispatcher: that scans call history on every
// dispatch to count "which call", which is itself O(n²) at 400 machines × many
// iterations and would drown the registry cost under test. Benchmarks care only
// about Run's registry-side overhead.
func benchDispatch(context.Context, DispatchTarget) (StepResult, error) {
	return StepResult{
		Outcome: OutcomeN1,
		Result:  agentv1.ApplyIntentResult_APPLY_INTENT_RESULT_SUCCESS,
		TxID:    "tx-bench",
	}, nil
}

// BenchmarkScheduler_Run_400Nodes is the end-to-end metric: 400 machines × 1
// low-risk intent, 800 markSeen calls per Run (excluding network and fake
// dispatch bookkeeping).
func BenchmarkScheduler_Run_400Nodes(b *testing.B) {
	r, _ := newBenchRegistry(b, benchNodeCount)
	plan := benchPlan(b, benchNodeCount)
	s := &Scheduler{
		Registry: r, RetryMax: 3, Now: time.Now, Policy: policy.Default(),
		Dispatch: benchDispatch,
	}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Run(ctx, plan); err != nil {
			b.Fatalf("Run: %v", err)
		}
	}
}
