package service_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/fakechain"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/service"
)

// fakeAgent polls the server-side Agent like the real printer agent does and
// reports every command done.
type fakeAgent struct {
	a    *printer.Agent
	mu   sync.Mutex
	cmds []printer.AgentCommand
	stop chan struct{}
	done chan struct{}
}

func runFakeAgent(a *printer.Agent) *fakeAgent {
	f := &fakeAgent{a: a, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		var results []printer.AgentResult
		for {
			select {
			case <-f.stop:
				return
			default:
			}
			cmds := a.Poll(context.Background(), printer.AgentPoll{Results: results, Status: printer.AgentStatus{Printer: "fake", State: "idle"}}, 20*time.Millisecond)
			results = nil
			for _, c := range cmds {
				f.mu.Lock()
				f.cmds = append(f.cmds, c)
				f.mu.Unlock()
				results = append(results, printer.AgentResult{Seq: c.Seq, OK: true})
			}
		}
	}()
	return f
}

func (f *fakeAgent) close() { close(f.stop); <-f.done }

func (f *fakeAgent) commands() []printer.AgentCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]printer.AgentCommand(nil), f.cmds...)
}

func newAgentEnv(t *testing.T) (*env, *printer.Agent) {
	t.Helper()
	a := &printer.Agent{OfflineAfter: 300 * time.Millisecond, Resend: 50 * time.Millisecond}
	e := &env{t: t, db: filepath.Join(t.TempDir(), "payprint.db"), fake: fakechain.New(), pr: a}
	e.pub, e.priv, _ = ed25519.GenerateKey(rand.Reader)
	cfg := testCfg
	cfg.PauseAfter, cfg.StopAfter = time.Minute, 2*time.Minute
	e.cfg = &cfg
	e.start()
	t.Cleanup(e.stop)
	return e, a
}

// An order on an operated printer waits for the operator: no deposit before
// they accept; once accepted it prints through the agent layer by layer; a
// stop sends the agent a finish; the operator then marks the part ready.
func TestAgentOrderWaitsForOperatorThenPrints(t *testing.T) {
	e, a := newAgentEnv(t)
	ctx := context.Background()
	fa := runFakeAgent(a)
	defer fa.close()

	if _, _, err := e.svc.CreateJob(ctx, "cube", ""); !errors.Is(err, service.ErrNeedsGCode) {
		t.Fatalf("built-in model on an agent printer: %v", err)
	}
	j, _, err := e.svc.CreateGCodeJob(ctx, "hex-cup.gcode", cup, "")
	if err != nil {
		t.Fatal(err)
	}
	if j.Operator != job.OperatorPending {
		t.Fatalf("operator %q", j.Operator)
	}
	if _, err := e.svc.OpenChannel(ctx, j.ID, e.key()); !errors.Is(err, service.ErrConflict) || !errors.Is(err, service.ErrConflict) {
		t.Fatalf("deposit before the operator accepted: %v", err)
	}
	if _, err := e.svc.PartReady(ctx, j.ID); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("part ready before accept: %v", err)
	}
	q, err := e.svc.OperatorQueue(ctx)
	if err != nil || len(q) != 1 || q[0].ID != j.ID {
		t.Fatalf("queue: %v %d", err, len(q))
	}
	if _, err := e.svc.Decide(ctx, j.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Decide(ctx, j.ID, false); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("decline after accept: %v", err)
	}
	j, err = e.svc.OpenChannel(ctx, j.ID, e.key())
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 3; n++ {
		e.payNext(j)
		e.waitFor(j.ID, "printed", func(j *job.Job) bool { return j.PrintedLayers == n })
	}
	if _, err := e.svc.PartReady(ctx, j.ID); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("part ready while printing: %v", err)
	}
	if _, err := e.svc.Stop(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	deadline := time.Now().Add(2 * time.Second)
	var finish *printer.AgentCommand
	for finish == nil && time.Now().Before(deadline) {
		for _, c := range fa.commands() {
			if c.Type == "finish" && c.Job == j.ID {
				finish = &c
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if finish == nil || finish.Completed {
		t.Fatalf("finish command: %+v", finish)
	}
	layers := 0
	for _, c := range fa.commands() {
		if c.Type == "print_layer" {
			layers++
			want := e.get(j.ID).Layers[c.Layer-1].GCode
			if c.Start != want.Start || c.End != want.End {
				t.Fatalf("layer %d range %d-%d, want %d-%d", c.Layer, c.Start, c.End, want.Start, want.End)
			}
		}
	}
	if layers != 3 {
		t.Fatalf("%d print_layer commands, want 3", layers)
	}
	q, _ = e.svc.OperatorQueue(ctx)
	if len(q) != 1 {
		t.Fatalf("closed job with the part still on the printer must stay in the queue, got %d", len(q))
	}
	if j, err = e.svc.PartReady(ctx, j.ID); err != nil || !j.PartReady {
		t.Fatalf("part ready: %v", err)
	}
	if q, _ = e.svc.OperatorQueue(ctx); len(q) != 0 {
		t.Fatalf("queue after part ready: %d", len(q))
	}
}

// A declined order is closed without a channel; it cannot be opened.
func TestAgentDeclinedOrderCloses(t *testing.T) {
	e, _ := newAgentEnv(t)
	ctx := context.Background()
	j, _, err := e.svc.CreateGCodeJob(ctx, "hex-cup.gcode", cup, "")
	if err != nil {
		t.Fatal(err)
	}
	j, err = e.svc.Decide(ctx, j.ID, false)
	if err != nil || j.State != job.StateClosed || j.Reason != job.ReasonDeclined {
		t.Fatalf("decline: %v %s %s", err, j.State, j.Reason)
	}
	if _, err := e.svc.OpenChannel(ctx, j.ID, e.key()); err == nil {
		t.Fatal("opened a declined order")
	}
	if q, _ := e.svc.OperatorQueue(ctx); len(q) != 0 {
		t.Fatalf("declined order in queue")
	}
}

// With no agent polling, a paid layer is not printed: the printer is
// offline, the service keeps retrying, and the layer prints once the agent
// connects.
func TestAgentOfflineLayerWaitsForAgent(t *testing.T) {
	e, a := newAgentEnv(t)
	ctx := context.Background()
	j, _, _ := e.svc.CreateGCodeJob(ctx, "hex-cup.gcode", cup, "")
	if _, err := e.svc.Decide(ctx, j.ID, true); err != nil {
		t.Fatal(err)
	}
	j, err := e.svc.OpenChannel(ctx, j.ID, e.key())
	if err != nil {
		t.Fatal(err)
	}
	e.payNext(j)
	time.Sleep(300 * time.Millisecond)
	if got := e.get(j.ID); got.PrintedLayers != 0 {
		t.Fatalf("printed %d layers with no agent", got.PrintedLayers)
	}
	if a.Info().Online {
		t.Fatal("agent online without polling")
	}
	fa := runFakeAgent(a)
	defer fa.close()
	e.waitFor(j.ID, "printed after the agent connected", func(j *job.Job) bool { return j.PrintedLayers == 1 })
	if !a.Info().Online || a.Info().Status.Printer != "fake" {
		t.Fatalf("info %+v", a.Info())
	}
}
