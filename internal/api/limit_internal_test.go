package api

import (
	"net/http/httptest"
	"testing"
	"time"
)

// The bucket allows a burst of PerHour, then refills at PerHour per hour.
func TestLimitRefills(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := &Limit{PerHour: 6, now: func() time.Time { return now }}
	for i := range 6 {
		if ok, _ := l.allow("a"); !ok {
			t.Fatalf("request %d refused", i+1)
		}
	}
	ok, retry := l.allow("a")
	if ok || retry <= 9*time.Minute || retry > 10*time.Minute {
		t.Fatalf("7th: ok=%v retry=%s, want a refusal and ~10 min", ok, retry)
	}
	now = now.Add(10 * time.Minute)
	if ok, _ := l.allow("a"); !ok {
		t.Fatal("not refilled after 10 min")
	}
	if ok, _ := l.allow("a"); ok {
		t.Fatal("refilled more than one token in 10 min")
	}
	now = now.Add(24 * time.Hour)
	for i := range 6 {
		if ok, _ := l.allow("a"); !ok {
			t.Fatalf("after a day, request %d refused: the bucket must hold %d", i+1, l.PerHour)
		}
	}
	if ok, _ := l.allow("a"); ok {
		t.Fatal("bucket held more than PerHour")
	}
}

// The client address comes from the configured header, else the connection.
func TestLimitClientAddress(t *testing.T) {
	r := httptest.NewRequest("POST", "/jobs", nil)
	r.RemoteAddr = "10.0.0.5:4242"
	r.Header.Set("X-Real-IP", "203.0.113.9")
	r.Header.Set("X-Forwarded-For", "198.51.100.1, 100.64.0.7")
	for header, want := range map[string]string{"": "10.0.0.5", "X-Real-IP": "203.0.113.9", "X-Forwarded-For": "100.64.0.7", "X-Missing": "10.0.0.5"} {
		if got := (&Limit{ClientHeader: header}).client(r); got != want {
			t.Errorf("header %q: client %s, want %s", header, got, want)
		}
	}
}
