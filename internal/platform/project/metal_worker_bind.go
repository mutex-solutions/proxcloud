package project

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

const metalVMLabel = "node-restriction.kubernetes.io/proxcloud-vm"
const metalLBExclude = "node.kubernetes.io/exclude-from-external-load-balancers"

// BindMetalWorker is repeatable after Argo or Proxmox finishes a partial write.
// No bootstrap material is issued here; join must verify this same policy before issuance.
func (h *Handler) BindMetalWorker(ctx context.Context, site, leaseID, requestID, actor string) (metal.WorkerIntent, error) {
	if h.metalNetwork == nil || h.sdnLock == nil {
		return metal.WorkerIntent{}, metal.ErrConflict
	}
	out, err := h.metalNetwork.WorkerIntent(ctx, leaseID, requestID)
	if err != nil {
		return out, err
	}
	if out.Cancellation != nil || (out.State != metal.WorkerPlanned && out.State != metal.WorkerJoining) {
		return out, metal.ErrConflict
	}
	lease, err := h.metalNetwork.Lease(ctx, leaseID)
	if err != nil {
		return out, err
	}
	check := out.WorkerCheck
	check.Revision = lease.Revision
	_, err = h.checkMetalWorker(ctx, site, leaseID, check, func(work context.Context, c metal.WorkerCandidate, rep metal.WorkerReport, snap kamaji.WorkerSnapshot, cr *cloud.CloudResource, compute, es *externalservice.ExternalService) error {
		if c.Binding != out.Binding || c.MachineID != out.MachineID || cr.ExternalID != out.ClusterID || es.ID != out.ServiceID || rep.ApplicationUID != out.ApplicationUID {
			return metal.ErrConflict
		}
		if !kamaji.ChartHasMetalWorker(snap.ChartVersion) {
			return fmt.Errorf("%w: apply the Metal-capable platform chart update before binding", metal.ErrConflict)
		}
		ks, err := h.kamajiFor(es)
		if err != nil {
			return err
		}
		endpoint, err := ks.WorkerEndpoint(work, out.ProjectID, out.ClusterID)
		if err != nil {
			return err
		}
		if endpoint.String() == c.Binding.IP || slices.Contains(snap.Workers, endpoint.String()) {
			return metal.ErrConflict
		}
		work, release, acquired, err := h.lockMetalPort(work, leaseID, 3*time.Second)
		if err != nil {
			return err
		}
		if !acquired {
			return fmt.Errorf("%w: the Metal port is busy", metal.ErrConflict)
		}
		defer release()
		if err := h.checkMetalFence(work); err != nil {
			return err
		}
		row, err := h.metalNetwork.Port(work, leaseID)
		if err != nil {
			return err
		}
		if !row.Open() || row.Seen != metal.PortCustomer || !row.Verified {
			return fmt.Errorf("%w: the lease needs a verified open customer port", metal.ErrConflict)
		}
		port, err := h.metalPort(work, leaseID)
		if err != nil {
			return err
		}
		if err := h.checkMetalPort(work, port, false); err != nil {
			return metalPortErr(err)
		}
		ps, fw, addrs, err := h.workerFirewallTarget(work, ks, out.ClusterID)
		if err != nil {
			return err
		}
		if fw.ProjectID != out.ProjectID || !slices.Equal(sorted(fw.Workers), sorted(snap.Workers)) || slices.Contains(addrs, endpoint.String()) {
			return metal.ErrConflict
		}
		workerFirewallMu.Lock()
		defer workerFirewallMu.Unlock()
		work, unlock, err := lockWorkerFirewall(work, ps)
		if err != nil {
			return err
		}
		defer unlock()
		protected, err := workerFirewallReport(work, ps, fw, addrs)
		if err != nil {
			return err
		}
		if !protected.Enforced || !protected.Protected || len(protected.Workers) == 0 || slices.ContainsFunc(protected.Workers, func(w pve.WorkerState) bool { return !w.Secured }) {
			return fmt.Errorf("%w: enable and verify the cluster's VM worker firewall first", metal.ErrConflict)
		}
		observed, err := port.Observe(work)
		if err != nil {
			return metalPortErr(err)
		}
		if observed.Stage != metal.PortCustomer || !observed.Forwarding {
			return metal.ErrConflict
		}
		if err := h.metalNetwork.BeginWorkerBinding(work, out, c, lease.Revision, endpoint, actor); err != nil {
			return err
		}
		ip, err := netip.ParseAddr(out.Binding.IP)
		if err != nil {
			return metal.ErrConflict
		}
		node := metal.WorkerNodeName(leaseID)
		changed, err := ks.SetMetalWorkerPolicy(work, out.ProjectID, out.ClusterID, out.ApplicationUID, requestID, node, ip)
		if err != nil {
			return err
		}
		if changed {
			return fmt.Errorf("%w: Metal worker placement is syncing; retry this bind after it settles", metal.ErrConflict)
		}
		if err := ks.CheckWorkerAdmitted(work, out.ProjectID, out.ClusterID, ip); err != nil {
			return err
		}
		kc, err := ks.TenantKubeconfig(work, out.ProjectID, out.ClusterID)
		if err != nil {
			return upstreamErr("Kubernetes backend", err)
		}
		tenant, err := kamajik8s.New(string(kc))
		if err != nil {
			return upstreamErr("Kubernetes backend", err)
		}
		if err := checkMetalPlacement(work, tenant, node, fw.Workers); err != nil {
			return err
		}
		if err := ps.AddMetalWorkerPeer(work, out.ProjectID, out.ClusterID, leaseID, ip); err != nil {
			return pveVolumeErr(err)
		}
		if err := port.AddWorkerPeers(work, pve.MetalWorkerPortPolicy{Workers: fw.Workers, Endpoint: endpoint}); err != nil {
			return metalPortErr(err)
		}
		out, err = h.metalNetwork.WorkerIntent(work, leaseID, requestID)
		return err
	})
	return out, err
}

func sorted(s []string) []string { out := slices.Clone(s); slices.Sort(out); return out }

func (h *Handler) metalWorkerPortPolicy(ctx context.Context, hold metal.WorkerIntent) (*pve.MetalWorkerPortPolicy, bool, error) {
	b := hold.Binding
	rows, err := h.publicIPs.ForServer(ctx, b.ServiceID, kamajiReservation(hold.ClusterID))
	if err != nil {
		return nil, false, err
	}
	endpoint, err := netip.ParseAddr(hold.Endpoint)
	if err != nil || !endpoint.Is4() || len(rows) != kamajiWorkerAddrs+kamajiLBAddrs {
		return nil, false, metal.ErrConflict
	}
	for _, row := range rows {
		if row.ProjectID != hold.ProjectID || row.ServiceID != b.ServiceID || row.NetworkID != b.VNet || row.NIC != ReservedNIC || row.IP == b.IP {
			return nil, false, metal.ErrConflict
		}
	}
	return &pve.MetalWorkerPortPolicy{Workers: kamajiWorkerPart(rows), Endpoint: endpoint}, hold.State != metal.WorkerActive, nil
}

// Read back the worker Node labels and the workloads installed by the add-on
// controllers, which can lag behind the management Application's sync.
func checkMetalPlacement(ctx context.Context, tenant *kamajik8s.Client, target string, workers []string) error {
	pending := fmt.Errorf("%w: waiting for VM-only add-on placement and scratch-workload admission", metal.ErrConflict)
	nodes, err := tenant.ListNodes(ctx)
	if err != nil {
		return upstreamErr("Kubernetes backend", err)
	}
	if len(nodes) == 0 {
		return pending
	}
	for _, node := range nodes {
		if nodeStr(node, "metadata", "name") == target || !slices.Contains(workers, nodeInternalIP(node)) || !strings.HasPrefix(nodeStr(node, "spec", "providerID"), "proxmox://") || nodeStr(node, "metadata", "labels", metalVMLabel) != "true" {
			return pending
		}
	}
	ads, err := tenant.GetCR(ctx, "metallb.io", "v1beta1", "l2advertisements", "metallb-system", "tenant")
	if err != nil {
		return pending
	}
	spec, _ := ads["spec"].(map[string]any)
	selectors, _ := spec["nodeSelectors"].([]any)
	if len(selectors) != 1 {
		return pending
	}
	selector, _ := selectors[0].(map[string]any)
	if nodeStr(selector, "matchLabels", metalVMLabel) != "true" {
		return pending
	}
	for _, addon := range []struct {
		ns, release string
		optional    bool
	}{{"metallb-system", "metallb", false}, {"csi-proxmox", "proxmoxcsi", true}, {"kube-system", "nfscsi", true}} {
		sets, err := tenant.ListCRs(ctx, "apps", "v1", "daemonsets", addon.ns, "app.kubernetes.io/instance="+addon.release)
		var api *kamajik8s.APIError
		if addon.optional && errors.As(err, &api) && api.Status == 404 {
			continue
		}
		if err != nil || (!addon.optional && len(sets) == 0) {
			return pending
		}
		for _, ds := range sets {
			if nodeStr(ds, "spec", "template", "spec", "nodeSelector", metalVMLabel) != "true" {
				return pending
			}
		}
	}
	// A kubelet can set the standard exclusion label, but admission must not
	// allow this Node name without it. Exercise the actual admission chain.
	labels := map[string]any{"proxcloud.io/metal": "true", metalLBExclude: "true"}
	n := map[string]any{"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"name": target, "labels": labels}, "spec": map[string]any{"taints": []map[string]string{{"key": "proxcloud.io/metal", "value": "true", "effect": "NoSchedule"}}}}
	user, groups := "system:node:"+target, []string{"system:nodes", "system:authenticated"}
	if err := tenant.CreateNodeDryRunAs(ctx, user, groups, n); err != nil {
		return pending
	}
	delete(labels, metalLBExclude)
	var denied *kamajik8s.APIError
	if err := tenant.CreateNodeDryRunAs(ctx, user, groups, n); !errors.As(err, &denied) || !strings.Contains(denied.Message, "proxcloud-metal-node") {
		return pending
	}
	return checkMetalScratch(ctx, tenant, pending)
}

func checkMetalScratch(ctx context.Context, tenant *kamajik8s.Client, pending error) error {
	podSpec := map[string]any{"containers": []map[string]string{{"name": "check", "image": "registry.k8s.io/pause:3.10"}}, "tolerations": []map[string]string{{"key": "proxcloud.io/metal", "operator": "Equal", "value": "true", "effect": "NoSchedule"}}}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]string{"generateName": "proxcloud-metal-check-"}, "spec": podSpec}
	if err := tenant.DryRunCreatePod(ctx, "kube-system", pod); err != nil {
		return pending
	}
	podSpec["volumes"] = []map[string]any{{"name": "storage", "persistentVolumeClaim": map[string]string{"claimName": "dry-run-only"}}}
	var denied *kamajik8s.APIError
	if err := tenant.DryRunCreatePod(ctx, "kube-system", pod); !errors.As(err, &denied) || !strings.Contains(denied.Message, "proxcloud-metal-scratch") {
		return pending
	}
	return nil
}
