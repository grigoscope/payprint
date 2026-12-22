// Package moonrakertest is a fake Moonraker server for tests: it records
// every G-code script in order and can be slowed down or made to fail.
package moonrakertest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// Fake is a Moonraker stand-in. Use New, then URL.
type Fake struct {
	*httptest.Server
	mu      sync.Mutex
	scripts []string
	// PerLine is how long each G-code line "takes".
	PerLine time.Duration
	// Fail, when set, makes /printer/gcode/script return this Klipper error.
	Fail string
	// State is what /printer/info reports; default "ready".
	State  string
	APIKey string // if set, requests must carry it
}

// New starts a fake.
func New() *Fake {
	f := &Fake{State: "ready"}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	key, state, fail, per := f.APIKey, f.State, f.Fail, f.PerLine
	f.mu.Unlock()
	if key != "" && r.Header.Get("X-Api-Key") != key {
		http.Error(w, `{"error":{"code":401,"message":"Unauthorized"}}`, http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/printer/info":
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"state": state, "state_message": "Printer is " + state}})
	case "/printer/gcode/script":
		var req struct{ Script string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if fail != "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 400, "message": fail}})
			return
		}
		time.Sleep(per * time.Duration(strings.Count(req.Script, "\n")+1))
		f.mu.Lock()
		f.scripts = append(f.scripts, req.Script)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "ok"})
	default:
		http.NotFound(w, r)
	}
}

// Scripts returns the scripts run so far, in order.
func (f *Fake) Scripts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.scripts...)
}

// Set changes the fake's behaviour under its lock.
func (f *Fake) Set(fn func(f *Fake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}
