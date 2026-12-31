package platformlife

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const testDistributedOperation = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

func distributedInstallation(t *testing.T) *Installation {
	t.Helper()
	in := storeRunInstallation(t)
	in.Spec.ObjectStore.Mode = StoreDistributed
	in.Spec.ObjectStore.StorageNodes = []string{"pve4", "pve1", "pve3", "pve2"}
	return in
}

func TestDistributedStoreTopology(t *testing.T) {
	in := distributedInstallation(t)
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	want := []string{"pve1", "pve2", "pve3", "pve4"}
	if !slices.Equal(in.ClusterNodes(), want) || in.Spec.platformCluster().NodeGroups[3].Name != groupStorage {
		t.Fatal("storage hosts did not reach the cluster's machine and image plan")
	}
	for name, tc := range map[string]struct {
		change func(*Installation)
		want   string
	}{
		"three hosts":      {func(in *Installation) { in.Spec.ObjectStore.StorageNodes = want[:3] }, "four distinct"},
		"one host twice":   {func(in *Installation) { in.Spec.ObjectStore.StorageNodes = []string{"pve1", "pve2", "pve3", "PVE1"} }, "four distinct"},
		"five hosts":       {func(in *Installation) { in.Spec.ObjectStore.StorageNodes = append(slices.Clone(want), "pve5") }, "four distinct"},
		"invalid host":     {func(in *Installation) { in.Spec.ObjectStore.StorageNodes[3] = "pve/2" }, "four distinct"},
		"unknown mode":     {func(in *Installation) { in.Spec.ObjectStore.Mode = "auto" }, "spec.objectStore.mode"},
		"disabled":         {func(in *Installation) { in.Spec.ObjectStore.Enabled = false }, "enabled distributed"},
		"standalone hosts": {func(in *Installation) { in.Spec.ObjectStore.Mode = "" }, "enabled distributed"},
		"routed":           {func(in *Installation) { in.Spec.Network.Mode = NetworkRouted }, "shared bridge"},
		"IP capacity":      {func(in *Installation) { in.Spec.Clusters[0].NodeRange = "10.200.200.30-10.200.200.39" }, "rolling surges"},
		"missing template": {func(in *Installation) {
			in.Spec.NodeImage = NodeImage{Mode: ImageTemplates, Templates: map[string]int{"pve1": 100, "pve2": 101, "pve3": 102}}
		}, "no template VMID for node pve4"},
	} {
		t.Run(name, func(t *testing.T) {
			in := distributedInstallation(t)
			tc.change(in)
			if err := in.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDistributedStorePreservation(t *testing.T) {
	standalone, distributed := storeRunInstallation(t).Spec, distributedInstallation(t).Spec
	const held = "recorded store"
	for _, pair := range [][2]*ObjectStoreSpec{{standalone.ObjectStore, distributed.ObjectStore}, {distributed.ObjectStore, standalone.ObjectStore}, {distributed.ObjectStore, {}}} {
		for _, approved := range []bool{false, true} {
			next := Spec{ObjectStore: pair[1]}
			if err := next.PreserveObjectStore(&Spec{ObjectStore: pair[0]}, []string{held}, approved); !errors.Is(err, ErrObjectStorePreserved) {
				t.Fatalf("built mode change (%v → %v, approved=%v): %v", pair[0].Mode, pair[1].Mode, approved, err)
			}
		}
	}
	changed := distributed.ObjectStore.clone()
	changed.StorageNodes[0] = "replacement-host"
	if err := (&Spec{ObjectStore: changed}).PreserveObjectStore(&distributed, []string{held}, true); !errors.Is(err, ErrObjectStorePreserved) {
		t.Fatalf("built host change: %v", err)
	}
	in := distributedInstallation(t)
	in.Status.StoreDistributedOperation = testDistributedOperation
	if len(in.StoreHeldBy(nil)) == 0 || !errors.Is(in.storeRefusal(RunRemove, false), ErrObjectStorePreserved) {
		t.Fatal("the write-ahead record did not preserve both stores")
	}
	in.Spec.ObjectStore = standalone.ObjectStore
	if !in.ObjectStoreBlocked() || !errors.Is(in.storeRefusal(RunApply, true), ErrObjectStorePreserved) {
		t.Fatal("a distributed operation may not be resumed as standalone")
	}
}

func TestDistributedStoreLocalCapacity(t *testing.T) {
	in := distributedInstallation(t)
	boot := in.Spec.Storage.Boot
	defs := []pve.StorageDef{{Storage: boot, Type: "lvmthin", Content: "images"}}
	rows := map[string][]pve.NodeStorage{}
	for _, host := range in.Spec.ObjectStore.StorageNodes {
		rows[host] = []pve.NodeStorage{{Storage: boot, Type: "lvmthin", Content: "images", Active: 1, Enabled: 1, Total: 200 * storeGiBBytes, Avail: 190 * storeGiBBytes}}
	}
	f := capacityFixture{in: in, defs: defs, rows: rows}
	f.check(t, 15, 150*storeGiBBytes, nil)
	rows["pve4"][0].Avail = 170*storeGiBBytes - 1
	f.check(t, 15, 0, errStoreCapacityShort)
	delete(rows, "pve4")
	f.check(t, 15, 0, errStoreCapacityUnknown)
	for _, def := range []pve.StorageDef{{Storage: boot, Shared: 1, Type: "lvmthin"}, {Storage: boot, Type: "rbd"}, {Storage: boot, Type: "nfs"}, {Storage: boot, Type: "dir"}} {
		if storeDistributedStorage([]pve.StorageDef{def}, boot) {
			t.Fatalf("accepted non-local or unverified backend: %+v", def)
		}
	}
}

func TestDistributedStoreChart(t *testing.T) {
	b, in := embedded(t), distributedInstallation(t)
	ri := storeRenderInput()
	ri.ID, ri.ObjectStore, ri.StoreDistributedOperation = in.ID, in.Spec.ObjectStore, testDistributedOperation
	ri.Templates["pve4"] = 9004
	ri.Cluster.NodeGroups = append(ri.Cluster.NodeGroups, renderGroup(in.Spec.storageGroups()[0]))
	cluster, err := ClusterValues(b, ri)
	if err != nil {
		t.Fatal(err)
	}
	groups := cluster["nodeGroups"].([]any)
	storage := groups[len(groups)-1]
	if dig(storage, "name") != groupStorage || dig(storage, "machineCount") != 4 || dig(storage, "machineLabels", GroupLabel) != groupStorage ||
		dig(storage, "machineImageId") == nil || len(dig(storage, "taints").([]any)) != 1 {
		t.Fatalf("cluster storage machines: %#v", storage)
	}
	apps, err := Applications(b.For(in.Spec), ri)
	if err != nil {
		t.Fatal(err)
	}
	helm, chart := helmBin(t), rustfsChartArchive(t)
	for role, size := range map[string]string{objectStoreTenant: "100Gi", objectStoreInternal: "50Gi"} {
		c := *comp(t, b, ClusterWorkload, role)
		i := slices.IndexFunc(apps, func(a map[string]any) bool { return str(a, "metadata", "name") == ClusterName+"-"+role })
		if i < 0 || dig(apps[i], "spec", "syncPolicy", "automated", "prune") != false {
			t.Fatalf("missing non-pruning ArgoCD app for %s", role)
		}
		values := dig(apps[i], "spec", "source", "helm", "valuesObject")
		objs := byKindName(t, helm, chart, role, c.Namespace, values)
		sts := objs["StatefulSet/"+role]
		if sts == nil || objs["Deployment/"+role] != nil || objs["Secret/"+role+"-secret"] != nil ||
			fmt.Sprint(dig(sts, "spec", "replicas")) != "4" || dig(sts, "spec", "podManagementPolicy") != "Parallel" {
			t.Fatalf("unexpected workload for %s: %v", role, sts)
		}
		in.Status.StoreDistributedOperation = testDistributedOperation
		if !distributedStatefulSetMatches(sts, role, in) {
			t.Fatalf("missing claim identity for %s: %v", role, sts)
		}
		spec := sts["spec"].(map[string]any)
		spec["persistentVolumeClaimRetentionPolicy"] = map[string]any{"whenScaled": "Delete"}
		if distributedStatefulSetMatches(sts, role, in) {
			t.Fatalf("accepted automatic deletion for %s", role)
		}
		delete(spec, "persistentVolumeClaimRetentionPolicy")
		claim := dig(sts, "spec", "volumeClaimTemplates").([]any)[0]
		if dig(claim, "spec", "storageClassName") != "std" || dig(claim, "spec", "resources", "requests", "storage") != size {
			t.Fatalf("unexpected claim for %s: %v", role, claim)
		}
		pod := dig(sts, "spec", "template", "spec")
		anti := dig(pod, "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution").([]any)
		node := dig(pod, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").([]any)
		exprs := dig(node[0], "matchExpressions").([]any)
		if len(anti) != 1 || dig(anti[0], "topologyKey") != storeZoneKey || len(exprs) != 2 ||
			dig(exprs[0], "key") != GroupLabel || !reflect.DeepEqual(dig(exprs[0], "values"), []any{groupStorage}) ||
			dig(exprs[1], "key") != storeZoneKey || !reflect.DeepEqual(dig(exprs[1], "values"), []any{"pve1", "pve2", "pve3", "pve4"}) {
			t.Fatalf("unexpected placement: %v", dig(pod, "affinity"))
		}
		main := dig(pod, "containers").([]any)[0].(map[string]any)
		if !strings.Contains(fmt.Sprint(main["image"]), "@sha256:") || containerEnv(main)["RUSTFS_LOCAL_ENDPOINT_HOST"] != "$(RUSTFS_CHART_POD_NAME)."+role+"-headless."+c.Namespace+".svc.cluster.local" {
			t.Fatalf("unexpected image or local peer: %v", main)
		}
		cfg := objs["ConfigMap/"+role+"-config"]
		if got := str(cfg, "data", "RUSTFS_VOLUMES"); got != "http://"+role+"-{0...3}."+role+"-headless."+c.Namespace+".svc.cluster.local:9000/data" ||
			str(cfg, "data", "RUSTFS_STORAGE_CLASS_STANDARD") != "EC:2" || str(cfg, "data", "RUSTFS_CONSOLE_ENABLE") != "false" {
			t.Fatalf("unexpected store configuration: %v", cfg)
		}
		if dig(objs["Service/"+role+"-headless"], "spec", "clusterIP") != "None" || dig(objs["Service/"+role+"-headless"], "spec", "publishNotReadyAddresses") != true ||
			dig(objs["Service/"+role+"-svc"], "spec", "type") != "ClusterIP" || fmt.Sprint(dig(objs["PodDisruptionBudget/"+role], "spec", "maxUnavailable")) != "1" {
			t.Fatalf("missing private services or disruption budget for %s", role)
		}
		policy := StoreFencePolicy(c.Namespace, role, "platform-edge", []string{"192.0.2.0/24"})
		allowDistributedStorePeers(policy)
		rules := dig(policy, "spec", "ingress").([]any)
		source := dig(rules[len(rules)-1], "fromEndpoints").([]any)[0]
		if dig(source, "matchLabels", "k8s:io.kubernetes.pod.namespace") != c.Namespace || dig(source, "matchLabels", "k8s:app.kubernetes.io/instance") != role {
			t.Fatalf("peer access isn't namespaced: %v", source)
		}
	}
	ri.Cluster.NodeGroups = ri.Cluster.NodeGroups[:len(ri.Cluster.NodeGroups)-1]
	if _, err := Applications(b.For(in.Spec), ri); err == nil || !strings.Contains(err.Error(), "storage machine group") {
		t.Fatalf("render did not refuse absent placement: %v", err)
	}
}

func TestDistributedStoreClaimIdentity(t *testing.T) {
	in := distributedInstallation(t)
	in.Status.StoreDistributedOperation = testDistributedOperation
	route, err := storeRunFixture(t).storeGateway()
	if err != nil {
		t.Fatal(err)
	}
	claim := func(name string, operation string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name, "namespace": route.Tenant, "uid": "uid-1", "annotations": map[string]any{
			"proxcloud.io/platform-installation": in.ID, "proxcloud.io/component": objectStoreTenant, "proxcloud.io/store-operation": operation,
		}}, "spec": map[string]any{"storageClassName": "std", "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "100Gi"}}}}
	}
	for _, tc := range []struct {
		name, operation string
		want            bool
	}{{"data-objectstore-0", testDistributedOperation, true}, {"data-objectstore-4", testDistributedOperation, false}, {"objectstore-data", testDistributedOperation, false}, {"data-objectstore-0", "", false}} {
		inv := &kamajik8s.VolumeInventory{Class: distributedTestClass(), Claims: []map[string]any{claim(tc.name, tc.operation)}}
		if why, _ := distributedClaimProblem(inv, route, in); (why == "") != tc.want {
			t.Errorf("claim %s (%q): want acceptance %v, got %q", tc.name, tc.operation, tc.want, why)
		}
	}
}

func distributedTestClass() map[string]any {
	return map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": map[string]any{"name": "std", "uid": "33333333-3333-4333-8333-333333333333", "resourceVersion": "rv-1"},
		"provisioner": csiDriver, "volumeBindingMode": "WaitForFirstConsumer", "reclaimPolicy": "Delete", "allowVolumeExpansion": true,
		"parameters": map[string]any{"storage": "local-lvm", "csi.storage.k8s.io/fstype": "ext4"}}
}

func distributedBoundClaims(in *Installation, route storeGatewayRoute) *kamajik8s.VolumeInventory {
	inv := &kamajik8s.VolumeInventory{Class: distributedTestClass()}
	for i, store := range []struct{ ns, role, size string }{{route.Tenant, objectStoreTenant, "100Gi"}, {route.Internal, objectStoreInternal, "50Gi"}} {
		for n, zone := range in.Spec.ObjectStore.StorageNodes {
			name := fmt.Sprintf("data-%s-%d", store.role, n)
			uid := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", 1+i*storeHostCount+n)
			volume := "pvc-" + uid
			pvc := object("v1", "PersistentVolumeClaim", store.ns, name)
			m := pvc["metadata"].(map[string]any)
			m["uid"], m["resourceVersion"] = uid, "2"
			m["annotations"] = map[string]any{"proxcloud.io/platform-installation": in.ID, "proxcloud.io/component": store.role, "proxcloud.io/store-operation": in.Status.StoreDistributedOperation}
			pvc["spec"] = map[string]any{"storageClassName": "std", "accessModes": []any{"ReadWriteOnce"}, "volumeName": volume,
				"resources": map[string]any{"requests": map[string]any{"storage": store.size}}}
			pvc["status"] = map[string]any{"phase": "Bound"}
			pv := object("v1", "PersistentVolume", "", volume)
			pm := pv["metadata"].(map[string]any)
			delete(pm, "namespace")
			pm["uid"], pm["resourceVersion"] = fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-%012d", 1+i*storeHostCount+n), "3"
			pv["spec"] = map[string]any{"storageClassName": "std", "claimRef": map[string]any{"namespace": store.ns, "uid": uid, "name": name},
				"capacity": map[string]any{"storage": store.size}, "csi": map[string]any{"driver": csiDriver, "volumeHandle": "lab/" + zone + "/local-lvm/vm-9999-" + volume},
				"nodeAffinity": map[string]any{"required": map[string]any{"nodeSelectorTerms": []any{storeZoneTerm(zone)}}}}
			pv["status"] = map[string]any{"phase": "Bound"}
			inv.Claims, inv.PVs = append(inv.Claims, pvc), append(inv.PVs, pv)
		}
	}
	return inv
}

func storeZoneTerm(zone string) map[string]any {
	return map[string]any{"matchExpressions": []any{map[string]any{"key": storeZoneKey, "operator": "In", "values": []any{zone}}}}
}

func TestDistributedStoreBoundDrift(t *testing.T) {
	in := distributedInstallation(t)
	in.Status.StoreDistributedOperation, in.Status.StoreBootstrapDone = testDistributedOperation, true
	route, err := storeRunFixture(t).storeGateway()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		edit func(*kamajik8s.VolumeInventory)
		want string
	}{
		"four drives per store":    {func(_ *kamajik8s.VolumeInventory) {}, ""},
		"all absent":               {func(inv *kamajik8s.VolumeInventory) { inv.Claims, inv.PVs = nil, nil }, "does not have all four bound drives"},
		"one absent":               {func(inv *kamajik8s.VolumeInventory) { inv.Claims, inv.PVs = inv.Claims[1:], inv.PVs[1:] }, "does not have all four bound drives"},
		"dangling claim":           {func(inv *kamajik8s.VolumeInventory) { inv.PVs = inv.PVs[1:] }, "does not have its own Bound volume"},
		"orphaned drive":           {func(inv *kamajik8s.VolumeInventory) { inv.Claims = inv.Claims[1:] }, "without its original bound claim"},
		"claim cloned from source": {func(inv *kamajik8s.VolumeInventory) { inv.Claims[0]["spec"].(map[string]any)["dataSource"] = true }, "does not match"},
		"shared handle": {func(inv *kamajik8s.VolumeInventory) {
			dig(inv.PVs[0], "spec", "csi").(map[string]any)["volumeHandle"] = "lab//local-lvm/disk"
		}, "distinct configured node-local"},
		"wrong driver": {func(inv *kamajik8s.VolumeInventory) {
			dig(inv.PVs[0], "spec", "csi").(map[string]any)["driver"] = "external"
		}, "distinct configured node-local"},
		"different zone": {func(inv *kamajik8s.VolumeInventory) {
			dig(inv.PVs[0], "spec", "nodeAffinity", "required").(map[string]any)["nodeSelectorTerms"] = []any{storeZoneTerm("pve16")}
		}, "distinct configured node-local"},
		"same zone for two members": {func(inv *kamajik8s.VolumeInventory) {
			dig(inv.PVs[0], "spec", "csi").(map[string]any)["volumeHandle"] = "lab/pve1/local-lvm/distinct-disk"
			dig(inv.PVs[0], "spec", "nodeAffinity", "required").(map[string]any)["nodeSelectorTerms"] = []any{storeZoneTerm("pve1")}
		}, "distinct configured node-local"},
	} {
		t.Run(name, func(t *testing.T) {
			inv := distributedBoundClaims(in, route)
			tc.edit(inv)
			if problem, _ := distributedClaimProblem(inv, route, in); (tc.want == "" && problem != "") || !strings.Contains(problem, tc.want) {
				t.Fatalf("want %q, got %q", tc.want, problem)
			}
		})
	}
}

func TestDistributedStoreMissingBoundClaimsStopReapply(t *testing.T) {
	x, wl, p := storeClaimsFixture(t)
	x.in.Spec.ObjectStore = distributedInstallation(t).Spec.ObjectStore
	x.in.Status.StoreDistributedOperation = testDistributedOperation
	route, err := x.bom.storeGateway()
	if err != nil {
		t.Fatal(err)
	}
	if err := x.storeClaimsStep(t.Context(), wl); err != nil {
		t.Fatalf("bootstrap may resume before the first PVC exists: %v", err)
	}
	x.in.Status.StoreBootstrapDone = true
	if row := (Preflight{Workload: wl}).storeClaimsCheck(t.Context(), x.in, route); row == nil || row.Status != CheckFail || !strings.Contains(row.Message, "all four bound drives") {
		t.Fatalf("missing-drive preflight row: %+v", row)
	}
	var refused *stageErr
	if err := x.storeClaimsStep(t.Context(), wl); !errors.As(err, &refused) || refused.kind != kindFail || refused.code != CodeObjectStorePreserved {
		t.Fatalf("missing-drive reapply: %v", err)
	}
	inv := distributedBoundClaims(x.in, route)
	for _, pvc := range inv.Claims {
		ns := str(pvc, "metadata", "namespace")
		path := "/api/v1/namespaces/" + ns + "/persistentvolumeclaims"
		list := p.wl.obj(path)
		list["items"] = append(list["items"].([]any), pvc)
		p.wl.put(path, list)
	}
	pvs := make([]any, 0, len(inv.PVs))
	for _, pv := range inv.PVs {
		pvs = append(pvs, pv)
	}
	p.wl.put("/api/v1/persistentvolumes", map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeList", "metadata": map[string]any{"resourceVersion": "rv-2"}, "items": pvs})
	if row := (Preflight{Workload: wl}).storeClaimsCheck(t.Context(), x.in, route); row == nil || row.Status != CheckOK {
		t.Fatalf("healthy claim preflight row: %+v", row)
	}
	if err := x.storeClaimsStep(t.Context(), wl); err != nil {
		t.Fatalf("healthy claims must survive reapply: %v", err)
	}
	if writes := storeVolumeWrites(p.wl); len(writes) != 0 {
		t.Fatalf("claim guard wrote storage objects: %v", writes)
	}
}

// Binding of a store's first volumes is waited for; of an installed store, and with another claim's volume, it is not.
func TestDistributedStoreBindingInProgress(t *testing.T) {
	in := distributedInstallation(t)
	in.Status.StoreDistributedOperation = testDistributedOperation
	route, err := storeRunFixture(t).storeGateway()
	if err != nil {
		t.Fatal(err)
	}
	pending := func(inv *kamajik8s.VolumeInventory) { inv.Claims[0]["status"] = map[string]any{"phase": "Pending"} }
	unnamed := func(inv *kamajik8s.VolumeInventory) {
		pending(inv)
		delete(inv.Claims[0]["spec"].(map[string]any), "volumeName")
	}
	for name, edit := range map[string]func(*kamajik8s.VolumeInventory){"claim names its volume": pending, "only the volume names the claim": unnamed} {
		inv := distributedBoundClaims(in, route)
		edit(inv)
		in.Status.StoreBootstrapDone = false
		if problem, binding := distributedClaimProblem(inv, route, in); problem != "" || binding == "" {
			t.Errorf("%s: problem %q, binding %q", name, problem, binding)
		}
		dig(inv.PVs[0], "spec", "claimRef").(map[string]any)["uid"] = "another"
		if problem, _ := distributedClaimProblem(inv, route, in); problem == "" {
			t.Errorf("%s: a volume of another claim was waited for", name)
		}
		inv = distributedBoundClaims(in, route)
		edit(inv)
		in.Status.StoreBootstrapDone = true
		if problem, _ := distributedClaimProblem(inv, route, in); problem == "" {
			t.Errorf("%s: an installed store was waited for", name)
		}
	}
}

// An approved Remove of a distributed install that never reached the store goes on only while no volume exists.
func TestRemoveDistributedStoreWithoutVolumes(t *testing.T) {
	route, err := embedded(t).storeGateway()
	if err != nil {
		t.Fatal(err)
	}
	for _, volume := range []bool{false, true} {
		p := removal(t)
		p.mutate(func(r *Run, in *Installation, _ *Secrets) {
			in.Spec.ObjectStore, r.DeleteData = distributedInstallation(t).Spec.ObjectStore, true
			in.Status.StoreDistributedOperation = testDistributedOperation
		})
		if volume {
			p.wl.put("/api/v1/persistentvolumes/pvc-store", map[string]any{"metadata": map[string]any{"name": "pvc-store"},
				"spec": map[string]any{"claimRef": map[string]any{"namespace": route.Internal, "name": "data-objectstore-internal-0"}}})
		}
		end := p.once()
		if !volume && (end != "defer:waiting_remove_cluster" || p.disabled != 1) {
			t.Errorf("no volume: %s %+v", end, p.stage(StageRemoveCluster))
		}
		if volume && (end != "fail:"+CodeObjectStorePreserved || p.disabled != 0 || p.k8sWrites() != 0 || len(p.pve.writes) != 0) {
			t.Errorf("a volume: %s, disabled %d, writes %v", end, p.disabled, p.pve.writes)
		}
	}
	in := distributedInstallation(t)
	in.Status.StoreDistributedOperation = testDistributedOperation
	if err := in.storeRefusal(RunRemove, false); !errors.Is(err, ErrObjectStorePreserved) || !strings.Contains(err.Error(), DeleteDataApproval) {
		t.Errorf("without the approval: %v", err)
	}
	in.Status.StoreBootstrapDone = true
	if err := in.storeRefusal(RunRemove, true); !errors.Is(err, errDistributedStoreTeardown) {
		t.Errorf("a store that was reached: %v", err)
	}
}

// A storage host runs no other machine of the platform; its boot store is read all the same.
func TestPreflightBootStoreReadsStorageHosts(t *testing.T) {
	in := distributedInstallation(t)
	for i := range in.Spec.Clusters[0].NodeGroups {
		in.Spec.Clusters[0].NodeGroups[i].Nodes = []string{"pve1"}
	}
	f := &preflightPVE{extra: map[string]string{}}
	for _, node := range in.Spec.ObjectStore.StorageNodes {
		f.extra["/nodes/"+node+"/storage/"+in.Spec.Storage.Boot+"/content"] = `[]`
	}
	f.extra["/nodes/pve4/storage/"+in.Spec.Storage.Boot+"/content"] = `[{"volid":"local-lvm:vm-101-disk-0","vmid":101}]`
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	pf := Preflight{Installation: in, Portal: &pve.Service{C: f.client(t, srv.URL, pve.DefaultPlatformTokenID)},
		CAPI: f.client(t, srv.URL, pve.CAPITokenID), CSI: f.client(t, srv.URL, pve.CSITokenID)}
	c := pf.bootStore(t.Context(), []pve.StorageDef{{Storage: in.Spec.Storage.Boot, Content: "images"}}, nil)
	if c.Status != CheckWarn || !strings.Contains(c.Message, "1 other VM ids (101") {
		t.Fatalf("a foreign disk on a storage host: %+v", c)
	}
}
