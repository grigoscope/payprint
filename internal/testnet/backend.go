// Package testnet implements service.Channels on Stellar testnet with the
// one-way-channel contract, and watches channels for the payer's close_start.
package testnet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/stellar/go-stellar-sdk/keypair"

	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/service"
	"github.com/grigoscope/payprint/internal/store"
)

// Config configures the backend.
type Config struct {
	// RecipientSecret is the printer operator's testnet secret seed (S...).
	// If empty, one is generated once and kept in the local database.
	RecipientSecret string
	// RefundWaitingPeriod is the channel's waiting period in ledgers
	// (~5 s each). The operator must close within it after a close_start.
	RefundWaitingPeriod uint32
	Wasm                []byte
}

// Backend is the testnet channel backend.
type Backend struct {
	c          *chain.Client
	st         *store.Store
	log        *slog.Logger
	recipient  *keypair.Full
	token      string
	wasmHash   [32]byte
	refundWait uint32
	wasm       []byte
}

const kvRecipient = "recipient_secret"

// NewBackend prepares the operator account and makes sure the channel wasm
// is installed on testnet.
func NewBackend(ctx context.Context, c *chain.Client, st *store.Store, cfg Config, log *slog.Logger) (*Backend, error) {
	if len(cfg.Wasm) == 0 {
		return nil, errors.New("channel wasm is required")
	}
	if cfg.RefundWaitingPeriod < 24 {
		return nil, errors.New("refund waiting period must be at least 24 ledgers (~2 min) so the operator can react")
	}
	secret := cfg.RecipientSecret
	if secret == "" {
		s, err := st.GetKV(ctx, kvRecipient)
		switch {
		case err == nil:
			secret = s
		case errors.Is(err, store.ErrNotFound):
			kp := keypair.MustRandom()
			secret = kp.Seed()
			if err := st.SetKV(ctx, kvRecipient, secret); err != nil {
				return nil, err
			}
			log.Info("generated testnet operator account; secret kept in local database only", "address", kp.Address())
		default:
			return nil, err
		}
	}
	rec, err := keypair.ParseFull(secret)
	if err != nil {
		return nil, errors.New("PAYPRINT_RECIPIENT_SECRET is not a valid secret seed")
	}
	token, err := c.NativeTokenID()
	if err != nil {
		return nil, err
	}
	b := &Backend{c: c, st: st, log: log, recipient: rec, token: token, wasmHash: sha256.Sum256(cfg.Wasm), refundWait: cfg.RefundWaitingPeriod, wasm: cfg.Wasm}
	if err := c.Fund(ctx, rec.Address()); err != nil {
		return nil, fmt.Errorf("fund operator account: %w", err)
	}
	if err := b.ensureWasm(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Backend) ensureWasm(ctx context.Context) error {
	ok, err := b.c.CodeInstalled(ctx, b.wasmHash)
	if err != nil {
		return err
	}
	if ok {
		b.log.Info("channel wasm already installed", "hash", fmt.Sprintf("%x", b.wasmHash))
		return nil
	}
	_, res, err := b.c.UploadWasm(ctx, b.recipient, b.wasm)
	if err != nil {
		return fmt.Errorf("upload channel wasm: %w", err)
	}
	b.log.Info("uploaded channel wasm", "hash", fmt.Sprintf("%x", b.wasmHash), "tx", res.Hash)
	return nil
}

// Recipient is the operator's account.
func (b *Backend) Recipient() string { return b.recipient.Address() }

// WasmHash is the installed channel code hash.
func (b *Backend) WasmHash() string { return fmt.Sprintf("%x", b.wasmHash) }

// Token is the native XLM SAC contract id.
func (b *Backend) Token() string { return b.token }

// Client exposes the chain client (for demo and tests).
func (b *Backend) Client() *chain.Client { return b.c }

// Open implements service.Channels. DEMO ONLY: the server plays the payer.
// It creates a fresh testnet account, funds it with friendbot and deploys
// the channel from it. In production the payer deploys from their own
// wallet and only sends the channel id; see README.
func (b *Backend) Open(ctx context.Context, jobID string, key [32]byte, deposit int64) (service.OpenResult, error) {
	funder := keypair.MustRandom()
	var salt [32]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return service.OpenResult{}, err
	}
	predicted, err := b.c.ChannelID(funder.Address(), salt)
	if err != nil {
		return service.OpenResult{}, err
	}
	// Persist the would-be channel before anything touches the chain, so a
	// crash mid-deploy can be recovered (see RecoverOpen) instead of leaving
	// a funded channel nobody knows about.
	pending, _ := json.Marshal(pendingOpen{FunderSecret: funder.Seed(), ChannelID: predicted, Deposit: deposit})
	if err := b.st.SetKV(ctx, kvPendingOpen+jobID, string(pending)); err != nil {
		return service.OpenResult{}, err
	}
	if err := b.c.Fund(ctx, funder.Address()); err != nil {
		return service.OpenResult{}, fmt.Errorf("fund demo payer: %w", err)
	}
	id, res, err := b.c.DeployChannel(ctx, funder, chain.ChannelParams{
		WasmHash: b.wasmHash, Token: b.token, From: funder.Address(), CommitmentKey: key,
		To: b.recipient.Address(), Amount: deposit, RefundWaitingPeriod: b.refundWait, Salt: salt,
	})
	if err != nil {
		return service.OpenResult{}, fmt.Errorf("deploy channel: %w", err)
	}
	b.log.Info("deployed channel", "job", jobID, "channel", id, "tx", res.Hash, "deposit", deposit)
	return service.OpenResult{
		ChannelID: id, Funder: funder.Address(), Recipient: b.recipient.Address(), TxHash: res.Hash,
		Ledger: res.Ledger, RefundWaitingPeriod: b.refundWait, FunderSecret: funder.Seed(),
	}, nil
}

const kvPendingOpen = "pending_open:"

type pendingOpen struct {
	FunderSecret string `json:"funder_secret,omitempty"` // demo payer only
	Payer        string `json:"payer,omitempty"`         // wallet payer address
	ChannelID    string `json:"channel_id"`
	Deposit      int64  `json:"deposit"`
}

// PrepareOpen implements service.WalletOpener: it builds the deploy
// transaction with the payer's account as source, deployer and funder.
func (b *Backend) PrepareOpen(ctx context.Context, payer string, key [32]byte, deposit int64) (service.PreparedOpen, error) {
	id, tx, err := b.c.BuildDeploy(ctx, chain.ChannelParams{
		WasmHash: b.wasmHash, Token: b.token, From: payer, CommitmentKey: key,
		To: b.recipient.Address(), Amount: deposit, RefundWaitingPeriod: b.refundWait,
	})
	if err != nil {
		return service.PreparedOpen{}, err
	}
	return service.PreparedOpen{Payer: payer, ChannelID: id, TxXDR: tx.XDR, TxHash: tx.Hash, Deposit: deposit}, nil
}

// SubmitOpen implements service.WalletOpener.
func (b *Backend) SubmitOpen(ctx context.Context, jobID string, p service.PreparedOpen, signedTx string) (service.OpenResult, error) {
	pending, _ := json.Marshal(pendingOpen{Payer: p.Payer, ChannelID: p.ChannelID, Deposit: p.Deposit})
	if err := b.st.SetKV(ctx, kvPendingOpen+jobID, string(pending)); err != nil {
		return service.OpenResult{}, err
	}
	res, err := b.c.SubmitSigned(ctx, signedTx, p.TxHash)
	if err != nil {
		return service.OpenResult{}, err
	}
	b.log.Info("deployed channel from payer wallet", "job", jobID, "channel", p.ChannelID, "payer", p.Payer, "tx", res.Hash, "deposit", p.Deposit)
	return service.OpenResult{
		ChannelID: p.ChannelID, Funder: p.Payer, Recipient: b.recipient.Address(), TxHash: res.Hash,
		Ledger: res.Ledger, RefundWaitingPeriod: b.refundWait,
	}, nil
}

// PayerFunctions are the channel functions a payer may call from a wallet.
var PayerFunctions = map[string]bool{"close_start": true, "refund": true}

// PreparePayerCall builds an unsigned call of a payer-side channel function
// (close_start or refund) for the payer's wallet.
func (b *Backend) PreparePayerCall(ctx context.Context, payer, channelID, fn string) (chain.UnsignedTx, error) {
	if !PayerFunctions[fn] {
		return chain.UnsignedTx{}, fmt.Errorf("unsupported payer function %q", fn)
	}
	return b.c.BuildInvoke(ctx, payer, channelID, fn)
}

// SubmitSigned sends a wallet-signed transaction that must match wantHash.
func (b *Backend) SubmitSigned(ctx context.Context, signedTx, wantHash string) (string, error) {
	res, err := b.c.SubmitSigned(ctx, signedTx, wantHash)
	return res.Hash, err
}

// Fund funds a testnet account with friendbot (no-op if it exists).
func (b *Backend) Fund(ctx context.Context, address string) error { return b.c.Fund(ctx, address) }

// Passphrase is the network passphrase wallets must sign for.
func (b *Backend) Passphrase() string { return b.c.Passphrase() }

// RecoverOpen implements service.OpenRecoverer: after a crash during Open,
// it checks whether the channel was deployed and funded anyway.
func (b *Backend) RecoverOpen(ctx context.Context, jobID string) (service.OpenResult, bool, error) {
	raw, err := b.st.GetKV(ctx, kvPendingOpen+jobID)
	if errors.Is(err, store.ErrNotFound) {
		return service.OpenResult{}, false, nil
	}
	if err != nil {
		return service.OpenResult{}, false, err
	}
	var p pendingOpen
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return service.OpenResult{}, false, err
	}
	funderAddr := p.Payer
	if p.FunderSecret != "" {
		funder, err := keypair.ParseFull(p.FunderSecret)
		if err != nil {
			return service.OpenResult{}, false, err
		}
		funderAddr = funder.Address()
	}
	bal, err := b.c.ReadI128(ctx, b.recipient.Address(), p.ChannelID, "balance")
	if err != nil {
		var se *chain.SimulationError
		if errors.As(err, &se) {
			return service.OpenResult{}, false, nil // never deployed
		}
		return service.OpenResult{}, false, err // RPC trouble: try again later
	}
	if bal != p.Deposit {
		return service.OpenResult{}, false, fmt.Errorf("recovered channel %s holds %d, expected %d", p.ChannelID, bal, p.Deposit)
	}
	return service.OpenResult{
		ChannelID: p.ChannelID, Funder: funderAddr, Recipient: b.recipient.Address(),
		RefundWaitingPeriod: b.refundWait, FunderSecret: p.FunderSecret,
	}, true, nil
}

// Close implements service.Channels. Re-closing with the same commitment is
// safe: the contract pays out only the difference to what was withdrawn.
func (b *Backend) Close(ctx context.Context, channelID string, amount int64, sig []byte) (service.CloseResult, error) {
	res, err := b.c.Close(ctx, b.recipient, channelID, amount, sig)
	if err != nil {
		return service.CloseResult{}, err
	}
	return service.CloseResult{TxHash: res.Hash, Ledger: res.Ledger}, nil
}

// VerifyCommitment implements service.Channels.
func (b *Backend) VerifyCommitment(pub []byte, channelID string, amount int64, sig []byte) error {
	return chain.VerifyCommitment(pub, b.c.NetworkID(), channelID, amount, sig)
}

// PayerCloseStart makes the demo payer call close_start on its channel.
// DEMO ONLY: it exists so the operator-side protection can be shown; a real
// payer would do this from their own wallet.
func (b *Backend) PayerCloseStart(ctx context.Context, channelID, funderSecret string) (string, error) {
	kp, err := keypair.ParseFull(funderSecret)
	if err != nil {
		return "", errors.New("no demo payer key for this job")
	}
	res, err := b.c.Invoke(ctx, kp, channelID, "close_start")
	if err != nil {
		return "", err
	}
	return res.Hash, nil
}
