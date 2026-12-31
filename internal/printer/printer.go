// Package printer abstracts the 3D printer: a simulator, and Moonraker for
// a real Klipper printer that prints the uploaded G-code layer by layer.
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

// Finisher is implemented by printers that must act once a job will print
// no more layers: completed is false after a stop, a payment timeout or the
// payer's close_start.
type Finisher interface {
	Finish(ctx context.Context, jobID string, completed bool) error
}

// GCodeOnly is implemented by printers that print uploaded G-code only.
type GCodeOnly interface {
	NeedsGCode() bool
}

// Operated is implemented by printers an operator runs: orders wait for the
// operator to accept them before a deposit.
type Operated interface {
	NeedsOperator() bool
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
