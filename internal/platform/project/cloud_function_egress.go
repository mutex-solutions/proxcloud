package project

// cloud_function_egress.go — a function's own egress policy (function.BuildEgressPolicy): where the provider's
// cluster lets the portal write one, every function has one, written before its Deployment and recorded after
// (egressPolicyAt). Where it does not (the function role of chart 0.2.x has no verb on policies), functions are
// created and updated without one, as in v0.13.0, and reach the internet by the site-wide allow alone.
//
// The policy carries the function's outbound rules (Snapshot.Network). Rules that keep anything out are taken only
// where the location can enforce them (networkRefused), and a change of the rules is audited as SET_NETWORK.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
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

// functionNetworkRead bounds the read of the site-wide allow (networkRefused).
var functionNetworkRead = 10 * time.Second

// The refusals of outbound rules the location cannot enforce (networkRefused).
var (
	errNetworkNoVerb = httpx.BadRequest("network: this location cannot enforce outbound rules per function yet: its cluster does not let the portal write them. Only the open internet is offered here")
	errNetworkOpen   = httpx.BadRequest("network: this location cannot enforce allowInternet false per function yet: its site-wide internet allow for functions is in place, and it lets every function reach the internet whatever its own allow list says (denyOut rules are enforced)")
	errNetworkUnread = httpx.BadRequest("network: this location cannot enforce allowInternet false per function yet: the portal may not read the site-wide internet allow for functions, so it cannot tell that the allow is gone")
	// errNetworkKept: the rules change, the function's policy on the cluster holds the ones in force, and the cluster
	// no longer lets the portal write it (applyFunction).
	errNetworkKept   = httpx.BadRequest("network: the function's outbound rules cannot be changed now: its cluster no longer lets the portal write its egress policy, so the rules in force stay")
	errNetworkNoRead = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "network: the site-wide internet allow for functions could not be read, so allowInternet false cannot be taken now. Try again later")
)

// networkRefused refuses outbound rules n that keep anything out (n.Restrictive) where the location cannot enforce
// them (B16). Any of them needs the function's own policy: refused while its cluster refused a policy with 403 within
// the minute (and the apply refuses them when the write itself is refused). A deny holds over every allow, the
// site-wide one too, as the guardrail's do, so denies alone need no more. The allow-list mode does: Cilium allows add
// up, so while the site-wide allow (function.SiteWideEgress) selects a function's pods its own allow list holds
// nothing, and it is taken only when a read of that allow answers 404. A 403, a timeout or any other answer proves
// nothing; neither does a chart version, which is never asked. The open internet, or rules that keep nothing out, need
// no check.
func (h *Handler) networkRefused(ctx context.Context, fs *function.Service, serviceID string, n *sandbox.Network) error {
	if !n.Restrictive() {
		return nil
	}
	if !h.egressMayWrite(serviceID) {
		return errNetworkNoVerb
	}
	if !n.AllowList() {
		return nil
	}
	read, cancel := context.WithTimeout(ctx, functionNetworkRead)
	defer cancel()
	present, err := fs.SiteWideEgressPresent(read)
	var ae *kamajik8s.APIError
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusForbidden:
		return errNetworkUnread
	case err != nil:
		slog.Warn("function: read the site-wide internet allow", "service", serviceID, "err", err)
		return errNetworkNoRead
	case present:
		return errNetworkOpen
	}
	return nil
}

// networkAudit is the SET_NETWORK row of a change of the function's outbound rules to n: the rules, and widened when
// they let out more than the ones in force until then (sandbox.Network.Within).
func (h *Handler) networkAudit(c *fnCaller, fn *functionDoc, n *sandbox.Network) {
	meta := map[string]any{"network": n}
	if !n.Within(fn.Network) {
		meta["widened"] = true
	}
	h.functionAudit(c, fn, nil, "CLOUD_RESOURCE_ACTION", "SET_NETWORK", meta)
}

// syncEgress writes the egress policy of each function of the provider that has its Deployment (live, as just
// listed) and none on record, and records it: the functions made before the cluster let the portal write one. A
// function with a rollout in progress is left to its apply.
//
// fns were read when the sync began, and a deployment may have started, and written the policy of its own rules,
// since. So each function is read again under its record's lock, and the policy is written from that read while the
// lock is held: a deployment's claim waits for it and writes its own rules after, and one that claimed first is seen
// here. Without that the rules of the stale copy would replace the newer ones and be recorded as written, and
// nothing would write the policy again.
//
// ponytail: the record is locked for one cluster call per function that has no policy yet (once per function); a
// compare of the policy's resourceVersion instead if that wait ever matters.
func (h *Handler) syncEgress(ctx context.Context, fs *function.Service, serviceID string, fns []functionDoc, live map[string]function.Deployed) {
	for i := range fns {
		fn := &fns[i]
		if _, has := live[fn.ID]; !has || fn.EgressPolicyAt != nil || fn.DeployingID != "" {
			continue
		}
		if !h.egressMayWrite(serviceID) {
			return
		}
		err := h.fns.DB().WithTx(ctx, func(tc context.Context) error {
			var cur functionDoc
			if found, err := h.fns.GetForUpdate(tc, fn.ID, &cur); err != nil || !found || cur.EgressPolicyAt != nil || cur.DeployingID != "" {
				return err
			}
			if err := fs.ApplyEgress(ctx, cur.identity(), cur.Network); err != nil {
				return err
			}
			_, err := h.fns.SetByID(tc, cur.ID, pgdoc.M{"egressPolicyAt": h.fnNow()}, nil)
			return err
		})
		switch {
		case errors.Is(err, function.ErrEgressForbidden):
			h.egressRefused(serviceID, err)
			return
		case err != nil && !errors.Is(err, function.ErrNotFound):
			slog.Warn("function sync: egress policy", "function", fn.ID, "err", err)
		}
	}
}
