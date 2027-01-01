package kamaji

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// ClusterSyncProvider lists a project's kamaji clusters → KUBERNETES_CLUSTER cloud resources.
// It satisfies providers.Provider + ProjectScoped implicitly (no import — keeps the dependency
// arrow pointing kamaji→cloud only). One Application = one cached resource; the TCP + the CAPI
// MachineDeployments enrich it with live endpoint/health/replica counts.
type ClusterSyncProvider struct {
	svc       *Service
	region    string
	projectID string
	// existing, when non-nil, limits the list to clusters that already have a row, and cleanup skips the writes that
	// settleAutoscale would make. Used for a disabled project: it cleans up vanished rows and obsolete
	// MachineDeployments without inserting a row or changing the cluster's values while the project is suspended.
	existing map[string]bool
	cleanup  bool
}

// SyncProvider builds the read-sync provider for one project (syncjob leg).
func (s *Service) SyncProvider(region, projectID string) *ClusterSyncProvider {
	return &ClusterSyncProvider{svc: s, region: region, projectID: projectID}
}

// CleanupProvider builds the read-sync provider for a disabled project: only clusters that already have a cached row
// are listed, and no autoscale or announcer write is made. Reconcile then updates or archives those rows but inserts
// none.
func (s *Service) CleanupProvider(region, projectID string, existing map[string]bool) *ClusterSyncProvider {
	copied := make(map[string]bool, len(existing))
	for id := range existing {
		copied[id] = true
	}
	return &ClusterSyncProvider{svc: s, region: region, projectID: projectID, existing: copied, cleanup: true}
}

func (p *ClusterSyncProvider) Type() string      { return cloud.TypeKubernetesCluster }
func (p *ClusterSyncProvider) ProjectID() string { return p.projectID }

// VanishGrace: the management cluster is listed before the rows are read, so a cluster created in between has its
// row and is not in the list. Such a row is not archived while it is younger than the grace, and a row archived less
// than the grace ago is not written again for being still listed. The figure is pve's providers'.
func (p *ClusterSyncProvider) VanishGrace() time.Duration { return 2 * time.Minute }

func (p *ClusterSyncProvider) List(ctx context.Context) ([]cloud.CloudResource, error) {
	s := p.svc
	if s.cfg.Lifecycle != nil {
		if err := s.checkRegistrationTarget(ctx); err != nil {
			return nil, err
		}
	}
	// Ownership marker in the selector: pre-proxcloud clusters on the same management cluster
	// (unlabelled) never enter the cache, so they never surface in the UI or billing.
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace,
		LabelProject+"="+p.projectID+","+LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return nil, err
	}
	ns := NamespaceFor(p.projectID)
	out := make([]cloud.CloudResource, 0, len(apps))
	// Read once for the pass. Without them the rows only miss the offer until the next sync.
	registryHosts, err := s.registryHosts(ctx, s.cfg.ChartVersion)
	if err != nil {
		slog.WarnContext(ctx, "kamaji: registry updates are not offered in this sync", "project", p.projectID, "err", err)
	}
	// The Machines of the namespace, read at most once and only when a cluster has something to explain.
	var objs *progressObjs
	for _, app := range apps {
		id := digStr(app, "metadata", "name")
		if id == "" {
			continue
		}
		// A terminating Application (delete issued, resources-finalizer still cascading) must
		// not re-enter the cache — the row was archived at delete time, and resurrecting it
		// would flash the cluster back into the UI and billing until the cascade finishes.
		if dig(app, "metadata", "deletionTimestamp") != nil {
			continue
		}
		if p.existing != nil && !p.existing[id] {
			continue
		}
		var target cloud.DatabaseTarget
		if s.LifecycleStore != nil {
			a, err := s.LifecycleStore.LookupClusterLifecycle(ctx, s.serviceID, p.projectID, id)
			if err != nil {
				return nil, err
			}
			if a != nil {
				if a.DeleteID != "" || s.cfg.Lifecycle == nil || *s.cfg.Lifecycle != a.Target || !a.Confirmed() || !s.ownedApp(app, a) {
					continue
				}
				target = a.Target
			} else if digStr(app, "metadata", "annotations", clusterCreateAnnotation) != "" {
				continue
			}
		}
		// Best-effort enrichment: a half-provisioned cluster still syncs (status stays PROGRESSING).
		tcp, err := s.findTCP(ctx, ns, id)
		if err != nil {
			return nil, err
		}
		mds, err := s.api.ListMachineDeployments(ctx, ns, labelClusterName+"="+id)
		if err != nil {
			return nil, err
		}
		// The row speaks for what is left after this pass deletes: the objects just deleted count no more replicas
		// in this row than in the next pass's.
		if gone := s.pruneReplaced(ctx, p.projectID, id, app, mds); len(gone) > 0 {
			deleted := make(map[string]bool, len(gone))
			for _, name := range gone {
				deleted[name] = true
			}
			kept := make([]map[string]any, 0, len(mds))
			for _, md := range mds {
				if !deleted[digStr(md, "metadata", "name")] {
					kept = append(kept, md)
				}
			}
			mds = kept
		}
		if !p.cleanup {
			s.settleAutoscale(ctx, p.projectID, id, app, mds)
		}
		data := clusterData(app, tcp, mds)
		c := data["cluster"].(map[string]any)
		// What the tenant's page offers as an update beside a newer chart: the controller's image alone. Said only
		// while it is true, so a cluster that needs nothing keeps the row it had, and only on a provider with a chart
		// pin: without one the tenant's action refuses (APPLY_PLATFORM_UPDATE), so there is nothing to offer.
		if values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any); s.cfg.ChartVersion != "" && s.cfg.LBControllerBehind(values) {
			c["lb_controller_update"] = true
		}
		// The same offer for a registry that came after the cluster, but this one replaces its workers.
		if s.registryIdentityBehind(app, registryHosts) {
			c["registry_identity_update"] = true
		}
		if needsProgress(c, mds) {
			if objs == nil {
				read, err := s.readProgress(ctx, ns)
				if err != nil {
					return nil, err
				}
				objs = &read
			}
			if objs.ok {
				addProgress(c, app, mds, *objs, time.Now())
			}
		}
		if settledButProgressing(app, c, mds) {
			// A failed read keeps Argo's Progressing: the next sync tries again.
			if parts, err := s.addonParts(ctx, ns); err == nil && readyPastResourceSet(app, parts, time.Now()) {
				c["status"] = "READY"
			}
		}
		out = append(out, cloud.CloudResource{
			ObservedClusterUID: digStr(app, "metadata", "uid"), ObservedClusterTarget: target,
			Type:       cloud.TypeKubernetesCluster,
			ExternalID: id,
			Region:     p.region,
			ProjectID:  p.projectID,
			Data:       data,
		})
	}
	return out, nil
}

// SyncPlatformAccess updates existing clusters independently of inventory: disabling a project or offering does
// not stop its Kubernetes API. An empty list removes the maintenance grants.
func (s *Service) SyncPlatformAccess(ctx context.Context, cidrs []string) error {
	return s.syncPlatformAccessOf(ctx, func(context.Context, map[string]any, string) ([]string, error) { return cidrs, nil })
}

// SyncPlatformAccessByCompute is SyncPlatformAccess for a provider whose clusters are on several Proxmox providers: of
// answers the addresses for the one recorded on a cluster ("" = none recorded). A nil answer leaves the cluster as it is.
func (s *Service) SyncPlatformAccessByCompute(ctx context.Context, of func(ctx context.Context, computeID string) ([]string, error)) error {
	return s.syncPlatformAccessOf(ctx, func(ctx context.Context, app map[string]any, id string) ([]string, error) {
		computeID, err := s.computeRecord(ctx, NamespaceFor(digStr(app, "metadata", "labels", LabelProject)), id)
		if err != nil {
			return nil, err
		}
		return of(ctx, computeID)
	})
}

func (s *Service) syncPlatformAccessOf(ctx context.Context, of func(ctx context.Context, app map[string]any, id string) ([]string, error)) error {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	// In no fixed order: one Application whose write always times out must not keep the ones behind it waiting.
	for _, i := range rand.Perm(len(apps)) {
		app := apps[i]
		id := digStr(app, "metadata", "name")
		if id == "" || dig(app, "metadata", "deletionTimestamp") != nil {
			continue
		}
		if err := s.syncPlatformAccess(ctx, app, id, of); err != nil {
			if errors.Is(err, kamajik8s.ErrUnreachable) {
				return fmt.Errorf("cluster %s: %w", id, err) // each further write could wait as long
			}
			slog.WarnContext(ctx, "kamaji: platform addresses wait for the next sync", "cluster", id, "err", err)
		}
	}
	return ctx.Err()
}

// Use a revision-checked merge patch, not PatchClusterApp: a full apply also updates worker repair settings.
// The lock excludes other portal writers; the resourceVersion excludes a sync or delete that started after List.
func (s *Service) syncPlatformAccess(ctx context.Context, app map[string]any, id string, of func(context.Context, map[string]any, string) ([]string, error)) error {
	source := dig(app, "spec", "source")
	network, _ := dig(app, "spec", "source", "helm", "valuesObject", "kamajiControlPlane", "network").(map[string]any)
	stored, _ := network[apiSourceRanges].([]any)
	client := clientAllowedCIDRs(network)
	if len(stored) == 0 || len(client) == 0 {
		return nil // never restrict an open cluster or rewrite an unreadable list
	}
	cidrs, err := of(ctx, app, id)
	if err != nil || cidrs == nil {
		return err
	}
	next := map[string]any{}
	cloud.SetAllowedCIDRs(next, apiSourceRanges, client, cidrs)
	if reflect.DeepEqual(stored, next[apiSourceRanges]) {
		return nil
	}
	phase := digStr(app, "status", "operationState", "phase")
	if app["operation"] != nil || phase == "Running" || phase == "Terminating" {
		return nil
	}
	// Synced can still describe the source from before the last edit.
	compared := digStr(app, "status", "sync", "status") == "Synced" && reflect.DeepEqual(source, dig(app, "status", "sync", "comparedTo", "source"))
	if !compared && !(phase == "Succeeded" && reflect.DeepEqual(source, dig(app, "status", "operationState", "syncResult", "source"))) {
		return nil
	}
	uid, rv := digStr(app, "metadata", "uid"), digStr(app, "metadata", "resourceVersion")
	if uid == "" || rv == "" || rv == "0" || !managedBy(app) || digStr(app, "metadata", "labels", LabelProject) == "" ||
		digStr(app, "metadata", "labels", LabelService) != s.serviceID {
		return fmt.Errorf("missing application identity or revision")
	}
	ctx, release, acquired, err := s.lockApp(ctx, id, 0)
	if err != nil || !acquired {
		return err
	}
	defer release()
	values := map[string]any{"kamajiControlPlane": map[string]any{"network": next}}
	patch := map[string]any{
		"metadata": map[string]any{"uid": uid, "resourceVersion": rv},
		"spec":     map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": values}}},
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = s.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", s.cfg.ArgoNamespace, id, patch)
	return err
}

// addonParts reads the namespace's HelmChartProxies and ClusterResourceSets, keyed Kind/name, for
// readyPastResourceSet.
func (s *Service) addonParts(ctx context.Context, ns string) (map[string]map[string]any, error) {
	parts := map[string]map[string]any{}
	for _, k := range []struct{ group, version, plural, kind string }{
		{"addons.cluster.x-k8s.io", "v1alpha1", "helmchartproxies", "HelmChartProxy"},
		{"addons.cluster.x-k8s.io", "v1beta2", "clusterresourcesets", "ClusterResourceSet"},
	} {
		items, err := s.api.ListCRs(ctx, k.group, k.version, k.plural, ns, "")
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			parts[k.kind+"/"+digStr(it, "metadata", "name")] = it
		}
	}
	return parts, nil
}

// clusterData maps Application (+ optional TCP/MachineDeployments) → the cached `data` payload.
// bson-round-trip-stable by construction: strings, bools and JSON numbers only, timestamps as
// the RFC3339 strings Kubernetes already serializes (never time.Time — the dev-era churn lesson).
func clusterData(app, tcp map[string]any, mds []map[string]any) map[string]any {
	values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)

	status := "PENDING"
	h := digStr(app, "status", "health", "status")
	if h != "" {
		// Argo health: Healthy / Progressing / Degraded / Suspended / Missing / Unknown.
		status = map[string]string{
			"Healthy":     "READY",
			"Progressing": "PROGRESSING",
			"Degraded":    "DEGRADED",
			"Suspended":   "SUSPENDED",
			"Missing":     "PROGRESSING",
			"Unknown":     "UNKNOWN",
		}[h]
		if status == "" {
			status = "UNKNOWN"
		}
	}

	c := map[string]any{
		"id":            digStr(app, "metadata", "name"),
		"name":          digStr(app, "metadata", "annotations", AnnotationDisplayName),
		"version":       digStr(values, "kubernetesVersion"),
		"chart_version": digStr(app, "spec", "source", "targetRevision"),
		"status":        status,
		"sync_status":   digStr(app, "status", "sync", "status"),
		"created_at":    digStr(app, "metadata", "creationTimestamp"),
	}
	if replicas, ok := dig(values, "kamajiControlPlane", "replicas").(float64); ok {
		c["cp_replicas"] = replicas
	} else if replicas, ok := dig(values, "kamajiControlPlane", "replicas").(int); ok {
		c["cp_replicas"] = replicas
	}
	// The customer's list includes a provider default applied at creation, never a newer one.
	network, _ := dig(values, "kamajiControlPlane", "network").(map[string]any)
	cidrs := clientAllowedCIDRs(network)
	if cidrs == nil {
		cidrs = []any{}
	}
	c["allowed_cidrs"] = cidrs
	c["platform_access"] = cloud.ConfiguredPlatformAccess(cidrs, network[apiSourceRanges])
	// The vnet of the workers, read back off the values. Immutable after create.
	if bridge := digStr(values, "proxmox", "network", "bridge"); bridge != "" {
		c["network_id"] = bridge
	}
	// What storage the cluster was given, so the page can say why a claim stays Pending: the
	// block classes proxmox-csi installs, and whether a NAS dataset backs ReadWriteMany.
	classes := []any{}
	if list, ok := dig(values, "proxmox", "csi", "storageClasses").([]any); ok {
		for _, raw := range list {
			if m, ok := raw.(map[string]any); ok && m["name"] != nil {
				classes = append(classes, m["name"])
			}
		}
	}
	c["storage_classes"] = classes
	c["rwx"] = digStr(values, "proxmox", "rwx", "server") != ""
	if mode := LBMode(values); mode != "" {
		c["load_balancer"] = mode
	}
	// The choice, and the node groups it names now: none while every node still announces (Announcers).
	if FixedNodesAnnounce(values) {
		c["fixed_nodes_announce"], c["announcing_groups"] = true, anySlice(Announcing(values))
	}
	// Customer add-on toggles, read back for the UI (absent block = chart defaults). Filtered to
	// the curated menu: a legacy credential-push addon (and any operator hand-edit)
	// must not surface as a customer toggle — it would round-trip into SET_ADDONS and be
	// rejected as an unknown add-on.
	if adds, ok := dig(values, "addons").(map[string]any); ok {
		out := map[string]any{}
		for name, raw := range adds {
			if _, curated := ClusterAddons[name]; !curated && name != LegacyIngressAddon {
				continue
			}
			if m, ok := raw.(map[string]any); ok {
				if enabled, ok := m["enabled"].(bool); ok {
					out[name] = enabled
				}
			}
		}
		if len(out) > 0 {
			c["addons"] = out
		}
	}
	if issuer := digStr(values, "oidc", "issuerUrl"); issuer != "" {
		c["oidc_issuer"] = issuer
		// Full block (snake_case like the rest of the payload) — the client OIDC edit form
		// prefills from it; keys mirror OIDCValues.
		oidc := map[string]any{"issuer_url": issuer}
		for src, dst := range map[string]string{
			"clientId": "client_id", "usernameClaim": "username_claim", "usernamePrefix": "username_prefix",
			"groupsClaim": "groups_claim", "groupsPrefix": "groups_prefix",
		} {
			if v := digStr(values, "oidc", src); v != "" {
				oidc[dst] = v
			}
		}
		c["oidc"] = oidc
	}

	// Control-plane endpoint from the TCP status (host:port the kubeconfig points at).
	if tcp != nil {
		if ep := digStr(tcp, "status", "controlPlaneEndpoint"); ep != "" {
			c["endpoint"] = ep
		}
		if v := digStr(tcp, "status", "kubernetesResources", "version", "status"); v != "" {
			c["cp_status"] = v
		}
		if v := controlPlaneVersion(tcp); v != "" {
			c["cp_version"] = v
		}
		// What billing counts: the pods that exist, never more than the control plane was given (an update runs new ones
		// beside the old) and one when Kamaji does not say. A SET_HA that did not reach the cluster costs nothing.
		live, _ := intAt(tcp, "status", "kubernetesResources", "deployment", "replicas")
		given, _ := intAt(tcp, "spec", "controlPlane", "deployment", "replicas")
		c["cp_replicas_live"] = float64(max(min(live, given), 1))
	}
	// An Application ArgoCD could not compare or sync yet (the chart does not load) can be Healthy with nothing behind
	// it. A cluster with an endpoint does run, and keeps READY while the chart registry is away for a moment.
	if c["status"] == "READY" && c["endpoint"] == nil && (c["sync_status"] == "Unknown" || c["sync_status"] == "OutOfSync") {
		c["status"] = "PROGRESSING"
	}

	// Desired node groups from values, live replica counts from the MachineDeployments. A group has
	// one per PVE node (the chart labels them), so the counts add up.
	live := map[string]map[string]any{}
	for _, md := range mds {
		name := digStr(md, "metadata", "labels", labelNodeGroup)
		if name == "" {
			continue
		}
		entry := live[name]
		if entry == nil {
			entry = map[string]any{}
			live[name] = entry
		}
		for src, dst := range map[string]string{"replicas": "replicas", "readyReplicas": "ready_replicas"} {
			if r, ok := dig(md, "status", src).(float64); ok {
				prev, _ := entry[dst].(float64)
				entry[dst] = prev + r
			}
		}
		// The least settled pool speaks for the group.
		if phase := digStr(md, "status", "phase"); phase != "" && entry["phase"] != "ScalingUp" && entry["phase"] != "ScalingDown" {
			entry["phase"] = phase
		}
	}
	groups := []any{}
	desired := 0
	_, knownDesired := values["nodeGroups"].([]any)
	for _, g := range NodeGroupsFromValues(values) {
		name, _ := g["name"].(string)
		for k, v := range live[name] {
			g[k] = v
		}
		groups = append(groups, g)
		auto := g["autoscale"] == true
		// The autoscale minimum is not a target when the deployments have not been read.
		if (auto && live[name] == nil) || (!auto && g["count"] == nil) {
			knownDesired = false
			continue
		}
		desired += desiredCount(g, mds)
	}
	c["node_groups"] = groups
	if knownDesired {
		c["desired_replicas"] = float64(desired)
	}

	return map[string]any{"cluster": c}
}

// settledButProgressing: Argo still says Progressing, but the control plane, every node group
// and the sync are done. Only then are the add-on objects worth reading (readyPastResourceSet).
func settledButProgressing(app, c map[string]any, mds []map[string]any) bool {
	groups, _ := c["node_groups"].([]any)
	return digStr(app, "status", "health", "status") == "Progressing" && c["sync_status"] == "Synced" &&
		c["cp_status"] == "Ready" && c["endpoint"] != nil && groupsReady(groups, mds)
}

// resourceSetGrace bounds how long a cluster reads READY while its ClusterResourceSet has not
// applied: past it a CRS that never applies leaves the cluster PROGRESSING, as Argo says. Five lab
// creates turned Healthy 9.5 to 16 min after the Application was created. ponytail: a fixed value
// from the Application's creation; a provider setting if a slower site needs one.
const resourceSetGrace = 30 * time.Minute

// readyPastResourceSet reports whether the one part of the Application still not done is its
// ClusterResourceSet (the MetalLB address pool, plus the CSI config). It fails until MetalLB's
// webhook answers, and CAPI's retry backoff then leaves it unapplied for minutes after the
// cluster works: on the lab it applied 15 min after the Application was created, 8 min past
// CAPI's Available. Argo 3 no longer keeps per-resource health in app.status.resources, so the
// HelmChartProxies and the CRS that list names are read off the management cluster
// (parts, keyed Kind/name). Anything else not done, or a CRS past the grace, keeps Argo's answer.
func readyPastResourceSet(app map[string]any, parts map[string]map[string]any, now time.Time) bool {
	created, err := time.Parse(time.RFC3339, digStr(app, "metadata", "creationTimestamp"))
	if err != nil || now.Sub(created) > resourceSetGrace {
		return false
	}
	resources, _ := dig(app, "status", "resources").([]any)
	waiting := 0
	for _, raw := range resources {
		r, _ := raw.(map[string]any)
		kind, _ := r["kind"].(string)
		name, _ := r["name"].(string)
		obj := parts[kind+"/"+name]
		switch kind {
		case "HelmChartProxy":
			if !conditionTrue(obj, "Ready") {
				return false
			}
		case "ClusterResourceSet":
			if !conditionTrue(obj, "ResourcesApplied") {
				waiting++
			}
		}
	}
	return waiting == 1
}

func conditionTrue(obj map[string]any, typ string) bool {
	conds, _ := dig(obj, "status", "conditions").([]any)
	for _, raw := range conds {
		if c, _ := raw.(map[string]any); c["type"] == typ {
			return c["status"] == "True"
		}
	}
	return false
}

// groupsReady: every node group runs its desired count (desiredCount) of Ready nodes.
func groupsReady(groups []any, mds []map[string]any) bool {
	for _, raw := range groups {
		g, _ := raw.(map[string]any)
		ready, _ := g["ready_replicas"].(float64)
		if g["phase"] != "Running" || int(ready) < desiredCount(g, mds) {
			return false
		}
	}
	return true
}

// desiredCount is how many nodes a group of the cached payload is meant to have now: its count, or for a group that
// autoscales what its MachineDeployments ask for, which the autoscaler changes. The count (the minimum) stands in while
// it has none yet.
func desiredCount(g map[string]any, mds []map[string]any) int {
	n, found := 0, false
	if g["autoscale"] == true {
		for _, md := range mds {
			if digStr(md, "metadata", "labels", labelNodeGroup) == g["name"] {
				want, _ := intAt(md, "spec", "replicas")
				n, found = n+want, true
			}
		}
	}
	if found {
		return n
	}
	return int(count(g["count"]))
}

// count reads a node count: float64 off JSON, int off Go-built values, 1 when unset.
func count(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 1
}
