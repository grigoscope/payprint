package agent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/grigoscope/payprint/internal/bambu"
)

//go:embed ui.html
var uiHTML string

// Config is the agent's saved setup. It stays on this computer: the access
// code is used only on the local network, the token only with the server.
type Config struct {
	Server string `json:"server"`
	Token  string `json:"token"`
	// Mode is "sim" (no printer) or "bambu".
	Mode        string `json:"mode"`
	Host        string `json:"host"`
	Serial      string `json:"serial"`
	AccessCode  string `json:"access_code"`
	Model       string `json:"model"`
	StartMethod string `json:"start_method"`
	ProjectURL  string `json:"project_url"`
	GCodePath   string `json:"gcode_path"`
	AMSSlot     int    `json:"ams_slot"`
}

// ConfigPath is where the config is saved.
func ConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "PayPrintAgent", "config.json"), nil
}

// DefaultServer is the server a fresh install connects to; set at build
// time with -ldflags "-X github.com/grigoscope/payprint/internal/agent.DefaultServer=https://...".
var DefaultServer = ""

// LoadConfig reads the saved config, or returns defaults.
func LoadConfig(path string) Config {
	c := Config{Server: DefaultServer, Mode: "sim", Model: "H2S", StartMethod: bambu.StartProject}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c
}

func saveConfig(path string, c Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(path, b, 0o600)
}

// App is the running agent with its local operator page.
type App struct {
	ConfigFile string
	uiToken    string

	mu     sync.Mutex
	cfg    Config
	agent  *Agent
	bambu  *bambu.Printer
	cancel context.CancelFunc
	logs   []string
}

// NewApp loads the config and starts the agent if it is complete.
func NewApp(configFile string) *App {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	a := &App{ConfigFile: configFile, uiToken: hex.EncodeToString(b), cfg: LoadConfig(configFile)}
	a.restart()
	return a
}

// Logf adds a line to the operator's log and prints it.
func (a *App) Logf(format string, args ...any) {
	line := time.Now().Format("15:04:05") + "  " + fmt.Sprintf(format, args...)
	fmt.Println(line)
	a.mu.Lock()
	a.logs = append(a.logs, line)
	if len(a.logs) > 300 {
		a.logs = a.logs[len(a.logs)-300:]
	}
	a.mu.Unlock()
}

func (a *App) driver(c Config) (Driver, *bambu.Printer) {
	if c.Mode != "bambu" {
		return &Sim{LayerTime: 4 * time.Second}, nil
	}
	p := &bambu.Printer{Host: c.Host, Serial: c.Serial, AccessCode: c.AccessCode, Model: c.Model,
		StartMethod: c.StartMethod, ProjectURL: c.ProjectURL, GCodePath: c.GCodePath, AMSSlot: c.AMSSlot, Log: a.Logf}
	return p, p
}

// restart (re)starts the agent with the current config.
func (a *App) restart() {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	c := a.cfg
	a.agent, a.bambu, a.cancel = nil, nil, nil
	if c.Server == "" || c.Token == "" || (c.Mode == "bambu" && (c.Host == "" || c.Serial == "" || c.AccessCode == "")) {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	d, bp := a.driver(c)
	ag := &Agent{Server: c.Server, Token: c.Token, Driver: d, Log: a.Logf}
	a.agent, a.bambu, a.cancel = ag, bp, cancel
	a.mu.Unlock()
	if bp != nil {
		bp.Connect(ctx)
	}
	a.Logf("agent started: %s, server %s", d.Name(), c.Server)
	go ag.Run(ctx)
}

// Handler serves the operator page on localhost. Requests must come to the
// address it listens on, and changes need the page's per-run token, so
// another web page cannot drive the agent.
func (a *App) Handler(listenAddr string) http.Handler {
	mux := http.NewServeMux()
	page := strings.Replace(uiHTML, "{{UI_TOKEN}}", a.uiToken, 1)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		_, _ = w.Write([]byte(page))
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { a.writeState(w) })
	mux.HandleFunc("POST /api/config", a.guard(a.saveConfig))
	mux.HandleFunc("POST /api/test", a.guard(a.test))
	mux.HandleFunc("POST /api/jobs/{id}/{action}", a.guard(a.jobAction))
	host := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, port, _ := net.SplitHostPort(listenAddr)
			if r.Host != "127.0.0.1:"+port && r.Host != "localhost:"+port {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	return host(mux)
}

func (a *App) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Agent-UI")), []byte(a.uiToken)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

type uiState struct {
	Config  Config   `json:"config"`
	HasCode bool     `json:"has_code"`
	Running bool     `json:"running"`
	Agent   *State   `json:"agent,omitempty"`
	Logs    []string `json:"logs"`
}

func (a *App) writeState(w http.ResponseWriter) {
	a.mu.Lock()
	c := a.cfg
	ag := a.agent
	logs := append([]string{}, a.logs...)
	a.mu.Unlock()
	s := uiState{Config: c, HasCode: c.AccessCode != "", Running: ag != nil, Logs: logs}
	s.Config.AccessCode = "" // never sent back to the page
	if c.Token != "" {
		s.Config.Token = "••••" + c.Token[max(0, len(c.Token)-4):]
	}
	if ag != nil {
		st := ag.Snapshot()
		s.Agent = &st
	}
	writeJSON(w, http.StatusOK, s)
}

func (a *App) saveConfig(w http.ResponseWriter, r *http.Request) {
	var in Config
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	a.mu.Lock()
	in = normalize(in, a.cfg)
	if in.Server != "" && !strings.HasPrefix(in.Server, "https://") && !strings.HasPrefix(in.Server, "http://") {
		a.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the server address must start with https://"})
		return
	}
	a.cfg = in
	a.mu.Unlock()
	if err := saveConfig(a.ConfigFile, in); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.Logf("settings saved")
	a.restart()
	a.writeState(w)
}

// normalize cleans up settings from the page; empty secrets keep the old ones.
func normalize(in, old Config) Config {
	in.Server = strings.TrimRight(strings.TrimSpace(in.Server), "/")
	in.Token = strings.TrimSpace(in.Token)
	if in.Token == "" || strings.HasPrefix(in.Token, "••••") {
		in.Token = old.Token
	}
	if in.AccessCode == "" {
		in.AccessCode = old.AccessCode
	}
	in.Host, in.Serial, in.AccessCode = strings.TrimSpace(in.Host), strings.TrimSpace(in.Serial), strings.TrimSpace(in.AccessCode)
	if in.Mode != "bambu" {
		in.Mode = "sim"
	}
	if in.StartMethod != bambu.StartGCode {
		in.StartMethod = bambu.StartProject
	}
	if in.AMSSlot < 0 || in.AMSSlot > 16 {
		in.AMSSlot = 0
	}
	return in
}

func (a *App) test(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	c := a.cfg
	a.mu.Unlock()
	// Test what is in the form now, saved or not.
	var in Config
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&in); err == nil {
		c = normalize(in, c)
	}
	if c.Mode != "bambu" {
		writeJSON(w, http.StatusOK, map[string]string{"result": "simulated printer: nothing to test"})
		return
	}
	_, p := a.driver(c)
	msg, err := p.Check(r.Context())
	if err != nil {
		a.Logf("printer test failed (IP %s, serial %s): %v", c.Host, c.Serial, err)
		writeJSON(w, http.StatusOK, map[string]string{"error": err.Error()})
		return
	}
	a.Logf("printer test (serial %s): %s", c.Serial, msg)
	writeJSON(w, http.StatusOK, map[string]string{"result": msg})
}

func (a *App) jobAction(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	ag := a.agent
	a.mu.Unlock()
	if ag == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the agent is not connected; save the settings first"})
		return
	}
	id := r.PathValue("id")
	var err error
	switch r.PathValue("action") {
	case "accept":
		err = ag.Decide(r.Context(), id, true)
	case "decline":
		err = ag.Decide(r.Context(), id, false)
	case "part-ready":
		err = ag.PartReady(r.Context(), id)
	default:
		err = errors.New("unknown action")
	}
	if err != nil {
		a.Logf("job %s: %v", short(id), err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
