package project

import (
	"context"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// lbUnsettle notes on the row of a tenant's balancer that the platform has something to bring it. An apply takes the note
// off when it finds the balancer in order (lbApplyWhen). What goes on with it, lbConverge and lbRetry, lives in the memory of
// one process; the note is what another one goes on by (ResumeLoadBalancers). Each new piece of work has a stamp of its own.
// The Services of a cluster's balancer come again with its controller's next send, so its row has no note.
func lbUnsettle(lb *loadBalancer) {
	if lb.Cluster == nil {
		lb.UnsettledSince = time.Now().UTC().Format(time.RFC3339Nano)
	}
}

// lbOwed says that a tenant's balancer is still to be brought in line. One in BUILD is, also from a release without the note.
func lbOwed(lb *loadBalancer) bool {
	return lb.Cluster == nil && lb.CreateJob == "" && (lb.UnsettledSince != "" || lb.Replacing != "" || lb.Status == lbStatusBuild)
}

// ResumeLoadBalancers is a maintenance job: it goes on with the balancers that a stopped portal, this one before its restart or
// another replica, was bringing in line. It only reads the rows and starts the platform's own retries (lbRetry) for those
// that wait, so it is over at once, and a stop during it holds up no later run.
//
// The retries look at the row again under the balancer's lock, where one that is settled by then costs no call to Proxmox
// and no two replicas push at the same time. Each process follows a piece of work once: what cannot be settled (a host that
// is down) is left to the services sync and the next change, as before. A balancer in BUILD is followed until it is ACTIVE or
// its time is over, as lbConverge does.
func (h *Handler) ResumeLoadBalancers(ctx context.Context) {
	if h.sdnLock == nil {
		return
	}
	rows, err := h.cloud.FindByType(ctx, cloud.TypeLoadBalancer)
	if err != nil {
		slog.Error("load balancer: find those to go on with", "err", err)
		return
	}
	for i := range rows {
		if err := h.lbResume(ctx, &rows[i]); err != nil {
			slog.Warn("load balancer: go on after a stop", "project", rows[i].ProjectID, "lb", rows[i].ExternalID, "err", err)
		}
	}
}

func (h *Handler) lbResume(ctx context.Context, row *cloud.CloudResource) error {
	lb, err := lbOfRow(row)
	if err != nil {
		return err
	}
	if lb.Cluster != nil {
		return h.lbResumeDrain(ctx, lb.Cluster.ID)
	}
	if !lbOwed(lb) {
		return nil
	}
	ext := row.ExternalID
	if _, running := h.lbRetries.Load(ext); running {
		return nil
	}
	if lb.Status != lbStatusBuild && h.lbResumed(ext, lb.UnsettledSince+lb.Replacing) {
		return nil
	}
	if lb.Replacing != "" { // a replace that runs, in whichever replica, holds this lock to its end and applies by itself
		_, release, ok, err := h.lbBuildLock(ctx, ext)
		if err != nil || !ok {
			return err
		}
		release()
	}
	proj, err := h.svc.GetProjectByID(ctx, row.ProjectID)
	if err != nil || proj.Status != StatusEnabled {
		return err
	}
	es, err := h.esSvc.Get(ctx, row.ServiceID)
	if err != nil {
		return err
	}
	h.lbResumes.Store(ext, lb.UnsettledSince+lb.Replacing)
	h.lbRetryApply(es, proj, ext, func(lb *loadBalancer) (bool, error) { return lbOwed(lb), nil })
	return nil
}

// lbResumed says that this process went on with this piece of work already.
func (h *Handler) lbResumed(key, work string) bool {
	last, ok := h.lbResumes.Load(key)
	return ok && last == any(work)
}

// lbResumeDrain ends a worker's early removal that ran out (lbDrainExpire) where the process that kept the time is gone and the
// cluster's controller, whose next send would end it, is silent too.
func (h *Handler) lbResumeDrain(ctx context.Context, clusterID string) error {
	if h.lbGW == nil {
		return nil
	}
	st, err := h.lbGW.State(ctx, clusterID)
	if err != nil || st == nil || st.UpdatedAt == nil || len(st.DrainMembers) == 0 || lbDrainMembers(st) != nil {
		return err
	}
	work := st.UpdatedAt.Format(time.RFC3339Nano)
	if !h.lbResumed(clusterID, work) {
		h.lbResumes.Store(clusterID, work)
		go h.lbClusterConverge(context.WithoutCancel(ctx), clusterID, false)
	}
	return nil
}

// lbRetryApply queues the platform's own retries (lbRetry) of a tenant's balancer, unless they run already. due is lbApplyWhen's.
func (h *Handler) lbRetryApply(es *externalservice.ExternalService, proj *Project, externalID string, due func(*loadBalancer) (bool, error)) {
	h.lbRetry(externalID, func(ctx context.Context) bool {
		// It builds nothing, so it is bound as an apply's lock is.
		ctx, cancel := context.WithTimeout(ctx, lbLockMaxFor)
		defer cancel()
		status, waiting, err := h.lbApplyWhen(ctx, es, proj, externalID, due)
		if err != nil {
			slog.Warn("load balancer: retry of an apply", "project", proj.ID, "lb", externalID, "err", err)
		}
		return waiting || err != nil || (status != "" && status != lbStatusActive)
	})
}
