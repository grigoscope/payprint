package printer_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/gcode"
	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/printer/moonrakertest"
)

func setup(t *testing.T) (*moonrakertest.Fake, *printer.Moonraker, []byte, []job.Layer) {
	t.Helper()
	fake := moonrakertest.New()
	t.Cleanup(fake.Close)
	src := []byte(gcodetest.Write(gcodetest.Default()))
	r, err := gcode.Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	m := &printer.Moonraker{URL: fake.URL, ChunkLines: 25, Source: func(context.Context, string) ([]byte, error) { return src, nil }}
	return fake, m, src, job.GCodeLayers(r)
}

// Each layer is sent exactly as it is in the file, in chunks, then M400 so
// PrintLayer returns only when the moves are done.
func TestMoonrakerSendsTheLayerThenWaits(t *testing.T) {
	fake, m, src, layers := setup(t)
	ctx := context.Background()
	if err := m.Check(ctx); err != nil {
		t.Fatal(err)
	}
	for _, l := range layers[:3] {
		if err := m.PrintLayer(ctx, "j1", l); err != nil {
			t.Fatal(err)
		}
	}
	got := fake.Scripts()
	var sent []string
	m400 := 0
	for _, s := range got {
		if s == "M400" {
			m400++
			continue
		}
		if n := strings.Count(s, "\n") + 1; n > 25 {
			t.Fatalf("chunk of %d lines, want at most 25", n)
		}
		sent = append(sent, s)
	}
	if m400 != 3 || got[len(got)-1] != "M400" {
		t.Fatalf("M400 sent %d times, last script %q", m400, got[len(got)-1])
	}
	want := strings.TrimRight(string(src[:layers[2].GCode.End]), "\n")
	if strings.Join(sent, "\n") != want {
		t.Fatal("scripts sent are not layers 1-3 of the file")
	}
	if err := m.Finish(ctx, "j1", true); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.Scripts()); n != len(got) {
		t.Fatal("a completed job must not run the stop sequence (the file's end G-code already ran)")
	}
}

// A stop during a layer: sending ends at a chunk boundary, the stop
// sequence runs after the chunk in flight, and nothing of the job follows.
func TestMoonrakerStopMidLayer(t *testing.T) {
	fake, m, _, layers := setup(t)
	fake.Set(func(f *moonrakertest.Fake) { f.PerLine = time.Millisecond })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.PrintLayer(ctx, "j1", layers[0]) }() // the solid bottom: ~200 lines
	for len(fake.Scripts()) < 2 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := m.Finish(context.Background(), "j1", false); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("PrintLayer after stop: %v", err)
	}
	got := fake.Scripts()
	if got[len(got)-1] != printer.DefaultStopGCode {
		t.Fatalf("last script %q, want the stop sequence", got[len(got)-1])
	}
	for _, s := range got {
		if s == "M400" {
			t.Fatal("an aborted layer must not be completed with M400")
		}
	}
	// A late call for the stopped job sends nothing.
	if err := m.PrintLayer(context.Background(), "j1", layers[1]); err == nil {
		t.Fatal("printing a stopped job succeeded")
	}
	if len(fake.Scripts()) != len(got) {
		t.Fatal("scripts sent after the stop sequence")
	}
}

func TestMoonrakerErrors(t *testing.T) {
	fake, m, _, layers := setup(t)
	ctx := context.Background()
	fake.Set(func(f *moonrakertest.Fake) { f.State = "shutdown" })
	if err := m.Check(ctx); err == nil || !strings.Contains(err.Error(), "shutdown") {
		t.Fatalf("check on a shut down printer: %v", err)
	}
	fake.Set(func(f *moonrakertest.Fake) { f.Fail = "Must home axis first" })
	if err := m.PrintLayer(ctx, "j1", layers[0]); err == nil || !strings.Contains(err.Error(), "Must home axis first") {
		t.Fatalf("Klipper error not reported: %v", err)
	}
	fake.Set(func(f *moonrakertest.Fake) { f.Fail, f.APIKey = "", "secret" })
	if err := m.PrintLayer(ctx, "j1", layers[0]); err == nil {
		t.Fatal("missing API key accepted")
	}
	m.APIKey = "secret"
	if err := m.PrintLayer(ctx, "j1", layers[0]); err != nil {
		t.Fatal(err)
	}
	built, _ := job.BuildLayers("cube")
	if err := m.PrintLayer(ctx, "j2", built[0]); err == nil {
		t.Fatal("a built-in model layer has no G-code and must be refused")
	}
}
