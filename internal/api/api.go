// Package api exposes the service over REST + SSE. See openapi.yaml.
package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/gcode"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/service"
	"github.com/grigoscope/payprint/internal/store"
)

// Info is static server information for /health.
type Info struct {
	Network   string `json:"network"`
	Recipient string `json:"recipient,omitempty"`
	Printer   string `json:"printer"`
	// GCodeOnly: the printer is real and prints uploaded G-code only.
	GCodeOnly bool `json:"gcode_only"`
	// Operator: orders wait for the printer operator (printer agent); the
	// agent's live status is at GET /agent.
	Operator bool `json:"operator,omitempty"`
	// MaxGCodeBytes is the upload limit for POST /jobs/gcode.
	MaxGCodeBytes int    `json:"max_gcode_bytes"`
	WasmHash      string `json:"wasm_hash,omitempty"`
	Explorer      string `json:"explorer"`
	// TxJSON is a second place to look a transaction up (Horizon JSON),
	// for when the explorer is down: TxJSON + "/" + hash.
	TxJSON string `json:"tx_json,omitempty"`
	// Timing, so the UI can animate and show countdowns.
	LayerTimeMS  int64 `json:"layer_time_ms,omitempty"`
	PauseAfterMS int64 `json:"pause_after_ms,omitempty"`
	StopAfterMS  int64 `json:"stop_after_ms,omitempty"`
	// Demo says whether the demo-only payer endpoints are enabled.
	Demo bool `json:"demo"`
	// Wallet says whether the payer can open the channel from their own
	// wallet; wallets must sign for NetworkPassphrase.
	Wallet            bool   `json:"wallet"`
	NetworkPassphrase string `json:"network_passphrase,omitempty"`
}

// Server is the HTTP handler.
type Server struct {
	svc         *service.Service
	info        Info
	log         *slog.Logger
	openTimeout time.Duration
	mux         *http.ServeMux
	limit       *Limit
}

// SetLimit caps the requests that create jobs, deploy channels or call
// friendbot, per client (see Limit). Call before serving.
func (s *Server) SetLimit(l *Limit) { s.limit = l }

// limited applies the current limit at request time.
func (s *Server) limited(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.limit.wrap(h)(w, r) }
}

// New builds the handler. static may be nil.
func New(svc *service.Service, info Info, static fs.FS, log *slog.Logger) *Server {
	info.MaxGCodeBytes = gcode.MaxBytes
	s := &Server{svc: svc, info: info, log: log, openTimeout: 3 * time.Minute, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /health", s.health)
	s.mux.HandleFunc("GET /models", s.models)
	s.mux.HandleFunc("POST /jobs", s.limited(s.createJob))
	s.mux.HandleFunc("POST /jobs/gcode", s.limited(s.uploadGCode))
	s.mux.HandleFunc("GET /jobs/{id}/preview", s.preview)
	s.mux.HandleFunc("GET /jobs/{id}", s.getJob)
	s.mux.HandleFunc("POST /jobs/{id}/channel", s.openChannel)
	s.mux.HandleFunc("POST /jobs/{id}/channel/submit", s.submitChannel)
	s.mux.HandleFunc("POST /jobs/{id}/pay", s.pay)
	s.mux.HandleFunc("POST /jobs/{id}/stop", s.stop)
	s.mux.HandleFunc("GET /jobs/{id}/events", s.events)
	if static != nil {
		s.mux.Handle("GET /", http.FileServerFS(static))
	}
	return s
}

// DemoPayer lets the server act as the payer on testnet (demo only).
type DemoPayer interface {
	PayerCloseStart(ctx context.Context, jobID string) (tx string, err error)
}

// EnableDemo registers demo-only endpoints that act as the payer.
func (s *Server) EnableDemo(d DemoPayer) {
	s.info.Demo = true
	s.mux.HandleFunc("POST /demo/jobs/{id}/payer-close-start", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		tx, err := d.PayerCloseStart(ctx, r.PathValue("id"))
		if err != nil {
			if errors.Is(err, service.ErrNotFound) || errors.Is(err, service.ErrConflict) {
				s.fail(w, err)
				return
			}
			writeErr(w, http.StatusBadGateway, "chain_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"tx": tx})
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// JobView is the public representation of a job.
type JobView struct {
	ID         string      `json:"id"`
	Model      string      `json:"model"`
	File       string      `json:"file,omitempty"` // uploaded G-code file name
	State      job.State   `json:"state"`
	Reason     string      `json:"reason,omitempty"`
	LayerCount int         `json:"layer_count"`
	Layers     []job.Layer `json:"layers"`
	Deposit    int64       `json:"deposit"`

	CommitmentKey       string `json:"commitment_key,omitempty"`
	ChannelID           string `json:"channel_id,omitempty"`
	Funder              string `json:"funder,omitempty"`
	Recipient           string `json:"recipient,omitempty"`
	RefundWaitingPeriod uint32 `json:"refund_waiting_period,omitempty"`

	Operator      string `json:"operator,omitempty"`   // printer agent: pending, accepted or declined
	PartReady     bool   `json:"part_ready,omitempty"` // printer agent: the part was taken off the printer
	PaidLayers    int    `json:"paid_layers"`
	PrintedLayers int    `json:"printed_layers"`
	Paid          int64  `json:"paid"`    // signed so far (cumulative commitment)
	Charged       int64  `json:"charged"` // what the operator gets: Paid, or the settled close amount once closing
	Remaining     int64  `json:"remaining"`
	NextAmount    int64  `json:"next_amount"`
	LastSig       string `json:"last_sig,omitempty"`

	OpenTx           string    `json:"open_tx,omitempty"`
	CloseTx          string    `json:"close_tx,omitempty"`
	CloseAttempts    int       `json:"close_attempts,omitempty"`
	CloseStartLedger uint32    `json:"close_start_effective_ledger,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
	WalletTx         *WalletTx `json:"wallet_tx,omitempty"` // set while the deploy waits for the payer's signature
	Links            Links     `json:"links"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// WalletTx is an unsigned transaction for the payer's wallet to sign.
type WalletTx struct {
	XDR               string `json:"xdr"`
	Hash              string `json:"hash"`
	NetworkPassphrase string `json:"network_passphrase"`
	ChannelID         string `json:"channel_id,omitempty"`
}

// Links are stellar.expert explorer URLs.
type Links struct {
	Channel string `json:"channel,omitempty"`
	OpenTx  string `json:"open_tx,omitempty"`
	CloseTx string `json:"close_tx,omitempty"`
}

func (s *Server) view(j *job.Job) JobView {
	v := JobView{
		ID: j.ID, Model: j.Model, File: j.File, State: j.State, Reason: string(j.Reason),
		LayerCount: j.LayerCount(), Layers: j.Layers, Deposit: j.Total(),
		ChannelID: j.ChannelID, Funder: j.Funder, Recipient: j.Recipient, RefundWaitingPeriod: j.RefundWaitingPeriod,
		Operator: string(j.Operator), PartReady: j.PartReady,
		PaidLayers: j.PaidLayers, PrintedLayers: j.PrintedLayers, Paid: j.LastAmount, Charged: j.Charged(), Remaining: j.Refund(), NextAmount: j.NextAmount(),
		OpenTx: j.OpenTx, CloseTx: j.CloseTx, CloseAttempts: j.CloseAttempts, CloseStartLedger: j.CloseStartSeen, LastError: j.LastError,
		CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt,
	}
	if len(j.CommitmentKey) > 0 {
		v.CommitmentKey = hex.EncodeToString(j.CommitmentKey)
	}
	if len(j.LastSig) > 0 {
		v.LastSig = hex.EncodeToString(j.LastSig)
	}
	if !j.AcceptsPayments() {
		v.NextAmount = 0
	}
	if j.State == job.StateSigning && j.PendingTx != "" {
		v.WalletTx = &WalletTx{XDR: j.PendingTx, Hash: j.PendingTxHash, NetworkPassphrase: s.info.NetworkPassphrase, ChannelID: j.PendingChannel}
	}
	ex := strings.TrimRight(s.info.Explorer, "/")
	if ex != "" {
		if j.ChannelID != "" {
			v.Links.Channel = ex + "/contract/" + j.ChannelID
		}
		if j.OpenTx != "" {
			v.Links.OpenTx = ex + "/tx/" + j.OpenTx
		}
		if j.CloseTx != "" {
			v.Links.CloseTx = ex + "/tx/" + j.CloseTx
		}
	}
	return v
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "info": s.info})
}

type modelQuote struct {
	Model   string      `json:"model"`
	Layers  []job.Layer `json:"layers"`
	Deposit int64       `json:"deposit"`
}

// models returns the price list, so a client can quote before ordering.
func (s *Server) models(w http.ResponseWriter, _ *http.Request) {
	var out []modelQuote
	for _, m := range job.Models {
		layers, err := job.BuildLayers(m)
		if err != nil {
			s.internal(w, err)
			return
		}
		out = append(out, modelQuote{Model: m, Layers: layers, Deposit: layers[len(layers)-1].Cumulative})
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": out})
}

type createReq struct {
	Model string `json:"model"`
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var req createReq
	if !decode(w, r, &req) {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, "bad_request", "Idempotency-Key is too long")
		return
	}
	j, created, err := s.svc.CreateJob(r.Context(), req.Model, key)
	if err != nil {
		if errors.Is(err, job.ErrUnknownModel) {
			writeErr(w, http.StatusBadRequest, "unknown_model", err.Error())
			return
		}
		if errors.Is(err, service.ErrNeedsGCode) {
			writeErr(w, http.StatusBadRequest, "gcode_only", err.Error())
			return
		}
		s.fail(w, err)
		return
	}
	s.created(w, j, created)
}

func (s *Server) created(w http.ResponseWriter, j *job.Job, created bool) {
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	w.Header().Set("Location", "/jobs/"+j.ID)
	writeJSON(w, status, s.view(j))
}

// uploadGCode creates a job from a sliced G-code file sent as the raw
// request body; ?name= is the file name shown to the user.
func (s *Server) uploadGCode(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 {
		writeErr(w, http.StatusBadRequest, "bad_request", "Idempotency-Key is too long")
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = "upload.gcode"
	}
	if len(name) > 120 {
		name = name[:120]
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gcode.MaxBytes))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("G-code file must be at most %d MB", gcode.MaxBytes>>20))
		return
	}
	j, created, err := s.svc.CreateGCodeJob(r.Context(), name, data, key)
	if err != nil {
		if isGCodeErr(err) {
			writeErr(w, http.StatusBadRequest, "bad_gcode", err.Error())
			return
		}
		s.fail(w, err)
		return
	}
	s.created(w, j, created)
}

func isGCodeErr(err error) bool {
	for _, e := range []error{gcode.ErrTooLarge, gcode.ErrNoLayers, gcode.ErrInches, gcode.ErrBinary, gcode.ErrTooManyLayers} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// preview returns the toolpath outline of an uploaded G-code job.
func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	p, err := s.svc.Preview(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", "job has no G-code preview")
			return
		}
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	_, _ = w.Write(p)
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.view(j))
}

type channelReq struct {
	CommitmentKey string `json:"commitment_key"`  // hex ed25519 public key
	Payer         string `json:"payer,omitempty"` // payer's account (G...); empty: the demo payer funds the channel
}

func (s *Server) openChannel(w http.ResponseWriter, r *http.Request) {
	var req channelReq
	if !decode(w, r, &req) {
		return
	}
	raw, err := hex.DecodeString(req.CommitmentKey)
	if err != nil || len(raw) != 32 {
		writeErr(w, http.StatusBadRequest, "bad_commitment_key", "commitment_key must be a 32-byte ed25519 public key in hex")
		return
	}
	var key [32]byte
	copy(key[:], raw)
	if req.Payer != "" {
		if !strkey.IsValidEd25519PublicKey(req.Payer) {
			writeErr(w, http.StatusBadRequest, "bad_payer", "payer must be a Stellar account address (G...)")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		j, err := s.svc.PrepareWalletOpen(ctx, r.PathValue("id"), key, req.Payer)
		if err != nil {
			s.walletFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.view(j))
		return
	}
	// Deploying takes a few ledgers; don't let a client disconnect abort it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.openTimeout)
	defer cancel()
	j, err := s.svc.OpenChannel(ctx, r.PathValue("id"), key)
	if err != nil {
		if errors.Is(err, service.ErrNotFound) || errors.Is(err, service.ErrConflict) || errors.Is(err, service.ErrBusy) || errors.Is(err, service.ErrFull) {
			s.fail(w, err)
			return
		}
		s.log.Warn("open channel failed", "job", r.PathValue("id"), "err", err)
		writeErr(w, http.StatusBadGateway, "chain_error", err.Error())
		return
	}
	status := http.StatusOK
	if j.State == job.StateOpening {
		status = http.StatusAccepted
	}
	writeJSON(w, status, s.view(j))
}

type submitReq struct {
	SignedTx string `json:"signed_tx"` // base64 envelope XDR signed by the payer's wallet
}

// submitChannel sends the wallet-signed channel deploy transaction.
func (s *Server) submitChannel(w http.ResponseWriter, r *http.Request) {
	var req submitReq
	if !decode(w, r, &req) {
		return
	}
	if req.SignedTx == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "signed_tx is required")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.openTimeout)
	defer cancel()
	j, err := s.svc.SubmitWalletOpen(ctx, r.PathValue("id"), req.SignedTx)
	if err != nil {
		s.walletFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.view(j))
}

// walletFail maps errors of the wallet flows to HTTP responses.
func (s *Server) walletFail(w http.ResponseWriter, err error) {
	var se *chain.SimulationError
	switch {
	case errors.Is(err, service.ErrNotFound), errors.Is(err, service.ErrConflict), errors.Is(err, service.ErrBusy), errors.Is(err, service.ErrFull):
		s.fail(w, err)
	case errors.Is(err, service.ErrNoWallet):
		writeErr(w, http.StatusBadRequest, "wallet_unsupported", err.Error())
	case errors.Is(err, chain.ErrAccountNotFound):
		writeErr(w, http.StatusUnprocessableEntity, "payer_account_not_found", "the payer account does not exist on testnet yet; fund it with friendbot first")
	case errors.Is(err, chain.ErrBadSignedTx):
		writeErr(w, http.StatusUnprocessableEntity, "bad_signed_tx", err.Error())
	case errors.As(err, &se):
		// Usually the payer cannot cover the deposit plus fees.
		writeErr(w, http.StatusUnprocessableEntity, "simulation_failed", err.Error())
	default:
		s.log.Warn("wallet flow failed", "err", err)
		writeErr(w, http.StatusBadGateway, "chain_error", err.Error())
	}
}

// WalletTools serves the payer-wallet helpers: testnet funding and payer-side
// channel calls (close_start, refund) signed in the payer's wallet.
type WalletTools interface {
	Fund(ctx context.Context, address string) error
	PreparePayerCall(ctx context.Context, jobID, fn string) (WalletTx, error)
	SubmitPayerCall(ctx context.Context, jobID, signedTx string) (tx string, err error)
}

// EnableWallet registers the payer-wallet endpoints.
func (s *Server) EnableWallet(t WalletTools, passphrase string) {
	s.info.Wallet, s.info.NetworkPassphrase = true, passphrase
	s.mux.HandleFunc("POST /testnet/fund", s.limited(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Address string `json:"address"`
		}
		if !decode(w, r, &req) {
			return
		}
		if !strkey.IsValidEd25519PublicKey(req.Address) {
			writeErr(w, http.StatusBadRequest, "bad_payer", "address must be a Stellar account address (G...)")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		if err := t.Fund(ctx, req.Address); err != nil {
			writeErr(w, http.StatusBadGateway, "friendbot_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"funded": true, "address": req.Address})
	}))
	s.mux.HandleFunc("POST /jobs/{id}/payer-tx", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Function string `json:"function"`
		}
		if !decode(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		tx, err := t.PreparePayerCall(ctx, r.PathValue("id"), req.Function)
		if err != nil {
			s.walletFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tx)
	})
	s.mux.HandleFunc("POST /jobs/{id}/payer-tx/submit", func(w http.ResponseWriter, r *http.Request) {
		var req submitReq
		if !decode(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		tx, err := t.SubmitPayerCall(ctx, r.PathValue("id"), req.SignedTx)
		if err != nil {
			s.walletFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"tx": tx})
	})
}

type payReq struct {
	Amount    json.Number `json:"amount"`    // cumulative stroops, integer
	Signature string      `json:"signature"` // hex ed25519 signature over the commitment
}

type payResp struct {
	Replay bool    `json:"replay"`
	Job    JobView `json:"job"`
}

func (s *Server) pay(w http.ResponseWriter, r *http.Request) {
	var req payReq
	if !decode(w, r, &req) {
		return
	}
	amount, err := strconv.ParseInt(req.Amount.String(), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_amount", "amount must be an integer number of stroops")
		return
	}
	sig, err := hex.DecodeString(req.Signature)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_signature_encoding", "signature must be hex")
		return
	}
	j, replay, err := s.svc.Pay(r.Context(), r.PathValue("id"), amount, sig)
	if err != nil {
		var pe *service.PaymentError
		if errors.As(err, &pe) {
			status, code := paymentStatus(pe.Err)
			writeErrJob(w, status, code, pe.Error(), s.view(j))
			return
		}
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, payResp{Replay: replay, Job: s.view(j)})
}

func paymentStatus(err error) (int, string) {
	switch {
	case errors.Is(err, job.ErrNotAcceptingPayments):
		return http.StatusConflict, "not_accepting_payments"
	case errors.Is(err, job.ErrNotIncreasing):
		return http.StatusConflict, "amount_not_increasing"
	case errors.Is(err, job.ErrExceedsDeposit):
		return http.StatusUnprocessableEntity, "amount_exceeds_deposit"
	case errors.Is(err, job.ErrWrongAmount):
		return http.StatusUnprocessableEntity, "wrong_amount"
	case errors.Is(err, job.ErrBadSignature):
		return http.StatusUnprocessableEntity, "bad_signature"
	}
	return http.StatusUnprocessableEntity, "payment_rejected"
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	j, err := s.svc.Stop(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusOK
	if j.State == job.StateClosing {
		status = http.StatusAccepted
	}
	writeJSON(w, status, s.view(j))
}

// events streams a job's event log as Server-Sent Events. It first replays
// stored events after Last-Event-ID (or ?after=), then streams live ones.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.svc.Get(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	var after int64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("after"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "no_streaming", "streaming unsupported")
		return
	}
	live, unsubscribe := s.svc.Subscribe(id) // subscribe before replay: no gap
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(e store.Event) error {
		if e.Seq <= after {
			return nil
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, b); err != nil {
			return err
		}
		after = e.Seq
		flusher.Flush()
		return nil
	}
	past, err := s.svc.Events(r.Context(), id, after)
	if err != nil {
		return
	}
	for _, e := range past {
		if send(e) != nil {
			return
		}
	}
	fmt.Fprint(w, ": live\n\n")
	flusher.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-live:
			if !ok {
				return
			}
			if send(e) != nil {
				return
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// --- helpers ---------------------------------------------------------------

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "job not found")
	case errors.Is(err, service.ErrConflict):
		writeErr(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrBusy):
		writeErr(w, http.StatusConflict, "busy", err.Error())
	case errors.Is(err, service.ErrFull):
		w.Header().Set("Retry-After", "60")
		writeErr(w, http.StatusServiceUnavailable, "server_full", err.Error())
	default:
		s.internal(w, err)
	}
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.log.Error("internal error", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal", "internal error")
}

type errBody struct {
	Error string   `json:"error"`
	Code  string   `json:"code"`
	Job   *JobView `json:"job,omitempty"`
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errBody{Error: msg, Code: code})
}

func writeErrJob(w http.ResponseWriter, status int, code, msg string, j JobView) {
	writeJSON(w, status, errBody{Error: msg, Code: code, Job: &j})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		http.Error(w, `{"error":"encode","code":"internal"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
