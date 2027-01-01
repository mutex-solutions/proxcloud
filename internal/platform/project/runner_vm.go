package project

import (
	"context"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// ReconcileRunnerVM advances a slot previously written by ReserveRunner. It
// is not a route or a service startup hook. New effects require a qualified
// site, refreshed project admission, and the existing quota reservation. The
// caller may still reconcile removals after admission, billing, or attachment
// has been revoked; an unidentifiable provider, node or guest stays held.
func (h *Handler) ReconcileRunnerVM(ctx context.Context, projectID, poolID, vmID string) error {
	return h.reconcileRunnerVM(ctx, projectID, poolID, vmID, false, false)
}

func (h *Handler) reconcileRunnerVM(ctx context.Context, projectID, poolID, vmID string, surplus, hostOnly bool) error {
	if h.cloud == nil || h.esSvc == nil || h.pveFor == nil {
		return runners.ErrBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	db := h.cloud.DB()
	s := runners.NewStore(db)
	return s.WithVMWork(ctx, projectID, poolID, vmID, func(work context.Context, p runners.Pool, v runners.VM, write func(runners.VM, runners.VM) error) error {
		now := func() time.Time { return time.Now().UTC() }
		if v.State == runners.Gone || hostOnly && !runnerListenerVMWork(p, v, false, now()) {
			return nil
		}
		var raw externalservice.ExternalService
		ok, err := db.C("externalService").Get(work, p.ServiceID, &raw)
		if err != nil || !ok {
			return runners.Refused("provider could not be read", err)
		}
		revision := externalservice.RawPVEObservationGeneration(&raw)
		// A saved change of the connection ends what makes a VM. Stop and delete go on: each proves the cluster's root
		// certificate, the build name and the UUID through the connection that is stored now.
		changed := v.ProviderRevision != "" && v.ProviderRevision != revision
		es, err := h.esSvc.Get(work, p.ServiceID)
		if err != nil {
			return err
		}
		if es == nil || !es.IsProxmox() || revision == "" || es.PVEPoolPrefix() == "" || strings.HasPrefix(runners.VMGroup, es.PVEPoolPrefix()) {
			return runners.Refused("provider is missing or its pool prefix covers the runner pool", nil)
		}
		ps, err := h.pveFor(es)
		if err != nil || ps == nil || ps.C == nil {
			return runners.Refused("provider has no usable Proxmox connection", nil)
		}
		provider := runnerPVEffects{ps.C, ps}
		if changed && v.State == runners.Starting && v.RunnerID == 0 { // it can never boot or register
			next := v
			next.State = runners.Removing
			if err := write(v, next); err != nil {
				return err
			}
			v = next
		}
		// One read of the group on GitHub serves this step; the project, its grant, the site and Proxmox are read each time.
		// The registrar reads the group again right before it mints.
		var group runners.Binding
		admit := func(ctx context.Context) error {
			if hostOnly {
				return runners.ErrBlocked
			}
			if changed {
				return runners.Refused("provider changed since the VM was reserved", nil)
			}
			if h.runnerGate == nil || h.pveReservations == nil || h.sdnLock == nil {
				return runners.Refused("runner controller is not running", nil)
			}
			if !group.PrivateOnly {
				b, err := h.proveRunnerGroup(ctx, projectID, p.Config)
				if err != nil {
					return runners.Refused("admission", err)
				}
				group = b
			}
			a, err := h.placeRunner(ctx, projectID, poolID, p.Config, group, &v)
			if err != nil || !a.VMQualified {
				return runners.Refused("admission", err)
			}
			return db.WithTx(ctx, func(tc context.Context) error {
				if err := db.LockXact(tc, pveQuotaLock(p.ServiceID, projectID)); err != nil {
					return err
				}
				var proj Project
				if ok, err := db.C("project").GetForUpdate(tc, projectID, &proj); err != nil || !ok || !proj.HasService(p.ServiceID) {
					return runners.Refused("project is not attached to the provider", err)
				}
				if err := h.checkRunnerRevision(tc, &proj, a.Binding); err != nil {
					return err
				}
				if err := h.sandboxBillingGate(tc, &proj); err != nil {
					return err
				}
				var current externalservice.ExternalService
				if ok, err := db.C("externalService").GetForUpdate(tc, p.ServiceID, &current); err != nil || !ok || current.IsDisabled() || externalservice.RawPVEObservationGeneration(&current) != revision {
					return runners.Refused("provider is disabled or changed since the VM was reserved", err)
				}
				if err := h.runnerReservation(tc, p); err != nil {
					return err
				}
				return s.VerifyVMAdmission(tc, p, v.ID, a)
			})
		}
		if v.Runtime != "" || (v.Prepared && v.State == runners.Starting && p.State == runners.Active && h.RunnerRuntimeConfigured() && time.Now().Before(v.Deadline)) {
			if v.ProviderRevision == "" {
				return runners.Refused("the VM has no provider revision", nil)
			} // do not retroactively attest an older clone
			if h.runnerRuntime.leases == nil {
				return runners.Refused("runner runtime is not configured", nil)
			} // never hand a runtime-owned slot to detached cleanup
			rt := runnerBootEffects{provider, h.runnerRuntime.leases}
			if hostOnly {
				return runners.ReconcileRuntimeHost(work, p, v, rt, write, now)
			}
			return runners.ReconcileRuntime(work, p, v, rt, h.runnerRuntime.registrar, write, admit, now, surplus)
		}
		if v.State == runners.Idle && v.Job == nil && p.State == runners.Draining && p.InstallationLosses == 2 {
			next := v
			next.State, next.RetireReason = runners.Removing, runners.UnconfirmedRemoval
			if err := write(v, next); err != nil {
				return err
			}
			v = next
		}
		if v.Cluster == "" && v.State == runners.Starting && v.ProviderRevision == "" {
			next := v
			next.ProviderRevision = revision
			if err := write(v, next); err != nil {
				return err
			}
			v = next
		}
		return runners.ReconcileVM(work, p, v, provider, write, admit, time.Now().UTC())
	})
}

type runnerPVEffects struct {
	*pve.Client
	svc *pve.Service
}

var _ runners.VMEffects = runnerPVEffects{}

func (e runnerPVEffects) PlanClone(ctx context.Context, p runners.Pool, v runners.VM) (pve.CloneOpts, string, error) {
	r := v.Placement
	if r.Node == "" || r.ServiceID != p.ServiceID || r.VCPUs != p.Size.VCPUs || r.RAMMiB != p.Size.RAMMiB || r.DiskGiB != p.Size.DiskGiB {
		return pve.CloneOpts{}, "", runners.ErrBlocked
	}
	if err := e.RunnerSource(ctx, r.Node, r.TemplateID, r.Version, r.Storage, r.DiskGiB); err != nil {
		return pve.CloneOpts{}, "", err
	}
	if pool, err := e.GetPool(ctx, runners.VMGroup); err != nil || pool == nil || pool.PoolID != runners.VMGroup {
		return pve.CloneOpts{}, "", runners.ErrBlocked
	}
	cluster := e.ClusterCAFingerprint(ctx, r.Node)
	if cluster == "" {
		return pve.CloneOpts{}, "", runners.ErrBlocked
	}
	return pve.CloneOpts{Name: v.BuildName, Pool: runners.VMGroup, Target: r.Node, Full: false}, cluster, nil
}

func (e runnerPVEffects) Clone(ctx context.Context, v runners.VM, o pve.CloneOpts, fence func(context.Context, int) error) (pve.UPID, error) {
	r := v.Placement
	if o.Name != v.BuildName || o.Pool != runners.VMGroup || o.Target != r.Node || o.Full || o.Storage != "" || e.ClusterCAFingerprint(ctx, r.Node) != v.Cluster {
		return "", runners.ErrBlocked
	}
	if err := e.RunnerSource(ctx, r.Node, r.TemplateID, r.Version, r.Storage, r.DiskGiB); err != nil {
		return "", err
	}
	return e.svc.CloneRunner(ctx, r.Node, r.TemplateID, o, fence)
}

func (e runnerPVEffects) CloneRunning(ctx context.Context, v runners.VM) (bool, error) {
	return e.TaskRunning(ctx, v.Placement.Node, v.Placement.TemplateID, "qmclone") // Proxmox logs a clone under its source
}

func runnerIdentity(v runners.VM) pve.RunnerVMIdentity {
	return pve.RunnerVMIdentity{Cluster: v.Cluster, Node: v.Placement.Node, Name: v.BuildName, UUID: v.UUID, VMID: v.VMID, TemplateID: v.Placement.TemplateID, Store: v.Placement.Storage}
}

func (e runnerPVEffects) Observe(ctx context.Context, v runners.VM) (pve.RunnerObservation, error) {
	return e.ObserveRunnerVM(ctx, runnerIdentity(v))
}

func (e runnerPVEffects) Prepare(ctx context.Context, p runners.Pool, v runners.VM, admit func(context.Context) error) error {
	r := v.Placement
	return e.PrepareRunnerVM(ctx, runnerIdentity(v), "pc-runner-"+p.ID, r.Storage, r.VCPUs, r.RAMMiB, r.DiskGiB, admit)
}

func (e runnerPVEffects) Stop(ctx context.Context, v runners.VM) (pve.UPID, error) {
	return e.StopRunnerVM(ctx, runnerIdentity(v))
}

func (e runnerPVEffects) Delete(ctx context.Context, v runners.VM) (pve.UPID, error) {
	return e.DeleteRunnerVM(ctx, runnerIdentity(v), v.Placement.Storage)
}
