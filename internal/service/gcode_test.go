package service_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/fakechain"
	"github.com/grigoscope/payprint/internal/gcode"
	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/printer/moonrakertest"
	"github.com/grigoscope/payprint/internal/service"
)

var cup = []byte(gcodetest.Write(gcodetest.Default()))

// newMoonrakerEnv runs the service with the Moonraker adapter against a
// fake Moonraker.
func newMoonrakerEnv(t *testing.T) (*env, *moonrakertest.Fake) {
	t.Helper()
	fake := moonrakertest.New()
	t.Cleanup(fake.Close)
	e := &env{t: t, db: t.TempDir() + "/payprint.db", layer: time.Millisecond}
	e.fake = fakechain.New()
	e.pub, e.priv, _ = ed25519.GenerateKey(rand.Reader)
	e.pr = &printer.Moonraker{URL: fake.URL, ChunkLines: 20, Source: func(ctx context.Context, id string) ([]byte, error) { return e.st.GCode(ctx, id) }}
	// No test here is about payment timeouts: with testCfg's 250 ms, a slow
	// runner closes an unpaid job mid-test.
	cfg := testCfg
	cfg.PauseAfter, cfg.StopAfter = time.Minute, 2*time.Minute
	e.cfg = &cfg
	e.start()
	t.Cleanup(e.stop)
	return e, fake
}

func (e *env) openGCodeJob() *job.Job {
	e.t.Helper()
	ctx := context.Background()
	j, created, err := e.svc.CreateGCodeJob(ctx, "hex-cup.gcode", cup, "")
	if err != nil || !created {
		e.t.Fatal(created, err)
	}
	j, err = e.svc.OpenChannel(ctx, j.ID, e.key())
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

// A G-code job is priced from the file, stored with it, and prints on the
// simulator like any other job.
func TestGCodeJobIsPricedFromTheFile(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	j, _, err := e.svc.CreateGCodeJob(ctx, "hex-cup.gcode", cup, "k1")
	if err != nil {
		t.Fatal(err)
	}
	r, _ := gcode.Parse(cup)
	if j.Model != job.ModelGCode || j.File != "hex-cup.gcode" || j.LayerCount() != len(r.Steps) {
		t.Fatalf("model %s file %s layers %d", j.Model, j.File, j.LayerCount())
	}
	// Solid bottom layers cost more than wall layers: price follows material.
	if j.Layers[0].Price <= j.Layers[10].Price || j.Layers[10].Price <= job.LayerBaseFee {
		t.Fatalf("prices %d %d", j.Layers[0].Price, j.Layers[10].Price)
	}
	again, created, err := e.svc.CreateGCodeJob(ctx, "hex-cup.gcode", cup, "k1")
	if err != nil || created || again.ID != j.ID {
		t.Fatalf("idempotent upload: %v %v %s", err, created, again.ID)
	}
	stored, err := e.st.GCode(ctx, j.ID)
	if err != nil || string(stored) != string(cup) {
		t.Fatalf("stored file: %v", err)
	}
	var p struct {
		Layers [][][]int32 `json:"layers"`
	}
	raw, err := e.svc.Preview(ctx, j.ID)
	if err != nil || json.Unmarshal(raw, &p) != nil || len(p.Layers) != j.LayerCount() || len(p.Layers[5]) == 0 {
		t.Fatalf("preview: %v, %d layers", err, len(p.Layers))
	}
	if _, _, err := e.svc.CreateGCodeJob(ctx, "x.gcode", []byte("G28\n"), ""); !errors.Is(err, gcode.ErrNoLayers) {
		t.Fatalf("file without extrusion: %v", err)
	}

	j, err = e.svc.OpenChannel(ctx, j.ID, e.key())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.payNext(j)
		n := e.get(j.ID).PaidLayers
		e.waitFor(j.ID, "printed", func(j *job.Job) bool { return j.PrintedLayers == n })
	}
}

// On a real printer: paid layers are sent byte for byte from the file, the
// next one only after payment; a stop runs the stop sequence; the printer
// takes one job at a time; built-in models are refused.
func TestGCodeJobOnMoonraker(t *testing.T) {
	e, fake := newMoonrakerEnv(t)
	ctx := context.Background()
	if _, _, err := e.svc.CreateJob(ctx, "cube", ""); !errors.Is(err, service.ErrNeedsGCode) {
		t.Fatalf("built-in model on a real printer: %v", err)
	}
	j := e.openGCodeJob()
	other, _, err := e.svc.CreateGCodeJob(ctx, "second.gcode", cup, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.OpenChannel(ctx, other.ID, e.key()); !errors.Is(err, service.ErrBusy) {
		t.Fatalf("second job on a busy printer: %v", err)
	}

	for n := 1; n <= 4; n++ {
		e.payNext(j)
		e.waitFor(j.ID, "printed", func(j *job.Job) bool { return j.PrintedLayers == n })
	}
	time.Sleep(20 * time.Millisecond) // layer 5 is not paid: nothing more is sent
	j = e.get(j.ID)
	var sent []string
	for _, s := range fake.Scripts() {
		if s != "M400" {
			sent = append(sent, s)
		}
	}
	if got, want := strings.Join(sent, "\n"), strings.TrimRight(string(cup[:j.Layers[3].GCode.End]), "\n"); got != want {
		t.Fatalf("sent %d bytes, want layers 1-4 = %d bytes", len(got), len(want))
	}

	if _, err := e.svc.Stop(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	deadline := time.Now().Add(2 * time.Second)
	for {
		s := fake.Scripts()
		if s[len(s)-1] == printer.DefaultStopGCode {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stop sequence not sent")
		}
		time.Sleep(2 * time.Millisecond)
	}
	evs, _ := e.svc.Events(ctx, j.ID, 0)
	if !hasEvent(evs, "printer_stopped") {
		t.Fatalf("no printer_stopped event: %v", types(evs))
	}
	// The printer is free again.
	if _, err := e.svc.OpenChannel(ctx, other.ID, e.key()); err != nil {
		t.Fatal(err)
	}
}

// A printer error does not spin: the layer is retried after PrintRetry,
// and printing goes on once the printer is back.
func TestPrinterErrorIsRetried(t *testing.T) {
	e, fake := newMoonrakerEnv(t)
	fake.Set(func(f *moonrakertest.Fake) { f.Fail = "Must home axis first" })
	j := e.openGCodeJob()
	e.payNext(j)
	// Retries are spaced by PrintRetry: compare event times, not wall-clock
	// sleeps, so a slow CI runner cannot fail the test.
	var aborts []time.Time
	deadline := time.Now().Add(5 * time.Second)
	for len(aborts) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		evs, _ := e.svc.Events(context.Background(), j.ID, 0)
		aborts = aborts[:0]
		for _, ev := range evs {
			if ev.Type == "layer_aborted" {
				aborts = append(aborts, ev.At)
			}
		}
	}
	if len(aborts) < 2 {
		t.Fatalf("%d layer_aborted events in 5s, want the layer tried again", len(aborts))
	}
	if gap := aborts[1].Sub(aborts[0]); gap < testCfg.PrintRetry {
		t.Fatalf("tried again after %s, want at least %s", gap, testCfg.PrintRetry)
	}
	fake.Set(func(f *moonrakertest.Fake) { f.Fail = "" })
	e.waitFor(j.ID, "layer 1 printed after the printer recovered", func(j *job.Job) bool { return j.PrintedLayers == 1 })
}
