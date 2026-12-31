// Package app wires the PayPrint server together. It is shared by the
// server binary, the demo CLI and the testnet integration test.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/grigoscope/payprint/contracts"
	"github.com/grigoscope/payprint/internal/api"
	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/service"
	"github.com/grigoscope/payprint/internal/store"
	"github.com/grigoscope/payprint/internal/testnet"
	"github.com/grigoscope/payprint/web"
)

// Config is the server configuration (see .env.example).
type Config struct {
	Addr, DB, RPCURL, FriendbotURL, RecipientSecret string
	LayerTime, PauseAfter, StopAfter, WatchEvery    time.Duration
	RefundWait                                      uint32
	DemoEndpoints                                   bool
	// Public demo guards: new jobs and friendbot calls per client per hour,
	// jobs in progress at once (0 = no limit), and the header a hosting
	// proxy puts the client address in (empty: the connection's address).
	LimitPerHour, MaxOpenJobs int
	ClientIPHeader            string
	// NewJobTTL deletes jobs never opened (no channel, no money) this long
	// after their last update; 0 keeps them.
	NewJobTTL time.Duration
	// Printer is "simulator" (default), "moonraker" (a Klipper printer
	// that prints uploaded G-code) or "agent" (a printer behind the PayPrint
	// printer agent, which connects with AgentToken).
	Printer, MoonrakerURL, MoonrakerAPIKey, MoonrakerStopGCode string
	AgentToken                                                 string
}

// Defaults returns the default configuration.
func Defaults() Config {
	return Config{
		Addr: ":8080", DB: "data/payprint.db", RPCURL: chain.TestnetRPCURL, FriendbotURL: chain.TestnetFriendbotURL,
		LayerTime: 4 * time.Second, PauseAfter: 15 * time.Second, StopAfter: 60 * time.Second, WatchEvery: 5 * time.Second,
		RefundWait: 120, DemoEndpoints: true, Printer: "simulator",
		LimitPerHour: 60, MaxOpenJobs: 20, NewJobTTL: 24 * time.Hour,
	}
}

// FromEnv overlays PAYPRINT_* environment variables on Defaults.
func FromEnv() (Config, error) {
	c := Defaults()
	str := map[string]*string{
		"PAYPRINT_ADDR": &c.Addr, "PAYPRINT_DB": &c.DB, "PAYPRINT_RPC_URL": &c.RPCURL,
		"PAYPRINT_FRIENDBOT_URL": &c.FriendbotURL, "PAYPRINT_RECIPIENT_SECRET": &c.RecipientSecret,
		"PAYPRINT_PRINTER": &c.Printer, "PAYPRINT_MOONRAKER_URL": &c.MoonrakerURL,
		"PAYPRINT_MOONRAKER_API_KEY": &c.MoonrakerAPIKey, "PAYPRINT_MOONRAKER_STOP_GCODE": &c.MoonrakerStopGCode,
		"PAYPRINT_AGENT_TOKEN": &c.AgentToken,
	}
	for k, dst := range str {
		if v := os.Getenv(k); v != "" {
			*dst = v
		}
	}
	dur := map[string]*time.Duration{
		"PAYPRINT_LAYER_TIME": &c.LayerTime, "PAYPRINT_PAUSE_AFTER": &c.PauseAfter,
		"PAYPRINT_STOP_AFTER": &c.StopAfter, "PAYPRINT_WATCH_EVERY": &c.WatchEvery,
		"PAYPRINT_NEW_JOB_TTL": &c.NewJobTTL,
	}
	for k, dst := range dur {
		if v := os.Getenv(k); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return c, fmt.Errorf("%s: %w", k, err)
			}
			*dst = d
		}
	}
	if v := os.Getenv("PAYPRINT_REFUND_WAIT_LEDGERS"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return c, fmt.Errorf("PAYPRINT_REFUND_WAIT_LEDGERS: %w", err)
		}
		c.RefundWait = uint32(n)
	}
	if v := os.Getenv("PAYPRINT_DEMO_ENDPOINTS"); v != "" {
		c.DemoEndpoints = v == "true"
	}
	for k, dst := range map[string]*int{"PAYPRINT_LIMIT_PER_HOUR": &c.LimitPerHour, "PAYPRINT_MAX_OPEN_JOBS": &c.MaxOpenJobs} {
		if v := os.Getenv(k); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return c, fmt.Errorf("%s: want a number >= 0, got %q", k, v)
			}
			*dst = n
		}
	}
	if v := os.Getenv("PAYPRINT_CLIENT_IP_HEADER"); v != "" {
		c.ClientIPHeader = v
	}
	return c, c.Validate()
}

// Validate checks invariants.
func (c Config) Validate() error {
	if c.PauseAfter <= 0 || c.PauseAfter >= c.StopAfter {
		return errors.New("PAUSE_AFTER must be positive and shorter than STOP_AFTER")
	}
	if c.NewJobTTL < 0 {
		return errors.New("PAYPRINT_NEW_JOB_TTL must not be negative")
	}
	if c.LayerTime <= 0 || c.WatchEvery <= 0 {
		return errors.New("LAYER_TIME and WATCH_EVERY must be positive")
	}
	switch c.Printer {
	case "", "simulator":
	case "moonraker":
		if c.MoonrakerURL == "" {
			return errors.New("PAYPRINT_PRINTER=moonraker needs PAYPRINT_MOONRAKER_URL")
		}
	case "agent":
		if len(c.AgentToken) < 24 {
			return errors.New("PAYPRINT_PRINTER=agent needs PAYPRINT_AGENT_TOKEN of at least 24 characters (e.g. openssl rand -hex 16)")
		}
	default:
		return fmt.Errorf("PAYPRINT_PRINTER must be simulator, moonraker or agent, not %q", c.Printer)
	}
	return nil
}

// App is a running PayPrint instance (without the HTTP listener).
type App struct {
	Handler *api.Server
	Service *service.Service
	Backend *testnet.Backend
	Store   *store.Store
	Chain   *chain.Client
	stop    context.CancelFunc
	done    chan struct{}
}

// New opens the database, prepares testnet, recovers jobs and starts the
// close_start watcher.
func New(ctx context.Context, cfg Config, log *slog.Logger) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DB), 0o755); err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.DB)
	if err != nil {
		return nil, err
	}
	c, err := chain.New(chain.Config{RPCURL: cfg.RPCURL, FriendbotURL: cfg.FriendbotURL})
	if err != nil {
		st.Close()
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	backend, err := testnet.NewBackend(initCtx, c, st, testnet.Config{
		RecipientSecret: cfg.RecipientSecret, RefundWaitingPeriod: cfg.RefundWait, Wasm: contracts.ChannelWasm,
	}, log)
	cancel()
	if err != nil {
		st.Close()
		return nil, fmt.Errorf("testnet backend: %w", err)
	}
	var pr printer.Printer = &printer.Simulator{LayerTime: cfg.LayerTime}
	if cfg.Printer == "moonraker" {
		// The stop sequence may contain newlines written as \n in .env.
		m := &printer.Moonraker{URL: cfg.MoonrakerURL, APIKey: cfg.MoonrakerAPIKey, Source: st.GCode,
			StopGCode: strings.ReplaceAll(cfg.MoonrakerStopGCode, `\n`, "\n")}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := m.Check(cctx); err != nil {
			log.Warn("moonraker printer not ready; layers will be retried", "url", cfg.MoonrakerURL, "err", err)
		} else {
			log.Info("moonraker printer ready", "url", cfg.MoonrakerURL)
		}
		cancel()
		pr = m
	}
	var agent *printer.Agent
	if cfg.Printer == "agent" {
		agent = &printer.Agent{}
		pr = agent
	}
	svc := service.New(st, backend, pr,
		service.Config{PauseAfter: cfg.PauseAfter, StopAfter: cfg.StopAfter, CloseRetry: 2 * time.Second, MaxOpen: cfg.MaxOpenJobs, NewJobTTL: cfg.NewJobTTL}, log)
	if err := svc.Start(ctx); err != nil {
		st.Close()
		return nil, err
	}
	h := api.New(svc, api.Info{
		Network: "testnet", Recipient: backend.Recipient(), Printer: pr.Name(), GCodeOnly: cfg.Printer != "simulator" && cfg.Printer != "", Operator: agent != nil,
		WasmHash: backend.WasmHash(), Explorer: "https://stellar.expert/explorer/testnet",
		TxJSON:      "https://horizon-testnet.stellar.org/transactions",
		LayerTimeMS: cfg.LayerTime.Milliseconds(), PauseAfterMS: cfg.PauseAfter.Milliseconds(), StopAfterMS: cfg.StopAfter.Milliseconds(),
	}, web.Static(), log)
	h.SetLimit(&api.Limit{PerHour: cfg.LimitPerHour, ClientHeader: cfg.ClientIPHeader})
	if cfg.DemoEndpoints {
		h.EnableDemo(demoPayer{st: st, svc: svc, b: backend})
	}
	h.EnableWallet(walletTools{st: st, svc: svc, b: backend}, backend.Passphrase())
	if agent != nil {
		h.EnableAgent(agent, cfg.AgentToken)
		log.Info("printer agent endpoints enabled; waiting for the agent to connect")
	}
	wctx, stop := context.WithCancel(context.Background())
	a := &App{Handler: h, Service: svc, Backend: backend, Store: st, Chain: c, stop: stop, done: make(chan struct{})}
	go func() {
		defer close(a.done)
		testnet.NewWatcher(c, st, svc, cfg.WatchEvery, log).Run(wctx)
	}()
	log.Info("testnet ready", "operator", backend.Recipient(), "wasm", backend.WasmHash(), "rpc", cfg.RPCURL)
	return a, nil
}

// Close stops background work and closes the database.
func (a *App) Close() {
	a.stop()
	<-a.done
	a.Service.Shutdown()
	a.Store.Close()
}

// Serve runs an HTTP server on addr until ctx is done.
func (a *App) Serve(ctx context.Context, addr string, log *slog.Logger) error {
	srv := &http.Server{Addr: addr, Handler: a.Handler, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", addr)
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

// demoPayer lets the server act as the payer (testnet demo only).
type demoPayer struct {
	st  *store.Store
	svc *service.Service
	b   *testnet.Backend
}

func (d demoPayer) PayerCloseStart(ctx context.Context, jobID string) (string, error) {
	j, err := d.svc.Get(ctx, jobID)
	if err != nil {
		return "", err
	}
	if j.ChannelID == "" {
		return "", fmt.Errorf("%w: job has no channel", service.ErrConflict)
	}
	if j.Terminal() {
		return "", fmt.Errorf("%w: job is already closed", service.ErrConflict)
	}
	secret, err := d.st.FunderSecret(ctx, jobID)
	if err != nil {
		return "", err
	}
	if secret == "" {
		return "", fmt.Errorf("%w: this channel was opened from the payer's wallet; call close_start from the wallet (POST /jobs/{id}/payer-tx)", service.ErrConflict)
	}
	return d.b.PayerCloseStart(ctx, j.ChannelID, secret)
}

// walletTools implements api.WalletTools: friendbot funding for wallet
// accounts, and payer-side channel calls built here and signed in the
// payer's wallet. The server never sees the payer's key.
type walletTools struct {
	st  *store.Store
	svc *service.Service
	b   *testnet.Backend
}

const kvPayerTx = "pending_payer_tx:"

func (w walletTools) Fund(ctx context.Context, address string) error { return w.b.Fund(ctx, address) }

func (w walletTools) PreparePayerCall(ctx context.Context, jobID, fn string) (api.WalletTx, error) {
	j, err := w.svc.Get(ctx, jobID)
	if err != nil {
		return api.WalletTx{}, err
	}
	if !testnet.PayerFunctions[fn] {
		return api.WalletTx{}, fmt.Errorf("%w: function must be close_start or refund", service.ErrConflict)
	}
	if j.ChannelID == "" || j.Funder == "" {
		return api.WalletTx{}, fmt.Errorf("%w: job has no channel", service.ErrConflict)
	}
	tx, err := w.b.PreparePayerCall(ctx, j.Funder, j.ChannelID, fn)
	if err != nil {
		return api.WalletTx{}, err
	}
	// Only this transaction may be submitted for the job.
	if err := w.st.SetKV(ctx, kvPayerTx+jobID, tx.Hash); err != nil {
		return api.WalletTx{}, err
	}
	return api.WalletTx{XDR: tx.XDR, Hash: tx.Hash, NetworkPassphrase: w.b.Passphrase(), ChannelID: j.ChannelID}, nil
}

func (w walletTools) SubmitPayerCall(ctx context.Context, jobID, signedTx string) (string, error) {
	hash, err := w.st.GetKV(ctx, kvPayerTx+jobID)
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("%w: no payer transaction was prepared for this job", service.ErrConflict)
	}
	if err != nil {
		return "", err
	}
	return w.b.SubmitSigned(ctx, signedTx, hash)
}
