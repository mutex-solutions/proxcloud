package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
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
// The deferred cleanup of the request only releases undispatched reservations.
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

// The inventory read can straddle a successful publication: this exact
// receipt in the cluster row proves the same transaction removed this hold.
// A row adopted by sync after an uncertain create carries no such proof.
func clusterClaimCovered(r PVEReservation, rows []cloud.CloudResource) (bool, error) {
	c := r.ClusterClaim
	if c == nil {
		return false, nil
	}
	for _, row := range rows {
		if row.Type != cloud.TypeKubernetesCluster || row.ServiceID != c.ServiceID || row.ExternalID != c.ClusterID {
			continue
		}
		if row.ProjectID != r.ProjectID || c.Generation == "" || row.Data["gpuClaimGeneration"] != c.Generation {
			return false, errGPUClaim
		}
		return true, nil
	}
	return false, nil
}
