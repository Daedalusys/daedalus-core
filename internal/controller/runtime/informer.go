package runtime

import (
	"context"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/desiredview"
	"github.com/Daedalusys/daedalus-sdk/objectmodel"
)

// EventType marks the event type (only Updated is emitted).
type EventType string

const (
	EventUpdated EventType = "Updated"
)

// Event is the minimal payload pushed by the informer: which resource changed
// and its source_tx.
type Event struct {
	Kind     objectmodel.Kind
	Name     string
	Type     EventType
	SourceTx string
}

// Informer interface: Run produces the event channel and Stop terminates polling.
type Informer interface {
	Run(ctx context.Context, interval time.Duration) (<-chan Event, error)
	Stop()
}

// pollingInformer polls desiredview on each tick and emits an Updated event
// whose source_tx differs from the last seen value.
type pollingInformer struct {
	view *desiredview.View
	seen map[objectmodel.Kind]map[string]string
	stop chan struct{}
}

// NewPollingInformer constructs a polling informer (the view is immutable).
func NewPollingInformer(view *desiredview.View) Informer {
	return &pollingInformer{
		view: view,
		seen: map[objectmodel.Kind]map[string]string{},
		stop: make(chan struct{}),
	}
}

// Run starts a background goroutine that emits periodically; the channel is
// buffered at 64 and drops on full (leaving a seam for backoff).
func (p *pollingInformer) Run(ctx context.Context, interval time.Duration) (<-chan Event, error) {
	ch := make(chan Event, 64)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.stop:
				return
			case <-ticker.C:
				for _, e := range p.view.Entries() {
					if last, ok := p.seen[e.Kind][e.Name]; ok && last == e.SourceTx {
						continue
					}
					if p.seen[e.Kind] == nil {
						p.seen[e.Kind] = map[string]string{}
					}
					p.seen[e.Kind][e.Name] = e.SourceTx
					select {
					case ch <- Event{Kind: e.Kind, Name: e.Name, Type: EventUpdated, SourceTx: e.SourceTx}:
					default:
						// non-blocking drop; backoff is left as a seam
					}
				}
			}
		}
	}()
	return ch, nil
}

// Stop terminates polling by closing the stop channel.
func (p *pollingInformer) Stop() {
	close(p.stop)
}
