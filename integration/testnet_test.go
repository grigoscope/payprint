//go:build integration

// Package integration runs the full PayPrint cycle against Stellar testnet.
// Run with: make integration (go test -tags=integration ./integration -v)
package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/grigoscope/payprint/internal/app"
	"github.com/grigoscope/payprint/internal/demo"
	"github.com/grigoscope/payprint/internal/job"
)

func config(t *testing.T, db string) app.Config {
	cfg := app.Defaults()
	cfg.DB = db
	cfg.LayerTime = time.Second
	cfg.WatchEvery = 2 * time.Second
	cfg.PauseAfter = 20 * time.Second
	cfg.StopAfter = 2 * time.Minute
	cfg.LimitPerHour = 0 // the suite opens many jobs from one address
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

	// Several jobs settling at the same moment all close from the operator's
	// account; each close must land on its first attempt (no two
	// transactions with the same sequence number).
	t.Run("parallel stops settle on the first attempt", func(t *testing.T) {
		const n = 3
		ids := make([]string, n)
		for i := range ids {
			j, err := c.Create(ctx, "cube")
			if err != nil {
				t.Fatal(err)
			}
			ids[i] = j.ID
		}
		var wg sync.WaitGroup
		errs := make(chan error, 2*n)
		each := func(f func(id string) error) {
			for _, id := range ids {
				wg.Add(1)
				go func() { defer wg.Done(); errs <- f(id) }()
			}
			wg.Wait()
			for len(errs) > 0 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
		}
		each(func(id string) error { // opened together, too
			j, err := c.Open(ctx, id)
			if err != nil {
				return err
			}
			if _, err := c.PayNext(ctx, j); err != nil {
				return err
			}
			_, err = c.WaitFor(ctx, id, "layer 1 printed", func(j demo.Job) bool { return j.PrintedLayers >= 1 })
			return err
		})
		t0 := time.Now()
		each(func(id string) error { _, err := c.Stop(ctx, id); return err })
		each(func(id string) error {
			j, err := c.WaitFor(ctx, id, "closed", func(j demo.Job) bool { return j.State == "closed" })
			if err != nil {
				return err
			}
			if j.CloseTx == "" || j.CloseAttempts != 1 || j.Charged != 1_800_000 { // close_attempts counts the successful one too
				return fmt.Errorf("job %s: close tx %q, attempts %d, charged %d", id, j.CloseTx, j.CloseAttempts, j.Charged)
			}
			return nil
		})
		t.Logf("%d jobs stopped together settled in %s", n, time.Since(t0).Round(time.Second))
	})

	t.Run("wallet payer: own key opens, own key calls close_start", func(t *testing.T) {
		r, err := demo.WalletPayer(ctx, c, a.Chain, recipient, 2)
		if err != nil {
			t.Fatal(err)
		}
		if r.Reason != "payer_close_start" || r.Withdrawn != 2*1_800_000 || r.CloseTx == "" || r.CloseStartTx == "" {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("wallet: unfunded payer and a foreign signature are refused", func(t *testing.T) {
		j, err := c.Create(ctx, "cube")
		if err != nil {
			t.Fatal(err)
		}
		payer := keypair.MustRandom()
		_, err = c.OpenWallet(ctx, j.ID, payer)
		var apiErr *demo.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "payer_account_not_found" {
			t.Fatalf("unfunded payer: %v", err)
		}
		if err := c.Fund(ctx, payer.Address()); err != nil {
			t.Fatal(err)
		}
		// Built for the payer but signed by someone else: refused before sending.
		_, err = c.OpenWalletSignedBy(ctx, j.ID, payer.Address(), keypair.MustRandom())
		if !errors.As(err, &apiErr) || apiErr.Code != "bad_signed_tx" {
			t.Fatalf("foreign signature: %v", err)
		}
		// The job still waits for the payer, and the payer's own signature works.
		got, err := c.Get(ctx, j.ID)
		if err != nil || got.State != "awaiting_signature" {
			t.Fatalf("after foreign signature: %v %+v", err, got)
		}
		if got, err = c.OpenWallet(ctx, j.ID, payer); err != nil || got.State != "ready" || got.Funder != payer.Address() {
			t.Fatalf("payer signature after a refused one: %v %+v", err, got)
		}
		if _, err := c.Stop(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.WaitFor(ctx, j.ID, "closed", func(j demo.Job) bool { return j.State == "closed" }); err != nil {
			t.Fatal(err)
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

// TestTestnetRecoverInterruptedOpen: the channel deploy lands on testnet but
// the server dies before recording it. After restart the job must pick up
// that channel instead of leaving the deposit stranded.
func TestTestnetRecoverInterruptedOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cfg := config(t, filepath.Join(t.TempDir(), "it.db"))
	a, ts := start(t, ctx, cfg)
	c := demo.NewClient(ts.URL, testWriter{t})

	j, err := c.Create(ctx, "cube")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := a.Store.GetJob(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	var key [32]byte
	copy(key[:], pub)
	stored.State, stored.CommitmentKey = job.StateOpening, pub
	if _, err := a.Store.SaveJob(ctx, stored); err != nil {
		t.Fatal(err)
	}
	// Deploy directly through the backend, as OpenChannel would, and "crash"
	// before the service records the result.
	res, err := a.Backend.Open(ctx, j.ID, key, stored.Total())
	if err != nil {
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
	if got.State != "ready" || got.ChannelID != res.ChannelID {
		t.Fatalf("not recovered: state %s channel %s, deployed %s", got.State, got.ChannelID, res.ChannelID)
	}
	t.Logf("recovered channel %s (deploy tx %s)", res.ChannelID, res.TxHash)
	if _, err := c.Stop(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
}
