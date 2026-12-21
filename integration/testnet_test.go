//go:build integration

// Package integration runs the full PayPrint cycle against Stellar testnet.
// Run with: make integration (go test -tags=integration ./integration -v)
package integration

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/app"
	"github.com/grigoscope/payprint/internal/demo"
)

func config(t *testing.T, db string) app.Config {
	cfg := app.Defaults()
	cfg.DB = db
	cfg.LayerTime = time.Second
	cfg.WatchEvery = 2 * time.Second
	cfg.PauseAfter = 20 * time.Second
	cfg.StopAfter = 2 * time.Minute
	return cfg
}

func start(t *testing.T, ctx context.Context, cfg app.Config) (*app.App, *httptest.Server) {
	t.Helper()
	var w io.Writer = io.Discard
	if testing.Verbose() {
		w = os.Stderr
	}
	a, err := app.New(ctx, cfg, slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		t.Fatal(err)
	}
	return a, httptest.NewServer(a.Handler)
}

func TestTestnetFullCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	db := filepath.Join(t.TempDir(), "it.db")
	a, ts := start(t, ctx, config(t, db))
	defer func() { ts.Close(); a.Close() }()

	c := demo.NewClient(ts.URL, testWriter{t})
	recipient, err := c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("stop after 3 layers", func(t *testing.T) {
		r, err := demo.StopAfterLayers(ctx, c, a.Chain, recipient, 3)
		if err != nil {
			t.Fatal(err)
		}
		if r.Reason != "client_stop" || r.Paid != 3*1_800_000 || r.Refund != 36_000_000-r.Paid || r.CloseTx == "" {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("payer close_start is answered with close", func(t *testing.T) {
		r, err := demo.PayerCloseStart(ctx, c, a.Chain, recipient, 2)
		if err != nil {
			t.Fatal(err)
		}
		if r.Reason != "payer_close_start" || r.Withdrawn != 2*1_800_000 || r.CloseTx == "" {
			t.Fatalf("%+v", r)
		}
	})
}

// TestTestnetRestartRecovery stops the server mid-job and starts a new one
// on the same SQLite file; the job continues and closes with the signature
// accepted before the restart.
func TestTestnetRestartRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	db := filepath.Join(t.TempDir(), "it.db")
	cfg := config(t, db)
	a, ts := start(t, ctx, cfg)
	c := demo.NewClient(ts.URL, testWriter{t})

	j, err := c.Create(ctx, "vase")
	if err != nil {
		t.Fatal(err)
	}
	if j, err = c.Open(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if j, err = c.PayNext(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	paid := j.Paid
	if _, err := c.WaitFor(ctx, j.ID, "2 printed", func(j demo.Job) bool { return j.PrintedLayers >= 2 }); err != nil {
		t.Fatal(err)
	}
	ts.Close()
	a.Close()

	a, ts = start(t, ctx, cfg)
	defer func() { ts.Close(); a.Close() }()
	c.Base = ts.URL
	got, err := c.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Paid != paid || got.PaidLayers != 2 || got.ChannelID != j.ChannelID {
		t.Fatalf("not recovered: %+v", got)
	}
	if _, err := c.Stop(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	final, err := c.WaitFor(ctx, j.ID, "closed", func(j demo.Job) bool { return j.State == "closed" })
	if err != nil {
		t.Fatal(err)
	}
	withdrawn, err := a.Chain.ReadI128(ctx, final.Recipient, final.ChannelID, "withdrawn")
	if err != nil {
		t.Fatal(err)
	}
	if withdrawn != paid {
		t.Fatalf("withdrawn %d, want %d", withdrawn, paid)
	}
	t.Logf("recovered job closed: channel %s close tx %s", final.ChannelID, final.CloseTx)
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p[:max(0, len(p)-1)]))
	return len(p), nil
}
