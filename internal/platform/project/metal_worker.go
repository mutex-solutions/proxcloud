package project

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// MetalWorkerCheck returns observations only, not a reservation. There is no
// write hook, bootstrap identity, cluster change or hardware operation here.
func (h *Handler) MetalWorkerCheck(ctx context.Context, site, leaseID string, in metal.WorkerCheck) (metal.WorkerReport, error) {
	return h.checkMetalWorker(ctx, site, leaseID, in, nil)
}

type workerCommit func(context.Context, metal.WorkerCandidate, metal.WorkerReport, kamaji.WorkerSnapshot, *cloud.CloudResource, *externalservice.ExternalService, *externalservice.ExternalService) error

func (h *Handler) checkMetalWorker(ctx context.Context, site, leaseID string, in metal.WorkerCheck, commit workerCommit) (metal.WorkerReport, error) {
	var empty metal.WorkerReport
	if h.metalNetwork == nil || h.sdnLock == nil || h.publicIPs == nil || h.kamajiFor == nil || h.pveFor == nil {
		return empty, httpx.NewError(503, 503, "Worker checks unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c, err := h.metalNetwork.WorkerCandidate(ctx, leaseID, site, in)
	if err != nil {
		return empty, err
	}
	b := c.Binding
	work, release, err := h.placeLockRequest(ctx, b.ServiceID)
	if err != nil {
		return empty, err
	}
	defer release()
	p, err := h.svc.GetProjectByID(work, in.ProjectID)
	if err != nil {
		return empty, err
	}
	compute, err := h.esSvc.Get(work, b.ServiceID)
	if err != nil {
		return empty, err
	}
	if !h.metalProviderOK(p, compute, site) || !metalSubnetEligible(compute.PVENetworkConfig(), b.NetworkRequest) {
		return empty, metal.ErrConflict
	}
	cr, err := h.cloud.FindByID(work, in.ClusterRowID)
	if err != nil {
		return empty, err
	}
	if cr == nil || cr.Type != cloud.TypeKubernetesCluster || cr.ProjectID != in.ProjectID || cr.Region != site || !p.HasService(cr.ServiceID) || cr.ExternalID == "" {
		return empty, metal.ErrConflict
	}
	es, err := h.esSvc.Get(work, cr.ServiceID)
	if err != nil {
		return empty, err
	}
	if !es.IsKamaji() || es.Status != externalservice.StatusPublic && es.Status != externalservice.StatusPrivate {
		return empty, metal.ErrConflict
	}
	ks, err := h.kamajiFor(es)
	if err != nil || ks == nil || ks.AppLock == nil {
		return empty, httpx.NewError(503, 503, "Cluster readback unavailable")
	}
	work, unlock, err := ks.HoldApp(work, cr.ExternalID)
	if err != nil {
		return empty, err
	}
	defer unlock()
	snap, err := ks.WorkerSnapshot(work, in.ProjectID, cr.ExternalID, kamajiMaxWorkers-1)
	if err != nil {
		return empty, httpx.NewError(409, 409, "Cannot verify cluster identity or room for one physical worker")
	}
	rows, err := h.publicIPs.ForServer(work, b.ServiceID, kamajiReservation(cr.ExternalID))
	if err != nil {
		return empty, err
	}
	if !workerNetworkMatches(c, cr.ExternalID, compute.PoolFor(in.ProjectID), snap, rows) {
		return empty, metal.ErrConflict
	}
	ps, err := h.pveFor(compute)
	if err != nil || ps == nil {
		return empty, httpx.NewError(503, 503, "EVPN readback unavailable")
	}
	if err := ps.CheckMetalVNet(work, in.ProjectID, b.VNet, b.CIDR, c.ProxmoxNode); err != nil {
		return empty, pveVolumeErr(err)
	}
	// A return may have started during either provider read. Never reinterpret
	// the stale delivered snapshot as still holding the machine.
	now, err := h.metalNetwork.WorkerCandidate(work, leaseID, site, in)
	if err != nil {
		return empty, err
	}
	if now != c {
		return empty, metal.ErrConflict
	}
	if err := work.Err(); err != nil {
		return empty, err
	}
	report := metal.WorkerReport{LeaseID: leaseID, Generation: in.Generation, Revision: in.Revision, ClusterRowID: cr.ID, ApplicationUID: snap.ApplicationUID, VMWorkersAtMaximum: snap.VMMaximum}
	if commit != nil {
		if ks.WorkerChangeGuard == nil || ks.WorkerReleaseGuard == nil || ks.LifecycleStore == nil || ks.Config().Lifecycle == nil {
			return empty, metal.ErrConflict
		}
		a, err := ks.LifecycleStore.LookupClusterLifecycle(work, es.ID, in.ProjectID, cr.ExternalID)
		if err != nil {
			return empty, err
		}
		if err := ks.CheckWorkerRegistration(work, a, report.ApplicationUID); err != nil {
			return empty, err
		}
		if err := commit(work, c, report, snap, cr, compute, es); err != nil {
			return empty, err
		}
	}
	return report, nil
}

// A lifecycle check must read the authoritative local delete/generation record
// in the insert transaction; the cluster row and Application GET alone cannot
// exclude a delayed teardown. Nil is an unconditional refusal, not a fallback.
type WorkerGenerationCheck func(ctx context.Context, serviceID, projectID, clusterID string) (*cloud.ClusterLifecycle, error)

func (h *Handler) RecordWorkerIntent(ctx context.Context, site, leaseID string, in metal.WorkerIntentRequest, actor string, lifecycle WorkerGenerationCheck) (metal.WorkerIntent, bool, error) {
	if lifecycle == nil || h.metalNetwork == nil {
		return metal.WorkerIntent{}, false, metal.ErrConflict
	}
	if saved, err := h.metalNetwork.WorkerIntent(ctx, leaseID, in.RequestID); err == nil {
		if saved.WorkerIntentRequest != in {
			return metal.WorkerIntent{}, false, metal.ErrConflict
		}
		return saved, false, nil
	} else if !errors.Is(err, metal.ErrNotFound) {
		return metal.WorkerIntent{}, false, err
	}
	var out metal.WorkerIntent
	var created bool
	_, err := h.checkMetalWorker(ctx, site, leaseID, in.WorkerCheck, func(work context.Context, c metal.WorkerCandidate, r metal.WorkerReport, _ kamaji.WorkerSnapshot, cr *cloud.CloudResource, compute, es *externalservice.ExternalService) error {
		if r.ApplicationUID != in.ApplicationUID {
			return metal.ErrConflict
		}
		current := func(ctx context.Context) error {
			p, err := h.svc.repo.findForUpdate(ctx, in.ProjectID)
			if err != nil {
				return err
			}
			if !p.HasService(es.ID) || !p.HasService(compute.ID) {
				return metal.ErrConflict
			}
			// The observer and final check refer to the same provider connection.
			// Compare decrypted typed configs in memory; never persist credentials.
			for _, seen := range []*externalservice.ExternalService{es, compute} {
				var raw externalservice.ExternalService
				found, err := h.cloud.DB().C("externalService").GetForUpdate(ctx, seen.ID, &raw)
				if err != nil {
					return err
				}
				if !found || raw.Type != seen.Type || raw.Status != seen.Status {
					return metal.ErrConflict
				}
				now := h.esSvc.Decrypt(&raw)
				if !reflect.DeepEqual(now.Config, seen.Config) || !reflect.DeepEqual(now.Secret, seen.Secret) {
					return metal.ErrConflict
				}
			}
			var now cloud.CloudResource
			found, err := h.cloud.DB().C("cloudResource").GetForUpdate(ctx, cr.ID, &now)
			if err != nil {
				return err
			}
			if !found || now.ServiceID != cr.ServiceID || now.ProjectID != in.ProjectID || now.ExternalID != cr.ExternalID || now.Region != site || now.Type != cloud.TypeKubernetesCluster {
				return metal.ErrConflict
			}
			a, err := lifecycle(ctx, es.ID, in.ProjectID, cr.ExternalID)
			if err != nil {
				return err
			}
			cfg := es.KamajiConfig()
			if !workerLifecycleMatches(a, cr, c, r, compute.PoolFor(in.ProjectID), cfg) {
				return metal.ErrConflict
			}
			return nil
		}
		var err error
		out, created, err = h.metalNetwork.RecordWorkerIntent(work, leaseID, in, c, r, es.ID, cr.ExternalID, actor, current)
		return err
	})
	return out, created, err
}

func workerLifecycleMatches(a *cloud.ClusterLifecycle, cr *cloud.CloudResource, c metal.WorkerCandidate, r metal.WorkerReport, pool string, cfg kamaji.Config) bool {
	return a != nil && cfg.Lifecycle != nil && cfg.Lifecycle.Valid() && cfg.Defaults.Shared == nil && a.Confirmed() && a.SecretUIDs[kamaji.CloudSecretName(cr.ExternalID)] != "" && a.DeleteID == "" && a.CreateID != "" && a.Target == *cfg.Lifecycle && a.ArgoNamespace == cfg.ArgoNamespace && a.RowID == cr.ID && a.ProjectID == c.Binding.ProjectID && a.ServiceID == cr.ServiceID && a.ClusterID == cr.ExternalID && a.ComputeID == c.Binding.ServiceID && a.ApplicationUID == r.ApplicationUID && a.Pool == pool && a.Bridge == c.Binding.VNet
}

func workerNetworkMatches(c metal.WorkerCandidate, clusterID, pool string, snap kamaji.WorkerSnapshot, rows []PublicIP) bool {
	b := c.Binding
	prefix, err := netip.ParsePrefix(b.CIDR)
	if err != nil || snap.ComputeID != b.ServiceID || snap.Region != c.Site || snap.Pool != pool || snap.Bridge != b.VNet || snap.Gateway != b.Gateway || snap.Prefix != prefix.Bits() || len(rows) != kamajiWorkerAddrs+kamajiLBAddrs || len(snap.Workers) != kamajiWorkerAddrs {
		return false
	}
	seen := map[string]bool{}
	for _, r := range rows {
		ip, err := netip.ParseAddr(r.IP)
		if err != nil || !prefix.Contains(ip) || r.IP == b.IP || r.IP == b.Gateway || seen[r.IP] || r.ProjectID != b.ProjectID || r.ServiceID != b.ServiceID || r.NetworkID != b.VNet || r.ServerID != kamajiReservation(clusterID) || r.NIC != ReservedNIC || r.Prefix != snap.Prefix {
			return false
		}
		seen[r.IP] = true
	}
	workers := kamajiWorkerPart(rows)
	slices.Sort(workers)
	chart := slices.Clone(snap.Workers)
	slices.Sort(chart)
	return slices.Equal(workers, chart)
}
