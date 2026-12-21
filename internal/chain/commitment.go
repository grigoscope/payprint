package chain

import (
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// CommitmentDomain is the domain separator the channel contract puts into
// every commitment (symbol_short!("chancmmt") in contracts/channel/src/lib.rs).
const CommitmentDomain = "chancmmt"

// CommitmentBytes returns the exact bytes the channel contract verifies for a
// cumulative payment of amount stroops.
//
// The contract builds them as `Commitment{domain, network, channel, amount}.to_xdr()`,
// which is a ScVal::Map with keys sorted alphabetically:
//
//	{amount: I128, channel: Address, domain: Symbol("chancmmt"), network: BytesN<32>}
//
// networkID is sha256(network passphrase). channelID is a C... strkey.
// The encoding is cross-checked against the on-chain prepare_commitment in
// cmd/riskcheck and in the testnet integration test.
func CommitmentBytes(networkID [32]byte, channelID string, amount int64) ([]byte, error) {
	if amount < 0 {
		return nil, errors.New("commitment amount must not be negative")
	}
	addr, err := ContractAddress(channelID)
	if err != nil {
		return nil, err
	}
	domain := xdr.ScSymbol(CommitmentDomain)
	network := xdr.ScBytes(networkID[:])
	entries := xdr.ScMap{
		{Key: symbol("amount"), Val: I128(amount)},
		{Key: symbol("channel"), Val: xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: &addr}},
		{Key: symbol("domain"), Val: xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &domain}},
		{Key: symbol("network"), Val: xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &network}},
	}
	m := &entries
	val := xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &m}
	b, err := val.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("encode commitment: %w", err)
	}
	return b, nil
}

// SignCommitment signs the commitment for amount with an ed25519 private key.
func SignCommitment(priv ed25519.PrivateKey, networkID [32]byte, channelID string, amount int64) ([]byte, error) {
	msg, err := CommitmentBytes(networkID, channelID, amount)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(priv, msg), nil
}

// VerifyCommitment checks sig against the commitment for amount, exactly as
// the contract does in Commitment::verify.
func VerifyCommitment(pub ed25519.PublicKey, networkID [32]byte, channelID string, amount int64, sig []byte) error {
	if len(pub) != ed25519.PublicKeySize {
		return errors.New("commitment key must be 32 bytes")
	}
	if len(sig) != ed25519.SignatureSize {
		return errors.New("signature must be 64 bytes")
	}
	msg, err := CommitmentBytes(networkID, channelID, amount)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, msg, sig) {
		return errors.New("invalid commitment signature")
	}
	return nil
}

// ContractAddress parses a C... strkey into an ScAddress.
func ContractAddress(id string) (xdr.ScAddress, error) {
	raw, err := strkey.Decode(strkey.VersionByteContract, id)
	if err != nil {
		return xdr.ScAddress{}, fmt.Errorf("invalid contract id %q: %w", id, err)
	}
	var h xdr.ContractId
	copy(h[:], raw)
	return xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &h}, nil
}

// AccountAddress parses a G... strkey into an ScAddress.
func AccountAddress(id string) (xdr.ScAddress, error) {
	acc, err := xdr.AddressToAccountId(id)
	if err != nil {
		return xdr.ScAddress{}, fmt.Errorf("invalid account id %q: %w", id, err)
	}
	return xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeAccount, AccountId: &acc}, nil
}

// I128 encodes a non-negative int64 as an ScVal i128.
func I128(v int64) xdr.ScVal {
	hi := xdr.Int64(0)
	if v < 0 {
		hi = -1
	}
	return xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi: hi, Lo: xdr.Uint64(uint64(v))}}
}

// ScI128ToInt64 decodes an i128 ScVal that fits in int64.
func ScI128ToInt64(v xdr.ScVal) (int64, error) {
	p, ok := v.GetI128()
	if !ok {
		return 0, fmt.Errorf("expected i128, got %s", v.Type)
	}
	lo := uint64(p.Lo)
	switch {
	case p.Hi == 0 && lo <= 1<<63-1:
		return int64(lo), nil
	case p.Hi == -1 && lo >= 1<<63:
		return int64(lo), nil
	default:
		return 0, errors.New("i128 value does not fit in int64")
	}
}

func symbol(s string) xdr.ScVal {
	sym := xdr.ScSymbol(s)
	return xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sym}
}

// EncodeContractID encodes a raw 32-byte contract id as a C... strkey.
func EncodeContractID(id [32]byte) (string, error) {
	return strkey.Encode(strkey.VersionByteContract, id[:])
}
