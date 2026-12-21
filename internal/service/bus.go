package service

import (
	"sync"

	"github.com/grigoscope/payprint/internal/store"
)

// bus fans out committed job events to live SSE subscribers.
type bus struct {
	mu   sync.Mutex
	subs map[string]map[chan store.Event]struct{}
}

func newBus() *bus { return &bus{subs: map[string]map[chan store.Event]struct{}{}} }

func (b *bus) subscribe(jobID string) (<-chan store.Event, func()) {
	ch := make(chan store.Event, 64)
	b.mu.Lock()
	if b.subs[jobID] == nil {
		b.subs[jobID] = map[chan store.Event]struct{}{}
	}
	b.subs[jobID][ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[jobID][ch]; ok {
			delete(b.subs[jobID], ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// publish never blocks: a subscriber that falls behind misses live events
// and recovers them from the store on reconnect (Last-Event-ID).
func (b *bus) publish(events []store.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range events {
		for ch := range b.subs[e.JobID] {
			select {
			case ch <- e:
			default:
			}
		}
	}
}
