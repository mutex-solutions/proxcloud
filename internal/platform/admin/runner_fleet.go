package admin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetRunnerSites records what startup admitted: provider -> end of its trial, zero when every case is measured.
func (h *Handler) SetRunnerSites(sites map[string]time.Time) { h.runnerSites = sites }

// The fleet is an operator observation, not an admission decision. Never
// serialize installation details, VM identities or individual job data here.
func (h *Handler) runnerFleet(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:service:read") || !h.require(w, r, "admin:cloud_resource:read") {
		return
	}
	unavailable := func() { httpx.Err(w, 503, 503, "Runner fleet observations unavailable") }
	if h.cloud == nil {
		unavailable()
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	db := h.cloud.DB()
	var pools []runners.Pool
	if err := db.C("runner_pool").Find(ctx, pgdoc.M{}, &pools, pgdoc.Sort(pgdoc.Asc("projectId"), pgdoc.Asc("name"))); err != nil {
		unavailable()
		return
	}
	var vms []struct {
		PoolID    string            `json:"poolId"`
		State     string            `json:"state"`
		Placement runners.Placement `json:"placement"`
	}
	if err := db.C("runner_vm").Find(ctx, pgdoc.M{"state": pgdoc.M{"$ne": runners.Gone}}, &vms); err != nil {
		unavailable()
		return
	}
	counts := map[string]map[string]int{}
	nodes := map[string]map[string]int{}
	for _, v := range vms {
		if counts[v.PoolID] == nil {
			counts[v.PoolID] = map[string]int{}
		}
		counts[v.PoolID][v.State]++
		if nodes[v.Placement.ServiceID] == nil {
			nodes[v.Placement.ServiceID] = map[string]int{}
		}
		nodes[v.Placement.ServiceID][v.Placement.Node]++
	}
	out := make([]map[string]any, 0, len(pools))
	for _, p := range pools {
		out = append(out, runnerPoolView(p, counts[p.ID]))
	}
	httpx.OK(w, map[string]any{"pools": out, "nodesByService": nodes, "live": len(vms), "sites": runnerSiteViews(h.runnerSites)})
}

// runnerSiteViews names each admitted site as measured or on trial.
func runnerPoolView(p runners.Pool, counts map[string]int) map[string]any {
	return map[string]any{"id": p.ID, "name": p.Name, "projectId": p.ProjectID, "serviceId": p.ServiceID, "state": p.State, "minIdle": p.MinIdle, "max": p.Max, "assignedWaiting": p.Waiting(), "observedAt": p.Observed, "counts": counts,
		"bootFailures": p.BootFailures, "drainReason": p.DrainReason}
}

func runnerSiteViews(sites map[string]time.Time) map[string]map[string]any {
	out := map[string]map[string]any{}
	for id, until := range sites {
		if until.IsZero() {
			out[id] = map[string]any{"evidence": "pass"}
		} else {
			out[id] = map[string]any{"evidence": "trial", "trialUntil": until}
		}
	}
	return out
}

// Preparation is available without a controller or a qualified site. It never
// writes admission evidence, creates a project pool or starts a runner.
func (h *Handler) prepareRunnerSite(w http.ResponseWriter, r *http.Request) {
	if !h.gate(w, r, "You do not have the required permission: ", externalServiceManagePerm, "admin:cloud_resource:manage") {
		return
	}
	var req struct {
		ServiceID string   `json:"serviceId"`
		Nodes     []string `json:"nodes"`
		CIDR      string   `json:"cidr"`
		Gateway   string   `json:"gateway"`
	}
	if !decodeStrictBody(w, r, &req) {
		return
	}
	if req.ServiceID == "" || len(req.Nodes) == 0 || len(req.Nodes) > 64 || req.CIDR == "" || req.Gateway == "" {
		httpx.WriteError(w, httpx.BadRequest("Specify serviceId, nodes, cidr and gateway"))
		return
	}
	unavailable := func(reason string, err error) {
		httpx.WriteError(w, httpx.NewError(503, 503, "Runner preparation unavailable: "+reason).WithCause(err))
	}
	if h.platformSDNLock == nil || h.cloud == nil || h.pveFor == nil || h.esSvc == nil {
		unavailable("this portal runs without a database or Proxmox support", nil)
		return
	}
	// A client disconnect must not release the lock during a cluster reload.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Minute)
	defer cancel()
	ctx, release, acquired, err := h.platformSDNLock(ctx) // the work ends with the lease
	if err != nil {
		unavailable("the lock for network changes could not be read from the portal database. Retry", err)
		return
	}
	if !acquired {
		httpx.WriteError(w, httpx.NewError(409, 409, "Another network change is in progress").WithRetryAfter(5))
		return
	}
	defer release()
	es, ok := h.loadServiceOr(w, r.WithContext(ctx), req.ServiceID)
	if !ok {
		return
	}
	if _, err := project.RunnerSiteRanges(ctx, h.cloud, es, req.CIDR); err != nil {
		httpx.Err(w, 409, 409, "Check Proxmox provider status, TLS, SDN guard, dedicated names and network ranges")
		return
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil || ps.C == nil {
		unavailable("the saved connection of this Proxmox provider cannot be used. Test the connection and save it again", err)
		return
	}
	if err := ps.PrepareRunnerSite(ctx, req.Nodes, req.CIDR, req.Gateway); err != nil {
		httpx.WriteError(w, runnerPrepareErr(err))
		return
	}
	httpx.OK(w, map[string]any{"id": es.ID, "pool": pve.RunnerVMPool, "zone": pve.RunnerZone, "vnet": pve.RunnerVNet})
}

// SetRunnerSiteDraft wires project.Handler.DraftRunnerSite with the approvals of this start.
func (h *Handler) SetRunnerSiteDraft(f func(context.Context, *externalservice.ExternalService, project.RunnerSiteRequest) project.RunnerSiteDraft) {
	h.runnerSiteDraft = f
}

// draftRunnerSite answers the private site record for the operator's files. It changes and approves nothing.
func (h *Handler) draftRunnerSite(w http.ResponseWriter, r *http.Request) {
	if !h.gate(w, r, "You do not have the required permission: ", externalServiceManagePerm, "admin:cloud_resource:manage") {
		return
	}
	var req project.RunnerSiteRequest
	if !decodeStrictBodyN(w, r, &req, 64<<10) {
		return
	}
	if req.ServiceID == "" || len(req.Nodes) == 0 || len(req.Nodes) > 64 || req.CIDR == "" || req.Gateway == "" {
		httpx.WriteError(w, httpx.BadRequest("Specify serviceId, nodes, cidr and gateway"))
		return
	}
	if h.runnerSiteDraft == nil {
		httpx.Err(w, 503, 503, "Runner site drafts unavailable: this portal runs without a database or Proxmox support")
		return
	}
	es, ok := h.loadServiceOr(w, r, req.ServiceID)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	httpx.OK(w, h.runnerSiteDraft(ctx, es, req))
}

// runnerPrepareErr answers the operator with the reason and has it logged. The
// error of a failed step names the step and what Proxmox said, never a token.
func runnerPrepareErr(err error) *httpx.HTTPError {
	status, msg := http.StatusConflict, ""
	var conflict *pve.ConflictError
	var refused *pve.ApplyRefused
	switch {
	case errors.As(err, &conflict):
		msg = conflict.Error()
	case errors.As(err, &refused):
		msg = refused.Error()
	case errors.Is(err, pve.ErrRunnerVMIdentity):
		msg = "Cannot verify dedicated runner pool, online nodes or nonoverlapping SDN configuration"
	default:
		status, msg = http.StatusServiceUnavailable, "Runner preparation stopped: "+err.Error()
	}
	return httpx.NewError(status, status, msg).WithCause(err)
}
