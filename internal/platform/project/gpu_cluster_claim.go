package project

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Only new clusters have a portal-minted instance generation here. An edit
// with no immutable Application generation retains its existing quota gate.
type clusterGPUClaim struct {
	Generation string `json:"generation"`
	ClusterID  string `json:"clusterId"`
	ServiceID  string `json:"serviceId"` // Kubernetes service, not worker compute
}
type gpuCreateClaims struct {
	owner            clusterGPUClaim
	project, compute string
	ids              []string
}
type gpuCreateKey struct{}

func newGPUCreateClaims(ctx context.Context, project, compute, service, cluster string) (context.Context, *gpuCreateClaims) {
	b := &gpuCreateClaims{owner: clusterGPUClaim{Generation: pgdoc.NewID(), ClusterID: cluster, ServiceID: service}, project: project, compute: compute}
	return context.WithValue(ctx, gpuCreateKey{}, b), b
}

func (b *gpuCreateClaims) matches(r PVEReservation) bool {
	return b != nil && b.project != "" && b.compute != "" && b.owner.Generation != "" && b.owner.ClusterID != "" && b.owner.ServiceID != "" && r.ProjectID == b.project && r.ServiceID == b.compute && r.GPUCount > 0 && r.GPUModel != "" && r.ClusterClaim != nil && *r.ClusterClaim == b.owner
}

// Before a provider write, promote ALL admitted models to non-expiring holds.
// The deferred cleanup of the request releases undispatched reservations, and settleClusterClaims the others.
func (h *Handler) clusterClaimCheckpoint(ctx context.Context, b *gpuCreateClaims, publish bool) error {
	if len(b.ids) == 0 {
		return nil
	}
	if h.pveReservations == nil {
		return errGPUClaim
	}
	col := h.pveReservations.col
	return col.DB().WithTx(ctx, func(tc context.Context) error {
		for _, id := range b.ids {
			var r PVEReservation
			found, err := col.GetForUpdate(tc, id, &r)
			if err != nil {
				return err
			}
			if !found || !b.matches(r) {
				return errGPUClaim
			}
			if publish {
				if !r.Dispatched {
					return errGPUClaim
				}
				if _, err = col.DeleteByID(tc, id); err != nil {
					return err
				}
			} else if !r.Dispatched {
				if !r.ExpiresAt.After(time.Now().UTC()) {
					return errGPUClaim
				}
				if _, err = col.SetByID(tc, id, pgdoc.M{"dispatched": true}, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// The rows were read after the hold. A row with this generation proves that the hold has gone meanwhile (publish). A row
// without one was made by the sync from the cluster's Application, so the cluster counts by its live values: the ID is random
// and belongs to this create alone. A row whose create is unconfirmed proves no Application, so the hold counts in full.
func clusterClaimCovered(r PVEReservation, rows []cloud.CloudResource) bool {
	c := r.ClusterClaim
	if c == nil {
		return false
	}
	for _, row := range rows {
		if row.Type != cloud.TypeKubernetesCluster || row.ProjectID != r.ProjectID || row.ServiceID != c.ServiceID || row.ExternalID != c.ClusterID {
			continue
		}
		if generation, _ := row.Data["gpuClaimGeneration"].(string); generation != "" {
			return generation == c.Generation
		}
		cluster, _ := row.Data["cluster"].(map[string]any)
		return cluster["status"] != "CREATE_UNCONFIRMED"
	}
	return false
}

// settleClusterClaims drops what the create of a cluster still holds once nothing needs it: the cluster has no Application, or
// one that is being deleted (its nodes count by their rows), or it has a row and an Application, whose values count. An
// Application without a row keeps the holds, and so does one that cannot be read. The create must be over, or be the caller.
func (h *Handler) settleClusterClaims(ctx context.Context, ks *kamaji.Service, projectID, clusterID string) error {
	if h.pveReservations == nil {
		return nil
	}
	claims := pgdoc.M{"projectId": projectID, "clusterClaim.serviceId": ks.ServiceID(), "clusterClaim.clusterId": clusterID}
	if held, err := h.pveReservations.col.Exists(ctx, claims); err != nil || !held {
		return err
	}
	_, _, err := ks.LiveValues(ctx, clusterID)
	switch {
	case errors.Is(err, kamaji.ErrNoCluster):
	case err == nil || errors.Is(err, cloud.ErrClusterLifecycle): // it is there, for the latter with an unconfirmed create
		row, err := h.cloud.FindByServiceIDAndExternalID(ctx, ks.ServiceID(), clusterID)
		if err != nil || row == nil || row.ProjectID != projectID {
			return err
		}
	default:
		return err
	}
	n, err := h.pveReservations.col.DeleteMany(ctx, claims)
	if n > 0 {
		slog.Info("gpu quota: released what the create of a cluster still held", "project", projectID, "cluster", clusterID, "holds", n)
	}
	return err
}

// SweepGPUClaims is the maintenance job gpuQuotaHolds: it settles the holds of creates that ended without doing so, as
// when the API stopped or the management cluster did not answer.
func (h *Handler) SweepGPUClaims(ctx context.Context) {
	if h.pveReservations == nil {
		return
	}
	h.sweepVMGPUClaims(ctx)
	var held []PVEReservation
	if err := h.pveReservations.col.Find(ctx, pgdoc.M{"clusterClaim": pgdoc.M{"$exists": true}, "dispatched": true}, &held); err != nil {
		slog.Warn("gpu quota: list the holds of cluster creates", "err", err)
		return
	}
	away := map[string]bool{} // management clusters that did not answer: each is waited for once
	for _, r := range held {
		if c := r.ClusterClaim; r.ExpiresAt.Before(time.Now()) && !away[c.ServiceID] {
			if err := h.sweepClusterGPUClaim(ctx, r); err != nil {
				away[c.ServiceID] = errors.Is(err, kamajik8s.ErrUnreachable)
				slog.Warn("gpu quota: a cluster's create still holds GPUs, the next run looks again", "project", r.ProjectID, "service", c.ServiceID,
					"cluster", c.ClusterID, "model", r.GPUModel, "count", r.GPUCount, "err", err)
			}
		}
	}
}

func (h *Handler) sweepClusterGPUClaim(ctx context.Context, r PVEReservation) error {
	ks, err := h.kamajiByID(ctx, r.ClusterClaim.ServiceID)
	if err != nil {
		return err
	}
	// The create has this lock from before its hold until its row is there.
	ctx, unlock, err := ks.HoldCreate(ctx, r.ClusterClaim.ClusterID)
	if err != nil {
		return err
	}
	defer unlock()
	return h.settleClusterClaims(ctx, ks, r.ProjectID, r.ClusterClaim.ClusterID)
}
