package runtime

import (
	"sync"

	"github.com/Daedalusys/daedalus-core/internal/controller"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// Registry is the per-kind ReconcileFunc registry (concurrency-safe).
type Registry struct {
	mu    sync.RWMutex
	funcs map[objectmodel.Kind]controller.ReconcileFunc
}

// Register registers (or overrides) the ReconcileFunc for a kind.
func (r *Registry) Register(k objectmodel.Kind, f controller.ReconcileFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.funcs == nil {
		r.funcs = map[objectmodel.Kind]controller.ReconcileFunc{}
	}
	r.funcs[k] = f
}

// Get returns the ReconcileFunc for a kind; ok=false means unregistered.
func (r *Registry) Get(k objectmodel.Kind) (controller.ReconcileFunc, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	f, ok := r.funcs[k]
	return f, ok
}
