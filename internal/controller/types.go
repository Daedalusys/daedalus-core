// Contract types for package controller (wire contract of the v2 controller
// runtime; changing them is breaking).
//
// This file holds pure types (the envelope aliases the SDK) and JSON tags only:
// no function bodies, methods, constructors or Validate — validation belongs to
// the v2 runtime and the v1 reservation package stays unwired. The serialized
// shape is pinned byte-for-byte by the golden round-trip tests (key order =
// field declaration order); any drift must update the test before the type.
package controller

import (
	"context"
	"time"

	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// Object is the top-level contract object consumed by the v2 controller
// runtime reconciliation loop. The single source of truth for its shape is the
// SDK objectmodel (the plugins repo needs to import it and cannot reach this
// internal package); aliasing it here keeps the v1 wire contract and golden
// byte shape unchanged.
type (
	Object         = objectmodel.Object
	Metadata       = objectmodel.Metadata
	Status         = objectmodel.Status
	Condition      = objectmodel.Condition
	OwnerReference = objectmodel.OwnerReference
	Finalizer      = objectmodel.Finalizer
)

// Result is the verb handler's return contract (requeue_after_ns is a
// non-negative nanosecond count; zero omits it).
type Result struct {
	Requeue      bool          `json:"requeue"`
	RequeueAfter time.Duration `json:"requeue_after_ns,omitempty"`
}

// Op is a wire-protocol token of the standard verb grammar (lowercase;
// VISION.md §6 corresponds verbatim to this constant table, and this file wins
// on conflict, with the doc updated to match — one-way normative to avoid a
// second source of truth).
//
// Note the distinction: begin/propose are not verbs — transaction lifecycle
// primitives (begin→propose→apply→rollback) are not resource operations and
// are carried by daedalus-tx subcommands; this table holds resource-operation
// verbs only.
type Op string

const (
	OpQuery    Op = "query"    // observe: read a single instance (matches service.query and peers)
	OpList     Op = "list"     // observe: read a collection (matches service.list)
	OpSet      Op = "set"      // declare: drive toward desired_state (v1 implements only service via daedalus-tx)
	OpDelete   Op = "delete"   // declare: semantics = desired_state reaches DesiredStateAbsent; v1 implements no delete adapter
	OpApply    Op = "apply"    // execute: commit transaction (implemented: daedalus-tx apply subcommand, verbatim)
	OpRollback Op = "rollback" // execute: roll back transaction (implemented: daedalus-tx rollback, verbatim)
	OpStatus   Op = "status"   // execute: transaction status (implemented: daedalus-tx status, verbatim)
)

// DesiredStateAbsent is the sentinel value of the delete verb in the
// desired_state vocabulary; each kind's delete semantics belong to its provider,
// and this layer pins the token only.
const DesiredStateAbsent = "absent"

// ReconcileFunc is the v2 controller runtime reconcile callback: invoked once
// when a Watch event arrives or a fallback trigger fires. This package has no
// callers in v1 — the type is the seam named by the "contract seam, zero
// runtime" row of the VISION.md §5 parity table and provides no default
// implementation.
type ReconcileFunc func(ctx context.Context, obj Object) (Result, error)

// AdmissionOp is the admission operation token of write verbs (its values are
// the strings of OpSet and OpDelete).
type AdmissionOp string

// Decision is an admission decision.
type Decision struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

// AdmissionFunc is the seam for the v2 dynamic admission chain. The framework
// pins v1 static admission to a single policy.toml implementation (fail-closed);
// this type is an insertion point for the v2 chain, not a second source of
// truth for the enforce values, which the SDK policy package owns exclusively.
type AdmissionFunc func(op AdmissionOp, obj Object) Decision
