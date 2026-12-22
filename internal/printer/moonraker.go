package printer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/grigoscope/payprint/internal/job"
)

// DefaultStopGCode runs after a job stops before its last layer: lift the
// nozzle off the part, heaters and fan off, motors off.
const DefaultStopGCode = "G91\nG1 Z5 F600\nG90\nTURN_OFF_HEATERS\nM107\nM84"

// Moonraker prints a job's uploaded G-code on a Klipper printer through the
// Moonraker API, one paid layer at a time.
//
// A layer is sent in chunks with POST /printer/gcode/script, followed by
// M400, which returns only when the printer has finished every move of the
// layer. So a layer counts as printed only once it physically is, and the
// next layer is never sent before it is paid. A stop takes effect at the
// next chunk boundary.
type Moonraker struct {
	URL    string // e.g. http://printer.local:7125
	APIKey string // optional X-Api-Key
	// Source returns a job's G-code file.
	Source func(ctx context.Context, jobID string) ([]byte, error)
	// StopGCode runs when a job stops early; empty means DefaultStopGCode.
	StopGCode string
	// ChunkLines is how many lines go in one request; 0 means 200.
	ChunkLines int
	Client     *http.Client

	mu       sync.Mutex // one script at a time, in order
	finished map[string]bool
	cacheID  string
	cache    []byte
}

// Name implements Printer.
func (m *Moonraker) Name() string { return "moonraker" }

// NeedsGCode implements GCodeOnly.
func (m *Moonraker) NeedsGCode() bool { return true }

// Check asks Moonraker whether Klipper is ready.
func (m *Moonraker) Check(ctx context.Context) error {
	var info struct {
		Result struct {
			State        string `json:"state"`
			StateMessage string `json:"state_message"`
		} `json:"result"`
	}
	if err := m.call(ctx, http.MethodGet, "/printer/info", nil, &info); err != nil {
		return err
	}
	if info.Result.State != "ready" {
		return fmt.Errorf("klipper is %q: %s", info.Result.State, strings.TrimSpace(info.Result.StateMessage))
	}
	return nil
}

// PrintLayer implements Printer.
func (m *Moonraker) PrintLayer(ctx context.Context, jobID string, l job.Layer) error {
	if l.GCode == nil {
		return errors.New("layer has no G-code (built-in models print on the simulator only)")
	}
	data, err := m.file(ctx, jobID)
	if err != nil {
		return err
	}
	if l.GCode.Start < 0 || l.GCode.End > int64(len(data)) || l.GCode.Start > l.GCode.End {
		return fmt.Errorf("layer %d: byte range %d-%d outside the file", l.Index, l.GCode.Start, l.GCode.End)
	}
	lines := strings.Split(strings.TrimSuffix(string(data[l.GCode.Start:l.GCode.End]), "\n"), "\n")
	n := m.ChunkLines
	if n <= 0 {
		n = 200
	}
	for i := 0; i < len(lines); i += n {
		chunk := strings.Join(lines[i:min(i+n, len(lines))], "\n")
		if err := m.script(ctx, jobID, chunk); err != nil {
			return err
		}
	}
	// Wait until the moves are done, not just queued.
	return m.script(ctx, jobID, "M400")
}

// Finish implements Finisher. After an early stop no chunk of that job is
// sent any more, and the stop sequence runs.
func (m *Moonraker) Finish(ctx context.Context, jobID string, completed bool) error {
	m.mu.Lock()
	if m.finished == nil {
		m.finished = map[string]bool{}
	}
	m.finished[jobID] = true
	if m.cacheID == jobID {
		m.cacheID, m.cache = "", nil
	}
	m.mu.Unlock()
	if completed {
		return nil // the file's own end G-code already ran
	}
	stop := m.StopGCode
	if stop == "" {
		stop = DefaultStopGCode
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.post(ctx, stop)
}

// script sends one G-code script for a job, unless the job was stopped.
func (m *Moonraker) script(ctx context.Context, jobID, script string) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.finished[jobID] {
		return errors.New("job stopped")
	}
	return m.post(ctx, script)
}

func (m *Moonraker) post(ctx context.Context, script string) error {
	body, _ := json.Marshal(map[string]string{"script": script})
	return m.call(ctx, http.MethodPost, "/printer/gcode/script", body, nil)
}

func (m *Moonraker) file(ctx context.Context, jobID string) ([]byte, error) {
	m.mu.Lock()
	if m.cacheID == jobID {
		defer m.mu.Unlock()
		return m.cache, nil
	}
	m.mu.Unlock()
	data, err := m.Source(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("load G-code: %w", err)
	}
	m.mu.Lock()
	m.cacheID, m.cache = jobID, data
	m.mu.Unlock()
	return data, nil
}

func (m *Moonraker) call(ctx context.Context, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(m.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if m.APIKey != "" {
		req.Header.Set("X-Api-Key", m.APIKey)
	}
	c := m.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Minute} // a chunk returns when Klipper has run it
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("moonraker %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		return fmt.Errorf("moonraker %s: %s: %s", path, resp.Status, msg)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}
