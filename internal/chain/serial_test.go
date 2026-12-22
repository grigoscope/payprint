package chain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// seqRPC is a fake Soroban RPC with Stellar Core's sequence rule: a
// transaction is accepted only if its sequence number is the account's
// current one plus one. Each RPC call takes a little time, so concurrent
// callers really overlap.
type seqRPC struct {
	mu       sync.Mutex
	seq      map[string]int64 // account -> current sequence number
	accepted int
	rejected int
}

func (f *seqRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	time.Sleep(20 * time.Millisecond)
	var result any
	f.mu.Lock()
	switch req.Method {
	case "getLedgerEntries":
		var p struct{ Keys []string }
		_ = json.Unmarshal(req.Params, &p)
		var key xdr.LedgerKey
		_ = xdr.SafeUnmarshalBase64(p.Keys[0], &key)
		addr := key.Account.AccountId.Address()
		data, _ := xdr.MarshalBase64(xdr.LedgerEntryData{Type: xdr.LedgerEntryTypeAccount, Account: &xdr.AccountEntry{
			AccountId: key.Account.AccountId, Balance: 1e9, SeqNum: xdr.SequenceNumber(f.seq[addr]),
		}})
		result = map[string]any{"entries": []map[string]any{{"key": p.Keys[0], "xdr": data}}, "latestLedger": 1}
	case "simulateTransaction":
		data, _ := xdr.MarshalBase64(xdr.SorobanTransactionData{ResourceFee: 1000})
		ret, _ := xdr.MarshalBase64(xdr.ScVal{Type: xdr.ScValTypeScvVoid})
		result = map[string]any{"transactionData": data, "minResourceFee": "1000", "results": []map[string]any{{"xdr": ret, "auth": []string{}}}, "latestLedger": 1}
	case "sendTransaction":
		var p struct{ Transaction string }
		_ = json.Unmarshal(req.Params, &p)
		var env xdr.TransactionEnvelope
		_ = xdr.SafeUnmarshalBase64(p.Transaction, &env)
		src := env.SourceAccount().ToAccountId().Address()
		status := "PENDING"
		if int64(env.SeqNum()) == f.seq[src]+1 {
			f.seq[src]++
			f.accepted++
		} else {
			status = "ERROR" // txBAD_SEQ
			f.rejected++
		}
		result = map[string]any{"status": status, "hash": "", "latestLedger": 1, "latestLedgerCloseTime": "0"}
	case "getTransaction":
		result = map[string]any{"status": "SUCCESS", "ledger": 2, "latestLedger": 2, "latestLedgerCloseTime": "0", "oldestLedger": 1, "oldestLedgerCloseTime": "0"}
	default:
		f.mu.Unlock()
		http.Error(w, "unexpected method "+req.Method, http.StatusBadRequest)
		return
	}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

// Several jobs may settle at the same moment, all from the operator's
// account. Each transaction must get its own sequence number; before the
// fix both loaded the same one and the second hung until it timed out.
func TestSubmitsFromOneAccountDoNotShareASequence(t *testing.T) {
	operator, other := keypair.MustRandom(), keypair.MustRandom()
	fake := &seqRPC{seq: map[string]int64{operator.Address(): 100, other.Address(): 500}}
	rpc := httptest.NewServer(fake)
	defer rpc.Close()
	c, err := New(Config{RPCURL: rpc.URL})
	if err != nil {
		t.Fatal(err)
	}
	contract := strkey.MustEncode(strkey.VersionByteContract, make([]byte, 32))

	const n = 5
	var wg sync.WaitGroup
	errs := make(chan error, n+1)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Invoke(context.Background(), operator, contract, "close")
			errs <- err
		}()
	}
	wg.Add(1)
	go func() { // another account is not blocked by the operator's queue
		defer wg.Done()
		_, err := c.Invoke(context.Background(), other, contract, "close_start")
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if fake.rejected != 0 || fake.accepted != n+1 {
		t.Fatalf("accepted %d, rejected %d (bad sequence); want %d accepted", fake.accepted, fake.rejected, n+1)
	}
	if got := fake.seq[operator.Address()]; got != 100+n {
		t.Fatalf("operator sequence %d, want %d", got, 100+n)
	}
}

// Waiting for the account's turn gives up when the context does.
func TestSubmitQueueHonoursContext(t *testing.T) {
	c, err := New(Config{RPCURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	kp := keypair.MustRandom()
	unlock, err := c.lockSource(context.Background(), kp.Address())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.lockSource(ctx, kp.Address()); err == nil {
		t.Fatal("second lock on a busy account succeeded")
	}
	other, err := c.lockSource(context.Background(), keypair.MustRandom().Address())
	if err != nil {
		t.Fatal("another account was blocked:", err)
	}
	other()
}
