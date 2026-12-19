package runtime

import (
	"context"
	"fmt"

	"github.com/Daedalusys/daedalus-core/internal/controller"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// Reconciler feeds an Event to the registered ReconcileFunc and enforces
// generation gating: it fires only when
// metadata.generation > status.observed_generation.
type Reconciler struct {
	reg       *Registry
	objectFor func(objectmodel.Kind, string) (controller.Object, error)
}

// NewReconciler constructs a Reconciler; objectFor provides the resource's
// current Object.
func NewReconciler(reg *Registry, objectFor func(objectmodel.Kind, string) (controller.Object, error)) *Reconciler {
	return &Reconciler{reg: reg, objectFor: objectFor}
}

// Reconcile handles one event: an unregistered kind errors; an up-to-date
// generation skips; otherwise it calls the handler.
func (r *Reconciler) Reconcile(ctx context.Context, ev Event) (controller.Result, error) {
	fn, ok := r.reg.Get(ev.Kind)
	if !ok {
		return controller.Result{}, fmt.Errorf("runtime: 未注册 kind %q", ev.Kind)
	}
	obj, err := r.objectFor(ev.Kind, ev.Name)
	if err != nil {
		return controller.Result{}, err
	}
	if obj.Metadata.Generation <= obj.Status.ObservedGeneration {
		return controller.Result{}, nil // up-to-date, skip
	}
	return fn(ctx, obj)
}
