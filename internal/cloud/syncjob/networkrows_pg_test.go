//go:build integration

package syncjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// The sync read the subnets while a removal held the lock and had already taken one off the row. That list must not
// put it back, however the removal ended; a list read with the lock free does.
func TestNetworkRowGetsNoSubnetFromAListDuringAChange(t *testing.T) {
	ctx := t.Context()
	db := sweepPG(t)
	repo, sdn := cloud.NewRepo(db), lock.New(db)
	during := func() {}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); path {
		case "/access/permissions":
			write(map[string]any{r.URL.Query().Get("path"): map[string]int{"SDN.Audit": 1}})
		case "/cluster/sdn/zones":
			write([]any{map[string]any{"zone": "z", "type": "evpn"}})
		case "/cluster/sdn/vnets":
			write([]any{map[string]any{"vnet": "v1", "zone": "z", "alias": pve.OwnershipAlias("p1", "web")}})
		case "/cluster/sdn/vnets/v1/subnets":
			write([]any{map[string]any{"cidr": "10.0.0.0/24"}, map[string]any{"cidr": "10.0.1.0/24"}})
			during()
		default:
			t.Errorf("unexpected %s", path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "key"})
	if err != nil {
		t.Fatal(err)
	}
	row, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "s", ProjectID: "p1", Type: cloud.TypeNetwork, ExternalID: "v1",
		Data: pve.NetworkData("v1", "web", "z", map[string]any{"cidr": "10.0.0.0/24", "subnets": []any{"10.0.0.0/24"}})})
	if err != nil {
		t.Fatal(err)
	}
	sync := func() ([]string, error) {
		t.Helper()
		p := &networkRows{NetworkSyncProvider: (&pve.Service{C: c}).NetworkSyncProvider("r", "p1"), sdnLock: sdn}
		_, err := providers.Reconcile(ctx, p, repo, "s", time.Now().UTC())
		got, ferr := repo.FindByID(ctx, row.ID)
		if ferr != nil || got == nil {
			t.Fatalf("row: %+v %v", got, ferr)
		}
		return pve.NetworkCIDRs(got), err
	}
	// Held before the list and still held; then held only while the list was read.
	_, release, ok, err := sdn.HoldWork(ctx, project.SDNApplyLockName, project.SDNApplyMaxFor, 0)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	if got, err := sync(); !errors.Is(err, errNetworkChanging) || !slices.Equal(got, []string{"10.0.0.0/24"}) {
		t.Fatalf("during a change: %v %v", got, err)
	}
	during = release
	if got, err := sync(); !errors.Is(err, errNetworkChanging) || !slices.Equal(got, []string{"10.0.0.0/24"}) {
		t.Fatalf("a change that ended during the list: %v %v", got, err)
	}
	during = func() {}
	time.Sleep(200 * time.Millisecond) // more than HeldSince allows for the clocks
	if got, err := sync(); err != nil || !slices.Equal(got, []string{"10.0.0.0/24", "10.0.1.0/24"}) {
		t.Fatalf("with the lock free: %v %v", got, err)
	}
}

type copyingVolume struct {
	pve.HolderOperationStore
	op pve.HolderOperation
}

func (c copyingVolume) Pending(context.Context, string) (*pve.HolderOperation, error) {
	return &c.op, nil
}

const copyTask = "UPID:node:0:0:0:qmmove:101:u:"

// networkPVE is a cluster with one network of project p1. With copying, the project's pool holds a VM locked by a
// disk copy that still runs; without, the pool is empty. accepts counts the project's isolation rules written.
func networkPVE(t *testing.T, copying bool, accepts *atomic.Int32) *pve.Client {
	t.Helper()
	vms, members := []pve.ClusterResource{}, []map[string]any{}
	if copying {
		vms = []pve.ClusterResource{{ID: "qemu/101", Type: "qemu", VMID: 101, Node: "node", Pool: "pc-p1", Status: "stopped", MaxCPU: 1, MaxMem: 1, Lock: "disk"}}
		members = []map[string]any{{"type": "qemu", "vmid": 101, "node": "node", "id": "qemu/101"}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); path {
		case "/nodes/node/tasks/" + copyTask + "/status":
			write(map[string]any{"status": "running"})
		case "/cluster/resources":
			write(vms)
		case "/pools/pc-p1":
			write(map[string]any{"poolid": "pc-p1", "members": members})
		case "/nodes":
			write([]pve.Node{{Node: "node", Status: "online"}})
		case "/access/permissions":
			write(map[string]any{r.URL.Query().Get("path"): map[string]int{"SDN.Audit": 1, "VM.Audit": 1, "Pool.Audit": 1, "Sys.Audit": 1}})
		case "/cluster/sdn/zones":
			write([]pve.SDNZone{{Zone: "zone", Type: "simple"}})
		case "/cluster/sdn/vnets":
			write([]pve.SDNVnet{{Vnet: "vnet", Zone: "zone", Alias: pve.OwnershipAlias("p1", "web")}})
		case "/cluster/sdn/vnets/vnet/subnets":
			write([]pve.SDNSubnet{{CIDR: "192.0.2.0/25"}})
		case "/cluster/status":
			write([]any{})
		case "/cluster/firewall/rules":
			if r.Method == http.MethodPost && r.FormValue("comment") == "proxcloud:isolation:p1" {
				accepts.Add(1)
			}
			write([]pve.FirewallRule{})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOpenVolumeCopyDoesNotBlockVerifiedNetworkSync(t *testing.T) {
	ctx := t.Context()
	db := sweepPG(t)
	repo := cloud.NewRepo(db)
	var accepts atomic.Int32
	c := networkPVE(t, true, &accepts)
	now := time.Now().UTC()
	ps := &pve.Service{C: c, ServiceID: "s", PoolPrefix: "pc-", HolderOperations: copyingVolume{op: pve.HolderOperation{
		ID: "operation-1", UPID: copyTask, CreatedAt: now.Add(-4 * time.Hour),
	}}}
	var logs bytes.Buffer
	job := New(nil, nil, repo, slog.New(slog.NewTextHandler(&logs, nil))).WithNow(func() time.Time { return now }).
		WithSDNLock(lock.New(db)).WithProxmoxFactory(func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil })
	es := &externalservice.ExternalService{ID: "s", Config: map[string]any{"provider": "proxmox", "importStorage": "imp", "network": map[string]any{"cidrPool": "192.0.2.0/24"}}}
	job.syncProxmoxService(withInventoryFailures(ctx), &project.Project{ID: "p1"}, es)
	rows, err := repo.FindByServiceProjectAndType(ctx, "s", "p1", cloud.TypeNetwork)
	if err != nil || len(rows) != 1 || accepts.Load() == 0 || !strings.Contains(logs.String(), "alert=pve_holder_operation_stale") {
		t.Fatalf("network rows %d, isolation rules %d, err %v; logs: %s", len(rows), accepts.Load(), err, logs.String())
	}
	// The sync looks for files that image imports left, and this site cannot list its stores.
	if !strings.Contains(logs.String(), "remove the files of image imports") {
		t.Fatalf("the sync did not look for the files of cut imports: %s", logs.String())
	}
}

// One project on two Proxmox services: the first one's unproved VM inventory, during a copy, holds nothing back on the
// second, whose networks are synced and isolation rules repaired.
func TestVolumeCopyOnOneServiceDoesNotHoldAnother(t *testing.T) {
	ctx := withInventoryFailures(t.Context())
	db := sweepPG(t)
	repo := cloud.NewRepo(db)
	var acceptsA, acceptsB atomic.Int32
	now := time.Now().UTC()
	services := map[string]*pve.Service{
		"a": {C: networkPVE(t, true, &acceptsA), ServiceID: "a", PoolPrefix: "pc-", HolderOperations: copyingVolume{op: pve.HolderOperation{
			ID: "operation-1", UPID: copyTask, CreatedAt: now,
		}}},
		"b": {C: networkPVE(t, false, &acceptsB), ServiceID: "b", PoolPrefix: "pc-"},
	}
	esCache := map[string]*externalservice.ExternalService{}
	for id := range services {
		esCache[id] = &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud,
			Config: map[string]any{"provider": "proxmox", "network": map[string]any{"cidrPool": "192.0.2.0/24"}}}
	}
	var logs bytes.Buffer
	job := New(nil, nil, repo, slog.New(slog.NewTextHandler(&logs, nil))).WithNow(func() time.Time { return now }).
		WithSDNLock(lock.New(db)).WithProxmoxFactory(func(es *externalservice.ExternalService) (*pve.Service, error) { return services[es.ID], nil })
	job.syncProject(ctx, &project.Project{ID: "p1", Services: []any{map[string]any{"serviceId": "a"}, map[string]any{"serviceId": "b"}}}, esCache)
	rows, err := repo.FindByServiceProjectAndType(ctx, "b", "p1", cloud.TypeNetwork)
	if err != nil || len(rows) != 1 || acceptsB.Load() == 0 {
		t.Fatalf("second service: network rows %d, isolation rules %d, err %v; logs: %s", len(rows), acceptsB.Load(), err, logs.String())
	}
	if !inventoryFailed(ctx, "a", "") || !inventoryFailed(ctx, "", "p1") || inventoryFailed(ctx, "b", "") {
		t.Fatalf("the first service's failure is not recorded for the run; logs: %s", logs.String())
	}
}
