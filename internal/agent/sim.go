package agent

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Sim is a printer that only pretends: each layer takes LayerTime. It lets
// the operator try the whole flow without a printer.
type Sim struct {
	LayerTime time.Duration

	mu     sync.Mutex
	state  string
	detail string
}

// Name implements Driver.
func (s *Sim) Name() string { return "Simulated printer (no hardware)" }

// Status implements Driver.
func (s *Sim) Status() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == "" {
		return "idle", ""
	}
	return s.state, s.detail
}

func (s *Sim) set(state, detail string) {
	s.mu.Lock()
	s.state, s.detail = state, detail
	s.mu.Unlock()
}

// Load implements Driver.
func (s *Sim) Load(_ context.Context, _ string, _ []byte, ends []int64) error {
	s.set("ready", fmt.Sprintf("job loaded, %d layers", len(ends)))
	return nil
}

// PrintLayer implements Driver.
func (s *Sim) PrintLayer(ctx context.Context, _ string, n int) error {
	s.set("printing", fmt.Sprintf("layer %d", n))
	t := time.NewTimer(s.LayerTime)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	}
	s.set("paused", fmt.Sprintf("layer %d done, waiting for payment of the next one", n))
	return nil
}

// Stop implements Driver.
func (s *Sim) Stop(context.Context, string) error {
	s.set("idle", "stopped")
	return nil
}

// Done implements Driver.
func (s *Sim) Done(context.Context, string) error {
	s.set("idle", "finished: take the part off the bed")
	return nil
}
