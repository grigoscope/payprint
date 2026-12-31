package api

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
)

// AgentJob is an order as the printer operator sees it.
type AgentJob struct {
	ID            string       `json:"id"`
	File          string       `json:"file,omitempty"`
	State         job.State    `json:"state"`
	Reason        string       `json:"reason,omitempty"`
	Operator      job.Operator `json:"operator"`
	PartReady     bool         `json:"part_ready,omitempty"`
	Layers        int          `json:"layers"`
	PrintedLayers int          `json:"printed_layers"`
	PaidLayers    int          `json:"paid_layers"`
	Deposit       int64        `json:"deposit"`
	Charged       int64        `json:"charged"`
	CloseTx       string       `json:"close_tx,omitempty"`
	CreatedAt     time.Time    `json:"created_at"`
}

// agentPollResp is the answer to a poll.
type agentPollResp struct {
	Commands []printer.AgentCommand `json:"commands"`
	Queue    []AgentJob             `json:"queue"`
}

// maxPollWait caps how long a poll is held open.
const maxPollWait = 25 * time.Second

// EnableAgent registers the printer agent endpoints. Every /agent/ call
// except GET /agent needs "Authorization: Bearer <token>".
func (s *Server) EnableAgent(a *printer.Agent, token string) {
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				writeErr(w, http.StatusUnauthorized, "unauthorized", "wrong or missing agent token")
				return
			}
			h(w, r)
		}
	}
	// Public: is a printer connected, and what is it doing.
	s.mux.HandleFunc("GET /agent", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.Info())
	})
	s.mux.HandleFunc("POST /agent/poll", auth(func(w http.ResponseWriter, r *http.Request) {
		var p printer.AgentPoll
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&p); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "body must be a JSON poll")
			return
		}
		wait := maxPollWait
		if v, err := strconv.Atoi(r.URL.Query().Get("wait")); err == nil && v >= 0 && time.Duration(v)*time.Second < wait {
			wait = time.Duration(v) * time.Second
		}
		cmds := a.Poll(r.Context(), p, wait)
		jobs, err := s.svc.OperatorQueue(r.Context())
		if err != nil {
			s.internal(w, err)
			return
		}
		resp := agentPollResp{Commands: cmds, Queue: []AgentJob{}}
		if resp.Commands == nil {
			resp.Commands = []printer.AgentCommand{}
		}
		for _, j := range jobs {
			resp.Queue = append(resp.Queue, agentJob(j))
		}
		writeJSON(w, http.StatusOK, resp)
	}))
	s.mux.HandleFunc("GET /agent/jobs/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		j, err := s.svc.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.view(j))
	}))
	s.mux.HandleFunc("GET /agent/jobs/{id}/gcode", auth(func(w http.ResponseWriter, r *http.Request) {
		data, err := s.svc.GCode(r.Context(), r.PathValue("id"))
		if err != nil {
			s.fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/x-gcode")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}))
	decide := func(accept bool) http.HandlerFunc {
		return auth(func(w http.ResponseWriter, r *http.Request) {
			j, err := s.svc.Decide(r.Context(), r.PathValue("id"), accept)
			if err != nil {
				s.fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, agentJob(j))
		})
	}
	s.mux.HandleFunc("POST /agent/jobs/{id}/accept", decide(true))
	s.mux.HandleFunc("POST /agent/jobs/{id}/decline", decide(false))
	s.mux.HandleFunc("POST /agent/jobs/{id}/part-ready", auth(func(w http.ResponseWriter, r *http.Request) {
		j, err := s.svc.PartReady(r.Context(), r.PathValue("id"))
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, agentJob(j))
	}))
}

func agentJob(j *job.Job) AgentJob {
	return AgentJob{
		ID: j.ID, File: j.File, State: j.State, Reason: string(j.Reason), Operator: j.Operator, PartReady: j.PartReady,
		Layers: j.LayerCount(), PrintedLayers: j.PrintedLayers, PaidLayers: j.PaidLayers,
		Deposit: j.Total(), Charged: j.Charged(), CloseTx: j.CloseTx, CreatedAt: j.CreatedAt,
	}
}
