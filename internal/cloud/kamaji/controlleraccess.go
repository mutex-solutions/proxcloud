package kamaji

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// Cluster API, its kubeadm bootstrap provider and the add-on provider reach a hosted cluster with the kubeconfig in the
// Secret <cluster>-kubeconfig. Its server is the load balancer address. The controllers are pods of the management cluster,
// and there kube-proxy compares loadBalancerSourceRanges with the address of the pod. So a list of Allowed API CIDRs kept
// them out, and no worker was made, scaled or replaced.
//
// The Cluster API provider for Kamaji writes the kubeconfig with the API's Service inside the cluster (admin.svc), which has
// no source ranges, when spec.network.advertiseAddress of the KamajiControlPlane is set. The portal sets it to the address
// the API has anyway. Kamaji puts that address in the kubeadm configuration, the certificate and --advertise-address in
// either case, so nothing of a control plane changes, and workers go on joining by it.
//
// Not the annotation kamaji.clastix.io/kubeconfig-secret-key: Kamaji reads it too and then writes the name of the Service
// into the ConfigMap cluster-info, by which a worker joins and which it cannot resolve. Not a range of pod addresses:
// customers' databases and sandboxes are pods there too, their egress fences let them reach public addresses, and a load
// balancer address may be one. Not in the chart: the address is known only once the load balancer gave it.

// controlPlaneAddress is a control plane whose advertiseAddress is to become address.
type controlPlaneAddress struct{ namespace, name, uid, address string }

// addressToAdvertise is the address the KamajiControlPlane of tcp has to name and does not: "" when it does, while the API
// has no address, and on an open cluster that never named one.
func addressToAdvertise(tcp map[string]any) string {
	host, _, err := net.SplitHostPort(digStr(tcp, "status", "controlPlaneEndpoint"))
	if err != nil {
		return ""
	}
	if _, err := netip.ParseAddr(host); err != nil {
		return "" // Kamaji takes an IP address alone
	}
	named := digStr(tcp, "spec", "networkProfile", "advertiseAddress")
	ranges, _ := dig(tcp, "spec", "networkProfile", apiSourceRanges).([]any)
	// One that names an address goes on following it, also once it is open again: workers join by what it names.
	if named == host || named == "" && (len(ranges) == 0 || slices.Contains(ranges, any(openRange))) {
		return ""
	}
	return host
}

// keptOut are the control planes of this provider's clusters that Cluster API may not reach. One read when there is none.
func (s *Service) keptOut(ctx context.Context) ([]controlPlaneAddress, error) {
	tcps, err := s.api.ListCRsAllNamespaces(ctx, "kamaji.clastix.io", "v1alpha1", "tenantcontrolplanes", "")
	if err != nil {
		return nil, err
	}
	var out []controlPlaneAddress
	for _, tcp := range tcps {
		address := addressToAdvertise(tcp)
		if address == "" || dig(tcp, "metadata", "deletionTimestamp") != nil {
			continue
		}
		owners, _ := dig(tcp, "metadata", "ownerReferences").([]any)
		for _, raw := range owners {
			if o, _ := raw.(map[string]any); digStr(o, "kind") == "KamajiControlPlane" && digStr(o, "uid") != "" {
				out = append(out, controlPlaneAddress{digStr(tcp, "metadata", "namespace"), digStr(o, "name"), digStr(o, "uid"), address})
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return nil, err
	}
	ours := map[string]bool{}
	for _, app := range apps {
		if project := digStr(app, "metadata", "labels", LabelProject); project != "" && dig(app, "metadata", "deletionTimestamp") == nil {
			ours[NamespaceFor(project)+"/"+ControlPlaneName(digStr(app, "metadata", "name"))] = true
		}
	}
	return slices.DeleteFunc(out, func(c controlPlaneAddress) bool { return !ours[c.namespace+"/"+c.name] }), nil
}

// SyncControllerAccess lets Cluster API into the clusters with Allowed API CIDRs, new ones and those that exist, a disabled
// project's too. It changes no source range, no chart pin, no worker and no API server. ArgoCD leaves the field alone: the
// chart does not render it.
func (s *Service) SyncControllerAccess(ctx context.Context) error {
	planes, err := s.keptOut(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range planes {
		// The uid makes the API refuse the patch when the control plane is another one by now.
		kcp, err := s.api.MergePatchCR(ctx, "controlplane.cluster.x-k8s.io", "v1alpha2", "kamajicontrolplanes", c.namespace, c.name, map[string]any{
			"metadata": map[string]any{"uid": c.uid},
			"spec":     map[string]any{"network": map[string]any{"advertiseAddress": c.address}},
		})
		if err == nil && digStr(kcp, "spec", "network", "advertiseAddress") != c.address {
			err = errors.New("the Cluster API provider for Kamaji does not know spec.network.advertiseAddress: v0.20.0 and later do")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("control plane %s/%s: %w", c.namespace, c.name, err))
			if errors.Is(err, kamajik8s.ErrUnreachable) {
				break // each further write could wait as long
			}
			continue
		}
		slog.InfoContext(ctx, "kamaji: Cluster API uses the address in the management cluster", "namespace", c.namespace, "controlPlane", c.name, "advertiseAddress", c.address)
	}
	return errors.Join(errs...)
}

// ControllerAccessNote is what the provider's page says when Cluster API is kept out of clusters with Allowed API CIDRs: ""
// when it is not, or when the management cluster does not answer in time.
func (s *Service) ControllerAccessNote(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	planes, err := s.keptOut(ctx)
	if err != nil || len(planes) == 0 {
		return ""
	}
	return fmt.Sprintf("Cluster API may not reach the API of %d cluster(s) with Allowed API CIDRs, and then no worker is made, scaled or replaced there. "+
		"The clusterAPIAccess maintenance job repairs it within a minute. If this note stays, check that the job is running, "+
		"the Cluster API provider for Kamaji is v0.20.0 or later, and the service account can patch KamajiControlPlanes: "+
		"apply deploy/mgmt-cluster/rbac.yaml (the installer: make services), or upgrade the managed-services platform", len(planes))
}
