// Package printer abstracts the 3D printer. Today the only implementation is
// a simulator; a real one (e.g. OctoPrint/Moonraker G-code streaming per
// layer) would satisfy the same interface.
package printer

import (
	"context"
	"time"

	"github.com/grigoscope/payprint/internal/job"
)

// Printer prints one layer at a time. PrintLayer must return only after the
// layer is done, or with ctx.Err() if printing was aborted.
type Printer interface {
	Name() string
	PrintLayer(ctx context.Context, jobID string, layer job.Layer) error
}

// Simulator pretends to print: each layer takes a fixed time.
type Simulator struct {
	LayerTime time.Duration
}

// Name implements Printer.
func (s *Simulator) Name() string { return "simulator" }

// PrintLayer implements Printer.
func (s *Simulator) PrintLayer(ctx context.Context, _ string, _ job.Layer) error {
	t := time.NewTimer(s.LayerTime)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
