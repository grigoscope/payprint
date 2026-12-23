package api

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Limit caps new jobs and friendbot calls per client, so one script cannot
// use up a public demo: every job's channel is deployed from a fresh
// friendbot-funded account. A job opens at most one channel, so this caps
// deploys too. Payments, stops and reads are not limited.
type Limit struct {
	PerHour int // new jobs and friendbot calls per client per hour; 0 means no limit
	// ClientHeader names the request header that carries the client address,
	// set by a hosting proxy that overwrites any copy the client sends (on
	// Railway: X-Real-IP). For X-Forwarded-For the last entry is used. Empty:
	// the connection's address. Only behind such a proxy: otherwise clients
	// pick their own address.
	ClientHeader string

	mu      sync.Mutex
	clients map[string]*bucket
	now     func() time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// allow takes one token from the client's bucket. It refills at PerHour per
// hour and holds at most PerHour, so a burst of PerHour is allowed.
func (l *Limit) allow(client string) (ok bool, retry time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	if l.clients == nil {
		l.clients = map[string]*bucket{}
	}
	rate := float64(l.PerHour) / float64(time.Hour) // tokens per nanosecond
	b, found := l.clients[client]
	if !found {
		b = &bucket{tokens: float64(l.PerHour), at: now}
		l.clients[client] = b
	}
	b.tokens = min(float64(l.PerHour), b.tokens+float64(now.Sub(b.at))*rate)
	b.at = now
	if len(l.clients) > 10000 {
		l.prune(now, rate)
	}
	if b.tokens < 1-1e-9 { // float rounding: a full refill period is a token
		return false, time.Duration((1 - b.tokens) / rate)
	}
	b.tokens--
	return true, 0
}

// prune drops clients whose bucket is full again: they would start full anyway.
func (l *Limit) prune(now time.Time, rate float64) {
	for k, b := range l.clients {
		if b.tokens+float64(now.Sub(b.at))*rate >= float64(l.PerHour) {
			delete(l.clients, k)
		}
	}
}

func (l *Limit) client(r *http.Request) string {
	if l.ClientHeader != "" {
		if vals := r.Header.Values(l.ClientHeader); len(vals) > 0 {
			parts := strings.Split(vals[len(vals)-1], ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// wrap applies the limit to a handler.
func (l *Limit) wrap(h http.HandlerFunc) http.HandlerFunc {
	if l == nil || l.PerHour <= 0 {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, retry := l.allow(l.client(r)); !ok {
			secs := int(retry/time.Second) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErr(w, http.StatusTooManyRequests, "rate_limited",
				fmt.Sprintf("Too many orders from your address on this public demo (limit %d per hour). Try again in %s.", l.PerHour, time.Duration(secs)*time.Second))
			return
		}
		h(w, r)
	}
}
