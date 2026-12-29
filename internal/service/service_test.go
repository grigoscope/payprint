package service_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/fakechain"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/service"
	"github.com/grigoscope/payprint/internal/store"
)

var testCfg = service.Config{PauseAfter: 80 * time.Millisecond, StopAfter: 250 * time.Millisecond, CloseRetry: 5 * time.Millisecond, PrintRetry: 100 * time.Millisecond}

type env struct {
	t     *testing.T
	db    string
	st    *store.Store
	fake  *fakechain.Chain
	svc   *service.Service
	pub   ed25519.PublicKey
	priv  ed25519.PrivateKey
	layer time.Duration
	pr    printer.Printer // nil: simulator
	cfg   *service.Config // nil: testCfg
}

func newEnv(t *testing.T) *env { return newEnvLayer(t, 5*time.Millisecond) }

// newEnvLayer is newEnv with a chosen simulated layer time.
func newEnvLayer(t *testing.T, layer time.Duration) *env {
	t.Helper()
	e := &env{t: t, db: filepath.Join(t.TempDir(), "payprint.db"), fake: fakechain.New(), layer: layer}
	e.pub, e.priv, _ = ed25519.GenerateKey(rand.Reader)
	e.start()
	t.Cleanup(e.stop)
	return e
}

func (e *env) start() {
	st, err := store.Open(e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	e.st = st
	var pr printer.Printer = &printer.Simulator{LayerTime: e.layer}
	if e.pr != nil {
		pr = e.pr
	}
	cfg := testCfg
	if e.cfg != nil {
		cfg = *e.cfg
	}
	e.svc = service.New(st, e.fake, pr, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := e.svc.Start(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) stop() {
	if e.svc != nil {
		e.svc.Shutdown()
		e.st.Close()
		e.svc = nil
	}
}

func (e *env) key() [32]byte {
	var k [32]byte
	copy(k[:], e.pub)
	return k
}

// openJob creates a cube job and opens its channel.
func (e *env) openJob() *job.Job {
	e.t.Helper()
	ctx := context.Background()
	j, _, err := e.svc.CreateJob(ctx, "cube", "")
	if err != nil {
		e.t.Fatal(err)
	}
	j, err = e.svc.OpenChannel(ctx, j.ID, e.key())
	if err != nil {
		e.t.Fatal(err)
	}
	if j.State != job.StateReady || j.ChannelID == "" {
		e.t.Fatalf("after open: state %s channel %q", j.State, j.ChannelID)
	}
	return j
}

func (e *env) sign(j *job.Job, amount int64) []byte {
	sig, err := chain.SignCommitment(e.priv, e.fake.NetworkID, j.ChannelID, amount)
	if err != nil {
		e.t.Fatal(err)
	}
	return sig
}

// payNext pays for the next layer and returns the updated job.
func (e *env) payNext(j *job.Job) *job.Job {
	e.t.Helper()
	cur := e.get(j.ID)
	amount := cur.NextAmount()
	got, replay, err := e.svc.Pay(context.Background(), j.ID, amount, e.sign(cur, amount))
	if err != nil || replay {
		e.t.Fatalf("pay %d: replay=%v err=%v", amount, replay, err)
	}
	return got
}

func (e *env) get(id string) *job.Job {
	e.t.Helper()
	j, err := e.svc.Get(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func (e *env) waitFor(id string, what string, cond func(*job.Job) bool) *job.Job {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j := e.get(id)
		if cond(j) {
			return j
		}
		time.Sleep(2 * time.Millisecond)
	}
	j := e.get(id)
	e.t.Fatalf("timeout waiting for %s; state=%s paid=%d printed=%d", what, j.State, j.PaidLayers, j.PrintedLayers)
	return nil
}

func TestFullJobPaidLayerByLayer(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	for i := 1; i <= j.LayerCount(); i++ {
		e.payNext(j)
		e.waitFor(j.ID, "layer printed", func(j *job.Job) bool { return j.PrintedLayers >= i })
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if j.Reason != job.ReasonCompleted || j.CloseTx == "" || j.LastAmount != j.Total() || j.Refund() != 0 {
		t.Fatalf("unexpected final job: %+v", j)
	}
	closes := e.fake.ClosesCopy()
	if len(closes) != 1 || closes[0].Amount != j.Total() {
		t.Fatalf("closes = %+v", closes)
	}
}

func TestLayerIsNotPrintedWithoutPayment(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	e.payNext(j) // layer 1 only
	e.waitFor(j.ID, "layer 1", func(j *job.Job) bool { return j.PrintedLayers == 1 })
	time.Sleep(testCfg.PauseAfter / 2)
	if got := e.get(j.ID).PrintedLayers; got != 1 {
		t.Fatalf("printed %d layers with 1 paid", got)
	}
}

func TestPauseThenResume(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	e.payNext(j)
	e.waitFor(j.ID, "paused", func(j *job.Job) bool { return j.State == job.StatePaused })
	e.payNext(j)
	e.waitFor(j.ID, "resumed and printed", func(j *job.Job) bool { return j.PrintedLayers == 2 })
	events, _ := e.svc.Events(context.Background(), j.ID, 0)
	if !hasEvent(events, "paused") || !hasEvent(events, "resumed") {
		t.Fatalf("missing paused/resumed events: %v", types(events))
	}
}

func TestPaymentTimeoutClosesWithLastSignature(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	for range 3 {
		e.payNext(j)
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if j.Reason != job.ReasonPaymentTimeout || j.PrintedLayers != 3 {
		t.Fatalf("reason %s printed %d", j.Reason, j.PrintedLayers)
	}
	closes := e.fake.ClosesCopy()
	if len(closes) != 1 || closes[0].Amount != j.Cumulative(3) {
		t.Fatalf("closes = %+v, want amount %d", closes, j.Cumulative(3))
	}
	if j.Refund() != j.Total()-j.Cumulative(3) {
		t.Fatalf("refund %d", j.Refund())
	}
}

func TestTimeoutWithoutAnyPaymentClosesWithoutTx(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if j.Reason != job.ReasonPaymentTimeout || j.PrintedLayers != 0 || j.CloseTx != "" {
		t.Fatalf("unexpected: %+v", j)
	}
	if n := len(e.fake.ClosesCopy()); n != 0 {
		t.Fatalf("closed on chain %d times with nothing paid", n)
	}
}

func TestPaymentRejections(t *testing.T) {
	// Long payment timeouts: the subtests take longer than testCfg.StopAfter
	// on a slow runner, and a closed job rejects payments for another reason.
	cfg := testCfg
	cfg.PauseAfter, cfg.StopAfter = time.Minute, 2*time.Minute
	e := newEnv(t)
	e.stop()
	e.cfg = &cfg
	e.start()
	j := e.openJob()
	j = e.payNext(j) // layer 1 accepted
	ctx := context.Background()
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	l1, l2 := j.Cumulative(1), j.Cumulative(2)
	otherChannel, _ := chain.EncodeContractID([32]byte{1, 2, 3})

	sigWith := func(priv ed25519.PrivateKey, channel string, amount int64) []byte {
		s, err := chain.SignCommitment(priv, e.fake.NetworkID, channel, amount)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	cases := []struct {
		name   string
		amount int64
		sig    []byte
		want   error
	}{
		{"lower amount", l1 - 1, sigWith(e.priv, j.ChannelID, l1-1), job.ErrNotIncreasing},
		{"same amount, new signature", l1, sigWith(otherPriv, j.ChannelID, l1), job.ErrNotIncreasing},
		{"zero", 0, sigWith(e.priv, j.ChannelID, 0), job.ErrNotIncreasing},
		{"foreign key", l2, sigWith(otherPriv, j.ChannelID, l2), job.ErrBadSignature},
		{"other channel", l2, sigWith(e.priv, otherChannel, l2), job.ErrBadSignature},
		{"other amount signed", l2, sigWith(e.priv, j.ChannelID, l2+1), job.ErrBadSignature},
		{"truncated signature", l2, sigWith(e.priv, j.ChannelID, l2)[:32], job.ErrBadSignature},
		{"more than deposit", j.Total() + 1, sigWith(e.priv, j.ChannelID, j.Total()+1), job.ErrExceedsDeposit},
		{"skips a layer", j.Cumulative(3), sigWith(e.priv, j.ChannelID, j.Cumulative(3)), job.ErrWrongAmount},
		{"not on a layer boundary", l2 - 1, sigWith(e.priv, j.ChannelID, l2-1), job.ErrWrongAmount},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := e.svc.Pay(ctx, j.ID, c.amount, c.sig)
			var pe *service.PaymentError
			if !errors.As(err, &pe) || !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			got := e.get(j.ID)
			if got.PaidLayers != 1 || got.LastAmount != l1 {
				t.Fatalf("state changed: paid=%d last=%d", got.PaidLayers, got.LastAmount)
			}
		})
	}
}

func TestPaymentBeforeChannelRejected(t *testing.T) {
	e := newEnv(t)
	j, _, _ := e.svc.CreateJob(context.Background(), "vase", "")
	_, _, err := e.svc.Pay(context.Background(), j.ID, j.Cumulative(1), make([]byte, 64))
	if !errors.Is(err, job.ErrNotAcceptingPayments) {
		t.Fatalf("got %v", err)
	}
}

func TestPaymentAfterCloseRejectedButReplayOK(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	j = e.payNext(j)
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if _, replay, err := e.svc.Pay(context.Background(), j.ID, j.LastAmount, j.LastSig); err != nil || !replay {
		t.Fatalf("replay after close: replay=%v err=%v", replay, err)
	}
	next := j.Cumulative(2)
	if _, _, err := e.svc.Pay(context.Background(), j.ID, next, e.sign(j, next)); !errors.Is(err, job.ErrNotAcceptingPayments) {
		t.Fatalf("got %v", err)
	}
}

func TestPayIsIdempotent(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	amount := j.Cumulative(1)
	sig := e.sign(j, amount)
	for i := range 3 {
		got, replay, err := e.svc.Pay(context.Background(), j.ID, amount, sig)
		if err != nil || replay != (i > 0) || got.PaidLayers != 1 {
			t.Fatalf("attempt %d: replay=%v paid=%d err=%v", i, replay, got.PaidLayers, err)
		}
	}
}

func TestStopClosesWithLatestAndIsIdempotent(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	e.payNext(j)
	e.payNext(j)
	for range 2 {
		if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
			t.Fatal(err)
		}
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if j.Reason != job.ReasonClientStop || j.LastAmount != j.Cumulative(2) {
		t.Fatalf("reason %s last %d", j.Reason, j.LastAmount)
	}
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(e.fake.ClosesCopy()); n != 1 {
		t.Fatalf("closed %d times", n)
	}
}

func TestCloseIsRetried(t *testing.T) {
	e := newEnv(t)
	e.fake.FailCloses = 2
	j := e.openJob()
	e.payNext(j)
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if j.CloseAttempts != 3 || j.CloseTx == "" {
		t.Fatalf("attempts %d tx %q", j.CloseAttempts, j.CloseTx)
	}
}

func TestOpenChannelIdempotentAndConflict(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	again, err := e.svc.OpenChannel(context.Background(), j.ID, e.key())
	if err != nil || again.ChannelID != j.ChannelID {
		t.Fatalf("reopen: %v %s", err, again.ChannelID)
	}
	var other [32]byte
	other[0] = 9
	if _, err := e.svc.OpenChannel(context.Background(), j.ID, other); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("got %v", err)
	}
}

func TestOpenFailureLeavesJobRetryable(t *testing.T) {
	e := newEnv(t)
	e.fake.FailOpen = errors.New("friendbot down")
	j, _, _ := e.svc.CreateJob(context.Background(), "cube", "")
	if _, err := e.svc.OpenChannel(context.Background(), j.ID, e.key()); err == nil {
		t.Fatal("want error")
	}
	if got := e.get(j.ID); got.State != job.StateNew || got.LastError == "" {
		t.Fatalf("state %s err %q", got.State, got.LastError)
	}
	e.fake.FailOpen = nil
	if _, err := e.svc.OpenChannel(context.Background(), j.ID, e.key()); err != nil {
		t.Fatal(err)
	}
}

func TestCreateJobIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	a, created1, err := e.svc.CreateJob(context.Background(), "vase", "k-1")
	if err != nil || !created1 {
		t.Fatal(err)
	}
	b, created2, err := e.svc.CreateJob(context.Background(), "vase", "k-1")
	if err != nil || created2 || a.ID != b.ID {
		t.Fatalf("second create: %v %v %s %s", err, created2, a.ID, b.ID)
	}
}

func TestRecoveryAfterRestart(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	e.payNext(j)
	e.payNext(j)
	e.waitFor(j.ID, "2 printed", func(j *job.Job) bool { return j.PrintedLayers == 2 })
	sig := e.get(j.ID).LastSig

	e.stop()
	e.start()

	got := e.get(j.ID)
	if got.PaidLayers != 2 || got.LastAmount != got.Cumulative(2) || string(got.LastSig) != string(sig) {
		t.Fatalf("not restored: %+v", got)
	}
	// Printing continues after restart once the next layer is paid.
	e.payNext(j)
	e.waitFor(j.ID, "3 printed", func(j *job.Job) bool { return j.PrintedLayers == 3 })
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	got = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if got.LastAmount != got.Cumulative(3) {
		t.Fatalf("closed with %d", got.LastAmount)
	}
}

func TestRecoveryRetriesPendingClose(t *testing.T) {
	e := newEnv(t)
	e.fake.FailCloses = 1_000_000 // chain down
	j := e.openJob()
	e.payNext(j)
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	e.waitFor(j.ID, "close attempted", func(j *job.Job) bool { return j.CloseAttempts > 0 })
	e.stop()
	e.fake.FailCloses = 0 // chain back
	e.start()
	got := e.waitFor(j.ID, "closed after restart", func(j *job.Job) bool { return j.State == job.StateClosed })
	if got.CloseTx == "" || got.LastAmount != got.Cumulative(1) {
		t.Fatalf("%+v", got)
	}
}

func hasEvent(events []store.Event, typ string) bool {
	for _, e := range events {
		if e.Type == typ {
			return true
		}
	}
	return false
}

func types(events []store.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

// putOpening simulates a crash during OpenChannel: the job is stored in
// state opening with the client's key, and the server goes down.
func (e *env) putOpening() string {
	e.t.Helper()
	ctx := context.Background()
	j, _, err := e.svc.CreateJob(ctx, "cube", "")
	if err != nil {
		e.t.Fatal(err)
	}
	j.State = job.StateOpening
	j.CommitmentKey = e.pub
	if _, err := e.st.SaveJob(ctx, j); err != nil {
		e.t.Fatal(err)
	}
	e.stop()
	return j.ID
}

func TestRecoveryOfInterruptedOpenThatLanded(t *testing.T) {
	e := newEnv(t)
	id := e.putOpening()
	channel, _ := chain.EncodeContractID([32]byte{7})
	e.fake.Register(channel, e.key())
	e.fake.Recover = map[string]service.OpenResult{id: {ChannelID: channel, Funder: "GF", Recipient: "GR", RefundWaitingPeriod: 120}}
	e.start()
	j := e.get(id)
	if j.State != job.StateReady || j.ChannelID != channel {
		t.Fatalf("not recovered: %s %s", j.State, j.ChannelID)
	}
	e.payNext(j)
	e.waitFor(id, "printed after recovered open", func(j *job.Job) bool { return j.PrintedLayers == 1 })
}

func TestRecoveryOfInterruptedOpenThatDidNotLand(t *testing.T) {
	e := newEnv(t)
	id := e.putOpening()
	e.start()
	j := e.get(id)
	if j.State != job.StateNew || j.LastError == "" {
		t.Fatalf("state %s err %q", j.State, j.LastError)
	}
	if _, err := e.svc.OpenChannel(context.Background(), id, e.key()); err != nil {
		t.Fatalf("reopen: %v", err)
	}
}

func TestConcurrentOpenDeploysOnce(t *testing.T) {
	e := newEnv(t)
	e.fake.OpenDelay = 100 * time.Millisecond
	j, _, _ := e.svc.CreateJob(context.Background(), "cube", "")
	type res struct {
		j   *job.Job
		err error
	}
	out := make(chan res, 2)
	for range 2 {
		go func() {
			got, err := e.svc.OpenChannel(context.Background(), j.ID, e.key())
			out <- res{got, err}
		}()
	}
	states := map[job.State]int{}
	for range 2 {
		r := <-out
		if r.err != nil {
			t.Fatal(r.err)
		}
		states[r.j.State]++
	}
	if states[job.StateReady] != 1 || states[job.StateOpening] != 1 {
		t.Fatalf("states %v", states)
	}
	e.waitFor(j.ID, "ready", func(j *job.Job) bool { return j.State == job.StateReady })
}

func TestConcurrentPaymentsAcceptOnlyOne(t *testing.T) {
	e := newEnv(t)
	j := e.openJob()
	amount := j.Cumulative(1)
	sig := e.sign(j, amount)
	errs := make(chan error, 10)
	replays := make(chan bool, 10)
	for range 10 {
		go func() {
			_, replay, err := e.svc.Pay(context.Background(), j.ID, amount, sig)
			errs <- err
			replays <- replay
		}()
	}
	fresh := 0
	for range 10 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if !<-replays {
			fresh++
		}
	}
	if fresh != 1 || e.get(j.ID).PaidLayers != 1 {
		t.Fatalf("fresh %d paid %d", fresh, e.get(j.ID).PaidLayers)
	}
}

// stopMidLayer pays two layers on a slow printer and stops while layer 2 is
// printing. It returns the job right after the stop request.
func stopMidLayer(t *testing.T, e *env, stop func(j *job.Job)) *job.Job {
	t.Helper()
	j := e.openJob()
	e.payNext(j)
	e.waitFor(j.ID, "layer 1 printed", func(j *job.Job) bool { return j.PrintedLayers == 1 })
	e.payNext(j)
	e.waitFor(j.ID, "layer 2 printing", func(j *job.Job) bool { return j.State == job.StatePrinting && j.PaidLayers == 2 })
	stop(j)
	return e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
}

func TestStopMidLayerChargesOnlyPrintedLayers(t *testing.T) {
	e := newEnvLayer(t, 400*time.Millisecond)
	j := stopMidLayer(t, e, func(j *job.Job) {
		if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
			t.Fatal(err)
		}
	})
	closes := e.fake.ClosesCopy()
	if j.PrintedLayers != 1 || j.LastAmount != j.Cumulative(2) {
		t.Fatalf("printed %d signed %d", j.PrintedLayers, j.LastAmount)
	}
	// The fake chain verifies the signature, so this also proves the close
	// used the layer-1 signature with the layer-1 amount.
	if len(closes) != 1 || closes[0].Amount != j.Cumulative(1) {
		t.Fatalf("closes %+v, want one close for %d", closes, j.Cumulative(1))
	}
	if j.Charged() != j.Cumulative(1) || j.Refund() != j.Total()-j.Cumulative(1) {
		t.Fatalf("charged %d refund %d", j.Charged(), j.Refund())
	}
}

func TestPayerCloseStartMidLayerUsesLatestSignature(t *testing.T) {
	e := newEnvLayer(t, 400*time.Millisecond)
	j := stopMidLayer(t, e, func(j *job.Job) {
		cur := e.get(j.ID)
		if err := e.svc.OnPayerCloseStart(context.Background(), cur.ChannelID, 100, 220, "tx"); err != nil {
			t.Fatal(err)
		}
	})
	closes := e.fake.ClosesCopy()
	if len(closes) != 1 || closes[0].Amount != j.Cumulative(2) || j.Charged() != j.Cumulative(2) {
		t.Fatalf("closes %+v charged %d, want %d", closes, j.Charged(), j.Cumulative(2))
	}
}

func TestStopDuringFirstLayerChargesIt(t *testing.T) {
	e := newEnvLayer(t, 400*time.Millisecond)
	j := e.openJob()
	e.payNext(j)
	e.waitFor(j.ID, "layer 1 printing", func(j *job.Job) bool { return j.State == job.StatePrinting })
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	closes := e.fake.ClosesCopy()
	if j.PrintedLayers != 0 || len(closes) != 1 || closes[0].Amount != j.Cumulative(1) {
		t.Fatalf("printed %d closes %+v", j.PrintedLayers, closes)
	}
}

// openWalletJob runs the wallet flow: prepare, "sign" in the fake wallet,
// submit.
func (e *env) openWalletJob(payer string) *job.Job {
	e.t.Helper()
	ctx := context.Background()
	j, _, err := e.svc.CreateJob(ctx, "cube", "")
	if err != nil {
		e.t.Fatal(err)
	}
	j, err = e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), payer)
	if err != nil {
		e.t.Fatal(err)
	}
	if j.State != job.StateSigning || j.PendingTx == "" || j.ChannelID != "" {
		e.t.Fatalf("after prepare: state %s pending %q channel %q", j.State, j.PendingTx, j.ChannelID)
	}
	j, err = e.svc.SubmitWalletOpen(ctx, j.ID, fakechain.SignFake(j.PendingTx))
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func TestWalletOpenThenPayAndStop(t *testing.T) {
	e := newEnv(t)
	j := e.openWalletJob("GPAYER")
	if j.State != job.StateReady || j.Funder != "GPAYER" || j.ChannelID == "" || j.PendingTx != "" {
		t.Fatalf("after submit: %+v", j)
	}
	if fs, _ := e.st.FunderSecret(context.Background(), j.ID); fs != "" {
		t.Fatal("a wallet job must not store a payer secret")
	}
	e.payNext(j)
	e.waitFor(j.ID, "printed", func(j *job.Job) bool { return j.PrintedLayers == 1 })
	if _, err := e.svc.Stop(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	j = e.waitFor(j.ID, "closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if closes := e.fake.ClosesCopy(); len(closes) != 1 || closes[0].Amount != j.Cumulative(1) {
		t.Fatalf("closes %+v", closes)
	}
}

func TestWalletSubmitRejectsOtherTransaction(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	j, _, _ := e.svc.CreateJob(ctx, "cube", "")
	j, err := e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), "GPAYER")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SubmitWalletOpen(ctx, j.ID, "signed:something-else"); !errors.Is(err, chain.ErrBadSignedTx) {
		t.Fatalf("got %v, want ErrBadSignedTx", err)
	}
	// Back to waiting for a signature, so the right transaction still works.
	if got := e.get(j.ID); got.State != job.StateSigning || got.LastError == "" {
		t.Fatalf("after bad submit: state %s err %q", got.State, got.LastError)
	}
	if j, err = e.svc.SubmitWalletOpen(ctx, j.ID, fakechain.SignFake(j.PendingTx)); err != nil || j.State != job.StateReady {
		t.Fatalf("good submit: %v %v", err, j)
	}
	// Submitting again is a no-op.
	if again, err := e.svc.SubmitWalletOpen(ctx, j.ID, fakechain.SignFake("x")); err != nil || again.ChannelID != j.ChannelID {
		t.Fatalf("resubmit: %v", err)
	}
}

func TestWalletPrepareRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	j, _, _ := e.svc.CreateJob(ctx, "cube", "")
	if _, err := e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), "GUNFUNDED"); !errors.Is(err, chain.ErrAccountNotFound) {
		t.Fatalf("unfunded payer: %v", err)
	}
	first, err := e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), "GPAYER")
	if err != nil {
		t.Fatal(err)
	}
	// Preparing again (e.g. the transaction expired) replaces it.
	second, err := e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), "GPAYER")
	if err != nil || second.PendingTxHash == first.PendingTxHash {
		t.Fatalf("re-prepare: %v", err)
	}
	var other [32]byte
	other[0] = 1
	if _, err := e.svc.PrepareWalletOpen(ctx, j.ID, other, "GPAYER"); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("other key: %v", err)
	}
	// Stopping while waiting for the signature closes without a channel.
	if j, err = e.svc.Stop(ctx, j.ID); err != nil || j.State != job.StateClosed || j.PendingTx != "" {
		t.Fatalf("stop: %v %+v", err, j)
	}
	if _, err := e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), "GPAYER"); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("prepare after close: %v", err)
	}
}

func TestWalletSubmitFailureThatLandedIsRecovered(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	j, _, _ := e.svc.CreateJob(ctx, "cube", "")
	j, err := e.svc.PrepareWalletOpen(ctx, j.ID, e.key(), "GPAYER")
	if err != nil {
		t.Fatal(err)
	}
	// The send times out, but the deploy landed: recovery must adopt it.
	e.fake.FailSubmit = errors.New("wait for tx: timeout")
	e.fake.Register(j.PendingChannel, e.key())
	e.fake.Recover = map[string]service.OpenResult{j.ID: {ChannelID: j.PendingChannel, Funder: "GPAYER", Recipient: "GFAKERECIPIENT", RefundWaitingPeriod: 120}}
	j, err = e.svc.SubmitWalletOpen(ctx, j.ID, fakechain.SignFake(j.PendingTx))
	if err != nil || j.State != job.StateReady || j.ChannelID == "" {
		t.Fatalf("recovered submit: %v %+v", err, j)
	}
}

func TestAbandonedNewJobsAreDeleted(t *testing.T) {
	cfg := testCfg
	// The fresh job below must stay younger than the TTL until the prune runs,
	// even on a slow CI runner with -race, so the margin is generous.
	cfg.NewJobTTL = time.Second
	e := newEnv(t)
	e.stop()
	e.cfg = &cfg
	e.start()
	ctx := context.Background()

	old, _, err := e.svc.CreateJob(ctx, "cube", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	opened := e.openJob()
	stopped, _, err := e.svc.CreateJob(ctx, "cube", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Stop(ctx, stopped.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(cfg.NewJobTTL + 50*time.Millisecond)
	fresh, _, err := e.svc.CreateJob(ctx, "cube", "")
	if err != nil {
		t.Fatal(err)
	}

	if err := e.svc.PruneNewJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Get(ctx, old.ID); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("abandoned new job: err %v, want not found", err)
	}
	if evs, err := e.svc.Events(ctx, old.ID, 0); err != nil || len(evs) != 0 {
		t.Fatalf("abandoned job events: %d, %v", len(evs), err)
	}
	for name, id := range map[string]string{"opened": opened.ID, "stopped": stopped.ID, "fresh": fresh.ID} {
		if _, err := e.svc.Get(ctx, id); err != nil {
			t.Fatalf("%s job %s should stay: %v", name, id, err)
		}
	}
	// The deleted job's idempotency key is free again.
	again, created, err := e.svc.CreateJob(ctx, "cube", "key-1")
	if err != nil || !created || again.ID == old.ID {
		t.Fatalf("reuse key: created=%v id=%s err=%v", created, again.ID, err)
	}

	// A restart deletes what went stale while the server was down.
	e.stop()
	time.Sleep(cfg.NewJobTTL + 50*time.Millisecond)
	e.start()
	if _, err := e.svc.Get(ctx, fresh.ID); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("after restart: err %v, want not found", err)
	}
	if _, err := e.svc.Get(ctx, opened.ID); err != nil {
		t.Fatalf("opened job after restart: %v", err)
	}
}
