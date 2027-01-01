package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
)

// CheckBuildCapacity counts the tenant and build namespaces the shared portal
// can read. The scheduler sees system pods too and cannot preempt other work.
func (s *Service) CheckBuildCapacity(ctx context.Context) error {
	nodes, pods, err := s.nodesAndPods(ctx)
	if err != nil {
		return err
	}
	if s.cfg.Functions.Enabled {
		lister, ok := s.api.(NamespaceLister)
		if !ok {
			return ErrNoCapacity
		}
		nss, err := TenantNamespaces(ctx, lister, s.serviceID, "fn-")
		if err != nil {
			return err
		}
		for _, ns := range nss {
			group, err := s.api.ListPods(ctx, ns, "")
			if err != nil {
				return err
			}
			pods = append(pods, group...)
		}
	}
	workers, err := s.api.ListPods(ctx, BuildNamespace, "")
	if err != nil {
		return err
	}
	return ManagedBuildCapacity(nodes, append(pods, workers...))
}

// The chart's only internet rule for build pods must exclude the platform
// network as well as private, node and link-local addresses.
func BuildEgressReady(policy map[string]any, platform, registry string) bool {
	rules, _ := policy["specs"].([]any)
	if len(rules) != 2 || platform == "" || registry == "" {
		return false
	}
	global, _ := rules[0].(map[string]any)
	// The common rule permits only cluster DNS and the registry (the
	// Service IP or its translated endpoint). Never accept another CIDR.
	allowed, _ := global["egress"].([]any)
	if len(allowed) != 3 {
		return false
	}
	for i, val := range allowed {
		rule, _ := val.(map[string]any)
		ports, _ := rule["toPorts"].([]any)
		if len(rule) != 2 || len(ports) != 1 {
			return false
		}
		entry, _ := ports[0].(map[string]any)
		items, _ := entry["ports"].([]any)
		if len(items) != 1 {
			return false
		}
		port, _ := items[0].(map[string]any)
		if port["port"] != []string{"53", "443", "8443"}[i] || i != 0 && port["protocol"] != "TCP" {
			return false
		}
		if i == 1 {
			cidrs, _ := rule["toCIDR"].([]any)
			if len(cidrs) != 1 || cidrs[0] != registry+"/32" {
				return false
			}
			continue
		}
		endpoints, _ := rule["toEndpoints"].([]any)
		if len(endpoints) != 1 {
			return false
		}
		ep, _ := endpoints[0].(map[string]any)
		labels, _ := ep["matchLabels"].(map[string]any)
		if i == 0 && (labels["k8s:io.kubernetes.pod.namespace"] != "kube-system" || labels["k8s:k8s-app"] != "kube-dns") || i == 2 && (labels["k8s:io.kubernetes.pod.namespace"] != "registry" || labels["k8s:app"] != "proxcloud-registry") {
			return false
		}
	}
	deny, _ := global["egressDeny"].([]any)
	if len(deny) < 2 {
		return false
	}
	first, _ := deny[0].(map[string]any)
	entities, _ := first["toEntities"].([]any)
	for _, key := range []string{"host", "remote-node", "kube-apiserver"} {
		if !slices.Contains(entities, any(key)) {
			return false
		}
	}
	run, _ := rules[1].(map[string]any)
	egress, _ := run["egress"].([]any)
	if len(egress) != 1 {
		return false
	}
	rule, _ := egress[0].(map[string]any)
	nets, _ := rule["toCIDRSet"].([]any)
	if len(rule) != 1 || len(nets) != 1 {
		return false
	}
	net, _ := nets[0].(map[string]any)
	except, _ := net["except"].([]any)
	for _, prefix := range []string{platform, registry + "/32", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"} {
		if !slices.Contains(except, any(prefix)) {
			return false
		}
	}
	return net["cidr"] == "0.0.0.0/0"
}

func (s *Service) ownsManagedBuild(pod map[string]any, project, build string) bool {
	return s.ownsBuild(pod, project, build) && digStr(pod, "metadata", "labels", LabelService) == s.serviceID && digStr(pod, "metadata", "labels", LabelImport) != "true"
}

// clusterRefused: the API server answered the write with a refusal, so it stored nothing. A lost answer, a timeout or
// a 5xx proves nothing.
func clusterRefused(err error) bool {
	var ae *kamajik8s.APIError
	if errors.As(err, &ae) {
		switch ae.Status {
		case 400, 401, 403, 404, 413, 422, 429:
			return true
		}
	}
	return false
}

// A managed pod is create-only. It cannot start before the recipe and writer
// exist. Bind all its inputs to the UID read back from the cluster.
func (s *Service) startManagedBuild(ctx context.Context, req BuildRequest) error {
	api, ok := s.api.(interface {
		CreateCore(context.Context, string, map[string]any) error
		CreateCoreUID(context.Context, string, map[string]any) (string, error)
	})
	if !ok {
		return badBuild("create-only build dispatch is unavailable")
	}
	policy, err := s.api.GetCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", BuildNamespace, "build-egress")
	if err != nil || !BuildEgressReady(policy, req.PlatformPrefix, req.RegistryAddress) {
		return fmt.Errorf("sandbox: managed build network policy is unavailable")
	}
	if err := s.CheckBuildCapacity(ctx); err != nil {
		return err
	}
	if !strings.HasPrefix(req.Result.Dockerfile, "FROM "+req.Base+"\n") || len(req.Result.Dockerfile) > 512<<10 {
		return badBuild("invalid or oversized build recipe")
	}
	var uid string
	var cm map[string]any
	err = req.Pins.Create(req.ProjectID, req.Base, req.Image, func(op, nonce string) error {
		req.operation, req.nonce = op, nonce
		var pod map[string]any
		cm, pod = BuildObjects(s.cfg, req)
		pod["metadata"].(map[string]any)["labels"].(map[string]any)[LabelService] = s.serviceID
		var createErr error
		uid, createErr = api.CreateCoreUID(ctx, "pods", pod)
		if clusterRefused(createErr) {
			return registrypins.ErrBuildRejected
		}
		return createErr
	})
	if err != nil {
		return err
	}
	if uid == "" {
		return ErrNotFound
	}
	if err = req.RecordUID(uid); err != nil {
		return err
	}
	live, err := s.api.GetCore(ctx, "pods", BuildNamespace, buildName(req.BuildID))
	if err != nil {
		return err
	}
	evidence := buildStateOf(live).Pod
	if !s.ownsManagedBuild(live, req.ProjectID, req.BuildID) || digStr(live, "metadata", "labels", LabelTemplateID) != req.TemplateID || evidence.UID == "" || uid != evidence.UID || evidence.Operation != req.operation || evidence.Nonce != req.nonce || evidence.BaseRef != req.Base || evidence.DestinationRef != req.Image {
		return fmt.Errorf("sandbox: build worker identity is unavailable")
	}
	cm["metadata"].(map[string]any)["ownerReferences"] = workerOwner(req.BuildID, evidence.UID)
	if err := api.CreateCore(ctx, "configmaps", cm); err != nil {
		return err
	}
	if req.BaseAuth == BaseAuthRegistry {
		if err = s.workerSecret(ctx, api.CreateCore, req.ProjectID, req.BuildID, evidence.UID, baseSecretName(req.BuildID), req.BaseDockerConfig); err != nil {
			return err
		}
	}
	return s.workerSecret(ctx, api.CreateCore, req.ProjectID, req.BuildID, evidence.UID, importAttemptSecret(req.BuildID, "push"), req.ManagedPush)
}

// StopBuild shortens the deadline rather than deleting the evidence needed
// to close the reservation. A stale observation must not stop another pod.
func (s *Service) StopBuild(ctx context.Context, project, build string, expected registrypins.BuildPodEvidence) (unscheduled bool, err error) {
	api, ok := s.api.(interface {
		MergePatchCore(context.Context, string, string, string, map[string]any) error
		DeleteUnscheduledPod(context.Context, string, string, string, string) error
	})
	if !ok || !s.cfg.Import.Managed || expected.UID == "" {
		return false, ErrNotFound
	}
	pod, err := s.api.GetCore(ctx, "pods", BuildNamespace, buildName(build))
	if err != nil {
		return false, err
	}
	if !s.ownsManagedBuild(pod, project, build) && !s.ownsImport(pod, project, build) || buildStateOf(pod).Pod != expected {
		return false, ErrNotFound
	}
	rev := digStr(pod, "metadata", "resourceVersion")
	// The kubelet's deadline does not run while waiting for a node. Deleting
	// an unassigned revision proves no container could ever have started.
	if expected.Phase == "Pending" && digStr(pod, "spec", "nodeName") == "" && digStr(pod, "status", "startTime") == "" {
		err = api.DeleteUnscheduledPod(ctx, BuildNamespace, buildName(build), expected.UID, rev)
		return err == nil, err
	}
	return false, api.MergePatchCore(ctx, "pods", BuildNamespace, buildName(build), map[string]any{
		"metadata": map[string]any{"uid": expected.UID, "resourceVersion": rev},
		"spec":     map[string]any{"activeDeadlineSeconds": int64(1)},
	})
}
