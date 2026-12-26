package kamaji

import (
	"context"
	"fmt"
	"strings"
)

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
