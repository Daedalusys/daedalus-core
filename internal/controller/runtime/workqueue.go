package runtime

import (
	"context"
	"sync/atomic"
)

// Workqueue interface: Enqueue adds an event; Run consumes events and calls the
// handler; Len reports the current length.
type Workqueue interface {
	Enqueue(ev Event)
	Run(ctx context.Context, handler func(Event)) error
	Len() int
}

// channelWorkqueue is a channel-based workqueue; backoff is left as an
// unimplemented seam.
type channelWorkqueue struct {
	ch chan Event
	n  atomic.Int64
}

// NewChannelWorkqueue constructs a channel-based workqueue (buffer 256).
func NewChannelWorkqueue() Workqueue {
	return &channelWorkqueue{ch: make(chan Event, 256)}
}

// Enqueue enqueues without blocking; it drops when full (leaving a backoff seam).
func (w *channelWorkqueue) Enqueue(ev Event) {
	select {
	case w.ch <- ev:
		w.n.Add(1)
	default:
	}
}

// Run blocks consuming the channel until ctx is canceled.
func (w *channelWorkqueue) Run(ctx context.Context, handler func(Event)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-w.ch:
			handler(ev)
			w.n.Add(-1)
		}
	}
}

// Len returns the current number of unprocessed events.
func (w *channelWorkqueue) Len() int { return int(w.n.Load()) }
