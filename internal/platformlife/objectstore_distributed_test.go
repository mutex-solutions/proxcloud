package platformlife

import (
	"errors"
	"fmt"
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
	if len(in.StoreHeldBy(nil)) == 0 || !errors.Is(in.storeRefusal(RunRemove, true), ErrObjectStorePreserved) {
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
		if !distributedStatefulSetMatches(sts, role, &Installation{ID: in.ID, Status: Status{StoreDistributedOperation: testDistributedOperation}}) {
			t.Fatalf("missing claim identity for %s: %v", role, sts)
		}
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
		}}, "spec": map[string]any{"storageClassName": "std"}}
	}
	for _, tc := range []struct {
		name, operation string
		want            bool
	}{{"data-objectstore-0", testDistributedOperation, true}, {"data-objectstore-4", testDistributedOperation, false}, {"objectstore-data", testDistributedOperation, false}, {"data-objectstore-0", "", false}} {
		inv := &kamajik8s.VolumeInventory{Claims: []map[string]any{claim(tc.name, tc.operation)}}
		if got := distributedClaimNamesMatch(inv, route, in); got != tc.want {
			t.Errorf("claim %s (%q): got %v, want %v", tc.name, tc.operation, got, tc.want)
		}
	}
}
