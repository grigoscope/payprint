package agent_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/agent"
	"github.com/grigoscope/payprint/internal/api"
	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/fakechain"
	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/service"
	"github.com/grigoscope/payprint/internal/store"
)

const token = "test-agent-token-0123456789abcdef"

// recorder is a driver that records what the agent asks for.
type recorder struct {
	agent.Sim
	mu     sync.Mutex
	loaded []int64
	file   int
	layers []int
	stops  int
}

func (r *recorder) Load(ctx context.Context, id string, g []byte, ends []int64) error {
	r.mu.Lock()
	r.loaded, r.file = ends, len(g)
	r.mu.Unlock()
	return r.Sim.Load(ctx, id, g, ends)
}

func (r *recorder) PrintLayer(ctx context.Context, id string, n int) error {
	if err := r.Sim.PrintLayer(ctx, id, n); err != nil {
		return err
	}
	r.mu.Lock()
	r.layers = append(r.layers, n)
	r.mu.Unlock()
	return nil
}

func (r *recorder) Stop(ctx context.Context, id string) error {
	r.mu.Lock()
	r.stops++
	r.mu.Unlock()
	return r.Sim.Stop(ctx, id)
}

// The agent against the real HTTP API: the operator accepts over the API,
// the customer deposits and pays, the agent downloads the file and prints
// exactly the paid layers, a stop reaches the printer, and the part is
// marked ready.
func TestAgentEndToEndOverHTTP(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fc := fakechain.New()
	hub := &printer.Agent{OfflineAfter: 2 * time.Second}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := service.New(st, fc, hub, service.Config{PauseAfter: time.Minute, StopAfter: 2 * time.Minute, CloseRetry: 5 * time.Millisecond, PrintRetry: 50 * time.Millisecond}, log)
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer svc.Shutdown()
	h := api.New(svc, api.Info{Network: "testnet", Printer: "agent", GCodeOnly: true, Operator: true}, nil, log)
	h.EnableAgent(hub, token)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// A wrong token is refused.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/agent/poll", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %v %v", err, res.StatusCode)
	}

	drv := &recorder{Sim: agent.Sim{LayerTime: 10 * time.Millisecond}}
	ag := &agent.Agent{Server: srv.URL, Token: token, Driver: drv}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)

	g := []byte(gcodetest.Write(gcodetest.Default()))
	j, _, err := svc.CreateGCodeJob(ctx, "cup.gcode", g, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "order in the agent's queue", func() bool {
		q := ag.Snapshot().Queue
		return len(q) == 1 && q[0].ID == j.ID && q[0].Operator == "pending"
	})
	if !hub.Info().Online || hub.Info().Status.Printer != drv.Name() {
		t.Fatalf("server sees agent %+v", hub.Info())
	}
	if err := ag.Decide(ctx, j.ID, true); err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var key [32]byte
	copy(key[:], pub)
	j, err = svc.OpenChannel(ctx, j.ID, key)
	if err != nil {
		t.Fatal(err)
	}
	pay := func() {
		cur, _ := svc.Get(ctx, j.ID)
		amount := cur.NextAmount()
		sig, _ := chain.SignCommitment(priv, fc.NetworkID, cur.ChannelID, amount)
		if _, _, err := svc.Pay(ctx, j.ID, amount, sig); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 4; n++ {
		pay()
		waitFor(t, "layer printed", func() bool { cur, _ := svc.Get(ctx, j.ID); return cur.PrintedLayers == n })
	}
	drv.mu.Lock()
	if drv.file != len(g) || len(drv.loaded) != j.LayerCount() || len(drv.layers) != 4 {
		t.Fatalf("driver: file %d/%d, %d ends, layers %v", drv.file, len(g), len(drv.loaded), drv.layers)
	}
	drv.mu.Unlock()
	if _, err := svc.Stop(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "printer stopped", func() bool { drv.mu.Lock(); defer drv.mu.Unlock(); return drv.stops == 1 })
	waitFor(t, "closed", func() bool { cur, _ := svc.Get(ctx, j.ID); return cur.State == job.StateClosed })
	if err := ag.PartReady(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	cur, _ := svc.Get(ctx, j.ID)
	if !cur.PartReady || cur.PrintedLayers != 4 {
		t.Fatalf("after part ready: %+v", cur.PrintedLayers)
	}
	drv.mu.Lock()
	defer drv.mu.Unlock()
	for i, n := range drv.layers {
		if n != i+1 {
			t.Fatalf("layers printed out of order: %v", drv.layers)
		}
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
