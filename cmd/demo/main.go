// Command demo runs the full PayPrint flow without a browser and prints the
// testnet transaction hashes.
//
// Without -server it starts its own PayPrint instance in-process (temp
// SQLite, fresh testnet accounts). With -server it drives a running one,
// e.g. the docker compose stack.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/grigoscope/payprint/internal/app"
	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/demo"
)

func main() {
	server := flag.String("server", "", "PayPrint base URL (default: start one in-process)")
	layers := flag.Int("layers", 4, "layers printed before the client stops during the next one")
	verbose := flag.Bool("v", false, "show server logs (in-process mode)")
	flag.Parse()
	if err := run(*server, *layers, *verbose); err != nil {
		fmt.Fprintln(os.Stderr, "DEMO FAILED:", err)
		os.Exit(1)
	}
}

func run(server string, layers int, verbose bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	out := os.Stdout
	fmt.Fprintln(out, "PayPrint demo on Stellar TESTNET (accounts are throwaway, funded by friendbot)")

	if server == "" {
		dir, err := os.MkdirTemp("", "payprint-demo-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		cfg := app.Defaults()
		cfg.DB = filepath.Join(dir, "demo.db")
		cfg.LayerTime = 1500 * time.Millisecond
		cfg.WatchEvery = 2 * time.Second
		if v := os.Getenv("PAYPRINT_RPC_URL"); v != "" {
			cfg.RPCURL = v
		}
		var w io.Writer = io.Discard
		if verbose {
			w = os.Stderr
		}
		fmt.Fprintln(out, "starting in-process server (operator account, wasm check)...")
		a, err := app.New(ctx, cfg, slog.New(slog.NewTextHandler(w, nil)))
		if err != nil {
			return err
		}
		defer a.Close()
		ts := httptest.NewServer(a.Handler)
		defer ts.Close()
		server = ts.URL
	}

	ch, err := chain.New(chain.Config{RPCURL: envOr("PAYPRINT_RPC_URL", chain.TestnetRPCURL)})
	if err != nil {
		return err
	}
	c := demo.NewClient(server, out)
	recipient, err := c.Health(ctx)
	if err != nil {
		return fmt.Errorf("health: %w", err)
	}
	fmt.Fprintf(out, "server %s, operator %s\n", server, recipient)

	var results []demo.Result
	fmt.Fprintf(out, "\n[1] %d layers printed, layer %d signed, then the client presses Stop (defect) while it prints\n", layers, layers+1)
	r1, err := demo.StopAfterLayers(ctx, c, ch, recipient, layers)
	if err != nil {
		return err
	}
	results = append(results, r1)

	fmt.Fprintln(out, "\n[2] the payer opens the channel from their own key (like a wallet), pays 2 layers, then calls close_start")
	r2, err := demo.WalletPayer(ctx, c, ch, recipient, 2)
	if err != nil {
		return err
	}
	results = append(results, r2)

	fmt.Fprintln(out, "\n== Summary (testnet) ==")
	for _, r := range results {
		fmt.Fprintf(out, "%s: reason=%s signed=%d paid=%d refund=%d\n", r.Name, r.Reason, r.Signed, r.Paid, r.Refund)
		fmt.Fprintf(out, "  channel     %s/contract/%s\n", demo.Explorer, r.Channel)
		fmt.Fprintf(out, "  open tx     %s/tx/%s\n", demo.Explorer, r.OpenTx)
		if r.CloseStartTx != "" {
			fmt.Fprintf(out, "  close_start %s/tx/%s\n", demo.Explorer, r.CloseStartTx)
		}
		fmt.Fprintf(out, "  close tx    %s/tx/%s\n", demo.Explorer, r.CloseTx)
	}
	fmt.Fprintln(out, "DEMO OK")
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
