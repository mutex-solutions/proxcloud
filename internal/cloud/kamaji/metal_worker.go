package kamaji

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var errWorkerCapacity = httpx.NewError(409, 409, "The cluster is changing, or its workers and API address cannot be verified. Try again when it has settled")

func (s *Service) guardWorkerChange(ctx context.Context, id string, app map[string]any) error {
	if s.WorkerChangeGuard == nil {
		return nil
	}
	return s.WorkerChangeGuard(ctx, s.serviceID, digStr(app, "metadata", "labels", LabelProject), id, digStr(app, "metadata", "uid"))
}

// pauseGuard is the guard of a write that pauses the autoscaler or starts it again. held says that an open hold of a
// physical worker let it through: nothing else may change then.
func (s *Service) pauseGuard(held *bool) func(context.Context, string, map[string]any) error {
	return func(ctx context.Context, id string, app map[string]any) error {
		err := s.guardWorkerChange(ctx, id, app)
		if err == nil || s.WorkerPauseGuard == nil {
			return err
		}
		if err := s.WorkerPauseGuard(ctx, s.serviceID, digStr(app, "metadata", "labels", LabelProject), id, digStr(app, "metadata", "uid")); err != nil {
			return err
		}
		*held = true
		return nil
	}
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
	ApplicationUID, ComputeID, Region, Pool, Bridge, Gateway, ChartVersion string
	Prefix, VMMaximum                                                      int
	Workers                                                                []string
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
	if !appSynced(app) || digStr(app, "status", "health", "status") != "Healthy" {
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
	out = WorkerSnapshot{ApplicationUID: uid, ChartVersion: digStr(app, "spec", "source", "targetRevision"), ComputeID: compute, Region: digStr(values, "proxmox", "region"), Pool: digStr(values, "proxmox", "pool"), Bridge: digStr(net, "bridge"), Gateway: digStr(net, "gateway"), Prefix: pre, VMMaximum: total}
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

// appSynced: ArgoCD has applied the Application as it is now.
func appSynced(app map[string]any) bool {
	source := dig(app, "spec", "source")
	return source != nil && app["operation"] == nil && digStr(app, "status", "sync", "status") == "Synced" && reflect.DeepEqual(source, dig(app, "status", "sync", "comparedTo", "source"))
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

const MetalWorkerChartVersion = "0.3.5"

func ChartHasMetalWorker(v string) bool { return chartAtLeast(v, MetalWorkerChartVersion) }

// WorkerEndpoint uses the status endpoint, not the public DNS name or an
// address provided by the caller. Both worker-facing ports share this VIP.
func (s *Service) WorkerEndpoint(ctx context.Context, projectID, clusterID string) (netip.Addr, error) {
	tcp, err := s.findTCP(ctx, NamespaceFor(projectID), clusterID)
	if err != nil {
		return netip.Addr{}, err
	}
	ep, err := netip.ParseAddrPort(digStr(tcp, "status", "controlPlaneEndpoint"))
	if err != nil || !ep.Addr().Is4() || !ep.Addr().IsGlobalUnicast() || ep.Port() != 6443 || digStr(tcp, "status", "kubernetesResources", "version", "status") != "Ready" {
		return netip.Addr{}, httpx.NewError(409, 409, "The cluster has no ready IPv4 worker API endpoint")
	}
	return ep.Addr(), nil
}

var kubernetesVersion = regexp.MustCompile(`^v?([0-9]+\.[0-9]+\.[0-9]+)$`)

// WorkerVersion is the Kubernetes version that the control plane is asked for and has reached, as 1.2.3: a machine that
// joins gets the packages of exactly this version.
func (s *Service) WorkerVersion(ctx context.Context, projectID, clusterID string) (string, error) {
	tcp, err := s.findTCP(ctx, NamespaceFor(projectID), clusterID)
	if err != nil {
		return "", err
	}
	m := kubernetesVersion.FindStringSubmatch(digStr(tcp, "spec", "kubernetes", "version"))
	if m == nil || digStr(tcp, "status", "kubernetesResources", "version", "status") != "Ready" {
		return "", httpx.NewError(409, 409, "The cluster's Kubernetes version is not settled. Try again when it is")
	}
	return m[1], nil
}

// SetMetalWorkerPolicy is the only Application writer allowed through the
// binding guard. It changes neither the chart pin nor ordinary worker values.
// A repeated call after Argo sync is observational only.
func (s *Service) SetMetalWorkerPolicy(ctx context.Context, projectID, clusterID, uid, requestID, nodeName string, address netip.Addr) (bool, error) {
	if requestID == "" || nodeName == "" || !address.Is4() || s.WorkerBindingGuard == nil {
		return false, errWorkerCapacity
	}
	desired := map[string]any{"intent": requestID, "nodeName": nodeName, "cidr": netip.PrefixFrom(address, 32).String()}
	already := errors.New("Metal policy already set")
	err := s.patchMetalWorker(ctx, projectID, clusterID, uid, requestID, s.WorkerBindingGuard, func(app map[string]any) error {
		version := digStr(app, "spec", "source", "targetRevision")
		if !ChartHasMetalWorker(version) {
			return errWorkerChart
		}
		values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
		if values == nil {
			return errWorkerCapacity
		}
		if existing := values["metalWorker"]; existing != nil {
			if reflect.DeepEqual(existing, desired) {
				return already
			}
			return httpx.NewError(409, 409, "The cluster already carries different Metal worker placement")
		}
		values["metalWorker"] = desired
		return nil
	})
	if errors.Is(err, already) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) patchMetalWorker(ctx context.Context, projectID, clusterID, uid, requestID string, guard func(ctx context.Context, serviceID, projectID, clusterID, appUID, requestID string) error, mutate func(map[string]any) error) error {
	return s.patchClusterAppGuarded(ctx, clusterID, func(work context.Context, id string, app map[string]any) error {
		if digStr(app, "metadata", "uid") != uid || digStr(app, "metadata", "labels", LabelProject) != projectID || digStr(app, "metadata", "labels", LabelService) != s.serviceID {
			return ErrNoCluster
		}
		return guard(work, s.serviceID, projectID, id, uid, requestID)
	}, func(_ context.Context, app map[string]any) error { return mutate(app) })
}

// ClearMetalWorkerPolicy takes the binding's placement out of the Application again, which gives the cluster its own
// announcement setting back. It answers true once ArgoCD has applied the Application without it.
func (s *Service) ClearMetalWorkerPolicy(ctx context.Context, projectID, clusterID, uid, requestID string) (bool, error) {
	if requestID == "" || s.WorkerDetachGuard == nil {
		return false, errWorkerCapacity
	}
	already, synced := errors.New("no Metal policy"), false
	err := s.patchMetalWorker(ctx, projectID, clusterID, uid, requestID, s.WorkerDetachGuard, func(app map[string]any) error {
		values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
		policy, _ := values["metalWorker"].(map[string]any)
		if len(policy) == 0 {
			synced = appSynced(app)
			return already
		}
		if policy["intent"] != requestID {
			return httpx.NewError(409, 409, "The cluster carries the Metal worker placement of another intent")
		}
		delete(values, "metalWorker")
		return nil
	})
	if errors.Is(err, already) {
		return synced, nil
	}
	return false, err
}

var errWorkerChart = httpx.NewError(409, 409, "Apply the Metal-capable platform chart update before binding a physical worker")

// CheckWorkerAdmitted reads the control plane as it runs, not the Application's values: the ranges Kamaji gives the
// API's Service must hold the leased address. No range at all admits everyone.
func (s *Service) CheckWorkerAdmitted(ctx context.Context, projectID, clusterID string, source netip.Addr) error {
	tcp, err := s.findTCP(ctx, NamespaceFor(projectID), clusterID)
	if err != nil {
		return err
	}
	profile, _ := dig(tcp, "spec", "networkProfile").(map[string]any)
	if profile == nil {
		return errWorkerCapacity
	}
	if profile[apiSourceRanges] == nil {
		return nil
	}
	ranges, _ := profile[apiSourceRanges].([]any)
	if slices.ContainsFunc(ranges, func(row any) bool {
		text, _ := row.(string)
		p, err := netip.ParsePrefix(text)
		return err == nil && p.Contains(source)
	}) {
		return nil
	}
	return httpx.NewError(409, 409, "The cluster API does not admit the leased address yet. Try again when the cluster has settled")
}
