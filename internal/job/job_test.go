package job

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestBuildLayersPricesAreIntegerAndCumulative(t *testing.T) {
	for _, m := range Models {
		layers, err := BuildLayers(m)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for i, l := range layers {
			if l.Index != i+1 || l.Price <= 0 {
				t.Fatalf("%s layer %d: %+v", m, i, l)
			}
			sum += l.Price
			if l.Cumulative != sum {
				t.Fatalf("%s layer %d cumulative %d, want %d", m, l.Index, l.Cumulative, sum)
			}
		}
	}
	cube, _ := BuildLayers("cube")
	if len(cube) != 20 || cube[0].Price != 1_800_000 || cube[19].Cumulative != 36_000_000 {
		t.Fatalf("cube pricing changed: %d layers, first %d, total %d", len(cube), cube[0].Price, cube[19].Cumulative)
	}
	if _, err := BuildLayers("teapot"); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("got %v", err)
	}
}

func okVerify([]byte, string, int64, []byte) error  { return nil }
func badVerify([]byte, string, int64, []byte) error { return errors.New("nope") }

func readyJob(t *testing.T) *Job {
	t.Helper()
	j, err := New("j1", "cube", time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	j.State = StateReady
	j.ChannelID = "C..."
	return j
}

func TestCheckPaymentRules(t *testing.T) {
	sig := make([]byte, 64)
	j := readyJob(t)
	if _, err := j.CheckPayment(j.Cumulative(1), sig, badVerify); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("bad sig: %v", err)
	}
	if _, err := j.CheckPayment(j.Cumulative(2), sig, okVerify); !errors.Is(err, ErrWrongAmount) {
		t.Fatalf("skip: %v", err)
	}
	if _, err := j.CheckPayment(j.Total()+1, sig, okVerify); !errors.Is(err, ErrExceedsDeposit) {
		t.Fatalf("deposit: %v", err)
	}
	if replay, err := j.CheckPayment(j.Cumulative(1), sig, okVerify); err != nil || replay {
		t.Fatalf("valid: %v %v", replay, err)
	}
	j.ApplyPayment(j.Cumulative(1), sig, time.Unix(1, 0))
	if j.State != StatePrinting || j.PaidLayers != 1 || !j.CanPrintLayer(1) || j.CanPrintLayer(2) {
		t.Fatalf("after apply: %+v", j)
	}
	if replay, err := j.CheckPayment(j.Cumulative(1), sig, badVerify); err != nil || !replay {
		t.Fatalf("replay: %v %v", replay, err)
	}
	other := make([]byte, 64)
	other[0] = 1
	if _, err := j.CheckPayment(j.Cumulative(1), other, okVerify); !errors.Is(err, ErrNotIncreasing) {
		t.Fatalf("same amount: %v", err)
	}
	j.State = StateClosing
	if _, err := j.CheckPayment(j.Cumulative(2), sig, okVerify); !errors.Is(err, ErrNotAcceptingPayments) {
		t.Fatalf("closing: %v", err)
	}
}

func TestCanPrintLayerNeedsSignature(t *testing.T) {
	j := readyJob(t)
	j.LastAmount = j.Total() // amount without a signature must not print
	if j.CanPrintLayer(1) {
		t.Fatal("printed without signature")
	}
}

func TestSettlement(t *testing.T) {
	j, _ := New("x", "cube", time.Now())
	j.State = StateReady
	sigs := [][]byte{bytes.Repeat([]byte{1}, 64), bytes.Repeat([]byte{2}, 64), bytes.Repeat([]byte{3}, 64)}
	for i, sig := range sigs {
		j.ApplyPayment(j.Cumulative(i+1), sig, time.Now())
	}
	cases := []struct {
		printed int
		reason  StopReason
		amount  int64
		sig     []byte
	}{
		{2, ReasonClientStop, j.Cumulative(2), sigs[1]}, // layer 3 aborted: not charged
		{3, ReasonClientStop, j.Cumulative(3), sigs[2]}, // all signed layers printed
		{0, ReasonClientStop, j.Cumulative(3), sigs[2]}, // nothing printed: latest, deposit back at once
		{1, ReasonPayerClose, j.Cumulative(3), sigs[2]}, // payer acting against the operator: latest
		{1, ReasonPaymentTimeout, j.Cumulative(1), sigs[0]},
	}
	for _, c := range cases {
		j.PrintedLayers = c.printed
		amount, sig := j.Settlement(c.reason)
		if amount != c.amount || !bytes.Equal(sig, c.sig) {
			t.Errorf("printed %d %s: got %d, want %d", c.printed, c.reason, amount, c.amount)
		}
	}
	// A job stored before Sigs existed falls back to the latest signature.
	j.Sigs, j.PrintedLayers = nil, 1
	if amount, _ := j.Settlement(ReasonClientStop); amount != j.LastAmount {
		t.Errorf("legacy job: got %d, want %d", amount, j.LastAmount)
	}
}
