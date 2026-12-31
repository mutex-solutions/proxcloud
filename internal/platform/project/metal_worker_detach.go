package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// DetachMetalWorker records an operator's detach. The loop of the ports carries it on, also after a restart.
func (h *Handler) DetachMetalWorker(ctx context.Context, leaseID, requestID string, in metal.DetachRequest, actor string) (metal.WorkerIntent, bool, error) {
	if h.metalNetwork == nil {
		return metal.WorkerIntent{}, false, metal.ErrConflict
	}
	out, changed, err := h.metalNetwork.DetachWorker(ctx, leaseID, requestID, in, actor)
	h.wakeMetalPorts()
	return out, changed, err
}

// ReconcileMetalDetach is one pass over one detach. Every step can be repeated, so a pass that was cut off is only made
// again.
func (h *Handler) ReconcileMetalDetach(ctx context.Context, hold metal.WorkerIntent) error {
	if h.sdnLock == nil || h.kamajiFor == nil || h.pveFor == nil {
		return httpx.NewError(503, 503, "Metal worker detach is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	ctx, release, ok, err := h.lockMetalWorker(ctx, hold.LeaseID, 0)
	if err != nil || !ok {
		return err
	}
	defer release()
	if hold, err = h.metalNetwork.WorkerIntent(ctx, hold.LeaseID, hold.RequestID); err != nil || hold.State != metal.WorkerLeaving || hold.Detach == nil {
		return err
	}
	es, err := h.esSvc.Get(ctx, hold.ServiceID)
	if err != nil {
		return err
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return err
	}
	d := metalDetach{hold: hold, store: h.metalNetwork,
		tenant: func(ctx context.Context) (*kamajik8s.Client, error) {
			kc, err := ks.TenantKubeconfig(ctx, hold.ProjectID, hold.ClusterID)
			if err != nil {
				return nil, err
			}
			return kamajik8s.New(string(kc))
		},
		fence: func(ctx context.Context) error {
			// A bind that is still writing holds both locks. What it wrote is there to remove once they are free.
			ctx, unlock, err := ks.HoldApp(ctx, hold.ClusterID)
			if err != nil {
				return err
			}
			defer unlock()
			return h.withMetalPort(ctx, hold.LeaseID, func(ctx context.Context) error {
				port, err := h.metalPort(ctx, hold.LeaseID)
				if err != nil {
					return err
				}
				return errors.Join(port.FenceWorker(ctx), port.RemoveMetalWorkerPeer(ctx, hold.ProjectID, hold.ClusterID, hold.LeaseID))
			})
		},
		unplace: func(ctx context.Context) (bool, error) {
			return ks.ClearMetalWorkerPolicy(ctx, hold.ProjectID, hold.ClusterID, hold.ApplicationUID, hold.RequestID)
		},
	}
	return d.run(ctx)
}

// metalDetach is one pass. tenant is the customer's cluster, fence and unplace are the two sides of what bind made.
type metalDetach struct {
	hold  metal.WorkerIntent
	store interface {
		StepWorkerDetach(ctx context.Context, held metal.WorkerIntent, step metal.DetachStep, waiting string) error
		ReleaseWorker(ctx context.Context, held metal.WorkerIntent) error
		metalTokenLedger
		WithdrawWorkerJoin(ctx context.Context, held metal.WorkerIntent, reason string) error
	}
	tenant  func(context.Context) (*kamajik8s.Client, error)
	fence   func(context.Context) error
	unplace func(context.Context) (applied bool, err error)
}

func detachWait(format string, a ...any) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(format, a...))
}

// run records what a pass could not finish. The operator reads it with the intent.
func (d *metalDetach) run(ctx context.Context) error {
	err := d.advance(ctx)
	if err == nil || ctx.Err() != nil {
		return err
	}
	reason := metalPortReason(err)
	if reason == metalPortUnverified {
		reason = "The cluster or Proxmox did not answer. The detach goes on when it does"
	}
	if reason == d.hold.Detach.WaitingFor {
		return nil
	}
	slog.Warn("Metal worker detach waits", "lease", d.hold.LeaseID, "step", d.hold.Detach.Step, "err", err)
	return d.save(ctx, d.hold.Detach.Step, reason)
}

func (d *metalDetach) save(ctx context.Context, step metal.DetachStep, waiting string) error {
	if err := d.store.StepWorkerDetach(ctx, d.hold, step, waiting); err != nil {
		return err
	}
	now := *d.hold.Detach
	now.Step, now.WaitingFor = step, waiting
	d.hold.Detach = &now
	return nil
}

func (d *metalDetach) advance(ctx context.Context) error {
	var tenant *kamajik8s.Client
	connect := func() error {
		if tenant != nil {
			return nil
		}
		t, err := d.tenant(ctx)
		if err != nil {
			return err
		}
		tenant = t
		return endMetalJoin(ctx, tenant, d.store, d.hold, time.Now()) // before anything else, so that nothing joins behind it
	}
	if d.hold.Detach.Step == metal.DetachDrain {
		if err := connect(); err != nil {
			return err
		}
		if err := d.drain(ctx, tenant); err != nil {
			return err
		}
		if err := d.save(ctx, metal.DetachReset, ""); err != nil {
			return err
		}
	}
	if d.hold.Detach.Step == metal.DetachReset {
		if err := connect(); err != nil {
			return err
		}
		node, err := d.node(ctx, tenant)
		if err != nil {
			return err
		}
		if node != nil && nodeReady(node) {
			return detachWait("The machine is drained. Run reset_script on it as root. The detach goes on when its kubelet has stopped")
		}
		if err := d.save(ctx, metal.DetachFence, ""); err != nil {
			return err
		}
	}
	// First the access: a kubelet that still runs could make its Node again. It needs no answer of the cluster.
	if err := d.fence(ctx); err != nil {
		return err
	}
	if d.hold.Detach.ClusterLost { // the block of the fence stays: nothing has shown that the machine's access ended
		if err := d.takePlacement(ctx); err != nil {
			return err
		}
		return d.store.ReleaseWorker(ctx, d.hold)
	}
	if err := connect(); err != nil {
		return err
	}
	node, err := d.node(ctx, tenant)
	if err != nil {
		return err
	}
	if node != nil {
		if err := tenant.DeleteNode(ctx, d.hold.NodeName, d.hold.NodeUID); err != nil {
			return err
		}
	}
	if err := d.takePlacement(ctx); err != nil {
		return err
	}
	// The chart no longer has the policies, but nothing takes them out of the cluster.
	for _, kind := range []string{"validatingadmissionpolicybindings", "validatingadmissionpolicies"} {
		for _, name := range []string{"proxcloud-metal-node", "proxcloud-metal-scratch", "proxcloud-metal-scheduler"} {
			if err := tenant.DeleteClusterScoped(ctx, "admissionregistration.k8s.io", "v1", kind, name); err != nil {
				return err
			}
		}
	}
	if node, err = tenant.GetClusterScoped(ctx, "", "v1", "nodes", d.hold.NodeName); err != nil {
		return err
	}
	if node != nil {
		return detachWait("Node %s is still in the cluster", d.hold.NodeName)
	}
	return d.store.ReleaseWorker(ctx, d.hold)
}

// takePlacement ends without error once ArgoCD has applied the cluster without the machine.
func (d *metalDetach) takePlacement(ctx context.Context) error {
	applied, err := d.unplace(ctx)
	if d.hold.Detach.ClusterLost && errors.Is(err, kamaji.ErrNoCluster) {
		return nil // its Application is gone, too
	}
	if err == nil && !applied {
		err = detachWait("ArgoCD is applying the cluster without the machine's placement")
	}
	return err
}

// node is the machine's Node, or nil when the cluster has none, as when it never joined. A Node whose UID was never
// recorded is taken for the machine's by its leased address and the labels that admission demands of that name.
func (d *metalDetach) node(ctx context.Context, tenant *kamajik8s.Client) (map[string]any, error) {
	node, err := tenant.GetClusterScoped(ctx, "", "v1", "nodes", d.hold.NodeName)
	if err != nil || node == nil {
		return nil, err
	}
	ip, uid := nodeInternalIP(node), nodeStr(node, "metadata", "uid")
	if ip == "" { // a kubelet that was cut off before its first report
		ip = d.hold.Binding.IP
	}
	switch {
	case d.hold.NodeUID == uid && uid != "":
		return node, nil
	case d.hold.NodeUID != "" || uid == "" || !isBoundMetalNode(d.hold, node, ip):
		return nil, detachWait("Node %s is not the one that this machine joined as. Check it and delete it in the cluster, then the detach goes on", d.hold.NodeName)
	}
	d.hold.NodeUID = uid
	return node, d.save(ctx, d.hold.Detach.Step, d.hold.Detach.WaitingFor)
}

// drain ends without error only when no pod but those of DaemonSets is left and no volume is in use.
func (d *metalDetach) drain(ctx context.Context, tenant *kamajik8s.Client) error {
	name := d.hold.NodeName
	node, err := d.node(ctx, tenant)
	if err != nil {
		return err
	}
	var refused, left, volumes []string
	if node != nil {
		if spec, _ := node["spec"].(map[string]any); spec["unschedulable"] != true {
			if err := tenant.SetNodeUnschedulable(ctx, name, true); err != nil {
				return err
			}
		}
		pods, err := tenant.ListPodsOnNode(ctx, name)
		if err != nil {
			return err
		}
		for _, pod := range pods {
			meta, _ := pod["metadata"].(map[string]any)
			ns, podName := nodeStr(meta, "namespace"), nodeStr(meta, "name")
			id := ns + "/" + podName
			if phase := nodeStr(pod, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
				continue
			}
			if staysOnNode(meta) {
				if podHasClaim(pod) {
					volumes = append(volumes, "pod "+id)
				}
				continue
			}
			if meta["deletionTimestamp"] == nil {
				err := tenant.EvictPod(ctx, ns, podName, nodeStr(meta, "uid"))
				var api *kamajik8s.APIError
				switch {
				case errors.As(err, &api) && api.Status == http.StatusTooManyRequests:
					refused = append(refused, id)
					continue
				case kamajik8s.NotFound(err):
					continue
				case err != nil:
					return err
				}
			}
			left = append(left, id)
		}
	}
	if len(refused) > 0 {
		return detachWait("A pod disruption budget keeps these pods on the machine: %s. Change the budget, or detach with force", names(refused))
	}
	if len(left) > 0 {
		return detachWait("Waiting for these pods to end on the machine: %s", names(left))
	}
	// The kubelet leaves out a claim that it cannot measure, so its answer alone does not prove that all are gone.
	attached, err := tenant.ListCRsAllNamespaces(ctx, "storage.k8s.io", "v1", "volumeattachments", "")
	if err != nil {
		return err
	}
	for _, a := range attached {
		if nodeStr(a, "spec", "nodeName") == name {
			volumes = append(volumes, "attachment "+nodeStr(a, "metadata", "name"))
		}
	}
	if node != nil {
		if node, err = d.node(ctx, tenant); err != nil { // as it is after the pods have gone
			return err
		}
		status, _ := node["status"].(map[string]any)
		used, _ := status["volumesInUse"].([]any)
		for _, v := range used {
			volumes = append(volumes, fmt.Sprint(v))
		}
		claims, err := tenant.NodeClaims(ctx, name)
		if err != nil {
			return fmt.Errorf("volumes of the machine: %w", err)
		}
		for _, c := range claims {
			volumes = append(volumes, "claim "+c.Namespace+"/"+c.Claim)
		}
	}
	if len(volumes) > 0 {
		return detachWait("Volumes are still in use on the machine: %s", names(volumes))
	}
	return nil
}

func names(s []string) string {
	const most = 20
	if len(s) > most {
		return fmt.Sprintf("%s and %d more", strings.Join(s[:most], ", "), len(s)-most)
	}
	return strings.Join(s, ", ")
}

// staysOnNode: the eviction of a DaemonSet's pod only makes another one, and a static pod is the kubelet's.
func staysOnNode(meta map[string]any) bool {
	owners, _ := meta["ownerReferences"].([]any)
	return nodeStr(meta, "annotations", "kubernetes.io/config.mirror") != "" || slices.ContainsFunc(owners, func(o any) bool {
		owner, _ := o.(map[string]any)
		return owner["kind"] == "DaemonSet" && owner["controller"] == true
	})
}

func podHasClaim(pod map[string]any) bool {
	spec, _ := pod["spec"].(map[string]any)
	volumes, _ := spec["volumes"].([]any)
	return slices.ContainsFunc(volumes, func(v any) bool {
		volume, _ := v.(map[string]any)
		return volume["persistentVolumeClaim"] != nil || volume["ephemeral"] != nil
	})
}
