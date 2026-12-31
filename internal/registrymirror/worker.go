// Package registrymirror runs in a separate pod with no mount of the registry
// volume. In particular, all image writes go through the normal quota ledger.
package registrymirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

type call struct {
	done   chan struct{}
	status int
}
type stamp struct {
	until   time.Time
	status  int
	digest  string
	version string
}

// A single worker owns the site's eight slots. Concurrent readers join the
// existing copy even when all slots have been taken. No unbounded job queue.
type Worker struct {
	ctx               context.Context
	host, portal, key string
	trusted, public   *http.Client
	mu                sync.Mutex
	running           map[registry.MirrorRequest]*call
	projects          map[string]int
	fresh             map[registry.MirrorRequest]stamp
	paused            map[string]stamp
}

func New(ctx context.Context, host, portal, key string) (*Worker, error) {
	u, err := url.Parse(portal)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" || host == "" || strings.ContainsAny(host, "/?#@ ") || len(key) < 32 {
		return nil, errors.New("registry-mirror requires a registry host, HTTPS portal and dedicated worker key")
	}
	return &Worker{ctx: ctx, host: host, portal: strings.TrimRight(portal, "/"), key: key,
		trusted: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 2 * time.Minute, IdleConnTimeout: time.Minute, DisableCompression: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, public: sourceClient(),
		running: make(map[registry.MirrorRequest]*call), projects: make(map[string]int), fresh: make(map[registry.MirrorRequest]stamp), paused: make(map[string]stamp)}, nil
}

func (w *Worker) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/egress" {
		w.egress(out, r)
		return
	}
	var req registry.MirrorRequest
	if r.Method != "POST" || r.URL.Path != "/resolve" || json.NewDecoder(http.MaxBytesReader(out, r.Body, 1024)).Decode(&req) != nil {
		out.WriteHeader(400)
		return
	}
	project, host, _, ok := req.Parts()
	if !ok {
		out.WriteHeader(400)
		return
	}
	key := project + "/" + host
	w.mu.Lock()
	c := w.running[req]
	if c == nil {
		if len(w.running) >= 8 || w.projects[project] >= 2 {
			w.mu.Unlock()
			out.WriteHeader(429)
			return
		}
		c = &call{done: make(chan struct{})}
		w.running[req] = c
		w.projects[project]++
		go w.run(req, project, key, c, w.fresh[req], w.paused[key])
	}
	w.mu.Unlock()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	select {
	case <-c.done:
		if req.CheckID != "" && c.status == 200 {
			out.Header().Set("Mirror-Checked", req.CheckID)
		}
		out.WriteHeader(c.status)
	case <-timer.C:
		out.WriteHeader(429)
	case <-r.Context().Done():
	}
}

func (w *Worker) run(req registry.MirrorRequest, project, key string, c *call, previous, paused stamp) {
	ctx, cancel := context.WithTimeout(w.ctx, time.Hour)
	defer cancel()
	j := &copyJob{worker: w, ctx: ctx, req: req}
	var status int
	var imageOnly bool
	if req.CheckID != "" {
		status = j.check()
	} else {
		// Backoff belongs to the login that failed. A replacement may be
		// anonymous and have no explicit check to clear the old result.
		status = j.portal(nil)
		switch {
		case time.Now().Before(paused.until) && (status == http.StatusTooManyRequests || paused.version == j.Version):
			// The portal uses 429 for every active pause. Preserve the
			// original denial or outage while the worker knows the cause.
			status = paused.status
			j.Pass = "" // No upstream request: do not report or extend the pause.
		case status == http.StatusOK:
			status = j.copy(previous)
			if j.slow.Load() {
				status = http.StatusServiceUnavailable // whatever the cut answer looked like
			}
			if status == 401 {
				status, imageOnly = j.denial()
			}
		}
	}
	now := time.Now()
	if j.Pass != "" && !imageOnly {
		if status == 429 || status == 503 || status == 401 {
			if j.retry.IsZero() {
				j.retry = now.Add(10 * time.Minute)
			}
		}
		if !j.reused || status != 200 && status != 404 {
			j.report(status)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.running, req)
	w.projects[project]--
	if w.projects[project] == 0 {
		delete(w.projects, project)
	}
	c.status = status
	defer close(c.done)
	if j.Pass == "" {
		return
	}
	// Bound the cardinality independently of the number of tags customers try.
	if len(w.fresh) >= 16384 {
		clear(w.fresh)
	}
	if len(w.paused) >= 4096 {
		for k, v := range w.paused {
			if !now.Before(v.until) {
				delete(w.paused, k)
			}
		}
	}
	if status == 200 || status == 404 || imageOnly {
		// A cache hit must not extend the freshness interval indefinitely.
		if !j.reused || status != previous.status {
			w.fresh[req] = stamp{until: now.Add(time.Minute), status: status, digest: j.digest, version: j.Version}
		}
	}
	if j.retry.After(now) && len(w.paused) < 4096 {
		w.paused[key] = stamp{until: j.retry, status: status, version: j.Version}
	}
}

type copyJob struct {
	registry.MirrorJob
	worker               *Worker
	ctx                  context.Context
	req                  registry.MirrorRequest
	source, auth, digest string
	probeURL             string
	retry                time.Time
	limit, remaining     string
	reused               bool
	cachedDigest         string
	// What the source sent and the time spent on waiting for it, in nanoseconds. The transport of an upload may still
	// read one body when the next fetch starts.
	received, waited atomic.Int64
	slow             atomic.Bool // the source was cut off for its pace
}

func (j *copyJob) portal(report *registry.MirrorReport) int {
	// A failed renewal must not leave the previous pass available to the
	// write or report paths. In particular it is not an upstream failure.
	if report == nil {
		j.Pass = ""
	}
	ctx, cancel := context.WithTimeout(j.ctx, 10*time.Second)
	defer cancel()
	body, _ := json.Marshal(registry.MirrorOperation{MirrorRequest: j.req, Report: report})
	req, err := http.NewRequestWithContext(ctx, "POST", j.worker.portal+"/api/v1/internal/registry/mirror", bytes.NewReader(body))
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req.SetBasicAuth("registry-mirror", j.worker.key)
	req.Header.Set("X-Registry-Host", j.worker.host)
	req.Header.Set("Content-Type", "application/json")
	res, err := j.worker.trusted.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		return http.StatusTooManyRequests
	}
	if res.StatusCode != 200 {
		return http.StatusServiceUnavailable
	}
	if report != nil {
		return http.StatusOK
	}
	var job registry.MirrorJob
	if json.NewDecoder(io.LimitReader(res.Body, 32<<10)).Decode(&job) != nil {
		return http.StatusServiceUnavailable
	}
	if j.req.CheckID != "" {
		if job.Version != j.req.CheckID || job.Pass != "" {
			return http.StatusServiceUnavailable
		}
	} else if job.Pass == "" || job.Version == "" || job.QuotaBytes < 1 || j.Version != "" && job.Version != j.Version {
		return http.StatusServiceUnavailable
	}
	j.MirrorJob = job
	return http.StatusOK
}

func (j *copyJob) report(status int) {
	j.portal(&registry.MirrorReport{Status: status, Version: j.Version, Retry: j.retry, Limit: j.limit, Remaining: j.remaining, CachedDigest: j.cachedDigest})
}
