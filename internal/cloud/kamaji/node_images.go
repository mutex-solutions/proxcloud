package kamaji

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// WorkersOnOneNode reports whether the bridge is a separate simple-zone network on each node of a multi-node site.
func WorkersOnOneNode(ctx context.Context, ps *pve.Service, bridge string) (bool, error) {
	nodes, err := ps.C.Nodes(ctx)
	if err != nil || len(nodes) == 1 {
		return false, err
	}
	zone, vnet, err := ps.SDNZoneOf(ctx, bridge)
	if err == nil && vnet && zone == "" {
		err = fmt.Errorf("proxmox does not list the zone of vnet %s", bridge)
	}
	return zone == "simple", err
}

// CheckWorkerNode rejects an unreliable inventory on the pinned node. Proxmox first reports stale template flags
// and later omits them. The client marks the node's VMs as NodeDown in both cases.
func CheckWorkerNode(vms []pve.ClusterResource, node string) *httpx.HTTPError {
	if slices.ContainsFunc(vms, func(vm pve.ClusterResource) bool { return vm.NodeDown && vm.Node == node }) {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			"The Proxmox node for this cluster's workers does not answer. Try again or contact the operator.")
	}
	return nil
}

// WorkerTemplatePresent checks the clone source, not another copy of the image or a VM with the same ID.
func WorkerTemplatePresent(vms []pve.ClusterResource, node string, vmid int) bool {
	return vmid > 0 && slices.ContainsFunc(vms, func(vm pve.ClusterResource) bool {
		return vm.Type == "qemu" && vm.Template == 1 && vm.Node == node && vm.VMID == vmid
	})
}

// MissingWorkerTemplate tells the operator how to recover without changing a running group's image pin.
func MissingWorkerTemplate(group, version string, retained bool) *httpx.HTTPError {
	action := "Ask the operator to publish the template on that node and check the provider's version matrix."
	if retained {
		action = "Ask the operator to restore the original template at its original VM ID on that node."
	}
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
		"Node group %q: the Proxmox node where this cluster's workers must run has no template for Kubernetes %s. %s",
		group, strings.TrimPrefix(version, "v"), action))
}

// NodeImageUse is a worker image that can still be cloned, even before a sync or during a rollout.
type NodeImageUse struct {
	Cluster, Project, Compute, Group, Image string
}

// NodeImageUsers follows the desired pins and the applied objects, in creation order. A MachineDeployment can
// outlive its group, a MachineSet can still replace a worker during rollout, and a clone may already be queued.
// Unreferenced templates are kept by Helm forever and do not count.
func (s *Service) NodeImageUsers(ctx context.Context) ([]NodeImageUse, error) {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return nil, err
	}
	var uses []NodeImageUse
	for _, app := range apps {
		id := digStr(app, "metadata", "name")
		project := digStr(app, "metadata", "labels", LabelProject)
		values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
		for _, g := range GroupPlacements(values) {
			uses = append(uses, NodeImageUse{Cluster: id, Project: project, Group: g.Name, Image: g.Image})
		}
	}

	refs := map[string][]NodeImageUse{}
	for _, kind := range []string{"machinedeployments", "machinesets"} {
		objects, err := s.api.ListCRsAllNamespaces(ctx, capiGroup, capiVersion, kind, labelClusterName)
		if err != nil {
			return nil, err
		}
		for _, obj := range objects {
			if n, ok := intAt(obj, "spec", "replicas"); kind == "machinesets" && ok && n == 0 {
				continue // old revisions retained for rollback
			}
			group := digStr(obj, "metadata", "labels", labelNodeGroup)
			if group == "" {
				group = digStr(obj, "spec", "template", "metadata", "labels", labelNodeGroup)
			}
			ns := digStr(obj, "metadata", "namespace")
			project, ok := strings.CutPrefix(ns, NamespaceFor(""))
			if !ok || group == "" {
				continue
			}
			id := digStr(obj, "metadata", "labels", labelClusterName)
			key := ns + "/" + digStr(obj, "spec", "template", "spec", "infrastructureRef", "name")
			refs[key] = append(refs[key], NodeImageUse{Cluster: id, Project: project, Group: group})
		}
	}
	if len(refs) > 0 {
		templates, err := s.api.ListCRsAllNamespaces(ctx, infraGroup, infraVersion, "proxmoxmachinetemplates", "")
		if err != nil {
			return nil, err
		}
		for _, t := range templates {
			key := digStr(t, "metadata", "namespace") + "/" + digStr(t, "metadata", "name")
			for _, u := range refs[key] {
				u.Image, err = nodeImagePin(t, "spec", "template", "spec")
				if err != nil {
					return nil, err
				}
				uses = append(uses, u)
			}
			delete(refs, key)
		}
		if len(refs) != 0 {
			return nil, fmt.Errorf("kamaji: %d worker machine templates could not be resolved", len(refs))
		}
	}
	workers, err := s.api.ListCRsAllNamespaces(ctx, infraGroup, infraVersion, "proxmoxmachines", labelClusterName)
	if err != nil {
		return nil, err
	}
	for _, pm := range workers {
		project, ok := strings.CutPrefix(digStr(pm, "metadata", "namespace"), NamespaceFor(""))
		if !ok || dig(pm, "metadata", "deletionTimestamp") != nil || condOf(pm, condVMProvisioned)["status"] == "True" {
			continue
		}
		pin, err := nodeImagePin(pm, "spec")
		if err != nil {
			return nil, err
		}
		group := digStr(pm, "metadata", "labels", labelNodeGroup)
		if group == "" {
			group = digStr(pm, "metadata", "name")
		}
		uses = append(uses, NodeImageUse{Cluster: digStr(pm, "metadata", "labels", labelClusterName), Project: project, Group: group, Image: pin})
	}
	// The current provider default is for new clusters only. Older clusters with no record may use any site.
	compute := map[string]string{}
	for i, u := range uses {
		ns := NamespaceFor(u.Project)
		key := ns + "/" + u.Cluster
		if _, ok := compute[key]; !ok {
			compute[key], err = s.computeRecord(ctx, ns, u.Cluster)
			if err != nil {
				return nil, err
			}
		}
		uses[i].Compute = compute[key]
	}
	return uses, nil
}

func nodeImagePin(obj map[string]any, path ...string) (string, error) {
	spec, _ := dig(obj, path...).(map[string]any)
	node := digStr(spec, "sourceNode")
	id, _ := intAt(spec, "templateID")
	if node == "" || id <= 0 {
		return "", fmt.Errorf("kamaji: missing worker image on %s", digStr(obj, "metadata", "name"))
	}
	return fmt.Sprintf("%s=%d", node, id), nil
}

// checkReplacementTemplate follows the live MachineSet, not the Application's desired image: during an upgrade
// a MachineSet can replace a worker using the previous version, or already be scaling down without replacing it.
func (s *Service) checkReplacementTemplate(ctx context.Context, ns, clusterID string, app, target map[string]any, machines []map[string]any) error {
	owner := machineSetOwner(target)
	if s.WorkerProxmox == nil || owner == "" {
		return nil
	}
	values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
	home := ""
	for _, g := range GroupPlacements(values) {
		for _, placement := range []map[string]int{g.Baseline(), g.PlacementMax} {
			for node, n := range placement {
				if n <= 0 {
					continue
				}
				if home != "" && home != node {
					return nil // a multi-node cluster keeps the old replacement path
				}
				home = node
			}
		}
	}
	if home == "" {
		return nil
	}
	compute, err := s.computeRecord(ctx, ns, clusterID)
	if err != nil || compute == "" {
		return err // a legacy cluster without a record must not inherit a different provider's inventory
	}
	ps, err := s.WorkerProxmox(ctx, compute)
	if err != nil {
		return replacementUnavailable(err)
	}
	one, zoneErr := WorkersOnOneNode(ctx, ps, digStr(values, "proxmox", "network", "bridge"))
	if !one && zoneErr == nil {
		return nil
	}

	sets, err := s.api.ListCRs(ctx, capiGroup, capiVersion, "machinesets", ns, labelClusterName+"="+clusterID)
	if err != nil {
		return replacementReadError(err)
	}
	i := slices.IndexFunc(sets, func(set map[string]any) bool { return digStr(set, "metadata", "uid") == owner })
	if i < 0 || dig(sets[i], "metadata", "deletionTimestamp") != nil {
		return nil // there is no live owner to replace this worker
	}
	set := sets[i]
	if replicas, ok := intAt(set, "spec", "replicas"); ok {
		active := 0
		for _, m := range machines {
			if machineSetOwner(m) == owner && dig(m, "metadata", "deletionTimestamp") == nil {
				active++
			}
		}
		if active > replicas {
			return nil // this set already has enough other workers (or is at zero)
		}
	}
	version := digStr(set, "spec", "template", "spec", "version")
	ref := digStr(set, "spec", "template", "spec", "infrastructureRef", "name")
	templates, err := s.api.ListCRs(ctx, infraGroup, infraVersion, "proxmoxmachinetemplates", ns, "")
	if err != nil {
		return replacementReadError(err)
	}
	i = slices.IndexFunc(templates, func(template map[string]any) bool { return digStr(template, "metadata", "name") == ref })
	if i < 0 {
		return replacementUnavailable(fmt.Errorf("kamaji: MachineSet references missing infrastructure template %q", ref))
	}
	spec, _ := dig(templates[i], "spec", "template", "spec").(map[string]any)
	if digStr(spec, "sourceNode") != home {
		return nil // an older MachineDeployment is still leaving another node
	}
	vms, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return replacementUnavailable(err)
	}
	for _, vm := range vms {
		if vm.Node != home && vm.Template != 1 && vm.Type == "qemu" && pve.HasTag(vm.Tags, "pc-k8s-"+clusterID) {
			return nil // workers are still on several nodes during an earlier move
		}
	}
	if herr := CheckWorkerNode(vms, home); herr != nil {
		return herr
	}
	id, _ := intAt(spec, "templateID")
	if WorkerTemplatePresent(vms, home, id) {
		return nil
	}
	if zoneErr != nil {
		return replacementUnavailable(zoneErr)
	}
	return MissingWorkerTemplate(digStr(target, "metadata", "labels", labelNodeGroup), version, true)
}

func machineSetOwner(machine map[string]any) string {
	owners, _ := dig(machine, "metadata", "ownerReferences").([]any)
	for _, raw := range owners {
		owner, _ := raw.(map[string]any)
		if digStr(owner, "kind") == "MachineSet" && owner["controller"] == true {
			return digStr(owner, "uid")
		}
	}
	return ""
}

func replacementUnavailable(err error) error {
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Could not check the replacement worker's template. Try again or contact the operator.").WithCause(err)
}

func replacementReadError(err error) error {
	var ae *kamajik8s.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusForbidden {
		return nil // older management RBAC allowed replacement but not reading these two kinds
	}
	return replacementUnavailable(err)
}
