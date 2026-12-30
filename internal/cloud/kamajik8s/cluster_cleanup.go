package kamajik8s

import (
	"context"
	"errors"
	"strings"
)

// Reject a recreated Secret as well as a changed one. The caller verifies
// absence independently; a successful DELETE may still leave finalizers.
func (c *Client) DeleteClusterSecret(ctx context.Context, ns, name, uid, revision string) error {
	if uid == "" || revision == "" {
		return errors.New("cluster Secret identity or revision missing")
	}
	return c.deleteIf(ctx, corePath("secrets", ns), name, map[string]any{"uid": uid, "resourceVersion": revision})
}

// ClusterObjectsLeft reads unfiltered collections: a missing label must not
// hide a terminating worker. A 403, missing CRD or partial page is not empty.
func (c *Client) ClusterObjectsLeft(ctx context.Context, ns, id string) (bool, error) {
	if !volumeNamespace.MatchString(ns) || !volumeNamespace.MatchString(id) {
		return false, errIncompleteVolumes
	}
	if _, err := c.createURL("/"); err != nil {
		return false, err
	}
	for _, q := range []struct{ group, version, plural, kind string }{
		{"cluster.x-k8s.io", "v1beta2", "clusters", "Cluster"},
		{"controlplane.cluster.x-k8s.io", "v1alpha2", "kamajicontrolplanes", "KamajiControlPlane"},
		{"kamaji.clastix.io", "v1alpha1", "tenantcontrolplanes", "TenantControlPlane"},
		{"cluster.x-k8s.io", "v1beta2", "machinehealthchecks", "MachineHealthCheck"},
		{"cluster.x-k8s.io", "v1beta2", "machinedeployments", "MachineDeployment"},
		{"cluster.x-k8s.io", "v1beta2", "machinesets", "MachineSet"},
		{"cluster.x-k8s.io", "v1beta2", "machines", "Machine"},
		{"infrastructure.cluster.x-k8s.io", "v1alpha2", "proxmoxmachines", "ProxmoxMachine"},
		{"infrastructure.cluster.x-k8s.io", "v1alpha2", "proxmoxclusters", "ProxmoxCluster"},
	} {
		objects, err := c.completeInventory(ctx, ns, crPath(q.group, q.version, q.plural, ns), q.group+"/"+q.version, q.kind)
		if err != nil {
			return false, err
		}
		for _, obj := range objects {
			name, _ := metaNameNS(obj)
			meta, _ := obj["metadata"].(map[string]any)
			labels, _ := meta["labels"].(map[string]any)
			spec, _ := obj["spec"].(map[string]any)
			if name == id || strings.HasPrefix(name, id+"-") || labels["proxcloud.io/cluster-id"] == id || labels["cluster.x-k8s.io/cluster-name"] == id || spec["clusterName"] == id {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}
