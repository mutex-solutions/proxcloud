package platformlife

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const (
	StoreStandalone   = "standalone"
	StoreDistributed  = "distributed"
	groupStorage      = "storage"
	storeHostCount    = 4
	storeZoneKey      = "topology.kubernetes.io/zone" // CAPMOX uses the physical Proxmox node name
	storeChartVersion = "1.0.7"
	storeChartDigest  = "sha256:f4ae63a21922549300fb4ed8a5f60c3068860ab1bb2b26f89e191b898c2dcbe5"
)

var errDistributedStoreTeardown = fmt.Errorf("%w. Automated switch-off of distributed RustFS is not supported, and Remove only while the store has not been reached and no volume exists in either store namespace; preserve the stores and contact the platform operator for a separate backup and decommission plan", ErrObjectStorePreserved)

func (s *ObjectStoreSpec) distributed() bool { return s.enabled() && s.Mode == StoreDistributed }

func (s *ObjectStoreSpec) topologyProblem() string {
	if s == nil {
		return ""
	}
	if s.Mode != "" && s.Mode != StoreStandalone && s.Mode != StoreDistributed {
		return "spec.objectStore.mode must be standalone or distributed"
	}
	if !s.distributed() {
		if s.Mode == StoreDistributed || len(s.StorageNodes) > 0 {
			return "spec.objectStore.storageNodes and distributed mode need enabled distributed object storage"
		}
		return ""
	}
	seen := map[string]bool{}
	for _, n := range s.StorageNodes {
		k := strings.ToLower(n)
		if !nodeRE.MatchString(n) || seen[k] {
			return "spec.objectStore.storageNodes must name four distinct Proxmox hosts"
		}
		seen[k] = true
	}
	if len(seen) != storeHostCount {
		return "spec.objectStore.storageNodes must name four distinct Proxmox hosts"
	}
	return ""
}

// storageGroups is derived rather than editable independently. This fixes one storage machine per
// selected PVE host and makes these machines participate in the normal CAPI resource and rollout checks.
func (s Spec) storageGroups() []NodeGroup {
	if !s.ObjectStore.distributed() {
		return nil
	}
	return []NodeGroup{{Name: groupStorage, Nodes: slices.Sorted(slices.Values(s.ObjectStore.StorageNodes)), Count: storeHostCount,
		Cores: 2, MemoryMiB: 8192, DiskGiB: 20}}
}

func storeDistributedValues(in RenderInput, c Component, v map[string]any) error {
	s := in.ObjectStore
	if problem := s.topologyProblem(); problem != "" {
		return fmt.Errorf("%s", problem)
	}
	if c.Chart.Version != storeChartVersion || c.Chart.Digest != storeChartDigest || !c.Stateful {
		return fmt.Errorf("distributed RustFS requires the pinned stateful RustFS %s chart", storeChartVersion)
	}
	groups := (Spec{ObjectStore: s}).storageGroups()
	want := groups[0]
	if !slices.ContainsFunc(in.Cluster.NodeGroups, func(g RenderNodeGroup) bool {
		return g.Name == groupStorage && g.Count == storeHostCount && g.Max == 0 && slices.Equal(g.Nodes, want.Nodes)
	}) {
		return fmt.Errorf("distributed RustFS requires the managed storage machine group")
	}
	if _, ok := s.storePairBytes(); !ok {
		return fmt.Errorf("distributed RustFS requires explicit per-drive capacities on std")
	}
	gib := s.TenantSizeGiB
	if c.Name == objectStoreInternal {
		gib = s.InternalCapacityGiB
	}
	v["replicaCount"], v["drivesPerNode"] = storeHostCount, 1
	v["mode"] = map[string]any{"standalone": map[string]any{"enabled": false}, "distributed": map[string]any{"enabled": true}}
	v["localEndpointHost"] = map[string]any{"autoInject": true}
	v["pdb"] = map[string]any{"create": true, "maxUnavailable": 1}
	v["config"].(map[string]any)["rustfs"].(map[string]any)["ec"] = map[string]any{"storage_class_standard": "EC:2"}
	v["storageclass"] = map[string]any{"name": "std", "dataStorageSize": fmt.Sprintf("%dGi", gib)}
	if in.StoreDistributedOperation != "" {
		v["storageclass"].(map[string]any)["pvcAnnotations"] = map[string]any{"data": map[string]any{
			"proxcloud.io/platform-installation": in.ID, "proxcloud.io/component": c.Name, "proxcloud.io/store-operation": in.StoreDistributedOperation,
		}}
	}
	v["affinity"] = map[string]any{
		"podAntiAffinity": map[string]any{"enabled": true, "topologyKey": storeZoneKey},
		// The upstream chart drops nodeSelector when node affinity is set, so keep both expressions here.
		"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{"nodeSelectorTerms": []any{
			map[string]any{"matchExpressions": []any{
				map[string]any{"key": GroupLabel, "operator": "In", "values": []string{groupStorage}},
				map[string]any{"key": storeZoneKey, "operator": "In", "values": want.Nodes},
			}},
		}}},
	}
	return nil
}

// storeDistributedStorage checks PVE rather than assuming that four CSI volumes mean four distinct
// disks. These are the local store types supported by the managed boot-store and CSI paths.
func storeDistributedStorage(defs []pve.StorageDef, boot string) bool {
	var count int
	for _, d := range defs {
		if d.Storage == boot {
			if d.Shared != 0 || !slices.Contains([]string{"lvmthin", "lvm", "zfspool"}, d.Type) {
				return false
			}
			count++
		}
	}
	return count == 1
}

// Check live claim and volume relationships before resubmitting the Applications. The operation annotation is
// necessary but does not attest to a binding or failure domain. No observation here authorizes deletion or repair.
// problem is a conflict. binding names a claim of a store not yet recorded as installed whose volume is still being
// bound: the next look reads it again.
func distributedClaimProblem(inv *kamajik8s.VolumeInventory, route storeGatewayRoute, in *Installation) (problem, binding string) {
	installed := func(role string) bool {
		return in.Status.StoreBootstrapDone || slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == role })
	}
	if id, err := uuid.Parse(in.Status.StoreDistributedOperation); err != nil || id == uuid.Nil || id.String() != in.Status.StoreDistributedOperation {
		return "The distributed store operation record is invalid.", ""
	}
	if inv == nil || !storeClass(inv, in.Spec.Storage.Boot) {
		return "The std StorageClass no longer matches the installation's boot storage.", ""
	}
	s := in.Spec.ObjectStore
	roles := map[string]string{route.Tenant: objectStoreTenant, route.Internal: objectStoreInternal}
	pvByName := map[string]map[string]any{}
	for _, pv := range inv.PVs {
		ns := str(pv, "spec", "claimRef", "namespace")
		name := str(pv, "metadata", "name")
		if ns == "" && str(pv, "spec", "storageClassName") == "std" {
			return fmt.Sprintf("Unowned volume %s could bind to a distributed claim.", name), ""
		}
		if roles[ns] != "" {
			if name == "" || pvByName[name] != nil {
				return "The distributed volume inventory contains a missing or duplicate volume name.", ""
			}
			pvByName[name] = pv
		}
	}
	seenClaims, seenHandles := map[string]bool{}, map[string]bool{}
	zones := map[string]map[string]bool{objectStoreTenant: {}, objectStoreInternal: {}}
	for _, pvc := range inv.Claims {
		ns, name := str(pvc, "metadata", "namespace"), str(pvc, "metadata", "name")
		role, key := roles[ns], ns+"/"+name
		size := s.TenantSizeGiB
		if role == objectStoreInternal {
			size = s.InternalCapacityGiB
		}
		meta, _ := pvc["metadata"].(map[string]any)
		spec, _ := pvc["spec"].(map[string]any)
		uid := str(meta, "uid")
		if role == "" || !distributedClaimName(name, role) || uid == "" || seenClaims[key] ||
			storeFieldPresent(meta, "deletionTimestamp", "ownerReferences") || !distributedClaimTemplateMatches(pvc, role, size, in) {
			return fmt.Sprintf("Distributed claim %s does not match the recorded operation and fixed claim template.", key), ""
		}
		seenClaims[key] = true
		volume := str(spec, "volumeName")
		phase := str(pvc, "status", "phase")
		unbound := phase == "" || phase == "Pending"
		claimed := func(pv map[string]any) bool {
			return !deleting(pv) && str(pv, "spec", "claimRef", "namespace") == ns && str(pv, "spec", "claimRef", "name") == name && str(pv, "spec", "claimRef", "uid") == uid
		}
		if volume == "" && unbound {
			// CSI names the claim on its new volume before the claim names the volume.
			for n, pv := range pvByName {
				if !installed(role) && claimed(pv) {
					binding = key
					delete(pvByName, n)
				}
			}
			continue // the StatefulSet controller and CSI may still be creating the first set of claims
		}
		pv := pvByName[volume]
		if unbound && !installed(role) && pv != nil && claimed(pv) {
			binding = key
			delete(pvByName, volume)
			continue
		}
		if pv == nil || deleting(pv) || phase != "Bound" || str(pv, "status", "phase") != "Bound" ||
			str(pv, "spec", "claimRef", "namespace") != ns || str(pv, "spec", "claimRef", "name") != name || str(pv, "spec", "claimRef", "uid") != uid {
			return fmt.Sprintf("Distributed claim %s does not have its own Bound volume.", key), ""
		}
		handle := str(pv, "spec", "csi", "volumeHandle")
		zone := distributedVolumeZone(pv, handle, in.Spec.Storage.Boot, s.StorageNodes)
		if zone == "" || zones[role][zone] || seenHandles[handle] || !storeQuantity(str(pv, "spec", "capacity", "storage"), size) {
			return fmt.Sprintf("Distributed claim %s is not on a distinct configured node-local CSI volume.", key), ""
		}
		zones[role][zone], seenHandles[handle] = true, true
		delete(pvByName, volume)
	}
	if len(pvByName) != 0 {
		return "A volume still references a distributed store namespace without its original bound claim.", ""
	}
	for _, role := range []string{objectStoreTenant, objectStoreInternal} {
		if installed(role) && len(zones[role]) != storeHostCount {
			return fmt.Sprintf("Previously installed store %s does not have all four bound drives. Restore the original claims before applying; no empty replacement is authorized.", role), ""
		}
	}
	return "", binding
}

func distributedClaimTemplateMatches(claim any, role string, size int, in *Installation) bool {
	ann := dig(claim, "metadata", "annotations")
	spec, _ := dig(claim, "spec").(map[string]any)
	return in.Status.StoreDistributedOperation != "" && dig(ann, "proxcloud.io/platform-installation") == in.ID &&
		dig(ann, "proxcloud.io/component") == role && dig(ann, "proxcloud.io/store-operation") == in.Status.StoreDistributedOperation &&
		spec["storageClassName"] == "std" && reflect.DeepEqual(spec["accessModes"], []any{"ReadWriteOnce"}) &&
		(spec["volumeMode"] == nil || spec["volumeMode"] == "Filesystem") && storeQuantity(str(spec, "resources", "requests", "storage"), size) &&
		!storeFieldPresent(spec, "dataSource", "dataSourceRef", "selector", "volumeAttributesClassName")
}

// A local CSI disk's handle and every alternative in its required scheduling affinity must agree on one host.
func distributedVolumeZone(pv map[string]any, handle, storage string, nodes []string) string {
	parts := strings.SplitN(handle, "/", 4)
	if str(pv, "spec", "storageClassName") != "std" || str(pv, "spec", "csi", "driver") != csiDriver ||
		len(parts) != 4 || parts[0] == "" || !slices.Contains(nodes, parts[1]) || parts[2] != storage || parts[3] == "" {
		return ""
	}
	zone := parts[1]
	terms, _ := dig(pv, "spec", "nodeAffinity", "required", "nodeSelectorTerms").([]any)
	if len(terms) == 0 {
		return ""
	}
	for _, term := range terms {
		exprs, _ := dig(term, "matchExpressions").([]any)
		if !slices.ContainsFunc(exprs, func(expr any) bool {
			return dig(expr, "key") == storeZoneKey && dig(expr, "operator") == "In" && reflect.DeepEqual(dig(expr, "values"), []any{zone})
		}) {
			return ""
		}
	}
	return zone
}

func distributedClaimName(name, role string) bool {
	for i := range storeHostCount {
		if name == "data-"+role+"-"+strconv.Itoa(i) {
			return true
		}
	}
	return false
}

func distributedStoreReady(ns, role string, pods []map[string]any) bool {
	ready := map[string]bool{}
	for _, pod := range pods {
		name := str(pod, "metadata", "name")
		if str(pod, "metadata", "namespace") == ns && distributedClaimName("data-"+name, role) && isReady(pod) {
			ready[name] = true
		}
	}
	return len(ready) == storeHostCount
}

func allowDistributedStorePeers(policy map[string]any) {
	ns, role := str(policy, "metadata", "namespace"), str(policy, "metadata", "labels", "proxcloud.io/component")
	labels := map[string]any{"k8s:io.kubernetes.pod.namespace": ns, "k8s:app.kubernetes.io/instance": role, "k8s:app.kubernetes.io/name": "rustfs"}
	spec := policy["spec"].(map[string]any)
	spec["ingress"] = append(spec["ingress"].([]any), map[string]any{
		"fromEndpoints": []any{map[string]any{"matchLabels": labels}},
		"toPorts":       []any{map[string]any{"ports": []any{map[string]any{"port": "9000", "protocol": "TCP"}}}},
	})
}

func (x *acq) distributedStoreClaims(ctx context.Context, wl *kamajik8s.Client, inv *kamajik8s.VolumeInventory, route storeGatewayRoute) error {
	refuse := func() error {
		return permanent(CodeObjectStorePreserved, "%s Distributed mode needs a new store pair and cannot reuse existing workloads or volumes.", ErrObjectStorePreserved)
	}
	for _, store := range []struct{ ns, role string }{{route.Tenant, objectStoreTenant}, {route.Internal, objectStoreInternal}} {
		for _, kind := range []string{"deployments", "statefulsets"} {
			obj, err := wl.GetCR(ctx, "apps", "v1", kind, store.ns, store.role)
			if kamajik8s.NotFound(err) {
				continue
			}
			if err != nil {
				return classify(CodeWorkloadUnreachable, err)
			}
			if obj != nil {
				if kind == "deployments" || x.in.Status.StoreDistributedOperation == "" || !distributedStatefulSetMatches(obj, store.role, x.in) {
					return refuse()
				}
			}
		}
	}
	if operation := x.in.Status.StoreDistributedOperation; operation != "" {
		if x.in.Status.StoreClaims != nil {
			return refuse()
		}
		problem, binding := distributedClaimProblem(inv, route, x.in)
		if problem != "" {
			return permanent(CodeObjectStorePreserved, "%s %s", ErrObjectStorePreserved, problem)
		}
		if binding != "" {
			return waiting(CodeComponentUnhealthy, "Distributed claim %s is still being bound to its volume.", binding)
		}
		return nil
	}
	if x.in.Status.StoreClaims != nil || !x.in.Status.storeInventory().empty() || x.in.Status.StoreBootstrapDone {
		return refuse()
	}
	if code, why := storeClaimsRefused(inv, route, x.in.Spec.Storage.Boot); why != "" {
		return permanent(code, "%s", why)
	}
	defs, err := x.capi.ListStorage(ctx)
	if err != nil {
		return classify(CodePreflightFailed, err)
	}
	rows := map[string][]pve.NodeStorage{}
	for _, n := range x.in.Spec.ObjectStore.StorageNodes {
		rows[n], err = x.capi.NodeStorages(ctx, n)
		if err != nil {
			return classify(CodePreflightFailed, err)
		}
	}
	if _, err := checkStoreCapacity(x.in, defs, rows, storeHeadroomPct); err != nil {
		return permanent(CodePreflightFailed, "Distributed RustFS needs room for both drives on each of four hosts, on a supported node-local boot store: %s.", err)
	}
	op, err := uuid.NewRandom()
	if err != nil {
		return permanent(CodeComponentUnhealthy, "The distributed store operation could not be made.")
	}
	return x.save(ctx, func(_ *Run, in *Installation, _ *Secrets) { in.Status.StoreDistributedOperation = op.String() })
}

func distributedStatefulSetMatches(obj map[string]any, role string, in *Installation) bool {
	claims, _ := dig(obj, "spec", "volumeClaimTemplates").([]any)
	if deleting(obj) || len(claims) != 1 || dig(claims[0], "metadata", "name") != "data" || fmt.Sprint(dig(obj, "spec", "replicas")) != strconv.Itoa(storeHostCount) ||
		dig(obj, "spec", "serviceName") != role+"-headless" {
		return false
	}
	for _, field := range []string{"whenDeleted", "whenScaled"} {
		if p := dig(obj, "spec", "persistentVolumeClaimRetentionPolicy", field); p != nil && p != "Retain" {
			return false
		}
	}
	size := in.Spec.ObjectStore.TenantSizeGiB
	if role == objectStoreInternal {
		size = in.Spec.ObjectStore.InternalCapacityGiB
	}
	return distributedClaimTemplateMatches(claims[0], role, size, in)
}
