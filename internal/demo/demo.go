// Package demo drives PayPrint over its HTTP API exactly like a client
// would (fresh ed25519 commitment key, one signature per layer), then checks
// the result on testnet. Used by cmd/demo and the integration test.
package demo

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/txnbuild"

	"github.com/grigoscope/payprint/internal/chain"
)

// Client is a minimal PayPrint API client that holds the commitment key.
type Client struct {
	Base string
	HTTP *http.Client
	Out  io.Writer
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

// NewClient creates a client with a fresh commitment key.
func NewClient(base string, out io.Writer) *Client {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	return &Client{Base: strings.TrimRight(base, "/"), HTTP: &http.Client{Timeout: 4 * time.Minute}, Out: out, priv: priv, pub: pub}
}

// Job is the subset of the API job view the demo uses.
type Job struct {
	ID            string    `json:"id"`
	State         string    `json:"state"`
	Reason        string    `json:"reason"`
	LayerCount    int       `json:"layer_count"`
	Deposit       int64     `json:"deposit"`
	ChannelID     string    `json:"channel_id"`
	Funder        string    `json:"funder"`
	Recipient     string    `json:"recipient"`
	PaidLayers    int       `json:"paid_layers"`
	PrintedLayers int       `json:"printed_layers"`
	Paid          int64     `json:"paid"`    // signed
	Charged       int64     `json:"charged"` // settled for the operator
	Remaining     int64     `json:"remaining"`
	NextAmount    int64     `json:"next_amount"`
	OpenTx        string    `json:"open_tx"`
	CloseTx       string    `json:"close_tx"`
	CloseStart    uint32    `json:"close_start_effective_ledger"`
	LastError     string    `json:"last_error"`
	CloseAttempts int       `json:"close_attempts"`
	WalletTx      *WalletTx `json:"wallet_tx"`
}

// WalletTx is an unsigned transaction for the payer's wallet.
type WalletTx struct {
	XDR               string `json:"xdr"`
	Hash              string `json:"hash"`
	NetworkPassphrase string `json:"network_passphrase"`
}

// walletSign does what a wallet extension does: sign the envelope with the
// payer's key for the given network.
func walletSign(tx WalletTx, payer *keypair.Full) (string, error) {
	g, err := txnbuild.TransactionFromXDR(tx.XDR)
	if err != nil {
		return "", err
	}
	t, ok := g.Transaction()
	if !ok {
		return "", fmt.Errorf("not a transaction")
	}
	if t, err = t.Sign(tx.NetworkPassphrase, payer); err != nil {
		return "", err
	}
	return t.Base64()
}

// Fund asks the server to fund a testnet account with friendbot.
func (c *Client) Fund(ctx context.Context, address string) error {
	return c.call(ctx, "POST", "/testnet/fund", map[string]string{"address": address}, nil)
}

// OpenWallet opens the channel the way the browser does with a wallet: the
// server builds the deploy transaction for the payer's account, the payer
// signs it (here with a local key standing in for the wallet), and the
// server submits it. The server never sees the payer's key.
func (c *Client) OpenWallet(ctx context.Context, id string, payer *keypair.Full) (Job, error) {
	return c.OpenWalletSignedBy(ctx, id, payer.Address(), payer)
}

// OpenWalletSignedBy is OpenWallet with the deploy transaction built for
// payer but signed by signer (to check that a foreign signature is refused).
func (c *Client) OpenWalletSignedBy(ctx context.Context, id, payer string, signer *keypair.Full) (Job, error) {
	var j Job
	if err := c.call(ctx, "POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": hex.EncodeToString(c.pub), "payer": payer}, &j); err != nil {
		return j, err
	}
	if j.WalletTx == nil {
		return j, fmt.Errorf("server returned no transaction to sign (state %s)", j.State)
	}
	signed, err := walletSign(*j.WalletTx, signer)
	if err != nil {
		return j, err
	}
	return j, c.call(ctx, "POST", "/jobs/"+id+"/channel/submit", map[string]string{"signed_tx": signed}, &j)
}

// PayerCall makes the payer call a channel function (close_start, refund)
// from their own key, through the server's build/submit endpoints.
func (c *Client) PayerCall(ctx context.Context, id, fn string, payer *keypair.Full) (string, error) {
	var tx WalletTx
	if err := c.call(ctx, "POST", "/jobs/"+id+"/payer-tx", map[string]string{"function": fn}, &tx); err != nil {
		return "", err
	}
	signed, err := walletSign(tx, payer)
	if err != nil {
		return "", err
	}
	var r struct {
		Tx string `json:"tx"`
	}
	return r.Tx, c.call(ctx, "POST", "/jobs/"+id+"/payer-tx/submit", map[string]string{"signed_tx": signed}, &r)
}

// APIError is a non-2xx response.
type APIError struct {
	Status int
	Code   string `json:"code"`
	Msg    string `json:"error"`
}

func (e *APIError) Error() string { return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Msg) }

func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		e := &APIError{Status: resp.StatusCode}
		_ = json.Unmarshal(data, e)
		return e
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Health returns the operator (recipient) account.
func (c *Client) Health(ctx context.Context) (recipient string, err error) {
	var h struct {
		Info struct {
			Recipient string `json:"recipient"`
			Network   string `json:"network"`
		} `json:"info"`
	}
	if err := c.call(ctx, "GET", "/health", nil, &h); err != nil {
		return "", err
	}
	if h.Info.Network != "testnet" {
		return "", fmt.Errorf("server is on %q, demo runs on testnet only", h.Info.Network)
	}
	return h.Info.Recipient, nil
}

// Create creates a job.
func (c *Client) Create(ctx context.Context, model string) (Job, error) {
	var j Job
	return j, c.call(ctx, "POST", "/jobs", map[string]string{"model": model}, &j)
}

// Get fetches a job.
func (c *Client) Get(ctx context.Context, id string) (Job, error) {
	var j Job
	return j, c.call(ctx, "GET", "/jobs/"+id, nil, &j)
}

// Open opens the channel with this client's commitment key.
func (c *Client) Open(ctx context.Context, id string) (Job, error) {
	var j Job
	return j, c.call(ctx, "POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": hex.EncodeToString(c.pub)}, &j)
}

// Sign signs a cumulative commitment for the channel.
func (c *Client) Sign(channelID string, amount int64) ([]byte, error) {
	return chain.SignCommitment(c.priv, sha256.Sum256([]byte(chain.TestnetPassphrase)), channelID, amount)
}

// PayNext signs and sends the payment for the next layer.
func (c *Client) PayNext(ctx context.Context, j Job) (Job, error) {
	cur, err := c.Get(ctx, j.ID)
	if err != nil {
		return cur, err
	}
	sig, err := c.Sign(cur.ChannelID, cur.NextAmount)
	if err != nil {
		return cur, err
	}
	var resp struct {
		Job Job `json:"job"`
	}
	err = c.call(ctx, "POST", "/jobs/"+j.ID+"/pay", map[string]any{"amount": cur.NextAmount, "signature": hex.EncodeToString(sig)}, &resp)
	return resp.Job, err
}

// Stop stops the job.
func (c *Client) Stop(ctx context.Context, id string) (Job, error) {
	var j Job
	return j, c.call(ctx, "POST", "/jobs/"+id+"/stop", nil, &j)
}

// PayerCloseStart asks the demo payer to call close_start.
func (c *Client) PayerCloseStart(ctx context.Context, id string) (string, error) {
	var r struct {
		Tx string `json:"tx"`
	}
	return r.Tx, c.call(ctx, "POST", "/demo/jobs/"+id+"/payer-close-start", nil, &r)
}

// WaitFor polls a job until cond holds.
func (c *Client) WaitFor(ctx context.Context, id string, what string, cond func(Job) bool) (Job, error) {
	for {
		j, err := c.Get(ctx, id)
		if err != nil {
			return j, err
		}
		if cond(j) {
			return j, nil
		}
		select {
		case <-ctx.Done():
			return j, fmt.Errorf("waiting for %s: %w (state %s, printed %d)", what, ctx.Err(), j.State, j.PrintedLayers)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (c *Client) logf(format string, args ...any) { fmt.Fprintf(c.Out, format+"\n", args...) }

// Result of one scenario.
type Result struct {
	Name, JobID, Channel, OpenTx, CloseTx, CloseStartTx, Reason string
	Signed, Paid, Refund, Withdrawn, ChannelBalance             int64
}

// Explorer is the testnet explorer base URL.
const Explorer = "https://stellar.expert/explorer/testnet"

// StopAfterLayers: pay and print n layers, sign layer n+1, and press Stop
// (defect) while it prints. The operator closes with the layer-n signature:
// the aborted layer is not charged.
func StopAfterLayers(ctx context.Context, c *Client, ch *chain.Client, recipient string, n int) (Result, error) {
	res := Result{Name: fmt.Sprintf("client stops during layer %d", n+1)}
	j, err := c.openJob(ctx, &res)
	if err != nil {
		return res, err
	}
	for i := 1; i <= n; i++ {
		if j, err = c.PayNext(ctx, j); err != nil {
			return res, fmt.Errorf("pay layer %d: %w", i, err)
		}
		c.logf("  signed layer %2d: cumulative %d stroops", i, j.Paid)
		if j, err = c.WaitFor(ctx, j.ID, "layer printed", func(j Job) bool { return j.PrintedLayers >= i }); err != nil {
			return res, err
		}
	}
	if j, err = c.PayNext(ctx, j); err != nil {
		return res, fmt.Errorf("pay layer %d: %w", n+1, err)
	}
	c.logf("  signed layer %2d: cumulative %d stroops; it starts printing", n+1, j.Paid)
	c.logf("  stop (defect) during layer %d/%d", n+1, j.LayerCount)
	if _, err := c.Stop(ctx, j.ID); err != nil {
		return res, err
	}
	r, err := c.finish(ctx, ch, recipient, j.ID, &res)
	if err == nil && r.Paid >= r.Signed {
		err = fmt.Errorf("aborted layer was charged: paid %d, signed %d", r.Paid, r.Signed)
	}
	return r, err
}

// PayerCloseStart: pay n layers, then the payer calls close_start; the
// operator must notice and close with the latest commitment.
func PayerCloseStart(ctx context.Context, c *Client, ch *chain.Client, recipient string, n int) (Result, error) {
	res := Result{Name: fmt.Sprintf("payer calls close_start after %d layers", n)}
	j, err := c.openJob(ctx, &res)
	if err != nil {
		return res, err
	}
	for i := 1; i <= n; i++ {
		if j, err = c.PayNext(ctx, j); err != nil {
			return res, fmt.Errorf("pay layer %d: %w", i, err)
		}
		c.logf("  signed layer %2d: cumulative %d stroops", i, j.Paid)
	}
	if _, err := c.WaitFor(ctx, j.ID, "paid layers printed", func(j Job) bool { return j.PrintedLayers >= n }); err != nil {
		return res, err
	}
	tx, err := c.PayerCloseStart(ctx, j.ID)
	if err != nil {
		return res, fmt.Errorf("payer close_start: %w", err)
	}
	res.CloseStartTx = tx
	c.logf("  payer close_start tx %s; waiting for the operator to react", tx)
	return c.finish(ctx, ch, recipient, j.ID, &res)
}

// WalletPayer: the payer opens the channel from their own key (as a wallet
// would), pays n layers, then calls close_start from that key. The server
// never holds the payer's key; its watcher must still close in time.
func WalletPayer(ctx context.Context, c *Client, ch *chain.Client, recipient string, n int) (Result, error) {
	res := Result{Name: fmt.Sprintf("wallet payer opens, pays %d layers, calls close_start", n)}
	payer := keypair.MustRandom()
	c.logf("  payer account %s (key stays with the client, like a wallet)", payer.Address())
	if err := c.Fund(ctx, payer.Address()); err != nil {
		return res, fmt.Errorf("fund payer: %w", err)
	}
	j, err := c.Create(ctx, "cube")
	if err != nil {
		return res, err
	}
	res.JobID = j.ID
	c.logf("  job %s: deploy tx built by the server, signed by the payer, submitted", j.ID)
	if j, err = c.OpenWallet(ctx, j.ID, payer); err != nil {
		return res, fmt.Errorf("open from wallet: %w", err)
	}
	if j.Funder != payer.Address() {
		return res, fmt.Errorf("channel funder %s, want the payer %s", j.Funder, payer.Address())
	}
	res.Channel, res.OpenTx = j.ChannelID, j.OpenTx
	c.logf("  channel %s, open tx %s", j.ChannelID, j.OpenTx)
	for i := 1; i <= n; i++ {
		if j, err = c.PayNext(ctx, j); err != nil {
			return res, fmt.Errorf("pay layer %d: %w", i, err)
		}
		c.logf("  signed layer %2d: cumulative %d stroops", i, j.Paid)
	}
	if _, err := c.WaitFor(ctx, j.ID, "paid layers printed", func(j Job) bool { return j.PrintedLayers >= n }); err != nil {
		return res, err
	}
	tx, err := c.PayerCall(ctx, j.ID, "close_start", payer)
	if err != nil {
		return res, fmt.Errorf("payer close_start: %w", err)
	}
	res.CloseStartTx = tx
	c.logf("  payer close_start tx %s (signed by the payer); waiting for the operator", tx)
	return c.finish(ctx, ch, recipient, j.ID, &res)
}

func (c *Client) openJob(ctx context.Context, res *Result) (Job, error) {
	j, err := c.Create(ctx, "cube")
	if err != nil {
		return j, fmt.Errorf("create job: %w", err)
	}
	res.JobID = j.ID
	c.logf("  job %s: %d layers, deposit %d stroops", j.ID, j.LayerCount, j.Deposit)
	c.logf("  opening channel on testnet (deploy + deposit)...")
	if j, err = c.Open(ctx, j.ID); err != nil {
		return j, fmt.Errorf("open channel: %w", err)
	}
	res.Channel, res.OpenTx = j.ChannelID, j.OpenTx
	c.logf("  channel %s", j.ChannelID)
	c.logf("  open tx %s", j.OpenTx)
	return j, nil
}

func (c *Client) finish(ctx context.Context, ch *chain.Client, recipient, id string, res *Result) (Result, error) {
	j, err := c.WaitFor(ctx, id, "channel closed", func(j Job) bool { return j.State == "closed" })
	if err != nil {
		return *res, err
	}
	res.CloseTx, res.Reason, res.Signed, res.Paid, res.Refund = j.CloseTx, j.Reason, j.Paid, j.Charged, j.Remaining
	c.logf("  closed (%s): signed %d, operator paid %d, payer refunded %d", j.Reason, j.Paid, j.Charged, j.Remaining)
	c.logf("  close tx %s", j.CloseTx)
	if ch == nil {
		return *res, nil
	}
	if res.Withdrawn, err = ch.ReadI128(ctx, recipient, j.ChannelID, "withdrawn"); err != nil {
		return *res, err
	}
	if res.ChannelBalance, err = ch.ReadI128(ctx, recipient, j.ChannelID, "balance"); err != nil {
		return *res, err
	}
	c.logf("  on-chain: withdrawn %d, channel balance %d", res.Withdrawn, res.ChannelBalance)
	if res.Withdrawn != res.Paid || res.ChannelBalance != 0 {
		return *res, fmt.Errorf("on-chain state mismatch: withdrawn %d (want %d), balance %d (want 0)", res.Withdrawn, res.Paid, res.ChannelBalance)
	}
	return *res, nil
}
