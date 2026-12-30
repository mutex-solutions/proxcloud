package kamaji

import (
	"context"
	"errors"
	"reflect"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

var errWorkerCapacity = errors.New("cluster is changing or its VM worker capacity cannot be verified")

func (s *Service) guardWorkerChange(ctx context.Context, id string, app map[string]any) error {
	if s.WorkerChangeGuard == nil {
		return nil
	}
	return s.WorkerChangeGuard(ctx, s.serviceID, digStr(app, "metadata", "labels", LabelProject), id, digStr(app, "metadata", "uid"))
}

// Unlike the advisory preflight an intent belongs only to a directly
// acknowledged registered incarnation. Do not promote a matching name or UID
// from a list to independent proof of the management target.
func (s *Service) CheckWorkerRegistration(ctx context.Context, a *cloud.ClusterLifecycle, uid string) error {
	if a == nil || s.cfg.Lifecycle == nil || a.Target != *s.cfg.Lifecycle || a.ArgoNamespace != s.cfg.ArgoNamespace || !a.Confirmed() || a.DeleteID != "" || a.ApplicationUID != uid {
		return cloud.ErrClusterLifecycle
	}
	if err := s.checkRegistrationTarget(ctx); err != nil {
		return err
	}
	app, err := s.liveApp(ctx, a.ClusterID)
	if err != nil {
		return err
	}
	if !s.ownedApp(app, a) {
		return cloud.ErrClusterLifecycle
	}
	return nil
}

// WorkerSnapshot uses only management-side reads. Require a settled deployment
// for every rendered image pin; a removed group, rolling replacement, missing
// count or unreadable autoscaler maximum is not evidence of a free slot.
type WorkerSnapshot struct {
	ApplicationUID, ComputeID, Region, Pool, Bridge, Gateway string
	Prefix, VMMaximum                                        int
	Workers                                                  []string
}

func (s *Service) WorkerSnapshot(ctx context.Context, projectID, id string, limit int) (WorkerSnapshot, error) {
	var out WorkerSnapshot
	app, err := s.liveApp(ctx, id)
	if err != nil {
		return out, err
	}
	uid, rv := digStr(app, "metadata", "uid"), digStr(app, "metadata", "resourceVersion")
	if uid == "" || rv == "" || !managedBy(app) || digStr(app, "metadata", "name") != id || digStr(app, "metadata", "labels", LabelProject) != projectID || digStr(app, "metadata", "labels", LabelService) != s.serviceID {
		return out, ErrNoCluster
	}
	source := dig(app, "spec", "source")
	if source == nil || app["operation"] != nil || digStr(app, "status", "health", "status") != "Healthy" || digStr(app, "status", "sync", "status") != "Synced" || !reflect.DeepEqual(source, dig(app, "status", "sync", "comparedTo", "source")) {
		return out, errWorkerCapacity
	}
	values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
	if dig(values, "autoscaler", "paused") == true || dig(values, "proxmox", "network", "vlan") != nil {
		return out, errWorkerCapacity
	}
	ns := NamespaceFor(projectID)
	compute, err := s.computeRecord(ctx, ns, id)
	if err != nil {
		return out, err
	}
	if compute == "" {
		return out, errWorkerCapacity
	}
	mds, err := s.api.ListMachineDeployments(ctx, ns, labelClusterName+"="+id)
	if err != nil {
		return out, err
	}
	total, err := workerCeiling(id, values, mds, limit)
	if err != nil {
		return out, err
	}
	net, _ := dig(values, "proxmox", "network").(map[string]any)
	pre, ok := workerNumber(net["prefix"], 32)
	if !ok || pre < 1 {
		return out, errWorkerCapacity
	}
	out = WorkerSnapshot{ApplicationUID: uid, ComputeID: compute, Region: digStr(values, "proxmox", "region"), Pool: digStr(values, "proxmox", "pool"), Bridge: digStr(net, "bridge"), Gateway: digStr(net, "gateway"), Prefix: pre, VMMaximum: total}
	addrs, _ := net["addresses"].([]any)
	for _, a := range addrs {
		v, ok := a.(string)
		if !ok {
			return WorkerSnapshot{}, errWorkerCapacity
		}
		out.Workers = append(out.Workers, v)
	}
	now, err := s.liveApp(ctx, id)
	if err != nil {
		return WorkerSnapshot{}, err
	}
	if digStr(now, "metadata", "uid") != uid || digStr(now, "metadata", "resourceVersion") != rv {
		return WorkerSnapshot{}, errWorkerCapacity
	}
	return out, nil
}

func workerNumber(v any, limit int) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n >= 0 && n <= limit
	case int64:
		return int(n), n >= 0 && n <= int64(limit)
	case float64:
		return int(n), n >= 0 && n <= float64(limit) && float64(int(n)) == n
	}
	return 0, false
}

func workerCeiling(id string, values map[string]any, mds []map[string]any, limit int) (int, error) {
	groups, _ := values["nodeGroups"].([]any)
	if limit < 1 || len(groups) == 0 || len(mds) == 0 {
		return 0, errWorkerCapacity
	}
	type expected struct {
		top       int
		autoscale bool
	}
	pins := map[string]expected{}
	names := map[string]bool{}
	for _, raw := range groups {
		g, _ := raw.(map[string]any)
		name := digStr(g, "name")
		if name == "" || names[name] {
			return 0, errWorkerCapacity
		}
		names[name] = true
		if g["addresses"] != nil || g["pool"] != nil {
			return 0, errWorkerCapacity
		}
		nodes := ImageNodes(digStr(g, "machineImageId"))
		if len(nodes) == 0 || len(ImageTemplates(digStr(g, "machineImageId"))) != len(nodes) {
			return 0, errWorkerCapacity
		}
		auto, ok := g["autoscale"].(bool)
		if !ok && g["autoscale"] != nil {
			return 0, errWorkerCapacity
		}
		key, placement := "machineCount", "machinePlacement"
		if auto {
			key, placement = "machineCountMax", "machinePlacementMax"
		}
		top, ok := workerNumber(g[key], limit)
		if !ok {
			return 0, errWorkerCapacity
		}
		shares := EvenSplit(top, nodes)
		if raw, exists := g[placement]; exists {
			p, ok := raw.(map[string]any)
			if !ok || len(p) == 0 {
				return 0, errWorkerCapacity
			}
			for n := range shares {
				shares[n] = 0
			}
			sum := 0
			for n, v := range p {
				c, ok := workerNumber(v, limit)
				_, known := shares[n]
				if !ok || !known || c > limit-sum {
					return 0, errWorkerCapacity
				}
				shares[n] = c
				sum += c
			}
			if sum < top {
				return 0, errWorkerCapacity
			}
		}
		for n, v := range shares {
			pins[name+"/"+n] = expected{v, auto}
		}
	}
	total, ready := 0, 0
	for _, md := range mds {
		g, n := groupNode(id, md)
		key := g + "/" + n
		e, ok := pins[key]
		if !ok || dig(md, "metadata", "deletionTimestamp") != nil {
			return 0, errWorkerCapacity
		}
		delete(pins, key)
		r, ok := workerNumber(dig(md, "spec", "replicas"), limit)
		if !ok {
			return 0, errWorkerCapacity
		}
		for _, k := range []string{"replicas", "readyReplicas", "upToDateReplicas"} {
			v := dig(md, "status", k)
			if v == nil && r == 0 {
				continue
			}
			count, ok := workerNumber(v, limit)
			if !ok || count != r {
				return 0, errWorkerCapacity
			}
		}
		a := dig(md, "metadata", "annotations", AnnotationMaxSize)
		live := r
		if a != nil || e.autoscale {
			text, ok := a.(string)
			maxSize, err := strconv.Atoi(text)
			if !ok || err != nil || maxSize < 0 || maxSize > limit {
				return 0, errWorkerCapacity
			}
			live = max(live, maxSize)
		}
		cost := max(live, e.top)
		if cost > limit-total {
			return 0, errWorkerCapacity
		}
		total += cost
		ready += r
	}
	if len(pins) != 0 || ready == 0 {
		return 0, errWorkerCapacity
	}
	return total, nil
}
