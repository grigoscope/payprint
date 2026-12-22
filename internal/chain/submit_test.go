package chain

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/txnbuild"
)

// SubmitSigned must refuse, without contacting the network, anything but
// the prepared transaction signed by its source account.
func TestSubmitSignedRefusesBeforeSending(t *testing.T) {
	var calls atomic.Int32
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer rpc.Close()
	c, err := New(Config{RPCURL: rpc.URL})
	if err != nil {
		t.Fatal(err)
	}
	payer := keypair.MustRandom()
	build := func(seq int64) *txnbuild.Transaction {
		tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
			SourceAccount:        &txnbuild.SimpleAccount{AccountID: payer.Address(), Sequence: seq},
			IncrementSequenceNum: true,
			Operations:           []txnbuild.Operation{&txnbuild.BumpSequence{BumpTo: 0}},
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewInfiniteTimeout()},
		})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	prepared, err := c.unsigned(build(1))
	if err != nil {
		t.Fatal(err)
	}
	b64 := func(tx *txnbuild.Transaction, signers ...*keypair.Full) string {
		if len(signers) > 0 {
			if tx, err = tx.Sign(c.passphrase, signers...); err != nil {
				t.Fatal(err)
			}
		}
		s, err := tx.Base64()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	cases := map[string]string{
		"garbage":           "not xdr",
		"unsigned":          prepared.XDR,
		"foreign signature": b64(build(1), keypair.MustRandom()),
		"other transaction": b64(build(2), payer),
	}
	for name, signed := range cases {
		if _, err := c.SubmitSigned(context.Background(), signed, prepared.Hash); !errors.Is(err, ErrBadSignedTx) {
			t.Errorf("%s: got %v, want ErrBadSignedTx", name, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("refused transactions reached the RPC %d times", n)
	}
	// The right one is sent (and fails here only because the fake RPC does).
	if _, err := c.SubmitSigned(context.Background(), b64(build(1), payer), prepared.Hash); err == nil || errors.Is(err, ErrBadSignedTx) {
		t.Fatalf("valid transaction: %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("valid transaction was not sent")
	}
}
