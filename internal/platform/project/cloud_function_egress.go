package project

// cloud_function_egress.go — a function's own egress policy (function.BuildEgressPolicy): where the provider's
// cluster lets the portal write one, every function has one, written before its Deployment and recorded after
// (egressPolicyAt). Where it does not (the function role of chart 0.2.x has no verb on policies), functions are
// created and updated without one, as in v0.13.0, and reach the internet by the site-wide allow alone.

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// functionEgressRecheck is how long a provider whose cluster refused a policy with 403 is taken at its word: its
// functions are applied without one until then, and the next write after asks again.
const functionEgressRecheck = time.Minute

// fnEgress holds, by provider id, when its cluster last refused a function's egress policy with 403.
type fnEgress struct {
	mu      sync.Mutex
	refused map[string]time.Time
}

// egressMayWrite reports whether a function of the provider is applied with its egress policy: unless its cluster
// refused one with 403 within functionEgressRecheck.
func (h *Handler) egressMayWrite(serviceID string) bool {
	h.fnEgress.mu.Lock()
	defer h.fnEgress.mu.Unlock()
	at, refused := h.fnEgress.refused[serviceID]
	return !refused || h.fnNow().Sub(at) >= functionEgressRecheck
}

// egressRefused remembers the 403 of the provider's cluster (err) for functionEgressRecheck.
func (h *Handler) egressRefused(serviceID string, err error) {
	h.fnEgress.mu.Lock()
	defer h.fnEgress.mu.Unlock()
	if h.fnEgress.refused == nil {
		h.fnEgress.refused = map[string]time.Time{}
	}
	h.fnEgress.refused[serviceID] = h.fnNow()
	slog.Info("function: the cluster does not let the portal write egress policies, functions go on without one", "service", serviceID, "err", err)
}

// recordEgress records that fn's egress policy is written (egressPolicyAt). One that is not recorded is written
// again by the deploy sync.
func (h *Handler) recordEgress(ctx context.Context, fn *functionDoc) {
	now := h.fnNow()
	if _, err := h.fns.SetByID(ctx, fn.ID, pgdoc.M{"egressPolicyAt": now}, nil); err != nil {
		slog.Warn("function: record the egress policy", "function", fn.ID, "err", err)
		return
	}
	fn.EgressPolicyAt = &now
}

// syncEgress writes the egress policy of each function of the provider that has its Deployment (live, as just
// listed) and none on record, and records it: the functions made before the cluster let the portal write one. A
// function with a rollout in progress is left to its apply.
func (h *Handler) syncEgress(ctx context.Context, fs *function.Service, serviceID string, fns []functionDoc, live map[string]function.Deployed) {
	for i := range fns {
		fn := &fns[i]
		if _, has := live[fn.ID]; !has || fn.EgressPolicyAt != nil || fn.DeployingID != "" {
			continue
		}
		if !h.egressMayWrite(serviceID) {
			return
		}
		err := fs.ApplyEgress(ctx, fn.identity())
		switch {
		case errors.Is(err, function.ErrEgressForbidden):
			h.egressRefused(serviceID, err)
			return
		case err != nil:
			if !errors.Is(err, function.ErrNotFound) {
				slog.Warn("function sync: egress policy", "function", fn.ID, "err", err)
			}
			continue
		}
		h.recordEgress(ctx, fn)
	}
}
