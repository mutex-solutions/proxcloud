package sse

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Handler serves the SSE stream endpoint. GET /api/v1/events/{projectId}
// opens a text/event-stream; events for that project (or the authed user) are pushed as they arrive,
// with a periodic heartbeat keepalive.
//
// AUTH NOTE: the intended design authenticates via a short-lived `sse` access token passed as
// ?token= (because the browser EventSource API can't set an Authorization header). That token
// subsystem is not yet built, so for now the endpoint is RS-bearer-authed like the rest of
// /api/v1 (the subscriber's userId = the token sub). Swapping to the sse-token is a later task.
//
// An open stream is asked about again: a stream outlives the membership and the sign-in that opened it (may).
type Handler struct {
	pool      *Pool
	heartbeat time.Duration
	fresh     time.Duration // how long an answer counts for the next event, and the wait after a check that failed
	// member reports whether userID may subscribe to projectID's stream; an error is a membership that could not be
	// read. nil = allow (until the membership checker is wired) — SET it to enforce project-scoped subscription.
	member func(ctx context.Context, userID, projectID string) (bool, error)
	// accepted reports whether the credential of the request that opened a stream is still good; nil = not asked again.
	accepted func(r *http.Request) bool
}

// checkTimeout bounds one check of the membership or the credential.
const checkTimeout = 5 * time.Second

func NewHandler(pool *Pool) *Handler {
	return &Handler{pool: pool, heartbeat: 15 * time.Second, fresh: 5 * time.Second}
}

// SetMembership wires the project-membership check gating who may subscribe to a project's stream.
func (h *Handler) SetMembership(fn func(ctx context.Context, userID, projectID string) (bool, error)) {
	h.member = fn
}

// SetAccepted wires the check of the credential that opened a stream: a key deleted since then ends it.
func (h *Handler) SetAccepted(fn func(r *http.Request) bool) { h.accepted = fn }

func (h *Handler) Routes(r chi.Router) {
	r.Get("/events/{projectId}", h.stream)
}

func (h *Handler) stream(w http.ResponseWriter, r *http.Request) {
	if _, ok := w.(http.Flusher); !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	projectID := chi.URLParam(r, "projectId")
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" {
		// No authenticated principal → no stream (the path is bearer-enforced, not public).
		http.Error(w, "", http.StatusUnauthorized)
		return
	}
	userID := rc.Sub
	// A stream ends with the sign-in or the key that opened it, also while a check waits for its answer.
	ctx := r.Context()
	for _, end := range []time.Time{rc.SignInExpiry, rc.KeyExpiry} {
		if !end.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, end)
			defer cancel()
		}
	}
	member := func() (bool, error) {
		if h.member == nil {
			return true, nil
		}
		ctx, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		return h.member(ctx, userID, projectID)
	}
	// accepted: a "no" after the time is up is no answer.
	accepted := func() (bool, error) {
		if h.accepted == nil {
			return true, nil
		}
		ctx, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		if h.accepted(r.WithContext(ctx)) {
			return true, nil
		}
		return false, ctx.Err()
	}
	asked := time.Now()
	// Enforce project membership before subscribing: a user must not receive another project's
	// events. (nil checker = allow, until the membership checker is wired.)
	if in, err := member(); err != nil {
		httpx.WriteError(w, httpx.AccessUnchecked(err))
		return
	} else if !in {
		http.Error(w, "", http.StatusForbidden)
		return
	}

	sub := h.pool.add(projectID, userID)
	if sub == nil {
		httpx.WriteError(w, httpx.NewError(http.StatusTooManyRequests, http.StatusTooManyRequests,
			"Too many open event streams: close one and try again"))
		return
	}
	defer h.pool.remove(sub.id)

	// The expiry also ends a write to a client that does not read. The end of the answer itself gets a little longer, so
	// that a client that does read sees a complete one.
	ctl := http.NewResponseController(w)
	if end, ok := ctx.Deadline(); ok {
		_ = ctl.SetWriteDeadline(end)
		defer func() { _ = ctl.SetWriteDeadline(time.Now().Add(checkTimeout)) }()
	}
	send := func(frame string) bool {
		_, err := w.Write([]byte(frame))
		return err == nil && ctl.Flush() == nil
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable proxy buffering
	w.WriteHeader(http.StatusOK)
	if ctl.Flush() != nil {
		return
	}

	// may reports whether the stream may be written to now. It asks again when the last answer is older than fresh. While
	// the check fails nothing is written and it is asked again: the event in hand waits, later ones wait in the
	// subscriber's buffer.
	may := func(fresh time.Duration) bool {
		for time.Since(asked) >= fresh {
			at := time.Now()
			ok, err := member()
			if ok && err == nil {
				ok, err = accepted()
			}
			if err == nil {
				if !ok {
					return false
				}
				asked = at
				break
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(h.fresh):
			}
		}
		return ctx.Err() == nil
	}

	ticker := time.NewTicker(h.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !may(0) || !send("event: heartbeat\ndata: {}\n\n") {
				return
			}
		case d, open := <-sub.ch:
			if !open || !may(h.fresh) {
				return
			}
			payload, _ := json.Marshal(d)
			if !send("event: " + d.Type + "\ndata: " + string(payload) + "\n\n") {
				return
			}
		}
	}
}
