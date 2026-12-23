package api_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/api"
	"github.com/grigoscope/payprint/internal/chain"
	"github.com/grigoscope/payprint/internal/fakechain"
	"github.com/grigoscope/payprint/internal/gcode"
	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/service"
	"github.com/grigoscope/payprint/internal/store"
)

type harness struct {
	t    *testing.T
	srv  *httptest.Server
	fake *fakechain.Chain
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, service.Config{PauseAfter: time.Second, StopAfter: 2 * time.Second, CloseRetry: 5 * time.Millisecond}, nil)
}

// newHarnessWith is newHarness with a chosen service config and request limit.
func newHarnessWith(t *testing.T, cfg service.Config, limit *api.Limit) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	fake := fakechain.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := service.New(st, fake, &printer.Simulator{LayerTime: 5 * time.Millisecond}, cfg, log)
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := api.New(svc, api.Info{Network: "testnet", Printer: "simulator", Explorer: "https://stellar.expert/explorer/testnet"}, nil, log)
	h.SetLimit(limit)
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		svc.Shutdown()
		st.Close()
	})
	return &harness{t: t, srv: srv, fake: fake}
}

func (h *harness) do(method, path string, body any, headers ...string) (int, map[string]any) {
	h.t.Helper()
	var r io.Reader
	if s, ok := body.(string); ok {
		r = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, r)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func num(v any) int64 { f, _ := v.(float64); return int64(f) }

func TestHTTPFlow(t *testing.T) {
	h := newHarness(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)

	code, body := h.do("GET", "/health", nil)
	if code != 200 || body["status"] != "ok" {
		t.Fatalf("health %d %v", code, body)
	}

	code, j := h.do("POST", "/jobs", map[string]string{"model": "cube"}, "Idempotency-Key", "abc")
	if code != 201 || num(j["layer_count"]) != 20 || num(j["deposit"]) != 36_000_000 {
		t.Fatalf("create %d %v", code, j)
	}
	id := j["id"].(string)
	if code, again := h.do("POST", "/jobs", map[string]string{"model": "cube"}, "Idempotency-Key", "abc"); code != 200 || again["id"] != id {
		t.Fatalf("idempotent create %d %v", code, again)
	}

	code, j = h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": hex.EncodeToString(pub)})
	if code != 200 || j["state"] != "ready" || j["channel_id"] == "" {
		t.Fatalf("channel %d %v", code, j)
	}
	channel := j["channel_id"].(string)
	links := j["links"].(map[string]any)
	if !strings.HasSuffix(links["channel"].(string), channel) {
		t.Fatalf("links %v", links)
	}

	pay := func(amount int64, signAmount int64) (int, map[string]any) {
		sig, _ := chain.SignCommitment(priv, h.fake.NetworkID, channel, signAmount)
		return h.do("POST", "/jobs/"+id+"/pay", map[string]any{"amount": amount, "signature": hex.EncodeToString(sig)})
	}
	first := num(j["next_amount"])
	code, r := pay(first, first)
	if code != 200 || r["replay"] != false {
		t.Fatalf("pay %d %v", code, r)
	}
	if code, r = pay(first, first); code != 200 || r["replay"] != true {
		t.Fatalf("replay %d %v", code, r)
	}
	second := first * 2
	if code, r = pay(second, second+1); code != 422 || r["code"] != "bad_signature" {
		t.Fatalf("bad sig %d %v", code, r)
	}
	if code, r = pay(first-1, first-1); code != 409 || r["code"] != "amount_not_increasing" {
		t.Fatalf("lower %d %v", code, r)
	}
	if code, r = pay(36_000_001, 36_000_001); code != 422 || r["code"] != "amount_exceeds_deposit" {
		t.Fatalf("deposit %d %v", code, r)
	}
	if code, r = h.do("POST", "/jobs/"+id+"/pay", `{"amount": 1.5, "signature": "00"}`); code != 400 || r["code"] != "bad_amount" {
		t.Fatalf("float %d %v", code, r)
	}
	if code, r = pay(second, second); code != 200 {
		t.Fatalf("pay 2 %d %v", code, r)
	}

	code, j = h.do("POST", "/jobs/"+id+"/stop", nil)
	if code != 202 && code != 200 {
		t.Fatalf("stop %d %v", code, j)
	}
	deadline := time.Now().Add(5 * time.Second)
	for j["state"] != "closed" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		_, j = h.do("GET", "/jobs/"+id, nil)
	}
	// Fair stop: 2 layers signed; if only layer 1 was printed when Stop came,
	// the close settles on layer 1. Otherwise (0 or 2 printed) on the latest.
	wantCharged := second
	if num(j["printed_layers"]) == 1 {
		wantCharged = first
	}
	if j["state"] != "closed" || j["reason"] != "client_stop" || num(j["paid"]) != second || num(j["charged"]) != wantCharged || num(j["remaining"]) != 36_000_000-wantCharged {
		t.Fatalf("final %v", j)
	}
	if code, _ := h.do("POST", "/jobs/"+id+"/stop", nil); code != 200 {
		t.Fatalf("stop again %d", code)
	}
}

func TestHTTPErrors(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		method, path string
		body         any
		code         int
		errCode      string
	}{
		{"GET", "/jobs/nope", nil, 404, "not_found"},
		{"POST", "/jobs", map[string]string{"model": "teapot"}, 400, "unknown_model"},
		{"POST", "/jobs", `{"model":`, 400, "bad_request"},
		{"POST", "/jobs", `{"model":"cube","extra":1}`, 400, "bad_request"},
		{"POST", "/jobs/nope/stop", nil, 404, "not_found"},
		{"POST", "/jobs/nope/channel", map[string]string{"commitment_key": strings.Repeat("ab", 32)}, 404, "not_found"},
	}
	for _, c := range cases {
		code, body := h.do(c.method, c.path, c.body)
		if code != c.code || body["code"] != c.errCode {
			t.Errorf("%s %s: %d %v, want %d %s", c.method, c.path, code, body, c.code, c.errCode)
		}
	}
	_, j := h.do("POST", "/jobs", map[string]string{"model": "vase"})
	id := j["id"].(string)
	if code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": "xyz"}); code != 400 || body["code"] != "bad_commitment_key" {
		t.Errorf("bad key: %d %v", code, body)
	}
	if code, body := h.do("POST", "/jobs/"+id+"/pay", map[string]any{"amount": 1, "signature": strings.Repeat("00", 64)}); code != 409 || body["code"] != "not_accepting_payments" {
		t.Errorf("pay before channel: %d %v", code, body)
	}
	h.fake.FailOpen = io.ErrUnexpectedEOF
	if code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": strings.Repeat("ab", 32)}); code != 502 || body["code"] != "chain_error" {
		t.Errorf("chain failure: %d %v", code, body)
	}
}

func TestSSEReplayAndResume(t *testing.T) {
	h := newHarness(t)
	_, j := h.do("POST", "/jobs", map[string]string{"model": "cube"})
	id := j["id"].(string)
	h.do("POST", "/jobs/"+id+"/stop", nil) // job_created, closed

	read := func(lastID string) []string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", h.srv.URL+"/jobs/"+id+"/events", nil)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("content type %q", ct)
		}
		var ids []string
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				ids = append(ids, strings.TrimPrefix(line, "id: "))
			}
			if line == ": live" {
				return ids
			}
		}
		return ids
	}
	all := read("")
	if len(all) != 2 || all[0] != "1" {
		t.Fatalf("replay ids %v", all)
	}
	if rest := read("1"); len(rest) != 1 || rest[0] != "2" {
		t.Fatalf("resume ids %v", rest)
	}
}

func TestModels(t *testing.T) {
	h := newHarness(t)
	code, body := h.do("GET", "/models", nil)
	models, _ := body["models"].([]any)
	if code != 200 || len(models) != 2 {
		t.Fatalf("%d %v", code, body)
	}
}

func TestHTTPConflicts(t *testing.T) {
	h := newHarness(t)
	code, j := h.do("POST", "/jobs", map[string]string{"model": "cube"}, "Idempotency-Key", "k1")
	if code != 201 {
		t.Fatalf("create: %d %v", code, j)
	}
	// Same key, different request: refused, not silently answered with the old job.
	if code, body := h.do("POST", "/jobs", map[string]string{"model": "vase"}, "Idempotency-Key", "k1"); code != 409 || body["code"] != "conflict" {
		t.Errorf("idempotency key reuse: %d %v", code, body)
	}
	id := j["id"].(string)
	if code, _ := h.do("POST", "/jobs/"+id+"/stop", nil); code != 200 {
		t.Fatalf("stop: %d", code)
	}
	code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": strings.Repeat("ab", 32)})
	if code != 409 || body["code"] != "conflict" || !strings.Contains(body["error"].(string), "closed") {
		t.Errorf("channel on closed job: %d %v", code, body)
	}
}

func TestHTTPWalletOpen(t *testing.T) {
	h := newHarness(t)
	_, j := h.do("POST", "/jobs", map[string]string{"model": "cube"})
	id := j["id"].(string)
	key := strings.Repeat("ab", 32)
	if code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": key, "payer": "not-an-address"}); code != 400 || body["code"] != "bad_payer" {
		t.Errorf("bad payer: %d %v", code, body)
	}
	payer := "GAAZI4TCR3TY5OJHCTJC2A4QSY6CJWJH5IAJTGKIN2ER7LBNVKOCCWN7"
	code, body := h.do("POST", "/jobs/"+id+"/channel", map[string]string{"commitment_key": key, "payer": payer})
	if code != 200 || body["state"] != "awaiting_signature" {
		t.Fatalf("prepare: %d %v", code, body)
	}
	wtx, _ := body["wallet_tx"].(map[string]any)
	if wtx == nil || wtx["xdr"] == "" || wtx["hash"] == "" {
		t.Fatalf("no wallet_tx: %v", body)
	}
	if code, body := h.do("POST", "/jobs/"+id+"/channel/submit", map[string]string{"signed_tx": "signed:wrong"}); code != 422 || body["code"] != "bad_signed_tx" {
		t.Errorf("wrong tx: %d %v", code, body)
	}
	code, body = h.do("POST", "/jobs/"+id+"/channel/submit", map[string]string{"signed_tx": fakechain.SignFake(wtx["xdr"].(string))})
	if code != 200 || body["state"] != "ready" || body["funder"] != payer || body["wallet_tx"] != nil {
		t.Fatalf("submit: %d %v", code, body)
	}
}

func TestHTTPGCodeUpload(t *testing.T) {
	h := newHarness(t)
	src := gcodetest.Write(gcodetest.Default())
	code, j := h.do("POST", "/jobs/gcode?name=hex-cup.gcode", src, "Content-Type", "text/x-gcode", "Idempotency-Key", "up-1")
	if code != http.StatusCreated || j["model"] != "gcode" || j["file"] != "hex-cup.gcode" || num(j["layer_count"]) != 30 {
		t.Fatalf("%d %v", code, j)
	}
	layers := j["layers"].([]any)
	first := layers[0].(map[string]any)
	if first["gcode"] == nil || num(first["filament_um"]) == 0 || first["shape"].(map[string]any)["kind"] != "path" {
		t.Fatalf("layer 1: %v", first)
	}
	if code, again := h.do("POST", "/jobs/gcode?name=hex-cup.gcode", src, "Idempotency-Key", "up-1"); code != http.StatusOK || again["id"] != j["id"] {
		t.Fatalf("repeat upload: %d %v", code, again)
	}

	resp, err := http.Get(h.srv.URL + "/jobs/" + j["id"].(string) + "/preview")
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Unit   float64     `json:"unit_mm"`
		Layers [][][]int32 `json:"layers"`
	}
	err = json.NewDecoder(resp.Body).Decode(&p)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || p.Unit != 0.1 || len(p.Layers) != 30 {
		t.Fatalf("preview %d %v: %d layers", resp.StatusCode, err, len(p.Layers))
	}

	if code, body := h.do("POST", "/jobs/gcode", "G28\nG1 X10 Y10\n"); code != http.StatusBadRequest || body["code"] != "bad_gcode" {
		t.Fatalf("no extrusion: %d %v", code, body)
	}
	if code, body := h.do("POST", "/jobs/gcode", strings.Repeat(";", gcode.MaxBytes+1)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d %v", code, body)
	}
	_, cube := h.do("POST", "/jobs", map[string]string{"model": "cube"})
	if code, _ := h.do("GET", "/jobs/"+cube["id"].(string)+"/preview", nil); code != http.StatusNotFound {
		t.Fatalf("preview of a built-in model: %d", code)
	}
	if _, health := h.do("GET", "/health", nil); num(health["info"].(map[string]any)["max_gcode_bytes"]) != gcode.MaxBytes {
		t.Fatalf("health: %v", health)
	}
}
