package main

// adapters_test.go -- test-only adapters (registered during _test runs only;
// the production registry stays empty).
//
//   - noop:       Propose returns non-empty before/after (so the step enters the
//                 rollback plan), Apply/Rollback both succeed;
//   - failapply:  Propose returns a non-empty before, Apply always fails
//                 (Returncode 1 + Error) -- the stub for the "failed step ->
//                 MarkFailed + partial rollback" test;
//   - nobefore:   Propose returns an **empty** before -- such a step stays out of
//                 the rollback plan (BuildRollbackPlan filters on non-empty
//                 BeforeState), pinning the "no snapshot, no inverse" filter.
//
// Registered via init: it takes effect when go test loads this file, while a
// `go build` production binary never includes them.

import (
	"context"
	"encoding/json"

	"github.com/Daedalusys/daedalus-core/internal/tx"
)

func init() {
	RegisterAdapter("noop", noopAdapter{})
	RegisterAdapter("failapply", failApplyAdapter{})
	RegisterAdapter("nobefore", noBeforeAdapter{})
}

type noopAdapter struct{}

func (noopAdapter) Propose(_ context.Context, args json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	return json.RawMessage(`{"before":"snapshot"}`), json.RawMessage(`{"after":` + string(args) + `}`), nil
}
func (noopAdapter) Apply(_ context.Context, _ tx.Step) tx.OpResult {
	return tx.OpResult{Returncode: 0, Stdout: "noop ok"}
}
func (noopAdapter) Rollback(_ context.Context, _ tx.Step) tx.OpResult {
	return tx.OpResult{Returncode: 0, Stdout: "noop rb"}
}

type failApplyAdapter struct{}

func (failApplyAdapter) Propose(_ context.Context, _ json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	return json.RawMessage(`{"before":"snapshot"}`), json.RawMessage(`{}`), nil
}
func (failApplyAdapter) Apply(_ context.Context, s tx.Step) tx.OpResult {
	return tx.OpResult{Returncode: 1, Error: "boom"}
}
func (failApplyAdapter) Rollback(_ context.Context, _ tx.Step) tx.OpResult {
	return tx.OpResult{Returncode: 0, Stdout: "failapply rb"}
}

type noBeforeAdapter struct{}

func (noBeforeAdapter) Propose(_ context.Context, _ json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	return nil, json.RawMessage(`{"after":"x"}`), nil // empty before -> not in the rollback plan
}
func (noBeforeAdapter) Apply(_ context.Context, _ tx.Step) tx.OpResult {
	return tx.OpResult{Returncode: 0}
}
func (noBeforeAdapter) Rollback(_ context.Context, _ tx.Step) tx.OpResult {
	return tx.OpResult{Returncode: 0}
}
