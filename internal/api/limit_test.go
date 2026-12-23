package api_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/api"
	"github.com/grigoscope/payprint/internal/service"
)

// New jobs are limited per client; reads and payments are not.
func TestNewJobsAreLimitedPerClient(t *testing.T) {
	h := newHarnessWith(t, service.Config{PauseAfter: time.Second, StopAfter: 2 * time.Second, CloseRetry: 5 * time.Millisecond},
		&api.Limit{PerHour: 3, ClientHeader: "X-Forwarded-For"})
	var id string
	for i := range 3 {
		code, body := h.do("POST", "/jobs", map[string]string{"model": "cube"}, "X-Forwarded-For", "203.0.113.7")
		if code != 201 {
			t.Fatalf("job %d: %d %v", i+1, code, body)
		}
		id, _ = body["id"].(string)
	}
	code, body := h.do("POST", "/jobs", map[string]string{"model": "cube"}, "X-Forwarded-For", "203.0.113.7")
	if code != 429 || body["code"] != "rate_limited" {
		t.Fatalf("4th job from the same client: %d %v", code, body)
	}
	// The address is the last X-Forwarded-For entry (the proxy's), so a
	// client cannot pick a fresh one by sending its own header.
	code, _ = h.do("POST", "/jobs", map[string]string{"model": "cube"}, "X-Forwarded-For", "198.51.100.1, 203.0.113.7")
	if code != 429 {
		t.Fatalf("spoofed first X-Forwarded-For entry got through: %d", code)
	}
	if code, body := h.do("POST", "/jobs", map[string]string{"model": "cube"}, "X-Forwarded-For", "203.0.113.8"); code != 201 {
		t.Fatalf("another client: %d %v", code, body)
	}
	if code, _ := h.do("GET", "/jobs/"+id, nil, "X-Forwarded-For", "203.0.113.7"); code != 200 {
		t.Fatalf("read limited: %d", code)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	if code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": hex.EncodeToString(pub)}, "X-Forwarded-For", "203.0.113.7"); code != 200 && code != 201 {
		t.Fatalf("opening an existing job is not limited: %d %v", code, body)
	}
}

// With MaxOpen jobs in progress, opening another one is refused with 503
// until one closes.
func TestOpenRefusedWhenServerIsFull(t *testing.T) {
	h := newHarnessWith(t, service.Config{PauseAfter: time.Hour, StopAfter: 2 * time.Hour, CloseRetry: 5 * time.Millisecond, MaxOpen: 2}, nil)
	open := func() (string, int, map[string]any) {
		t.Helper()
		_, job := h.do("POST", "/jobs", map[string]string{"model": "cube"})
		id, _ := job["id"].(string)
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": hex.EncodeToString(pub)})
		return id, code, body
	}
	first, code, _ := open()
	if code >= 300 {
		t.Fatalf("first open: %d", code)
	}
	if _, code, _ := open(); code >= 300 {
		t.Fatalf("second open: %d", code)
	}
	third, code, body := open()
	if code != 503 || body["code"] != "server_full" {
		t.Fatalf("third open: %d %v", code, body)
	}
	if code, body := h.do("POST", "/jobs/"+first+"/stop", nil); code >= 300 {
		t.Fatalf("stop: %d %v", code, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, j := h.do("GET", "/jobs/"+first, nil)
		if j["state"] == "closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first job not closed: %v", j["state"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	if code, body := h.do("POST", "/jobs/"+third+"/channel", map[string]string{"commitment_key": hex.EncodeToString(pub)}); code >= 300 {
		t.Fatalf("third job after one closed: %d %v", code, body)
	}
}
