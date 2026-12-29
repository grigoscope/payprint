package printer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/grigoscope/payprint/internal/job"
)

// Agent is a printer reached through the PayPrint printer agent: a program
// the operator runs on a computer next to the printer. The agent connects
// out to this server (no open port at the operator's side), long-polls for
// commands and reports results. Orders on an agent printer wait for the
// operator to accept them before any deposit.
//
// A command is resent until the agent acknowledges it, and the agent
// treats a repeated (job, layer) as the same layer, so a lost response
// never prints a layer twice.
type Agent struct {
	// OfflineAfter: no poll for this long means the agent is offline;
	// 0 means 30s.
	OfflineAfter time.Duration
	// Resend: an unacknowledged command is sent again after this long;
	// 0 means 15s.
	Resend time.Duration

	mu       sync.Mutex
	seq      int64
	cmds     map[int64]*agentCmd
	notify   chan struct{}
	lastSeen time.Time
	polling  int // polls being held open right now
	status   AgentStatus
	now      func() time.Time
}

// AgentCommand is what the agent is asked to do.
type AgentCommand struct {
	Seq  int64  `json:"seq"`
	Type string `json:"type"` // "print_layer" or "finish"
	Job  string `json:"job"`
	// print_layer: the 1-based layer and its byte range in the job's
	// G-code (the agent fetches the file and every layer's range itself).
	Layer int   `json:"layer,omitempty"`
	Start int64 `json:"start,omitempty"`
	End   int64 `json:"end,omitempty"`
	// finish: true if every layer printed, false after a stop.
	Completed bool `json:"completed,omitempty"`
}

// AgentResult reports a finished command.
type AgentResult struct {
	Seq   int64  `json:"seq"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// AgentStatus is what the agent says about itself and the printer.
type AgentStatus struct {
	Printer string `json:"printer"`          // e.g. "Bambu Lab H2S" or "simulator"
	State   string `json:"state"`            // e.g. "idle", "printing", "paused"
	Detail  string `json:"detail,omitempty"` // free text for the operator and the customer
	Version string `json:"version,omitempty"`
}

// AgentPoll is one poll from the agent.
type AgentPoll struct {
	Acks    []int64       `json:"acks,omitempty"`
	Results []AgentResult `json:"results,omitempty"`
	Status  AgentStatus   `json:"status"`
}

// AgentInfo is the agent's state as the server sees it.
type AgentInfo struct {
	Online   bool        `json:"online"`
	LastSeen time.Time   `json:"last_seen,omitzero"`
	Status   AgentStatus `json:"status"`
}

type agentCmd struct {
	AgentCommand
	sentAt time.Time
	acked  bool
	done   chan AgentResult
}

// ErrAgentOffline means no agent is polling.
var ErrAgentOffline = errors.New("the printer agent is offline")

func (a *Agent) init() {
	if a.cmds == nil {
		a.cmds = map[int64]*agentCmd{}
		a.notify = make(chan struct{}, 1)
	}
	if a.now == nil {
		a.now = time.Now
	}
}

// Name implements Printer.
func (a *Agent) Name() string { return "agent" }

// NeedsGCode implements GCodeOnly.
func (a *Agent) NeedsGCode() bool { return true }

// NeedsOperator implements Operated.
func (a *Agent) NeedsOperator() bool { return true }

// Info returns whether the agent is online and what it last reported.
func (a *Agent) Info() AgentInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.init()
	return AgentInfo{Online: a.onlineLocked(), LastSeen: a.lastSeen, Status: a.status}
}

func (a *Agent) onlineLocked() bool {
	off := a.OfflineAfter
	if off <= 0 {
		off = 30 * time.Second
	}
	return a.polling > 0 || (!a.lastSeen.IsZero() && a.now().Sub(a.lastSeen) < off)
}

// PrintLayer implements Printer: it returns once the agent reports the
// layer physically printed.
func (a *Agent) PrintLayer(ctx context.Context, jobID string, l job.Layer) error {
	if l.GCode == nil {
		return errors.New("layer has no G-code (built-in models print on the simulator only)")
	}
	return a.run(ctx, AgentCommand{Type: "print_layer", Job: jobID, Layer: l.Index, Start: l.GCode.Start, End: l.GCode.End})
}

// Finish implements Finisher: after a stop the agent stops the print.
func (a *Agent) Finish(ctx context.Context, jobID string, completed bool) error {
	return a.run(ctx, AgentCommand{Type: "finish", Job: jobID, Completed: completed})
}

func (a *Agent) run(ctx context.Context, c AgentCommand) error {
	a.mu.Lock()
	a.init()
	if !a.onlineLocked() {
		a.mu.Unlock()
		return ErrAgentOffline
	}
	a.seq++
	c.Seq = a.seq
	cmd := &agentCmd{AgentCommand: c, done: make(chan AgentResult, 1)}
	a.cmds[c.Seq] = cmd
	a.mu.Unlock()
	a.wake()
	defer func() {
		a.mu.Lock()
		delete(a.cmds, c.Seq)
		a.mu.Unlock()
	}()
	check := time.NewTicker(5 * time.Second)
	defer check.Stop()
	for {
		select {
		case r := <-cmd.done:
			if !r.OK {
				if r.Error == "" {
					r.Error = "failed"
				}
				return fmt.Errorf("printer agent: %s", r.Error)
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-check.C:
			a.mu.Lock()
			online := a.onlineLocked()
			a.mu.Unlock()
			if !online {
				// The service retries the layer; the agent continues the
				// same layer when it comes back.
				return ErrAgentOffline
			}
		}
	}
}

func (a *Agent) wake() {
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

// Poll records the agent's acks, results and status, then returns the
// commands to run, waiting up to wait for one to appear.
func (a *Agent) Poll(ctx context.Context, p AgentPoll, wait time.Duration) []AgentCommand {
	a.mu.Lock()
	a.init()
	a.lastSeen = a.now()
	a.polling++
	a.status = p.Status
	for _, s := range p.Acks {
		if c := a.cmds[s]; c != nil {
			c.acked = true
		}
	}
	for _, r := range p.Results {
		if c := a.cmds[r.Seq]; c != nil {
			c.acked = true
			select {
			case c.done <- r:
			default:
			}
		}
	}
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.polling--
		a.lastSeen = a.now()
		a.mu.Unlock()
	}()

	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		if out := a.due(); len(out) > 0 {
			return out
		}
		select {
		case <-a.notify:
		case <-deadline.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// due returns commands never sent or not acknowledged within Resend.
func (a *Agent) due() []AgentCommand {
	a.mu.Lock()
	defer a.mu.Unlock()
	resend := a.Resend
	if resend <= 0 {
		resend = 15 * time.Second
	}
	now := a.now()
	var out []AgentCommand
	for _, c := range a.cmds {
		if c.acked || (!c.sentAt.IsZero() && now.Sub(c.sentAt) < resend) {
			continue
		}
		c.sentAt = now
		out = append(out, c.AgentCommand)
	}
	// Oldest first.
	for i := 1; i < len(out); i++ {
		for k := i; k > 0 && out[k].Seq < out[k-1].Seq; k-- {
			out[k], out[k-1] = out[k-1], out[k]
		}
	}
	return out
}
