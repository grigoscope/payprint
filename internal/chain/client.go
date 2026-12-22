// Package chain talks to Stellar testnet: it uploads and deploys the
// one-way-channel contract, invokes it, and builds/verifies commitments.
package chain

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// Testnet defaults. This project never talks to mainnet.
const (
	TestnetRPCURL       = "https://soroban-testnet.stellar.org"
	TestnetFriendbotURL = "https://friendbot.stellar.org"
	TestnetPassphrase   = network.TestNetworkPassphrase
)

// Config configures a Client.
type Config struct {
	RPCURL       string
	FriendbotURL string
	Passphrase   string
	HTTPClient   *http.Client
}

// Client is a small Soroban client built on the Stellar Go SDK.
type Client struct {
	rpc        *rpcclient.Client
	http       *http.Client
	friendbot  string
	passphrase string
	networkID  [32]byte
	sources    sync.Map // account address -> chan struct{} (capacity 1): one transaction in flight per account
}

// New returns a Client. It refuses any network other than testnet.
func New(cfg Config) (*Client, error) {
	if cfg.RPCURL == "" {
		cfg.RPCURL = TestnetRPCURL
	}
	if cfg.FriendbotURL == "" {
		cfg.FriendbotURL = TestnetFriendbotURL
	}
	if cfg.Passphrase == "" {
		cfg.Passphrase = TestnetPassphrase
	}
	if cfg.Passphrase != TestnetPassphrase {
		return nil, errors.New("only Stellar testnet is supported")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		rpc:        rpcclient.NewClient(cfg.RPCURL, cfg.HTTPClient),
		http:       cfg.HTTPClient,
		friendbot:  cfg.FriendbotURL,
		passphrase: cfg.Passphrase,
		networkID:  sha256.Sum256([]byte(cfg.Passphrase)),
	}, nil
}

// NetworkID is sha256 of the network passphrase.
func (c *Client) NetworkID() [32]byte { return c.networkID }

// Passphrase returns the network passphrase.
func (c *Client) Passphrase() string { return c.passphrase }

// NativeTokenID returns the contract id of the native XLM Stellar Asset Contract.
func (c *Client) NativeTokenID() (string, error) {
	id, err := xdr.MustNewNativeAsset().ContractID(c.passphrase)
	if err != nil {
		return "", err
	}
	return strkey.Encode(strkey.VersionByteContract, id[:])
}

// Fund creates and funds a testnet account via friendbot. An account that
// already exists is not an error.
func (c *Client) Fund(ctx context.Context, address string) error {
	if _, err := c.rpc.LoadAccount(ctx, address); err == nil {
		return nil // already exists
	}
	u := c.friendbot + "?addr=" + url.QueryEscape(address)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("friendbot: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if strings.Contains(string(body), "createAccountAlreadyExist") || strings.Contains(string(body), "already funded") {
		return nil
	}
	return fmt.Errorf("friendbot: status %d: %s", resp.StatusCode, truncate(string(body), 300))
}

// LatestLedger returns the latest ledger sequence.
func (c *Client) LatestLedger(ctx context.Context) (uint32, error) {
	r, err := c.rpc.GetLatestLedger(ctx)
	if err != nil {
		return 0, err
	}
	return r.Sequence, nil
}

// TxResult is the outcome of a submitted transaction.
type TxResult struct {
	Hash       string
	Ledger     uint32
	FeeCharged int64 // stroops paid by the source account
	Return     xdr.ScVal
}

// UploadWasm installs contract code and returns its hash.
func (c *Client) UploadWasm(ctx context.Context, src *keypair.Full, wasm []byte) ([32]byte, TxResult, error) {
	hash := sha256.Sum256(wasm)
	hf := xdr.HostFunction{Type: xdr.HostFunctionTypeHostFunctionTypeUploadContractWasm, Wasm: &wasm}
	res, err := c.submit(ctx, src, hf)
	return hash, res, err
}

// ChannelParams are the one-way-channel constructor arguments.
type ChannelParams struct {
	WasmHash            [32]byte
	Token               string // C... token contract (native SAC)
	From                string // G... funder, must be the tx source
	CommitmentKey       [32]byte
	To                  string // G... recipient
	Amount              int64  // initial deposit, stroops
	RefundWaitingPeriod uint32 // ledgers
	// Salt fixes the contract address (see ChannelID). Zero means random.
	Salt [32]byte
}

// ChannelID returns the address a channel deployed by deployer with salt
// will get, before deploying it.
func (c *Client) ChannelID(deployer string, salt [32]byte) (string, error) {
	addr, err := AccountAddress(deployer)
	if err != nil {
		return "", err
	}
	return c.contractID(xdr.ContractIdPreimage{
		Type:        xdr.ContractIdPreimageTypeContractIdPreimageFromAddress,
		FromAddress: &xdr.ContractIdPreimageFromAddress{Address: addr, Salt: xdr.Uint256(salt)},
	})
}

// DeployChannel deploys a new channel contract with the funder as deployer.
// The funder authorizes the deposit as the transaction source account.
func (c *Client) DeployChannel(ctx context.Context, funder *keypair.Full, p ChannelParams) (string, TxResult, error) {
	if funder.Address() != p.From {
		return "", TxResult{}, errors.New("funder keypair must match From")
	}
	id, hf, err := c.deployHF(p)
	if err != nil {
		return "", TxResult{}, err
	}
	res, err := c.submit(ctx, funder, hf)
	return id, res, err
}

// BuildDeploy prepares, but does not sign, the transaction that deploys a
// channel with p.From as the transaction source, deployer and funder. The
// payer's wallet signs it; see SubmitSigned.
func (c *Client) BuildDeploy(ctx context.Context, p ChannelParams) (string, UnsignedTx, error) {
	id, hf, err := c.deployHF(p)
	if err != nil {
		return "", UnsignedTx{}, err
	}
	tx, err := c.prepare(ctx, p.From, hf, WalletTxTimeout)
	if err != nil {
		return "", UnsignedTx{}, err
	}
	u, err := c.unsigned(tx)
	return id, u, err
}

// deployHF builds the CreateContractV2 host function for a channel deployed
// by p.From, and returns the channel's contract ID.
func (c *Client) deployHF(p ChannelParams) (string, xdr.HostFunction, error) {
	var hf xdr.HostFunction
	deployer, err := AccountAddress(p.From)
	if err != nil {
		return "", hf, err
	}
	token, err := ContractAddress(p.Token)
	if err != nil {
		return "", hf, err
	}
	from := deployer
	to, err := AccountAddress(p.To)
	if err != nil {
		return "", hf, err
	}
	salt := xdr.Uint256(p.Salt)
	if p.Salt == ([32]byte{}) {
		if _, err := rand.Read(salt[:]); err != nil {
			return "", hf, err
		}
	}
	preimage := xdr.ContractIdPreimage{
		Type:        xdr.ContractIdPreimageTypeContractIdPreimageFromAddress,
		FromAddress: &xdr.ContractIdPreimageFromAddress{Address: deployer, Salt: salt},
	}
	id, err := c.contractID(preimage)
	if err != nil {
		return "", hf, err
	}
	wasmHash := xdr.Hash(p.WasmHash)
	ck := xdr.ScBytes(p.CommitmentKey[:])
	rwp := xdr.Uint32(p.RefundWaitingPeriod)
	hf = xdr.HostFunction{
		Type: xdr.HostFunctionTypeHostFunctionTypeCreateContractV2,
		CreateContractV2: &xdr.CreateContractArgsV2{
			ContractIdPreimage: preimage,
			Executable:         xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &wasmHash},
			ConstructorArgs: []xdr.ScVal{
				{Type: xdr.ScValTypeScvAddress, Address: &token},
				{Type: xdr.ScValTypeScvAddress, Address: &from},
				{Type: xdr.ScValTypeScvBytes, Bytes: &ck},
				{Type: xdr.ScValTypeScvAddress, Address: &to},
				I128(p.Amount),
				{Type: xdr.ScValTypeScvU32, U32: &rwp},
			},
		},
	}
	return id, hf, nil
}

// Invoke calls a contract function in a transaction signed by src. All
// require_auth calls must be for src (source-account authorization).
func (c *Client) Invoke(ctx context.Context, src *keypair.Full, contractID, fn string, args ...xdr.ScVal) (TxResult, error) {
	hf, err := invokeHF(contractID, fn, args)
	if err != nil {
		return TxResult{}, err
	}
	return c.submit(ctx, src, hf)
}

// Read simulates a read-only call and returns its result. source is any
// existing account; it does not sign.
func (c *Client) Read(ctx context.Context, source, contractID, fn string, args ...xdr.ScVal) (xdr.ScVal, error) {
	hf, err := invokeHF(contractID, fn, args)
	if err != nil {
		return xdr.ScVal{}, err
	}
	acc, err := c.rpc.LoadAccount(ctx, source)
	if err != nil {
		return xdr.ScVal{}, fmt.Errorf("load account: %w", err)
	}
	op := &txnbuild.InvokeHostFunction{HostFunction: hf}
	tx, err := c.buildTx(acc, op, txnbuild.MinBaseFee, false, 2*time.Minute)
	if err != nil {
		return xdr.ScVal{}, err
	}
	sim, err := c.simulate(ctx, tx)
	if err != nil {
		return xdr.ScVal{}, err
	}
	return simReturn(sim)
}

// ReadI128 is Read for functions returning i128 (balance, withdrawn, ...).
func (c *Client) ReadI128(ctx context.Context, source, contractID, fn string, args ...xdr.ScVal) (int64, error) {
	v, err := c.Read(ctx, source, contractID, fn, args...)
	if err != nil {
		return 0, err
	}
	return ScI128ToInt64(v)
}

// Balance returns the token balance of an address (G... or C...).
func (c *Client) Balance(ctx context.Context, source, tokenID, holder string) (int64, error) {
	var addr xdr.ScAddress
	var err error
	if strings.HasPrefix(holder, "C") {
		addr, err = ContractAddress(holder)
	} else {
		addr, err = AccountAddress(holder)
	}
	if err != nil {
		return 0, err
	}
	return c.ReadI128(ctx, source, tokenID, "balance", xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: &addr})
}

// PrepareCommitment calls the contract's own prepare_commitment through
// simulation. Used to cross-check CommitmentBytes.
func (c *Client) PrepareCommitment(ctx context.Context, source, channelID string, amount int64) ([]byte, error) {
	v, err := c.Read(ctx, source, channelID, "prepare_commitment", I128(amount))
	if err != nil {
		return nil, err
	}
	b, ok := v.GetBytes()
	if !ok {
		return nil, fmt.Errorf("prepare_commitment returned %s", v.Type)
	}
	return b, nil
}

// Close calls close(amount, sig) as the recipient.
func (c *Client) Close(ctx context.Context, recipient *keypair.Full, channelID string, amount int64, sig []byte) (TxResult, error) {
	s := xdr.ScBytes(sig)
	return c.Invoke(ctx, recipient, channelID, "close", I128(amount), xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &s})
}

func invokeHF(contractID, fn string, args []xdr.ScVal) (xdr.HostFunction, error) {
	addr, err := ContractAddress(contractID)
	if err != nil {
		return xdr.HostFunction{}, err
	}
	if args == nil {
		args = []xdr.ScVal{}
	}
	return xdr.HostFunction{
		Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract,
		InvokeContract: &xdr.InvokeContractArgs{
			ContractAddress: addr,
			FunctionName:    xdr.ScSymbol(fn),
			Args:            args,
		},
	}, nil
}

func (c *Client) contractID(preimage xdr.ContractIdPreimage) (string, error) {
	hp := xdr.HashIdPreimage{
		Type:       xdr.EnvelopeTypeEnvelopeTypeContractId,
		ContractId: &xdr.HashIdPreimageContractId{NetworkId: xdr.Hash(c.networkID), ContractIdPreimage: preimage},
	}
	b, err := hp.MarshalBinary()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return strkey.Encode(strkey.VersionByteContract, h[:])
}

func (c *Client) buildTx(acc txnbuild.Account, op *txnbuild.InvokeHostFunction, fee int64, incSeq bool, timeout time.Duration) (*txnbuild.Transaction, error) {
	return txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        acc,
		IncrementSequenceNum: incSeq,
		Operations:           []txnbuild.Operation{op},
		BaseFee:              fee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimeout(int64(timeout / time.Second))},
	})
}

func (c *Client) simulate(ctx context.Context, tx *txnbuild.Transaction) (protocol.SimulateTransactionResponse, error) {
	b64, err := tx.Base64()
	if err != nil {
		return protocol.SimulateTransactionResponse{}, err
	}
	sim, err := c.rpc.SimulateTransaction(ctx, protocol.SimulateTransactionRequest{Transaction: b64})
	if err != nil {
		return sim, fmt.Errorf("simulate: %w", err)
	}
	if sim.Error != "" {
		return sim, &SimulationError{Message: sim.Error}
	}
	return sim, nil
}

// SimulationError is returned when the RPC simulation fails, e.g. because
// the contract panicked or returned an error.
type SimulationError struct{ Message string }

func (e *SimulationError) Error() string { return "simulation failed: " + truncate(e.Message, 600) }

func simReturn(sim protocol.SimulateTransactionResponse) (xdr.ScVal, error) {
	var v xdr.ScVal
	if len(sim.Results) == 0 || sim.Results[0].ReturnValueXDR == nil {
		return v, errors.New("simulation returned no result")
	}
	if err := xdr.SafeUnmarshalBase64(*sim.Results[0].ReturnValueXDR, &v); err != nil {
		return v, fmt.Errorf("decode result: %w", err)
	}
	return v, nil
}

// WalletTxTimeout is how long a transaction built for a wallet stays valid:
// enough for a person to read and approve it.
const WalletTxTimeout = 5 * time.Minute

// ErrAccountNotFound means the source account does not exist on the network
// (on testnet: not funded by friendbot yet).
var ErrAccountNotFound = errors.New("account not found on the network")

// ErrBadSignedTx means a transaction from an external signer was not the
// prepared one, was not signed, or could not be decoded.
var ErrBadSignedTx = errors.New("bad signed transaction")

// UnsignedTx is a prepared transaction for an external signer such as a
// wallet: base64 envelope XDR without signatures, and its hash.
type UnsignedTx struct {
	XDR  string `json:"xdr"`
	Hash string `json:"hash"`
}

// lockSource waits until no other transaction from address is between
// loading its sequence number and landing, then holds that turn until the
// returned func is called. Without it, two transactions built at the same
// time (say, two jobs settling together from the operator's account) get
// the same sequence number and one of them never lands. Different accounts
// do not wait for each other.
func (c *Client) lockSource(ctx context.Context, address string) (func(), error) {
	v, _ := c.sources.LoadOrStore(address, make(chan struct{}, 1))
	turn := v.(chan struct{})
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for account %s: %w", address, ctx.Err())
	}
}

// submit simulates, assembles, signs, sends and waits for a transaction.
// Transactions from one account go one at a time (see lockSource).
func (c *Client) submit(ctx context.Context, src *keypair.Full, hf xdr.HostFunction) (TxResult, error) {
	unlock, err := c.lockSource(ctx, src.Address())
	if err != nil {
		return TxResult{}, err
	}
	defer unlock()
	tx, err := c.prepare(ctx, src.Address(), hf, 2*time.Minute)
	if err != nil {
		return TxResult{}, err
	}
	tx, err = tx.Sign(c.passphrase, src)
	if err != nil {
		return TxResult{}, err
	}
	return c.send(ctx, tx)
}

// BuildInvoke prepares, but does not sign, a contract call with source as
// the transaction source. All require_auth calls must be for source.
func (c *Client) BuildInvoke(ctx context.Context, source, contractID, fn string, args ...xdr.ScVal) (UnsignedTx, error) {
	hf, err := invokeHF(contractID, fn, args)
	if err != nil {
		return UnsignedTx{}, err
	}
	tx, err := c.prepare(ctx, source, hf, WalletTxTimeout)
	if err != nil {
		return UnsignedTx{}, err
	}
	return c.unsigned(tx)
}

// SubmitSigned sends a transaction that an external signer signed. It must
// be exactly the transaction that was built (same hash), so the server
// never relays anything else, and it must carry a signature.
func (c *Client) SubmitSigned(ctx context.Context, signedXDR, wantHash string) (TxResult, error) {
	gtx, err := txnbuild.TransactionFromXDR(signedXDR)
	if err != nil {
		return TxResult{}, fmt.Errorf("%w: decode: %v", ErrBadSignedTx, err)
	}
	tx, ok := gtx.Transaction()
	if !ok {
		return TxResult{}, fmt.Errorf("%w: must be a plain transaction, not a fee bump", ErrBadSignedTx)
	}
	hash, err := tx.HashHex(c.passphrase)
	if err != nil {
		return TxResult{}, err
	}
	if hash != wantHash {
		return TxResult{}, fmt.Errorf("%w: transaction %s is not the prepared one %s", ErrBadSignedTx, hash, wantHash)
	}
	// Refuse to relay a transaction the network would reject for its
	// signature: one signature must be by the source account's key.
	// (Multisig source accounts are not supported.)
	raw, err := tx.Hash(c.passphrase)
	if err != nil {
		return TxResult{}, err
	}
	src, err := keypair.ParseAddress(tx.SourceAccount().AccountID)
	if err != nil {
		return TxResult{}, fmt.Errorf("%w: source account: %v", ErrBadSignedTx, err)
	}
	signed := false
	for _, s := range tx.Signatures() {
		if src.Verify(raw[:], s.Signature) == nil {
			signed = true
			break
		}
	}
	if !signed {
		return TxResult{}, fmt.Errorf("%w: not signed by the source account %s", ErrBadSignedTx, src.Address())
	}
	return c.send(ctx, tx)
}

func (c *Client) unsigned(tx *txnbuild.Transaction) (UnsignedTx, error) {
	b64, err := tx.Base64()
	if err != nil {
		return UnsignedTx{}, err
	}
	hash, err := tx.HashHex(c.passphrase)
	return UnsignedTx{XDR: b64, Hash: hash}, err
}

// prepare loads the source account, simulates hf and returns the assembled,
// unsigned transaction with resources, auth entries and fees set.
func (c *Client) prepare(ctx context.Context, source string, hf xdr.HostFunction, timeout time.Duration) (*txnbuild.Transaction, error) {
	acc, err := c.rpc.LoadAccount(ctx, source)
	if err != nil {
		if msg := strings.ToLower(err.Error()); strings.Contains(msg, "not found") || strings.Contains(msg, "failed to find ledger entry") {
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, source)
		}
		return nil, fmt.Errorf("load account: %w", err)
	}
	op := &txnbuild.InvokeHostFunction{HostFunction: hf, SourceAccount: source}
	draft, err := c.buildTx(acc, op, txnbuild.MinBaseFee, false, timeout)
	if err != nil {
		return nil, err
	}
	sim, err := c.simulate(ctx, draft)
	if err != nil {
		return nil, err
	}
	if sim.RestorePreamble != nil {
		return nil, errors.New("contract state is archived and needs a restore; not supported")
	}
	var data xdr.SorobanTransactionData
	if err := xdr.SafeUnmarshalBase64(sim.TransactionDataXDR, &data); err != nil {
		return nil, fmt.Errorf("decode soroban data: %w", err)
	}
	if len(sim.Results) > 0 && sim.Results[0].AuthXDR != nil {
		for _, a := range *sim.Results[0].AuthXDR {
			var entry xdr.SorobanAuthorizationEntry
			if err := xdr.SafeUnmarshalBase64(a, &entry); err != nil {
				return nil, fmt.Errorf("decode auth: %w", err)
			}
			if entry.Credentials.Type != xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount {
				return nil, errors.New("call needs authorization from an account other than the source")
			}
			op.Auth = append(op.Auth, entry)
		}
	}
	// Small safety margin on top of the simulated resource fee.
	data.ResourceFee += data.ResourceFee / 5
	op.Ext = xdr.TransactionExt{V: 1, SorobanData: &data}
	return c.buildTx(acc, op, txnbuild.MinBaseFee+int64(data.ResourceFee), true, timeout)
}

// send submits a signed transaction and waits for its result.
func (c *Client) send(ctx context.Context, tx *txnbuild.Transaction) (TxResult, error) {
	b64, err := tx.Base64()
	if err != nil {
		return TxResult{}, err
	}
	hash, err := tx.HashHex(c.passphrase)
	if err != nil {
		return TxResult{}, err
	}
	sent, err := c.rpc.SendTransaction(ctx, protocol.SendTransactionRequest{Transaction: b64})
	if err != nil {
		return TxResult{Hash: hash}, fmt.Errorf("send: %w", err)
	}
	switch sent.Status {
	case "PENDING", "DUPLICATE":
	default:
		return TxResult{Hash: hash}, fmt.Errorf("send: status %s %s", sent.Status, sent.ErrorResultXDR)
	}
	pctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	got, err := c.rpc.PollTransactionWithOptions(pctx, hash,
		rpcclient.NewPollTransactionOptions().WithInitialInterval(time.Second).WithMaxInterval(3*time.Second))
	if err != nil {
		return TxResult{Hash: hash}, fmt.Errorf("wait for tx %s: %w", hash, err)
	}
	if got.Status != protocol.TransactionStatusSuccess {
		return TxResult{Hash: hash, Ledger: got.Ledger}, fmt.Errorf("tx %s: %s", hash, got.Status)
	}
	res := TxResult{Hash: hash, Ledger: got.Ledger}
	if v, ok := returnValue(got.ResultMetaXDR); ok {
		res.Return = v
	}
	var tr xdr.TransactionResult
	if xdr.SafeUnmarshalBase64(got.ResultXDR, &tr) == nil {
		res.FeeCharged = int64(tr.FeeCharged)
	}
	return res, nil
}

func returnValue(metaB64 string) (xdr.ScVal, bool) {
	var meta xdr.TransactionMeta
	if metaB64 == "" || xdr.SafeUnmarshalBase64(metaB64, &meta) != nil {
		return xdr.ScVal{}, false
	}
	switch {
	case meta.V4 != nil && meta.V4.SorobanMeta != nil && meta.V4.SorobanMeta.ReturnValue != nil:
		return *meta.V4.SorobanMeta.ReturnValue, true
	case meta.V3 != nil && meta.V3.SorobanMeta != nil:
		return meta.V3.SorobanMeta.ReturnValue, true
	}
	return xdr.ScVal{}, false
}

// DecodeKey decodes a 32-byte ed25519 public key given as hex or base64.
func DecodeKey(s string) ([32]byte, error) {
	var out [32]byte
	b, err := decodeHexOrB64(s)
	if err != nil || len(b) != 32 {
		return out, errors.New("key must be 32 bytes, hex or base64")
	}
	copy(out[:], b)
	return out, nil
}

func decodeHexOrB64(s string) ([]byte, error) {
	if b, err := hex.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// CodeInstalled reports whether contract code with this hash is live on the
// network (testnet is reset periodically, so a cached hash can go stale).
func (c *Client) CodeInstalled(ctx context.Context, hash [32]byte) (bool, error) {
	key := xdr.LedgerKey{Type: xdr.LedgerEntryTypeContractCode, ContractCode: &xdr.LedgerKeyContractCode{Hash: xdr.Hash(hash)}}
	b64, err := xdr.MarshalBase64(key)
	if err != nil {
		return false, err
	}
	resp, err := c.rpc.GetLedgerEntries(ctx, protocol.GetLedgerEntriesRequest{Keys: []string{b64}})
	if err != nil {
		return false, fmt.Errorf("getLedgerEntries: %w", err)
	}
	return len(resp.Entries) > 0, nil
}

// LedgerRange returns the oldest and latest ledger the RPC has data for.
func (c *Client) LedgerRange(ctx context.Context) (oldest, latest uint32, err error) {
	h, err := c.rpc.GetHealth(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("getHealth: %w", err)
	}
	return h.OldestLedger, h.LatestLedger, nil
}
