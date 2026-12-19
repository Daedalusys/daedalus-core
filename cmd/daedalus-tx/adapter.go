package main

// adapter.go -- transaction adapter registry.
//
// Adapters implement domain-specific mutate/invert semantics; the tx layer
// (internal/tx) owns only the state machine and log and knows nothing about
// adapters (see internal/tx package doc). Test-only noop/failapply/nobefore
// adapters call RegisterAdapter only from _test.go and never enter the
// production binary.

import (
	"context"
	"encoding/json"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

// Adapter executes one transaction step. Its three stages align with the tx
// state machine:
//   - Propose: builds the step snapshot during proposed (before = state needed
//     for rollback, after = target state) with no side effects; tx.Step persists
//     the returned before/after verbatim.
//   - Apply: applies side effects and returns a normalized OpResult; failure is
//     expressed as Returncode!=0 or Error!="".
//   - Rollback: restores the original state from step.BeforeState and returns
//     the result.
//
// Invariant: only a non-empty before means there is something reversible
// (BuildRollbackPlan uses this to select rollback steps).
type Adapter interface {
	Propose(ctx context.Context, args json.RawMessage) (before, after json.RawMessage, err error)
	Apply(ctx context.Context, step tx.Step) tx.OpResult
	Rollback(ctx context.Context, step tx.Step) tx.OpResult
}

// registry maps adapter name to implementation.
var registry = map[string]Adapter{}

func init() {
	// service.set -- user-scope systemd unit lifecycle adapter (see service_set.go).
	RegisterAdapter("service.set", serviceSetAdapter{})
	// package.set -- package lifecycle adapter (see package_set.go).
	RegisterAdapter("package.set", packageSetAdapter{})
	// disk.clean -- disk cleanup adapter (see disk_clean.go; daedalus.diskclean write channel).
	RegisterAdapter("disk.clean", diskCleanAdapter{})
	// organize.move -- file organization/move adapter (see organize_move.go; daedalus.organize write channel).
	RegisterAdapter("organize.move", organizeMoveAdapter{})
	// task.set -- task lifecycle adapter (see task_set.go; user-scope systemd timer lifecycle).
	RegisterAdapter("task.set", taskSetAdapter{})
	// container.set -- container lifecycle adapter (see container_set.go; rootless podman, A-form).
	RegisterAdapter("container.set", containerSetAdapter{})
	// policy.set -- policy lifecycle adapter (see policy_set.go; manager-only, euid==0 gate, absent writes the sentinel to trigger fail-closed).
	RegisterAdapter("policy.set", policySetAdapter{})
}

// RegisterAdapter registers an adapter; a duplicate name overwrites the prior registration.
func RegisterAdapter(name string, a Adapter) { registry[name] = a }

// lookupAdapter looks up an adapter by name; ok=false means unregistered (propose exits 1).
func lookupAdapter(name string) (Adapter, bool) {
	a, ok := registry[name]
	return a, ok
}
