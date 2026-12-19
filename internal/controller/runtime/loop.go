package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/controller"
	"github.com/Daedalusys/daedalus-core/internal/desiredview"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
	"github.com/Daedalusys/daedalus-sdk/policy"
	"github.com/Daedalusys/daedalus-sdk/state"
)

// viewLoader / stateReader are package-level injectable functions (test doubles
// use them); production code keeps the defaults pointing at desiredview.Load
// and state.Read.
var (
	viewLoader  = func() (*desiredview.View, error) { return desiredview.Load() }
	stateReader = func() ([]state.StateEntry, error) { return state.Read(time.Time{}) }
)

// SetViewLoaderForTest / SetStateReaderForTest / ResetInjections are test hooks.
// Production code must not call them; tests restore the defaults with
// t.Cleanup(ResetInjections).
func SetViewLoaderForTest(fn func() (*desiredview.View, error))   { viewLoader = fn }
func SetStateReaderForTest(fn func() ([]state.StateEntry, error)) { stateReader = fn }
func ResetInjections() {
	viewLoader = func() (*desiredview.View, error) { return desiredview.Load() }
	stateReader = func() ([]state.StateEntry, error) { return state.Read(time.Time{}) }
}

// ObjectFromViewAndState reads viewLoader + stateReader and builds a
// controller.Object. Generation = view size (placeholder; backfilled by the
// provider apply after the first reconcile); ObservedGeneration = 0.
func ObjectFromViewAndState(kind objectmodel.Kind, name string) (controller.Object, error) {
	v, err := viewLoader()
	if err != nil {
		return controller.Object{}, fmt.Errorf("runtime: %w", err)
	}
	for _, e := range v.Entries() {
		if e.Kind == kind && e.Name == name {
			spec, _ := json.Marshal(objectmodel.ResourceSpec{DesiredState: e.DesiredState})
			return controller.Object{
				Kind:     kind,
				Metadata: controller.Metadata{Name: name, Generation: int64(len(v.Entries()))},
				Spec:     spec,
			}, nil
		}
	}
	return controller.Object{}, fmt.Errorf("runtime: view 中无 kind=%s name=%s 条目", kind, name)
}

// RunLoop is the controller main loop: view + observed → informer → filter
// (drop when mode != managed/reconcile) → synchronously call reconciler and
// driver.
func RunLoop(
	ctx context.Context,
	interval time.Duration,
	reg *Registry,
	modeFor func(objectmodel.Kind, string) policy.OwnershipMode,
	objectFor func(objectmodel.Kind, string) (controller.Object, error),
) error {
	view, err := viewLoader()
	if err != nil {
		return fmt.Errorf("runtime: load view: %w", err)
	}
	inf := NewPollingInformer(view)
	defer inf.Stop()
	evCh, err := inf.Run(ctx, interval)
	if err != nil {
		return fmt.Errorf("runtime: informer: %w", err)
	}
	rec := NewReconciler(reg, objectFor)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-evCh:
			if !ok {
				return nil
			}
			if modeFor(ev.Kind, ev.Name) != policy.OwnershipManagedReconcile {
				continue
			}
			if _, err := rec.Reconcile(ctx, ev); err != nil {
				// swallow here so one reconcile failure does not block the
				// pipeline; backoff is left as a future seam
				_ = err
			}
		}
	}
}
