// Package health serves Actuator-compatible health endpoints on the
// management port so the existing chart probes pass unchanged:
//
//	liveness  GET /actuator/health
//	readiness GET /actuator/health/readiness
package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"time"
)

// Checker reports a named dependency's health (nil error = UP).
type Checker struct {
	Name  string
	Check func(ctx context.Context) error
}

type Handler struct {
	readiness []Checker
	liveness  []Checker
	draining  atomic.Bool
}

// Drain makes readiness answer DOWN from now on, whatever the dependencies say: the pod is about to stop and must
// leave the Service's endpoints before it stops taking connections. Liveness stays UP, or the kubelet would kill a
// pod that is still finishing its requests.
func (h *Handler) Drain() { h.draining.Store(true) }

func New(readiness ...Checker) *Handler {
	return &Handler{readiness: readiness}
}

// Live adds what liveness checks: only what a restart repairs, inside the process. A dependency belongs to readiness:
// its outage would otherwise restart every pod, and the requests they run with it.
func (h *Handler) Live(c ...Checker) { h.liveness = append(h.liveness, c...) }

// Liveness: UP while every liveness check passes; else 503 DOWN with per-component detail. A pod that drains stays UP
// whatever the checks say: its listeners close while it finishes its requests.
func (h *Handler) Liveness(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() {
		writeStatus(w, http.StatusOK, "UP", nil)
		return
	}
	run(w, r, h.liveness, nil)
}

// Readiness: UP only when every dependency check passes; else 503 DOWN with
// per-component detail (the chart enables show-components/show-details).
func (h *Handler) Readiness(w http.ResponseWriter, r *http.Request) {
	comps := map[string]string{}
	if h.draining.Load() {
		comps["shutdown"] = "DOWN"
	}
	run(w, r, h.readiness, comps)
}

func run(w http.ResponseWriter, r *http.Request, checks []Checker, comps map[string]string) {
	if comps == nil {
		comps = map[string]string{}
	}
	status := "UP"
	if len(comps) > 0 {
		status = "DOWN"
	}
	for _, c := range checks {
		if err := c.Check(r.Context()); err != nil {
			status = "DOWN"
			comps[c.Name] = "DOWN"
		} else {
			comps[c.Name] = "UP"
		}
	}
	code := http.StatusOK
	if status == "DOWN" {
		code = http.StatusServiceUnavailable
	}
	writeStatus(w, code, status, comps)
}

// answerTimeout bounds Answers when the probe itself sets no deadline (a kubelet's closes the request sooner).
const answerTimeout = 5 * time.Second

// Answers checks that the HTTP server at url answers, whatever the status, on a new connection each time: a server
// whose listener takes connections but never answers them looks alive from its port alone.
func Answers(url string) func(ctx context.Context) error {
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, answerTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
}

func writeStatus(w http.ResponseWriter, code int, status string, components map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	body := map[string]any{"status": status}
	if len(components) > 0 {
		comps := map[string]any{}
		for k, v := range components {
			comps[k] = map[string]string{"status": v}
		}
		body["components"] = comps
	}
	_ = json.NewEncoder(w).Encode(body)
}
