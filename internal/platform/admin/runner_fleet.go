package admin

import (
	"context"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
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
		out = append(out, map[string]any{"id": p.ID, "name": p.Name, "projectId": p.ProjectID, "serviceId": p.ServiceID, "state": p.State, "minIdle": p.MinIdle, "max": p.Max, "assignedWaiting": p.Waiting(), "observedAt": p.Observed, "counts": counts[p.ID]})
	}
	httpx.OK(w, map[string]any{"pools": out, "nodesByService": nodes, "live": len(vms), "sites": runnerSiteViews(h.runnerSites)})
}

// runnerSiteViews names each admitted site as measured or on trial.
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
