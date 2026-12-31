// Package service runs print jobs: it opens channels, accepts per-layer
// payments, drives the printer only for paid layers, pauses and stops on
// missing payments, and closes the channel with the latest commitment.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/grigoscope/payprint/internal/gcode"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/store"
)

// Channels is the payment-channel backend (Stellar testnet in production,
// a fake in unit tests).
type Channels interface {
	// Open deploys a channel funded with deposit for the given commitment key.
	Open(ctx context.Context, jobID string, commitmentKey [32]byte, deposit int64) (OpenResult, error)
	// Close closes the channel with the latest commitment (cumulative amount).
	Close(ctx context.Context, channelID string, amount int64, sig []byte) (CloseResult, error)
	// VerifyCommitment checks sig exactly like the contract does.
	VerifyCommitment(pub []byte, channelID string, amount int64, sig []byte) error
}

// WalletOpener is implemented by backends where the payer deploys the
// channel from their own wallet: the server builds the transaction, the
// wallet signs it, the server checks and submits it. The server never holds
// the payer's key.
type WalletOpener interface {
	PrepareOpen(ctx context.Context, payer string, commitmentKey [32]byte, deposit int64) (PreparedOpen, error)
	// SubmitOpen sends the signed deploy transaction. It must record what it
	// needs for RecoverOpen before sending.
	SubmitOpen(ctx context.Context, jobID string, p PreparedOpen, signedTx string) (OpenResult, error)
}

// PreparedOpen is an unsigned channel deploy transaction for a payer.
type PreparedOpen struct {
	Payer     string
	ChannelID string
	TxXDR     string
	TxHash    string
	Deposit   int64
}

// OpenRecoverer is implemented by backends that can tell, after a crash
// during Open, whether the channel was deployed anyway.
type OpenRecoverer interface {
	RecoverOpen(ctx context.Context, jobID string) (OpenResult, bool, error)
}

// OpenResult describes a newly opened channel.
type OpenResult struct {
	ChannelID           string
	Funder              string
	Recipient           string
	TxHash              string
	Ledger              uint32
	RefundWaitingPeriod uint32
	// FunderSecret is set only by the demo funder (server-managed testnet
	// payer). It is stored for the demo and never exposed or logged.
	FunderSecret string
}

// CloseResult describes a successful close.
type CloseResult struct {
	TxHash string
	Ledger uint32
}

// Config tunes timing.
type Config struct {
	PauseAfter time.Duration // no payment for this long: pause
	StopAfter  time.Duration // no payment for this long: stop and close
	CloseRetry time.Duration // first retry delay for a failed close (doubles, capped at 30s)
	PrintRetry time.Duration // wait after a printer error before trying the layer again
	// MaxOpen caps the jobs with a channel opening or open at once (each one
	// is a deploy and a runner); 0 means no cap.
	MaxOpen int
	// NewJobTTL deletes jobs left new (priced, never opened: no channel, no
	// money) this long after their last update; 0 keeps them.
	NewJobTTL time.Duration
}

// Errors returned to API callers.
var (
	ErrNotFound = store.ErrNotFound
	ErrConflict = errors.New("conflict")
	ErrBusy     = errors.New("operation in progress")
	// ErrFull means MaxOpen jobs are in progress; try again later.
	ErrFull = errors.New("too many jobs in progress")
	// ErrNoWallet means the backend cannot open channels from a payer wallet.
	ErrNoWallet = errors.New("wallet payments are not supported by this backend")
)

// Service owns all job state transitions.
type Service struct {
	store    *store.Store
	channels Channels
	printer  printer.Printer
	cfg      Config
	log      *slog.Logger
	now      func() time.Time
	bus      *bus

	mu      sync.Mutex // serializes every load-modify-save of a job
	runners map[string]*runner
	closers map[string]bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type runner struct {
	wake        chan struct{}
	mu          sync.Mutex
	cancelPrint context.CancelFunc
}

// New builds a Service. Call Start to recover jobs and Shutdown to stop.
func New(st *store.Store, ch Channels, pr printer.Printer, cfg Config, log *slog.Logger) *Service {
	if cfg.CloseRetry <= 0 {
		cfg.CloseRetry = time.Second
	}
	if cfg.PrintRetry <= 0 {
		cfg.PrintRetry = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		store: st, channels: ch, printer: pr, cfg: cfg, log: log,
		now: func() time.Time { return time.Now().UTC() },
		bus: newBus(), runners: map[string]*runner{}, closers: map[string]bool{},
		ctx: ctx, cancel: cancel,
	}
}

// Start recovers unfinished jobs from the store: printing resumes, pending
// closes are retried, interrupted channel opens are reset.
func (s *Service) Start(ctx context.Context) error {
	jobs, err := s.store.ActiveJobs(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		switch j.State {
		case job.StateOpening:
			if err := s.recoverOpening(ctx, j.ID); err != nil {
				return err
			}
		case job.StateReady, job.StatePrinting, job.StatePaused:
			// Downtime is the operator's fault, not the payer's: restart the
			// payment clock.
			if _, err := s.update(ctx, j.ID, func(j *job.Job) ([]store.Event, error) {
				if !j.WaitingSince.IsZero() {
					j.WaitingSince = s.now()
				}
				return []store.Event{ev("recovered", map[string]any{"state": j.State, "paid_layers": j.PaidLayers, "printed_layers": j.PrintedLayers})}, nil
			}); err != nil {
				return err
			}
			s.startRunner(j.ID)
		case job.StateClosing:
			s.startCloser(j.ID)
		}
		s.log.Info("recovered job", "job", j.ID, "state", j.State)
	}
	if s.cfg.NewJobTTL > 0 {
		if err := s.PruneNewJobs(ctx); err != nil {
			return err
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			t := time.NewTicker(pruneEvery)
			defer t.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-t.C:
					if err := s.PruneNewJobs(s.ctx); err != nil && s.ctx.Err() == nil {
						s.log.Warn("prune new jobs failed", "err", err)
					}
				}
			}
		}()
	}
	return nil
}

const pruneEvery = 10 * time.Minute

// PruneNewJobs deletes jobs that stayed new for NewJobTTL: abandoned orders
// that never opened a channel, so they hold no money.
func (s *Service) PruneNewJobs(ctx context.Context) error {
	s.mu.Lock() // no job may leave new while it is being deleted
	defer s.mu.Unlock()
	n, err := s.store.DeleteNewJobs(ctx, s.now().Add(-s.cfg.NewJobTTL))
	if err != nil {
		return fmt.Errorf("prune new jobs: %w", err)
	}
	if n > 0 {
		s.log.Info("deleted abandoned new jobs", "count", n, "older_than", s.cfg.NewJobTTL)
	}
	return nil
}

// recoverOpening resolves a job that was opening when the server stopped:
// if the deploy landed, the job continues with that channel; otherwise it
// goes back to new so the client can open again.
func (s *Service) recoverOpening(ctx context.Context, id string) error {
	if r, ok := s.channels.(OpenRecoverer); ok {
		res, found, err := r.RecoverOpen(ctx, id)
		if err != nil {
			return fmt.Errorf("recover channel open for job %s: %w", id, err)
		}
		if found {
			if err := s.finishOpen(ctx, id, res, true); err != nil {
				return err
			}
			s.startRunner(id)
			return nil
		}
	}
	_, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		j.State = job.StateNew
		j.LastError = "server restarted while opening the channel; the deploy did not land, open again"
		return []store.Event{ev("open_failed", map[string]any{"error": j.LastError})}, nil
	})
	return err
}

// finishOpen records an opened channel on the job.
func (s *Service) finishOpen(ctx context.Context, id string, res OpenResult, recovered bool) error {
	if res.FunderSecret != "" {
		if err := s.store.SetFunderSecret(ctx, id, res.FunderSecret); err != nil {
			return err
		}
	}
	_, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		j.State = job.StateReady
		j.ChannelID, j.Funder, j.Recipient = res.ChannelID, res.Funder, res.Recipient
		j.OpenTx, j.OpenLedger, j.RefundWaitingPeriod = res.TxHash, res.Ledger, res.RefundWaitingPeriod
		j.WaitingSince = s.now()
		j.LastError = ""
		j.PendingTx, j.PendingTxHash, j.PendingChannel = "", "", ""
		return []store.Event{ev("channel_opened", map[string]any{
			"channel_id": res.ChannelID, "tx": res.TxHash, "deposit": j.Total(), "recovered": recovered,
			"funder": res.Funder, "recipient": res.Recipient, "refund_waiting_period": res.RefundWaitingPeriod,
		})}, nil
	})
	return err
}

// Shutdown stops runners and closers and waits for them.
func (s *Service) Shutdown() {
	s.cancel()
	s.wg.Wait()
}

// ErrNeedsGCode means the printer prints uploaded G-code only, not the
// built-in demo models.
var ErrNeedsGCode = errors.New("this printer prints uploaded G-code only")

// CreateJob prices a model and stores a new job. A repeated idemKey returns
// the job created the first time.
func (s *Service) CreateJob(ctx context.Context, model, idemKey string) (*job.Job, bool, error) {
	if g, ok := s.printer.(printer.GCodeOnly); ok && g.NeedsGCode() {
		return nil, false, ErrNeedsGCode
	}
	j, err := job.New(newID(), model, s.now())
	if err != nil {
		return nil, false, err
	}
	e := ev("job_created", map[string]any{"model": model, "layers": j.LayerCount(), "total": j.Total()})
	e.At = s.now()
	got, created, err := s.store.CreateJob(ctx, j, idemKey, e)
	if err == nil && !created && got.Model != model {
		return nil, false, fmt.Errorf("%w: Idempotency-Key was already used for a %s job", ErrConflict, got.Model)
	}
	return got, created, err
}

// CreateGCodeJob slices and prices an uploaded G-code file and stores a new
// job with the file. A repeated idemKey returns the job created the first
// time.
func (s *Service) CreateGCodeJob(ctx context.Context, name string, data []byte, idemKey string) (*job.Job, bool, error) {
	r, err := gcode.Parse(data)
	if err != nil {
		return nil, false, err
	}
	j := job.NewFromGCode(newID(), name, r, s.now())
	if s.operated() {
		j.Operator = job.OperatorPending
	}
	preview, err := json.Marshal(newPreview(r))
	if err != nil {
		return nil, false, err
	}
	e := ev("job_created", map[string]any{"model": job.ModelGCode, "file": name, "layers": j.LayerCount(), "physical_layers": r.PhysicalLayers, "total": j.Total(), "operator": j.Operator})
	e.At = s.now()
	got, created, err := s.store.CreateJobWithFile(ctx, j, idemKey, e, data, preview)
	if err == nil && !created && got.Model != job.ModelGCode {
		return nil, false, fmt.Errorf("%w: Idempotency-Key was already used for a %s job", ErrConflict, got.Model)
	}
	return got, created, err
}

// operated reports whether orders wait for a printer operator.
func (s *Service) operated() bool {
	o, ok := s.printer.(printer.Operated)
	return ok && o.NeedsOperator()
}

// OperatorQueue returns the orders the operator has to look at, oldest
// first: waiting for a decision, accepted and not finished, and finished in
// the last day with a printed part not yet taken off the printer.
func (s *Service) OperatorQueue(ctx context.Context) ([]*job.Job, error) {
	jobs, err := s.store.JobsUpdatedSince(ctx, s.now().Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	var out []*job.Job
	for _, j := range jobs {
		switch {
		case j.Operator == job.OperatorNone, j.Operator == job.OperatorDeclined:
		case j.State == job.StateClosed && (j.PartReady || j.PrintedLayers == 0):
		default:
			out = append(out, j)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.Before(out[b].CreatedAt) })
	return out, nil
}

// Decide records the operator's decision on a waiting order. Accepting lets
// the customer deposit and print; declining closes the order (no channel
// was opened, nothing was paid).
func (s *Service) Decide(ctx context.Context, id string, accept bool) (*job.Job, error) {
	return s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		switch {
		case j.Operator == job.OperatorNone:
			return nil, fmt.Errorf("%w: this order has no operator step", ErrConflict)
		case accept && j.Operator == job.OperatorAccepted, !accept && j.Operator == job.OperatorDeclined:
			return nil, nil // repeated decision
		case j.Operator != job.OperatorPending || j.State != job.StateNew:
			return nil, fmt.Errorf("%w: the order was already decided", ErrConflict)
		}
		if accept {
			j.Operator = job.OperatorAccepted
			return []store.Event{ev("operator_accepted", map[string]any{})}, nil
		}
		j.Operator = job.OperatorDeclined
		j.State, j.Reason = job.StateClosed, job.ReasonDeclined
		return []store.Event{ev("operator_declined", map[string]any{}),
			ev("closed", map[string]any{"reason": j.Reason, "paid": int64(0), "refund": int64(0), "note": "the operator declined the order; no channel was opened"})}, nil
	})
}

// PartReady records that the operator took the printed part off the
// printer, so the customer knows it is ready and the printer is free.
func (s *Service) PartReady(ctx context.Context, id string) (*job.Job, error) {
	return s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		switch {
		case j.Operator != job.OperatorAccepted:
			return nil, fmt.Errorf("%w: the order was not accepted by the operator", ErrConflict)
		case j.PartReady:
			return nil, nil
		case j.State != job.StateClosing && j.State != job.StateClosed:
			return nil, fmt.Errorf("%w: the job is still printing", ErrConflict)
		case j.PrintedLayers == 0:
			return nil, fmt.Errorf("%w: no layer was printed", ErrConflict)
		}
		j.PartReady = true
		return []store.Event{ev("part_ready", map[string]any{"printed_layers": j.PrintedLayers, "of": j.LayerCount()})}, nil
	})
}

// capacity decides whether job id may open a channel now. A real printer
// prints one part at a time, so a second job is refused while another one
// is open; the simulator prints any number side by side, up to MaxOpen.
// Caller holds s.mu via update.
func (s *Service) capacity(ctx context.Context, id string) error {
	g, ok := s.printer.(printer.GCodeOnly)
	onPrinter := ok && g.NeedsGCode()
	if !onPrinter && s.cfg.MaxOpen <= 0 {
		return nil
	}
	jobs, err := s.store.ActiveJobs(ctx)
	if err != nil {
		return err
	}
	open := 0
	for _, o := range jobs {
		if o.ID == id {
			continue
		}
		switch o.State {
		case job.StateOpening, job.StateReady, job.StatePrinting, job.StatePaused:
			if onPrinter {
				return fmt.Errorf("%w: the printer is busy with job %s", ErrBusy, o.ID)
			}
			open++
		case job.StateClosing:
			open++ // a wallet deposit awaiting signature is not counted: it may never come
		}
	}
	if s.cfg.MaxOpen > 0 && open >= s.cfg.MaxOpen {
		return fmt.Errorf("%w: %d jobs are printing on this server; try again in a minute", ErrFull, open)
	}
	return nil
}

// GCode returns the uploaded G-code file of a job.
func (s *Service) GCode(ctx context.Context, id string) ([]byte, error) {
	return s.store.GCode(ctx, id)
}

// Preview returns the toolpath preview (JSON) of a G-code job.
func (s *Service) Preview(ctx context.Context, id string) ([]byte, error) {
	return s.store.Preview(ctx, id)
}

// Get returns a job.
func (s *Service) Get(ctx context.Context, id string) (*job.Job, error) {
	return s.store.GetJob(ctx, id)
}

// Events returns stored events after seq.
func (s *Service) Events(ctx context.Context, id string, after int64) ([]store.Event, error) {
	return s.store.Events(ctx, id, after)
}

// Subscribe streams live events of a job.
func (s *Service) Subscribe(id string) (<-chan store.Event, func()) { return s.bus.subscribe(id) }

// OpenChannel opens the payment channel for a job. It is idempotent for the
// same commitment key; a different key after opening is a conflict.
func (s *Service) OpenChannel(ctx context.Context, id string, key [32]byte) (*job.Job, error) {
	proceed := false
	j, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		switch {
		case j.State == job.StateNew:
			if err := j.WaitsForOperator(); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrConflict, err)
			}
			if err := s.capacity(ctx, j.ID); err != nil {
				return nil, err
			}
			j.State = job.StateOpening
			j.CommitmentKey = key[:]
			j.LastError = ""
			proceed = true
			return []store.Event{ev("channel_opening", map[string]any{"commitment_key": hex.EncodeToString(key[:]), "deposit": j.Total()})}, nil
		case j.Terminal() && hex.EncodeToString(j.CommitmentKey) != hex.EncodeToString(key[:]):
			return nil, fmt.Errorf("%w: job is closed", ErrConflict)
		case hex.EncodeToString(j.CommitmentKey) != hex.EncodeToString(key[:]):
			return nil, fmt.Errorf("%w: job already has a different commitment key", ErrConflict)
		default:
			return nil, nil // same key: opening or open already, return as is
		}
	})
	if err != nil || !proceed {
		return j, err
	}

	res, openErr := s.channels.Open(ctx, id, key, j.Total())
	if openErr != nil {
		s.log.Warn("channel open failed", "job", id, "err", openErr)
		_, err := s.update(context.WithoutCancel(ctx), id, func(j *job.Job) ([]store.Event, error) {
			j.State = job.StateNew
			j.LastError = openErr.Error()
			return []store.Event{ev("open_failed", map[string]any{"error": openErr.Error()})}, nil
		})
		return nil, errors.Join(fmt.Errorf("open channel: %w", openErr), err)
	}
	if err := s.finishOpen(context.WithoutCancel(ctx), id, res, false); err != nil {
		return nil, err
	}
	j, err = s.store.GetJob(context.WithoutCancel(ctx), id)
	if err != nil {
		return nil, err
	}
	s.log.Info("channel opened", "job", id, "channel", res.ChannelID, "tx", res.TxHash)
	s.startRunner(id)
	return j, nil
}

// PrepareWalletOpen builds the channel deploy transaction for the payer's
// wallet to sign. Calling it again replaces the pending transaction (for
// example after it expired); a different commitment key is a conflict.
func (s *Service) PrepareWalletOpen(ctx context.Context, id string, key [32]byte, payer string) (*job.Job, error) {
	w, ok := s.channels.(WalletOpener)
	if !ok {
		return nil, ErrNoWallet
	}
	j, err := s.store.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkWalletOpen(j, key); err != nil {
		return j, err
	}
	p, err := w.PrepareOpen(ctx, payer, key, j.Total())
	if err != nil {
		return j, err
	}
	return s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		if err := checkWalletOpen(j, key); err != nil {
			return nil, err
		}
		if err := s.capacity(ctx, j.ID); err != nil {
			return nil, err
		}
		j.State = job.StateSigning
		j.CommitmentKey = key[:]
		j.Funder = p.Payer
		j.PendingTx, j.PendingTxHash, j.PendingChannel = p.TxXDR, p.TxHash, p.ChannelID
		j.LastError = ""
		return []store.Event{ev("awaiting_signature", map[string]any{"payer": p.Payer, "channel_id": p.ChannelID, "tx_hash": p.TxHash, "deposit": j.Total()})}, nil
	})
}

func checkWalletOpen(j *job.Job, key [32]byte) error {
	switch j.State {
	case job.StateNew:
		if err := j.WaitsForOperator(); err != nil {
			return fmt.Errorf("%w: %v", ErrConflict, err)
		}
		return nil
	case job.StateSigning:
		if hex.EncodeToString(j.CommitmentKey) != hex.EncodeToString(key[:]) {
			return fmt.Errorf("%w: job already has a different commitment key", ErrConflict)
		}
		return nil
	case job.StateOpening:
		return fmt.Errorf("%w: channel is being opened", ErrBusy)
	}
	return fmt.Errorf("%w: job is %s, the channel can no longer be opened", ErrConflict, j.State)
}

// SubmitWalletOpen sends the deploy transaction signed by the payer's
// wallet. It must be exactly the prepared transaction. If sending fails
// ambiguously, the backend's recovery decides whether the channel exists.
func (s *Service) SubmitWalletOpen(ctx context.Context, id, signedTx string) (*job.Job, error) {
	w, ok := s.channels.(WalletOpener)
	if !ok {
		return nil, ErrNoWallet
	}
	var p PreparedOpen
	proceed := false
	j, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		switch j.State {
		case job.StateSigning:
			if err := s.capacity(ctx, j.ID); err != nil {
				return nil, err
			}
		case job.StateOpening:
			return nil, fmt.Errorf("%w: channel is being opened", ErrBusy)
		case job.StateReady, job.StatePrinting, job.StatePaused:
			return nil, nil // already open: idempotent
		default:
			return nil, fmt.Errorf("%w: job is %s, nothing to submit", ErrConflict, j.State)
		}
		p = PreparedOpen{Payer: j.Funder, ChannelID: j.PendingChannel, TxXDR: j.PendingTx, TxHash: j.PendingTxHash, Deposit: j.Total()}
		j.State = job.StateOpening
		proceed = true
		return []store.Event{ev("channel_opening", map[string]any{"commitment_key": hex.EncodeToString(j.CommitmentKey), "deposit": j.Total(), "payer": j.Funder, "tx_hash": j.PendingTxHash})}, nil
	})
	if err != nil || !proceed {
		return j, err
	}
	ctx = context.WithoutCancel(ctx)
	res, subErr := w.SubmitOpen(ctx, id, p, signedTx)
	if subErr != nil {
		s.log.Warn("wallet open failed", "job", id, "err", subErr)
		// The transaction may still have landed (e.g. a timeout while
		// waiting): ask the backend before letting the client retry.
		if r, ok := s.channels.(OpenRecoverer); ok {
			if rec, found, rerr := r.RecoverOpen(ctx, id); rerr == nil && found {
				res, subErr = rec, nil
			}
		}
	}
	if subErr != nil {
		_, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
			j.State = job.StateSigning
			j.LastError = subErr.Error()
			return []store.Event{ev("open_failed", map[string]any{"error": subErr.Error()})}, nil
		})
		return nil, errors.Join(fmt.Errorf("open channel: %w", subErr), err)
	}
	if err := s.finishOpen(ctx, id, res, false); err != nil {
		return nil, err
	}
	s.log.Info("channel opened from wallet", "job", id, "channel", res.ChannelID, "tx", res.TxHash)
	s.startRunner(id)
	return s.store.GetJob(ctx, id)
}

// PaymentError wraps a rejected payment with the rule it broke.
type PaymentError struct{ Err error }

func (e *PaymentError) Error() string { return e.Err.Error() }
func (e *PaymentError) Unwrap() error { return e.Err }

// Pay applies a signed cumulative commitment for the next layer. Replaying
// the last accepted payment returns replay=true and changes nothing.
func (s *Service) Pay(ctx context.Context, id string, amount int64, sig []byte) (*job.Job, bool, error) {
	var replay bool
	var rejected error
	j, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		r, err := j.CheckPayment(amount, sig, s.channels.VerifyCommitment)
		if err != nil {
			rejected = err
			// Record the rejection for the UI and audit, but change nothing else.
			return []store.Event{ev("payment_rejected", map[string]any{"amount": amount, "error": err.Error()})}, nil
		}
		if r {
			replay = true
			return nil, nil
		}
		wasPaused := j.State == job.StatePaused
		j.ApplyPayment(amount, sig, s.now())
		j.WaitingSince = time.Time{}
		events := []store.Event{ev("payment_accepted", map[string]any{
			"layer": j.PaidLayers, "amount": amount, "price": j.Layers[j.PaidLayers-1].Price,
			"refund_if_stopped": j.Refund(), "sig": hex.EncodeToString(sig),
		})}
		if wasPaused {
			events = append(events, ev("resumed", map[string]any{"layer": j.PaidLayers}))
		}
		return events, nil
	})
	if err != nil {
		return nil, false, err
	}
	if rejected != nil {
		return j, false, &PaymentError{Err: rejected}
	}
	if !replay {
		s.wakeRunner(id)
	}
	return j, replay, nil
}

// Stop ends printing (e.g. a defect) and closes the channel with the latest
// commitment. Stopping a stopped job returns it unchanged.
func (s *Service) Stop(ctx context.Context, id string) (*job.Job, error) {
	startClose := false
	j, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		switch j.State {
		case job.StateClosing, job.StateClosed:
			return nil, nil
		case job.StateOpening:
			return nil, fmt.Errorf("%w: channel is being opened", ErrBusy)
		case job.StateNew, job.StateSigning:
			j.State, j.Reason = job.StateClosed, job.ReasonClientStop
			j.PendingTx = ""
			return []store.Event{ev("closed", map[string]any{"reason": j.Reason, "paid": int64(0), "refund": int64(0), "note": "no channel was opened"})}, nil
		}
		startClose = true
		return s.beginClose(j, job.ReasonClientStop), nil
	})
	if err != nil {
		return nil, err
	}
	if startClose {
		s.cancelPrint(id)
		s.startCloser(id)
	}
	return j, nil
}

// beginClose moves a job to closing. Caller holds s.mu via update.
func (s *Service) beginClose(j *job.Job, reason job.StopReason) []store.Event {
	j.State, j.Reason = job.StateClosing, reason
	j.WaitingSince = time.Time{}
	j.CloseAmount, j.CloseSig = j.Settlement(reason)
	return []store.Event{ev("stopping", map[string]any{
		"reason": reason, "paid_layers": j.PaidLayers, "printed_layers": j.PrintedLayers,
		"signed": j.LastAmount, "paid": j.Charged(), "refund": j.Refund(),
	})}
}

// update is the only way job state changes: lock, load, mutate, save events
// atomically, then publish. fn returning (nil, nil) saves nothing.
func (s *Service) update(ctx context.Context, id string, fn func(j *job.Job) ([]store.Event, error)) (*job.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.store.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	before, _ := json.Marshal(j)
	events, err := fn(j)
	if err != nil {
		return j, err
	}
	after, _ := json.Marshal(j)
	if len(events) == 0 && string(before) == string(after) {
		return j, nil
	}
	now := s.now()
	j.UpdatedAt = now
	for i := range events {
		events[i].At = now
	}
	stored, err := s.store.SaveJob(ctx, j, events...)
	if err != nil {
		return nil, err
	}
	s.bus.publish(stored)
	return j, nil
}

// --- printing loop ---------------------------------------------------------

func (s *Service) startRunner(id string) {
	s.mu.Lock()
	if _, ok := s.runners[id]; ok {
		s.mu.Unlock()
		return
	}
	r := &runner{wake: make(chan struct{}, 1)}
	s.runners[id] = r
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.runners, id)
			s.mu.Unlock()
		}()
		if err := s.run(id, r); err != nil && !errors.Is(err, context.Canceled) {
			s.log.Error("runner stopped", "job", id, "err", err)
		}
	}()
}

func (s *Service) wakeRunner(id string) {
	s.mu.Lock()
	r := s.runners[id]
	s.mu.Unlock()
	if r != nil {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) cancelPrint(id string) {
	s.mu.Lock()
	r := s.runners[id]
	s.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		if r.cancelPrint != nil {
			r.cancelPrint()
		}
		r.mu.Unlock()
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

// run drives one job until it leaves the printing states.
func (s *Service) run(id string, r *runner) error {
	ctx := s.ctx
	for {
		var (
			printLayer *job.Layer
			wait       time.Duration
			done       bool
			closeNow   bool
		)
		_, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
			switch j.State {
			case job.StateReady, job.StatePrinting, job.StatePaused:
			default:
				done = true
				return nil, nil
			}
			if j.PrintedLayers >= j.LayerCount() {
				done, closeNow = true, true
				return s.beginClose(j, job.ReasonCompleted), nil
			}
			next := j.PrintedLayers + 1
			if j.CanPrintLayer(next) {
				j.State = job.StatePrinting
				j.WaitingSince = time.Time{}
				l := j.Layers[next-1]
				printLayer = &l
				return []store.Event{ev("layer_started", map[string]any{"layer": next})}, nil
			}
			// No valid signature for the next layer: do not print, run the clock.
			now := s.now()
			if j.WaitingSince.IsZero() {
				j.WaitingSince = now
			}
			idle := now.Sub(j.WaitingSince)
			if idle >= s.cfg.StopAfter {
				done, closeNow = true, true
				return s.beginClose(j, job.ReasonPaymentTimeout), nil
			}
			var events []store.Event
			if idle >= s.cfg.PauseAfter && j.State != job.StatePaused {
				j.State = job.StatePaused
				events = append(events, ev("paused", map[string]any{"waiting_for_layer": next, "amount_due": j.NextAmount(), "stop_in_ms": (s.cfg.StopAfter - idle).Milliseconds()}))
			}
			if j.State == job.StatePaused {
				wait = s.cfg.StopAfter - idle
			} else {
				wait = s.cfg.PauseAfter - idle
			}
			return events, nil
		})
		if err != nil {
			return err
		}
		if closeNow {
			s.startCloser(id)
		}
		if done {
			return nil
		}
		if printLayer != nil {
			// The state was just read, so a wake sent before now is stale:
			// left in the buffer, it would skip the retry wait below.
			select {
			case <-r.wake:
			default:
			}
			failed, err := s.printOne(ctx, id, r, *printLayer)
			if err != nil {
				return err
			}
			if !failed {
				continue
			}
			// The printer failed (not a stop): wait before trying the
			// layer again, unless something wakes the runner.
			wait = s.cfg.PrintRetry
		}
		t := time.NewTimer(wait)
		select {
		case <-r.wake:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
		t.Stop()
	}
}

// printOne prints one layer. failed reports a printer error while the job
// was still printing, so the caller can back off before retrying.
func (s *Service) printOne(ctx context.Context, id string, r *runner, l job.Layer) (failed bool, _ error) {
	pctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancelPrint = cancel
	r.mu.Unlock()
	err := s.printer.PrintLayer(pctx, id, l)
	r.mu.Lock()
	r.cancelPrint = nil
	r.mu.Unlock()
	cancel()
	if ctx.Err() != nil {
		return false, ctx.Err() // server shutting down; layer will be reprinted after restart
	}
	_, uerr := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
		if err != nil && j.State == job.StatePrinting {
			failed = true
			s.log.Warn("printer error", "job", id, "layer", l.Index, "err", err)
		}
		if err == nil && j.State != job.StatePrinting {
			// The stop won the race against the end of this layer. The close
			// already settled on the layers printed before it, so this one
			// counts as aborted too.
			err = errors.New("stopped")
		}
		if err != nil {
			return []store.Event{ev("layer_aborted", map[string]any{"layer": l.Index, "error": err.Error()})}, nil
		}
		j.PrintedLayers = l.Index
		return []store.Event{ev("layer_printed", map[string]any{"layer": l.Index, "of": j.LayerCount()})}, nil
	})
	return failed, uerr
}

// --- closing ---------------------------------------------------------------

func (s *Service) startCloser(id string) {
	s.mu.Lock()
	if s.closers[id] {
		s.mu.Unlock()
		return
	}
	s.closers[id] = true
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.closers, id)
			s.mu.Unlock()
		}()
		s.finishPrinter(id)
		s.closeLoop(id)
	}()
}

// finishPrinter tells a real printer that the job will print no more
// layers, so it can run its stop sequence (heaters off, lift the nozzle).
// It runs again if the server restarts while closing; that is harmless.
func (s *Service) finishPrinter(id string) {
	f, ok := s.printer.(printer.Finisher)
	if !ok {
		return
	}
	j, err := s.store.GetJob(s.ctx, id)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	completed := j.Reason == job.ReasonCompleted
	if err := f.Finish(ctx, id, completed); err != nil {
		s.log.Warn("printer stop sequence failed", "job", id, "err", err)
		return
	}
	if !completed {
		_, _ = s.update(s.ctx, id, func(j *job.Job) ([]store.Event, error) {
			return []store.Event{ev("printer_stopped", map[string]any{"printer": s.printer.Name()})}, nil
		})
	}
}

// closeLoop submits close with the latest commitment, retrying until it
// lands. Losing this race to the payer's refund loses the operator's money,
// so it never gives up while the server runs.
func (s *Service) closeLoop(id string) {
	ctx := s.ctx
	delay := s.cfg.CloseRetry
	for {
		j, err := s.store.GetJob(ctx, id)
		if err != nil {
			s.log.Error("close: load job", "job", id, "err", err)
			return
		}
		if j.State != job.StateClosing {
			return
		}
		if j.LastAmount == 0 {
			// Nothing was paid, so there is no commitment to close with. The
			// payer reclaims the deposit with close_start + refund.
			_, err := s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
				j.State = job.StateClosed
				return []store.Event{ev("closed", map[string]any{"reason": j.Reason, "paid": int64(0), "refund": j.Total(), "tx": "", "note": "nothing paid; payer reclaims the deposit via close_start and refund"})}, nil
			})
			if err != nil {
				s.log.Error("close: save", "job", id, "err", err)
			}
			return
		}
		amount, sig := j.CloseAmount, j.CloseSig
		if amount == 0 {
			amount, sig = j.LastAmount, j.LastSig // job saved before CloseAmount existed
		}
		res, cerr := s.channels.Close(ctx, j.ChannelID, amount, sig)
		if ctx.Err() != nil {
			return
		}
		_, err = s.update(ctx, id, func(j *job.Job) ([]store.Event, error) {
			if j.State != job.StateClosing {
				return nil, nil
			}
			j.CloseAttempts++
			if cerr != nil {
				j.LastError = cerr.Error()
				return []store.Event{ev("close_failed", map[string]any{"attempt": j.CloseAttempts, "error": cerr.Error(), "retry_in_ms": delay.Milliseconds()})}, nil
			}
			j.State, j.CloseTx, j.LastError = job.StateClosed, res.TxHash, ""
			return []store.Event{ev("closed", map[string]any{"reason": j.Reason, "tx": res.TxHash, "paid": amount, "signed": j.LastAmount, "refund": j.Total() - amount, "paid_layers": j.PaidLayers, "printed_layers": j.PrintedLayers})}, nil
		})
		if err != nil {
			s.log.Error("close: save", "job", id, "err", err)
		}
		if cerr == nil {
			s.log.Info("channel closed", "job", id, "tx", res.TxHash, "amount", amount)
			return
		}
		s.log.Warn("close failed, retrying", "job", id, "err", cerr, "in", delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay = min(delay*2, 30*time.Second)
	}
}

// --- helpers ---------------------------------------------------------------

func ev(typ string, data any) store.Event {
	e := store.Event{Type: typ}
	if data != nil {
		b, _ := json.Marshal(data)
		e.Data = b
	}
	return e
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- payer-side close ------------------------------------------------------

// WatchedChannels returns the channels whose events must be watched: every
// opened channel that is not closed yet.
func (s *Service) WatchedChannels(ctx context.Context) ([]string, error) {
	jobs, err := s.store.ActiveJobs(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, j := range jobs {
		if j.ChannelID != "" {
			out = append(out, j.ChannelID)
		}
	}
	return out, nil
}

// OnPayerCloseStart reacts to the payer calling close_start on a channel.
// The operator must close with the latest commitment before effectiveLedger,
// or the payer can refund everything, including what was already paid.
// So printing stops and the close starts immediately.
func (s *Service) OnPayerCloseStart(ctx context.Context, channelID string, ledger, effectiveLedger uint32, tx string) error {
	jobs, err := s.store.ActiveJobs(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.ChannelID != channelID {
			continue
		}
		startClose := false
		_, err := s.update(ctx, j.ID, func(j *job.Job) ([]store.Event, error) {
			if j.CloseStartSeen == effectiveLedger {
				return nil, nil // already handled
			}
			j.CloseStartSeen = effectiveLedger
			events := []store.Event{ev("close_start_detected", map[string]any{
				"ledger": ledger, "effective_at_ledger": effectiveLedger, "ledgers_left": int64(effectiveLedger) - int64(ledger), "tx": tx,
			})}
			switch j.State {
			case job.StateReady, job.StatePrinting, job.StatePaused:
				startClose = true
				events = append(events, s.beginClose(j, job.ReasonPayerClose)...)
			case job.StateClosing:
				startClose = true // make sure a closer is running
			}
			return events, nil
		})
		if err != nil {
			return err
		}
		s.log.Warn("payer started closing the channel", "job", j.ID, "channel", channelID, "effective_at_ledger", effectiveLedger)
		if startClose {
			s.cancelPrint(j.ID)
			s.startCloser(j.ID)
		}
	}
	return nil
}

// preview is the toolpath outline of a G-code job for the 3D view, in tenths
// of a millimetre: Layers[i] is a list of polylines x0,y0,x1,y1,...
type preview struct {
	Unit   float64     `json:"unit_mm"`
	Min    [2]int32    `json:"min"`
	Max    [2]int32    `json:"max"`
	Layers [][][]int32 `json:"layers"`
}

func newPreview(r *gcode.Result) preview {
	t := func(v float64) int32 { return int32(math.Round(v * 10)) }
	p := preview{Unit: 0.1, Min: [2]int32{t(r.MinX), t(r.MinY)}, Max: [2]int32{t(r.MaxX), t(r.MaxY)}, Layers: make([][][]int32, len(r.Steps))}
	for i, s := range r.Steps {
		p.Layers[i] = make([][]int32, len(s.Paths))
		for k, path := range s.Paths {
			q := make([]int32, len(path))
			for n, v := range path {
				q[n] = t(float64(v))
			}
			p.Layers[i][k] = q
		}
	}
	return p
}
