// Package job holds the print job domain: models, layers, prices, states and
// the payment rules. It has no I/O.
package job

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/grigoscope/payprint/internal/gcode"
)

// State of a print job.
type State string

const (
	StateNew      State = "new"                // priced, no channel yet
	StateSigning  State = "awaiting_signature" // deploy tx built, waiting for the payer's wallet to sign it
	StateOpening  State = "opening"            // channel deploy in flight
	StateReady    State = "ready"              // channel open, waiting for the first payment
	StatePrinting State = "printing"           // printing or waiting briefly for the next payment
	StatePaused   State = "paused"             // no payment for PauseAfter
	StateClosing  State = "closing"            // close tx in flight (or being retried)
	StateClosed   State = "closed"             // terminal
)

// StopReason says why printing ended.
type StopReason string

const (
	ReasonCompleted      StopReason = "completed"
	ReasonClientStop     StopReason = "client_stop"
	ReasonPaymentTimeout StopReason = "payment_timeout"
	ReasonPayerClose     StopReason = "payer_close_start"
	ReasonOpenFailed     StopReason = "open_failed"
	ReasonDeclined       StopReason = "operator_declined"
)

// Operator is the printer operator's decision on an order, for printers an
// operator runs (the printer agent). Orders on such printers wait for the
// operator before a deposit can be made, so no money is locked for an order
// nobody will print.
type Operator string

const (
	OperatorNone     Operator = ""         // no operator step (simulator, Moonraker)
	OperatorPending  Operator = "pending"  // waiting for the operator
	OperatorAccepted Operator = "accepted" // the operator will print it
	OperatorDeclined Operator = "declined" // the operator will not print it
)

// Job is one print order and its payment channel.
type Job struct {
	ID     string     `json:"id"`
	Model  string     `json:"model"`
	File   string     `json:"file,omitempty"` // uploaded G-code file name
	Layers []Layer    `json:"layers"`
	State  State      `json:"state"`
	Reason StopReason `json:"reason,omitempty"`

	// Channel, set once opened.
	CommitmentKey       []byte `json:"commitment_key,omitempty"` // ed25519 public key
	ChannelID           string `json:"channel_id,omitempty"`
	Funder              string `json:"funder,omitempty"`
	Recipient           string `json:"recipient,omitempty"`
	OpenTx              string `json:"open_tx,omitempty"`
	RefundWaitingPeriod uint32 `json:"refund_waiting_period,omitempty"`
	OpenLedger          uint32 `json:"open_ledger,omitempty"`

	// Wallet open: the unsigned deploy transaction waiting for the payer's
	// signature, and the channel it will create.
	PendingTx      string `json:"pending_tx,omitempty"`
	PendingTxHash  string `json:"pending_tx_hash,omitempty"`
	PendingChannel string `json:"pending_channel,omitempty"`

	// Payments: the latest accepted commitment. Amount is cumulative.
	PaidLayers int    `json:"paid_layers"`
	LastAmount int64  `json:"last_amount"`
	LastSig    []byte `json:"last_sig,omitempty"`
	// Sigs[i] is the accepted signature for the commitment that pays layers
	// 1..i+1. Kept so a stop can settle on the layers actually printed.
	Sigs [][]byte `json:"sigs,omitempty"`

	PrintedLayers int `json:"printed_layers"`

	// Operator step (printer agent only). PartReady: the operator took the
	// printed part off the printer.
	Operator  Operator `json:"operator,omitempty"`
	PartReady bool     `json:"part_ready,omitempty"`

	// Close. CloseAmount/CloseSig are the commitment chosen when the close
	// starts (see Settlement); the operator is paid exactly CloseAmount.
	CloseAmount    int64  `json:"close_amount,omitempty"`
	CloseSig       []byte `json:"close_sig,omitempty"`
	CloseTx        string `json:"close_tx,omitempty"`
	CloseAttempts  int    `json:"close_attempts,omitempty"`
	CloseStartSeen uint32 `json:"close_start_effective_ledger,omitempty"` // payer called close_start; effective at this ledger
	LastError      string `json:"last_error,omitempty"`

	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	WaitingSince time.Time `json:"waiting_since,omitzero"` // printer idle waiting for payment since
}

// New creates a priced job.
func New(id, model string, now time.Time) (*Job, error) {
	layers, err := BuildLayers(model)
	if err != nil {
		return nil, err
	}
	return &Job{ID: id, Model: model, Layers: layers, State: StateNew, CreatedAt: now, UpdatedAt: now}, nil
}

// NewFromGCode creates a job priced from an uploaded G-code file.
func NewFromGCode(id, file string, r *gcode.Result, now time.Time) *Job {
	return &Job{ID: id, Model: ModelGCode, File: file, Layers: GCodeLayers(r), State: StateNew, CreatedAt: now, UpdatedAt: now}
}

// Total is the full price and the channel deposit, in stroops.
func (j *Job) Total() int64 { return j.Layers[len(j.Layers)-1].Cumulative }

// LayerCount is the number of layers.
func (j *Job) LayerCount() int { return len(j.Layers) }

// Cumulative returns the commitment amount that pays for layers 1..n.
func (j *Job) Cumulative(n int) int64 {
	if n <= 0 {
		return 0
	}
	return j.Layers[n-1].Cumulative
}

// NextAmount is the amount the next payment must commit to, or 0 if all
// layers are paid.
func (j *Job) NextAmount() int64 {
	if j.PaidLayers >= j.LayerCount() {
		return 0
	}
	return j.Cumulative(j.PaidLayers + 1)
}

// Charged is what the operator gets: the settled amount once a close has
// started, otherwise everything signed so far.
func (j *Job) Charged() int64 {
	if j.CloseAmount > 0 {
		return j.CloseAmount
	}
	return j.LastAmount
}

// Refund is what goes back to the payer at close.
func (j *Job) Refund() int64 { return j.Total() - j.Charged() }

// Settlement picks the commitment to close with. Normally the customer pays
// only for printed layers: a layer that was signed but aborted by a stop is
// not charged, and the operator closes with the earlier signature. Two
// exceptions use the latest signature: the payer's unilateral close_start
// (the payer is acting against the operator), and a stop before the first
// layer finished (there is no earlier signature, and closing returns the
// rest of the deposit at once instead of leaving it for a refund).
func (j *Job) Settlement(reason StopReason) (int64, []byte) {
	n := j.PrintedLayers
	if reason == ReasonPayerClose || n >= j.PaidLayers || n == 0 || len(j.Sigs) < n {
		return j.LastAmount, j.LastSig
	}
	return j.Cumulative(n), j.Sigs[n-1]
}

// WaitsForOperator returns an error while the operator has not accepted the
// order, so no deposit can be made yet.
func (j *Job) WaitsForOperator() error {
	switch j.Operator {
	case OperatorPending:
		return ErrAwaitingOperator
	case OperatorDeclined:
		return ErrDeclined
	}
	return nil
}

// Operator errors.
var (
	ErrAwaitingOperator = errors.New("the printer operator has not accepted this order yet")
	ErrDeclined         = errors.New("the printer operator declined this order")
)

// Terminal reports whether the job is finished.
func (j *Job) Terminal() bool { return j.State == StateClosed }

// AcceptsPayments reports whether a payment can be applied now.
func (j *Job) AcceptsPayments() bool {
	switch j.State {
	case StateReady, StatePrinting, StatePaused:
		return j.PaidLayers < j.LayerCount()
	}
	return false
}

// CanPrintLayer reports whether layer n (1-based) is covered by the latest
// accepted signature. A layer without a valid signature is never printed.
func (j *Job) CanPrintLayer(n int) bool {
	return n >= 1 && n <= j.LayerCount() && len(j.LastSig) == 64 && j.LastAmount >= j.Cumulative(n)
}

// Payment errors. Each maps to one rule.
var (
	ErrNotAcceptingPayments = errors.New("job does not accept payments in its current state")
	ErrNotIncreasing        = errors.New("commitment amount must be greater than the last accepted one")
	ErrExceedsDeposit       = errors.New("commitment amount exceeds the channel deposit")
	ErrWrongAmount          = errors.New("commitment amount must pay exactly for the next layer")
	ErrBadSignature         = errors.New("signature does not verify for this channel and commitment key")
)

// Verifier checks an ed25519 commitment signature for (channel, amount)
// against the job's commitment key.
type Verifier func(pub []byte, channelID string, amount int64, sig []byte) error

// CheckPayment validates a payment against the payment rules. replay=true
// means it is exactly the last accepted payment, which is a no-op success.
func (j *Job) CheckPayment(amount int64, sig []byte, verify Verifier) (replay bool, err error) {
	if j.LastAmount > 0 && amount == j.LastAmount && bytes.Equal(sig, j.LastSig) {
		return true, nil
	}
	if !j.AcceptsPayments() {
		return false, ErrNotAcceptingPayments
	}
	if amount <= j.LastAmount {
		return false, fmt.Errorf("%w (last %d, got %d)", ErrNotIncreasing, j.LastAmount, amount)
	}
	if amount > j.Total() {
		return false, fmt.Errorf("%w (deposit %d, got %d)", ErrExceedsDeposit, j.Total(), amount)
	}
	if want := j.NextAmount(); amount != want {
		return false, fmt.Errorf("%w (want %d, got %d)", ErrWrongAmount, want, amount)
	}
	if err := verify(j.CommitmentKey, j.ChannelID, amount, sig); err != nil {
		return false, fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	return false, nil
}

// ApplyPayment records an accepted payment. Call only after CheckPayment.
func (j *Job) ApplyPayment(amount int64, sig []byte, now time.Time) {
	j.LastAmount = amount
	j.LastSig = append([]byte(nil), sig...)
	j.Sigs = append(j.Sigs, j.LastSig)
	j.PaidLayers++
	if j.State == StateReady || j.State == StatePaused {
		j.State = StatePrinting
	}
	j.UpdatedAt = now
}
