// Package agent is the PayPrint printer agent: it runs on a computer next to
// the printer, connects out to a PayPrint server (no open port needed),
// shows the operator the order queue, and prints a job's layers only when
// the server says they are paid.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grigoscope/payprint/internal/printer"
)

// Version of the agent.
const Version = "0.1.0"

// Driver prints on one printer.
type Driver interface {
	// Name describes the printer, e.g. "Bambu Lab H2S at 192.168.1.20".
	Name() string
	// Status is the printer's state for the operator: a short state word
	// ("idle", "printing", "paused", "offline") and a detail line.
	Status() (state, detail string)
	// Load prepares a job before its first layer: the whole G-code and the
	// byte offset where each layer ends.
	Load(ctx context.Context, jobID string, gcode []byte, layerEnds []int64) error
	// PrintLayer prints layer n (1-based) of the loaded job and returns once
	// it is physically printed. It is called with n = 1, 2, ... in order.
	PrintLayer(ctx context.Context, jobID string, n int) error
	// Stop ends the job early: the printer stops and parks.
	Stop(ctx context.Context, jobID string) error
	// Done is called when every layer printed.
	Done(ctx context.Context, jobID string) error
}

// Job is an order in the operator's queue.
type Job struct {
	ID            string    `json:"id"`
	File          string    `json:"file"`
	State         string    `json:"state"`
	Reason        string    `json:"reason"`
	Operator      string    `json:"operator"`
	PartReady     bool      `json:"part_ready"`
	Layers        int       `json:"layers"`
	PrintedLayers int       `json:"printed_layers"`
	PaidLayers    int       `json:"paid_layers"`
	Deposit       int64     `json:"deposit"`
	Charged       int64     `json:"charged"`
	CloseTx       string    `json:"close_tx"`
	CreatedAt     time.Time `json:"created_at"`
}

// Agent connects a Driver to a PayPrint server.
type Agent struct {
	Server string // e.g. https://payprint-printer.up.railway.app
	Token  string
	Driver Driver
	Client *http.Client
	// Log receives one line per event for the operator.
	Log func(format string, args ...any)

	mu        sync.Mutex
	connected bool
	lastErr   string
	queue     []Job
	results   []printer.AgentResult
	acks      []int64
	seen      map[int64]bool
	jobs      map[string]*jobRun
	work      chan printer.AgentCommand
}

// jobRun is the agent's progress on one job.
type jobRun struct {
	loaded  bool
	printed int     // layers physically printed
	waiting []int64 // seqs waiting for the layer in progress
	current int     // layer in progress, 0 if none
	stopped bool
	cancel  context.CancelFunc
}

// State is a snapshot for the operator UI.
type State struct {
	Connected     bool   `json:"connected"`
	LastError     string `json:"last_error,omitempty"`
	Printer       string `json:"printer"`
	PrinterState  string `json:"printer_state"`
	PrinterDetail string `json:"printer_detail,omitempty"`
	Queue         []Job  `json:"queue"`
}

func (a *Agent) logf(format string, args ...any) {
	if a.Log != nil {
		a.Log(format, args...)
	}
}

func (a *Agent) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// Snapshot returns the state for the operator UI.
func (a *Agent) Snapshot() State {
	st, detail := a.Driver.Status()
	a.mu.Lock()
	defer a.mu.Unlock()
	q := append([]Job{}, a.queue...)
	return State{Connected: a.connected, LastError: a.lastErr, Printer: a.Driver.Name(), PrinterState: st, PrinterDetail: detail, Queue: q}
}

// Run polls the server until ctx is done.
func (a *Agent) Run(ctx context.Context) {
	a.mu.Lock()
	a.seen = map[int64]bool{}
	a.jobs = map[string]*jobRun{}
	a.work = make(chan printer.AgentCommand, 64)
	a.mu.Unlock()
	go a.worker(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		cmds, err := a.poll(ctx, 3)
		if err != nil {
			a.setConn(false, err.Error())
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 15*time.Second)
			continue
		}
		backoff = time.Second
		a.setConn(true, "")
		for _, c := range cmds {
			a.handle(ctx, c)
		}
	}
}

func (a *Agent) setConn(ok bool, errText string) {
	a.mu.Lock()
	was := a.connected
	a.connected, a.lastErr = ok, errText
	a.mu.Unlock()
	if ok && !was {
		a.logf("connected to %s", a.Server)
	}
	if !ok && was {
		a.logf("lost connection to the server: %s", errText)
	}
}

// report sends finished results at once (instead of with the next poll)
// and runs any command that comes back.
func (a *Agent) report(ctx context.Context) {
	cmds, err := a.poll(ctx, 0)
	if err != nil {
		return // the main loop sends them
	}
	for _, c := range cmds {
		a.handle(ctx, c)
	}
}

// poll sends acks, results and status, and returns the commands to run.
// The server holds it up to wait seconds when it has nothing to say.
func (a *Agent) poll(ctx context.Context, wait int) ([]printer.AgentCommand, error) {
	st, detail := a.Driver.Status()
	a.mu.Lock()
	p := printer.AgentPoll{Acks: a.acks, Results: a.results,
		Status: printer.AgentStatus{Printer: a.Driver.Name(), State: st, Detail: detail, Version: Version}}
	a.acks, a.results = nil, nil
	a.mu.Unlock()
	var resp struct {
		Commands []printer.AgentCommand `json:"commands"`
		Queue    []Job                  `json:"queue"`
	}
	// A short wait: commands come back at once anyway, and the queue (new
	// orders for the operator) is fresh every few seconds.
	err := a.call(ctx, http.MethodPost, "/agent/poll?wait="+strconv.Itoa(wait), p, &resp)
	if err != nil {
		// Send them again with the next poll.
		a.mu.Lock()
		a.acks = append(p.Acks, a.acks...)
		a.results = append(p.Results, a.results...)
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Lock()
	a.queue = resp.Queue
	a.mu.Unlock()
	return resp.Commands, nil
}

// call does one authenticated request.
func (a *Agent) call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.Server, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return fmt.Errorf("server: %s (%d)", e.Error, res.StatusCode)
	}
	if out == nil {
		return nil
	}
	if b, ok := out.(*[]byte); ok {
		*b = data
		return nil
	}
	return json.Unmarshal(data, out)
}

// handle takes one command from the server. A command already seen is only
// acknowledged again.
func (a *Agent) handle(ctx context.Context, c printer.AgentCommand) {
	a.mu.Lock()
	a.acks = append(a.acks, c.Seq)
	if a.seen[c.Seq] {
		a.mu.Unlock()
		return
	}
	a.seen[c.Seq] = true
	r := a.jobs[c.Job]
	if r == nil {
		r = &jobRun{}
		a.jobs[c.Job] = r
	}
	switch c.Type {
	case "print_layer":
		switch {
		case c.Layer <= r.printed:
			a.results = append(a.results, printer.AgentResult{Seq: c.Seq, OK: true})
			a.mu.Unlock()
			return
		case r.stopped:
			a.results = append(a.results, printer.AgentResult{Seq: c.Seq, Error: "job stopped"})
			a.mu.Unlock()
			return
		case c.Layer == r.current:
			r.waiting = append(r.waiting, c.Seq)
			a.mu.Unlock()
			return
		case c.Layer != r.printed+1:
			a.results = append(a.results, printer.AgentResult{Seq: c.Seq, Error: fmt.Sprintf("layer %d asked, next is %d", c.Layer, r.printed+1)})
			a.mu.Unlock()
			return
		}
		r.current = c.Layer
		r.waiting = []int64{c.Seq}
		a.mu.Unlock()
		a.work <- c
	case "finish":
		stop := !c.Completed && !r.stopped
		r.stopped = true
		if r.cancel != nil && !c.Completed {
			r.cancel()
		}
		a.mu.Unlock()
		go func() {
			var err error
			fctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			if c.Completed {
				a.logf("job %s: all layers printed", short(c.Job))
				err = a.Driver.Done(fctx, c.Job)
			} else if stop {
				a.logf("job %s: stopped by the server (customer stop or no payment); stopping the printer", short(c.Job))
				err = a.Driver.Stop(fctx, c.Job)
			}
			res := printer.AgentResult{Seq: c.Seq, OK: err == nil}
			if err != nil {
				res.Error = err.Error()
				a.logf("job %s: %v", short(c.Job), err)
			}
			a.mu.Lock()
			a.results = append(a.results, res)
			a.mu.Unlock()
			a.report(ctx)
		}()
	default:
		a.results = append(a.results, printer.AgentResult{Seq: c.Seq, Error: "unknown command " + c.Type})
		a.mu.Unlock()
	}
}

// worker prints layers one at a time, in order.
func (a *Agent) worker(ctx context.Context) {
	for {
		var c printer.AgentCommand
		select {
		case <-ctx.Done():
			return
		case c = <-a.work:
		}
		err := a.printLayer(ctx, c)
		a.mu.Lock()
		r := a.jobs[c.Job]
		res := printer.AgentResult{OK: err == nil}
		if err != nil {
			res.Error = err.Error()
		} else {
			r.printed = c.Layer
		}
		for _, s := range r.waiting {
			res.Seq = s
			a.results = append(a.results, res)
		}
		r.waiting, r.current, r.cancel = nil, 0, nil
		stopped := r.stopped
		a.mu.Unlock()
		go a.report(ctx)
		switch {
		case err != nil && stopped:
			a.logf("job %s: layer %d not finished: the job was stopped", short(c.Job), c.Layer)
		case err != nil:
			a.logf("job %s: layer %d failed: %v", short(c.Job), c.Layer, err)
		default:
			a.logf("job %s: layer %d printed", short(c.Job), c.Layer)
		}
	}
}

func (a *Agent) printLayer(ctx context.Context, c printer.AgentCommand) error {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.mu.Lock()
	r := a.jobs[c.Job]
	if r.stopped {
		a.mu.Unlock()
		return errors.New("job stopped")
	}
	r.cancel = cancel
	loaded := r.loaded
	a.mu.Unlock()
	if !loaded {
		if err := a.load(lctx, c.Job); err != nil {
			return err
		}
		a.mu.Lock()
		r.loaded = true
		a.mu.Unlock()
	}
	a.logf("job %s: layer %d is paid, printing", short(c.Job), c.Layer)
	return a.Driver.PrintLayer(lctx, c.Job, c.Layer)
}

// load downloads the job's G-code and layer ranges and hands them to the
// driver.
func (a *Agent) load(ctx context.Context, id string) error {
	var j struct {
		Layers []struct {
			Index int `json:"index"`
			GCode *struct {
				Start int64 `json:"start"`
				End   int64 `json:"end"`
			} `json:"gcode"`
		} `json:"layers"`
	}
	if err := a.call(ctx, http.MethodGet, "/agent/jobs/"+id, nil, &j); err != nil {
		return err
	}
	var data []byte
	if err := a.call(ctx, http.MethodGet, "/agent/jobs/"+id+"/gcode", nil, &data); err != nil {
		return err
	}
	ends := make([]int64, len(j.Layers))
	for i, l := range j.Layers {
		if l.GCode == nil {
			return errors.New("job has no G-code layers")
		}
		ends[i] = l.GCode.End
	}
	if len(ends) == 0 || ends[len(ends)-1] != int64(len(data)) {
		return errors.New("layer ranges do not match the G-code file")
	}
	a.logf("job %s: downloaded %d KB of G-code, %d layers; sending it to the printer", short(id), len(data)/1024, len(ends))
	return a.Driver.Load(ctx, id, data, ends)
}

// Decide accepts or declines an order.
func (a *Agent) Decide(ctx context.Context, id string, accept bool) error {
	path := "/agent/jobs/" + id + "/decline"
	if accept {
		path = "/agent/jobs/" + id + "/accept"
	}
	if err := a.call(ctx, http.MethodPost, path, nil, nil); err != nil {
		return err
	}
	if accept {
		a.logf("job %s: accepted; the customer can now deposit and start printing", short(id))
	} else {
		a.logf("job %s: declined", short(id))
	}
	return nil
}

// PartReady tells the server the part was taken off the printer.
func (a *Agent) PartReady(ctx context.Context, id string) error {
	if err := a.call(ctx, http.MethodPost, "/agent/jobs/"+id+"/part-ready", nil, nil); err != nil {
		return err
	}
	a.logf("job %s: part marked ready; the printer is free for the next order", short(id))
	return nil
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
