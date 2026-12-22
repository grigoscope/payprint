// Package fakechain is an in-process stand-in for the Stellar channel
// backend, used only by unit tests. It verifies commitments with the real
// encoding (chain.CommitmentBytes) but submits nothing.
package fakechain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/service"
)

// Chain records opens and closes.
type Chain struct {
	mu        sync.Mutex
	NetworkID [32]byte
	n         int
	Closes    []Close
	// FailCloses makes the next N Close calls fail.
	FailCloses int
	// FailOpen makes Open fail.
	FailOpen error
	// OpenDelay makes Open slow (to test concurrent requests).
	OpenDelay time.Duration
	// Recover is returned by RecoverOpen for a job id.
	Recover map[string]service.OpenResult
	// FailSubmit makes SubmitOpen fail.
	FailSubmit error
	keys       map[string][32]byte
	pending    map[string][32]byte // wallet: prepared channel -> key
}

// Close is one recorded close call.
type Close struct {
	ChannelID string
	Amount    int64
}

// New returns a fake bound to testnet's network id.
func New() *Chain {
	return &Chain{NetworkID: sha256.Sum256([]byte(chain.TestnetPassphrase)), keys: map[string][32]byte{}, pending: map[string][32]byte{}}
}

// PrepareOpen implements service.WalletOpener. The "transaction" is a
// string; SignFake turns it into the matching "signed" one.
func (c *Chain) PrepareOpen(_ context.Context, payer string, key [32]byte, deposit int64) (service.PreparedOpen, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if payer == "GUNFUNDED" {
		return service.PreparedOpen{}, fmt.Errorf("%w: %s", chain.ErrAccountNotFound, payer)
	}
	c.n++
	h := sha256.Sum256([]byte(fmt.Sprintf("wallet-%s-%d", payer, c.n)))
	id, err := chainID(h)
	if err != nil {
		return service.PreparedOpen{}, err
	}
	c.pending[id] = key
	hash := hex.EncodeToString(h[:])
	return service.PreparedOpen{Payer: payer, ChannelID: id, TxXDR: "unsigned:" + hash, TxHash: hash, Deposit: deposit}, nil
}

// SignFake is what a wallet does to a fake prepared transaction.
func SignFake(txXDR string) string { return "signed:" + strings.TrimPrefix(txXDR, "unsigned:") }

// SubmitOpen implements service.WalletOpener.
func (c *Chain) SubmitOpen(_ context.Context, _ string, p service.PreparedOpen, signedTx string) (service.OpenResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.FailSubmit != nil {
		return service.OpenResult{}, c.FailSubmit
	}
	if signedTx != "signed:"+p.TxHash {
		return service.OpenResult{}, fmt.Errorf("%w: not the prepared transaction", chain.ErrBadSignedTx)
	}
	key, ok := c.pending[p.ChannelID]
	if !ok {
		return service.OpenResult{}, errors.New("unknown prepared channel")
	}
	c.keys[p.ChannelID] = key
	return service.OpenResult{ChannelID: p.ChannelID, Funder: p.Payer, Recipient: "GFAKERECIPIENT",
		TxHash: "open-" + p.TxHash[:16], Ledger: 100, RefundWaitingPeriod: 120}, nil
}

// Open implements service.Channels.
func (c *Chain) Open(_ context.Context, jobID string, key [32]byte, deposit int64) (service.OpenResult, error) {
	time.Sleep(c.OpenDelay)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.FailOpen != nil {
		return service.OpenResult{}, c.FailOpen
	}
	c.n++
	h := sha256.Sum256([]byte(fmt.Sprintf("channel-%s-%d", jobID, c.n)))
	id, err := chainID(h)
	if err != nil {
		return service.OpenResult{}, err
	}
	c.keys[id] = key
	return service.OpenResult{ChannelID: id, Funder: "GFAKEFUNDER", Recipient: "GFAKERECIPIENT",
		TxHash: hex.EncodeToString(h[:]), Ledger: 100, RefundWaitingPeriod: 120}, nil
}

// RecoverOpen implements service.OpenRecoverer.
func (c *Chain) RecoverOpen(_ context.Context, jobID string) (service.OpenResult, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.Recover[jobID]
	return r, ok, nil
}

// Register makes the fake know a channel and its commitment key.
func (c *Chain) Register(channelID string, key [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys[channelID] = key
}

// Close implements service.Channels.
func (c *Chain) Close(_ context.Context, channelID string, amount int64, sig []byte) (service.CloseResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.FailCloses > 0 {
		c.FailCloses--
		return service.CloseResult{}, errors.New("rpc unavailable (fake)")
	}
	key, ok := c.keys[channelID]
	if !ok {
		return service.CloseResult{}, errors.New("unknown channel")
	}
	if err := chain.VerifyCommitment(key[:], c.NetworkID, channelID, amount, sig); err != nil {
		return service.CloseResult{}, err
	}
	c.Closes = append(c.Closes, Close{ChannelID: channelID, Amount: amount})
	h := sha256.Sum256([]byte(fmt.Sprintf("close-%s-%d", channelID, amount)))
	return service.CloseResult{TxHash: hex.EncodeToString(h[:]), Ledger: 200}, nil
}

// VerifyCommitment implements service.Channels.
func (c *Chain) VerifyCommitment(pub []byte, channelID string, amount int64, sig []byte) error {
	return chain.VerifyCommitment(pub, c.NetworkID, channelID, amount, sig)
}

// ClosesCopy returns recorded closes.
func (c *Chain) ClosesCopy() []Close {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Close(nil), c.Closes...)
}

func chainID(h [32]byte) (string, error) { return chain.EncodeContractID(h) }
