//go:build integration

package integration

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A node group edit on the real flavor catalog, whose Get returns a retired row and nil for a deleted one, and whose
// pveFlavorOf answers a 400 for both. A fake that returned nil for "retired" is how this broke while tested.
func TestNodeGroupEditWithARetiredFlavor(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	flavors := pveflavor.New(db)
	for _, f := range []*pveflavor.Flavor{
		{Slug: "old", VCPUs: 2, RAMMb: 2048, DiskGb: 20, Active: false},
		{Slug: "new", VCPUs: 2, RAMMb: 2048, DiskGb: 20, Active: true},
	} {
		if err := flavors.Save(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	rows := cloud.NewRepo(db)
	h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, rows, externalservice.NewService(externalservice.NewRepo(db), nil), nil, nil, "")
	h.SetPVEFlavors(flavors)
	compute := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox"}}
	d := kamaji.ClusterDefaults{RootVolumeGiB: 30}
	// The quota counts an edit from the cluster's worker rows: p1 runs two workers, p2 the three of the last case.
	pid := "p1"
	seedWorkers(t, rows, "p1", "pc-c-1-w", 100, 2, 30)
	seedWorkers(t, rows, "p2", "pc-c-1-w", 200, 3, 100)

	row := func(groups ...map[string]any) *cloud.CloudResource {
		raw := make([]any, len(groups))
		for i, g := range groups {
			raw[i] = g
		}
		return &cloud.CloudResource{ExternalID: "pc-c-1", Data: map[string]any{"cluster": map[string]any{"node_groups": raw}}}
	}
	running := func(name, flavor string, count float64) map[string]any {
		return map[string]any{"name": name, "flavor_id": flavor, "count": count, "root_volume_gib": float64(30)}
	}
	edit := func(quota map[string]any, cr *cloud.CloudResource, groups ...kamaji.NodeGroup) error {
		return h.KamajiCheckNodeGroups(ctx, &project.Project{ID: pid, Quota: quota}, compute, d, cr, groups)
	}
	want4xx := func(what string, err error, status int) {
		t.Helper()
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != status {
			t.Errorf("%s: %v, want %d", what, err, status)
		}
	}
	noRoom := map[string]any{"servers": 0}

	if err := edit(nil, row(running("w", "old", 2)), kamaji.NodeGroup{Name: "w", FlavorID: "new", Count: 2}); err != nil {
		t.Errorf("move off a retired flavor: %v", err)
	}
	if err := edit(noRoom, row(running("w", "old", 2)), kamaji.NodeGroup{Name: "w", FlavorID: "new", Count: 2}); err != nil {
		t.Errorf("a move at the limit asks for nothing, the retired flavor still has its size: %v", err)
	}
	if err := edit(nil, row(running("a", "old", 1), running("b", "old", 1)),
		kamaji.NodeGroup{Name: "a", FlavorID: "new", Count: 1}, kamaji.NodeGroup{Name: "b", FlavorID: "old", Count: 3}); err != nil {
		t.Errorf("one group moves, another stays on the retired flavor and scales: %v", err)
	}
	want4xx("a new group on a retired flavor", edit(nil, row(running("w", "old", 1)),
		kamaji.NodeGroup{Name: "w", FlavorID: "old", Count: 1}, kamaji.NodeGroup{Name: "other", FlavorID: "old", Count: 1}), http.StatusBadRequest)
	want4xx("a group moving onto a retired flavor", edit(nil, row(running("w", "new", 1)), kamaji.NodeGroup{Name: "w", FlavorID: "old", Count: 1}), http.StatusBadRequest)
	want4xx("over the quota", edit(noRoom, row(running("w", "new", 1)), kamaji.NodeGroup{Name: "w", FlavorID: "new", Count: 2}), http.StatusConflict)

	// Deleted, not retired: the move still works, and counts the old workers as nothing.
	if err := flavors.Delete(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	if err := edit(nil, row(running("w", "old", 2)), kamaji.NodeGroup{Name: "w", FlavorID: "new", Count: 2}); err != nil {
		t.Errorf("move off a deleted flavor: %v", err)
	}
	want4xx("a move off a deleted flavor needs room", edit(noRoom, row(running("w", "old", 2)), kamaji.NodeGroup{Name: "w", FlavorID: "new", Count: 2}), http.StatusConflict)
	err := edit(nil, row(running("w", "old", 2)), kamaji.NodeGroup{Name: "w", FlavorID: "old", Count: 3})
	want4xx("staying on a deleted flavor", err, http.StatusBadRequest)
	if err != nil && !strings.Contains(err.Error(), "flavor") {
		t.Errorf("the refusal should name the flavor: %v", err)
	}

	// The reported 409: 3 x 100 GiB down to 2 x 100, with no disk left.
	pid = "p2"
	big := map[string]any{"name": "w", "flavor_id": "new", "count": float64(3), "root_volume_gib": float64(100)}
	if err := edit(map[string]any{"diskGb": 0}, row(big), kamaji.NodeGroup{Name: "w", FlavorID: "new", Count: 2, RootVolumeGiB: 100}); err != nil {
		t.Errorf("scale down a 100 GiB group: %v", err)
	}
}

// seedWorkers stores n workers of a cluster as the provider sync does: a SERVER row named after the cluster's id, and
// its root disk as a VOLUME row of its own, tied to the server by vmid. The quota's usage reads these rows. A worker is
// a clone Cluster API made: its identity is the creation time it shares with its node template, not a stamp.
func seedWorkers(t *testing.T, rows *cloud.Repo, projectID, namePrefix string, firstVMID, n, rootGiB int) {
	t.Helper()
	seedServers(t, rows, projectID, namePrefix, "m-1793988485", firstVMID, n, rootGiB)
}

// seedServers is seedWorkers for any server: identity is "c-<unix>" on one the portal created.
func seedServers(t *testing.T, rows *cloud.Repo, projectID, namePrefix, identity string, firstVMID, n, rootGiB int) {
	t.Helper()
	for i := range n {
		vmid := firstVMID + i
		name := fmt.Sprintf("%s-n1-%d", namePrefix, i)
		for _, cr := range []*cloud.CloudResource{
			{Type: cloud.TypeServer, ExternalID: strconv.Itoa(vmid), Data: map[string]any{"identity": identity, "server": map[string]any{
				"name": name, "status": "ACTIVE", "flavor": map[string]any{"vcpus": 2, "ram": 2048}}}},
			{Type: cloud.TypeVolume, ExternalID: fmt.Sprintf("local:vm-%d-disk-0", vmid), Data: map[string]any{"volume": map[string]any{
				"name": name + "-scsi0", "size": rootGiB, "bootable": true, "vmid": vmid, "identity": identity}}},
		} {
			cr.ProjectID, cr.ServiceID = projectID, "svc"
			if _, err := rows.Insert(context.Background(), cr); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A node group edit asks for the new groups less the workers the cluster holds, and that must be the workers the usage
// counts: its SERVER rows and their root disks. The row's `replicas` is the Machines that exist, which is more than
// the rows right after a scale-down (the row is up to 15 minutes old) and right after a scale-up (the Machines exist,
// their VMs not yet): subtracting it let the next edit pass the project's quota (#667).
func TestNodeGroupEditQuotaCountsFromTheWorkerRows(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	flavors := pveflavor.New(db)
	if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "f", VCPUs: 2, RAMMb: 2048, DiskGb: 20, Active: true}); err != nil {
		t.Fatal(err)
	}
	rows := cloud.NewRepo(db)
	h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, rows, externalservice.NewService(externalservice.NewRepo(db), nil), nil, nil, "")
	h.SetPVEFlavors(flavors)
	compute := &externalservice.ExternalService{ID: "svc", Config: map[string]any{"provider": "proxmox"}}
	d := kamaji.ClusterDefaults{RootVolumeGiB: 30}

	// The cluster's row: one group "w" on flavor f with 30 GiB roots, as the sync last saw it.
	cluster := func(count, replicas int) *cloud.CloudResource {
		return &cloud.CloudResource{ExternalID: "pc-c-1", Data: map[string]any{"cluster": map[string]any{"node_groups": []any{map[string]any{
			"name": "w", "flavor_id": "f", "count": float64(count), "replicas": float64(replicas), "root_volume_gib": float64(30)}}}}}
	}
	// One worker, and four servers named like workers whose rows have no stamp.
	namedAlike := func(p string) {
		seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
		seedWorkers(t, rows, p, "pc-c-1-mine", 300, 4, 30)
	}
	for _, c := range []struct {
		name      string
		seed      func(projectID string)
		row       *cloud.CloudResource
		quota     map[string]any
		to        int
		wantLimit string // the key the refusal names; "" = the edit passes
	}{
		{name: "the row still says 5 after a scale-down to 1 (5 Machines seen, 1 worker row): 1 + 8 more is over 5 servers",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30) },
			row:  cluster(5, 5), quota: map[string]any{"servers": 5}, to: 9, wantLimit: "servers"},
		{name: "a fresh row after a scale-up to 5 (5 Machines exist, 1 VM has its row): the same, no refresh can hide it",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30) },
			row:  cluster(5, 5), quota: map[string]any{"vcpus": 10}, to: 9, wantLimit: "vcpus"},
		{name: "the root disks count from their VOLUME rows: 30 GiB in use, 9 x 30 asked, limit 150",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30) },
			row:  cluster(5, 5), quota: map[string]any{"diskGb": 150}, to: 9, wantLimit: "diskGb"},
		{name: "an edit that changes nothing passes at the limit",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 5, 30) },
			row:  cluster(5, 5), quota: map[string]any{"servers": 5, "vcpus": 10, "ramMb": 10240, "diskGb": 150}, to: 5},
		{name: "a scale-down passes over the limit",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 5, 30) },
			row:  cluster(5, 5), quota: map[string]any{"servers": 2, "diskGb": 10}, to: 3},
		{name: "one more than the limit is refused",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 5, 30) },
			row:  cluster(5, 5), quota: map[string]any{"servers": 5}, to: 6, wantLimit: "servers"},
		{name: "another cluster's workers are not this cluster's: 1 + 3 in use, 1 more fits in 5",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedWorkers(t, rows, p, "pc-c-2-w", 200, 3, 30)
			},
			row: cluster(1, 1), quota: map[string]any{"servers": 5}, to: 2},
		{name: "and 2 more do not",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedWorkers(t, rows, p, "pc-c-2-w", 200, 3, 30)
			},
			row: cluster(1, 1), quota: map[string]any{"servers": 5}, to: 3, wantLimit: "servers"},
		// A tenant may name a server after a cluster's id. One the portal created carries its creation stamp and is no
		// worker: with the row still at 5 after a scale-down to 1, four of them must not stand in for the four workers
		// that are gone (9 servers at a limit of 5).
		{name: "a tenant's servers named like workers are no workers: stale row of 5, 1 worker + 4 such servers, 4 more workers asked",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedServers(t, rows, p, "pc-c-1-mine", "c-1793990000", 300, 4, 30)
			},
			row: cluster(5, 5), quota: map[string]any{"servers": 5}, to: 5, wantLimit: "servers"},
		{name: "and their root disks are not the cluster's: 5 x 30 GiB in use, 4 x 30 more asked, limit 150",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedServers(t, rows, p, "pc-c-1-mine", "c-1793990000", 300, 4, 30)
			},
			row: cluster(5, 5), quota: map[string]any{"diskGb": 150}, to: 5, wantLimit: "diskGb"},
		{name: "with such servers an edit that changes nothing still passes at the limit",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 3, 30)
				seedServers(t, rows, p, "pc-c-1-mine", "c-1793990000", 300, 2, 30)
			},
			row: cluster(3, 3), quota: map[string]any{"servers": 5, "vcpus": 10, "ramMb": 10240, "diskGb": 150}, to: 3},
		// A server with no stamp on its row cannot be told from a worker. The difference from the row's replicas stays
		// the least an edit asks for, so with a fresh row it makes no room.
		{name: "servers with no stamp named like workers make no room while the row is fresh: 1 worker + 4 servers, 4 more workers asked",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedWorkers(t, rows, p, "pc-c-1-mine", 300, 4, 30)
			},
			row: cluster(1, 1), quota: map[string]any{"servers": 5}, to: 5, wantLimit: "servers"},
		// While a scale-up is cloning, the workers with no row yet are asked for again: a scale-down to more workers than
		// have a row is counted as its final total, and is refused when that is over the limit.
		{name: "a scale-down while a scale-up is cloning counts its final total: 1 worker row + 2 other servers, 5 to 4 is 7",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedServers(t, rows, p, "web", "c-1793990000", 300, 2, 30)
			},
			row: cluster(5, 5), quota: map[string]any{"servers": 5}, to: 4, wantLimit: "servers"},
		{name: "and 5 to 3 fits: 3 in use, 2 more",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedServers(t, rows, p, "web", "c-1793990000", 300, 2, 30)
			},
			row: cluster(5, 5), quota: map[string]any{"servers": 5}, to: 3},
		// Each row below holds one part of the check that the rows above pass without.
		{name: "memory counts from the worker rows too: stale row of 5, 1 worker row, 2048 MiB in use, 8 x 2048 more asked, limit 10240",
			seed: func(p string) { seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30) },
			row:  cluster(5, 5), quota: map[string]any{"ramMb": 10240}, to: 9, wantLimit: "ramMb"},
		{name: "the row's replicas stay the least an edit asks for in vcpus: fresh row of 1, 1 worker + 4 servers with no stamp, 4 more workers asked",
			seed: namedAlike,
			row:  cluster(1, 1), quota: map[string]any{"vcpus": 10}, to: 5, wantLimit: "vcpus"},
		{name: "and in memory",
			seed: namedAlike,
			row:  cluster(1, 1), quota: map[string]any{"ramMb": 10240}, to: 5, wantLimit: "ramMb"},
		{name: "and in disk",
			seed: namedAlike,
			row:  cluster(1, 1), quota: map[string]any{"diskGb": 150}, to: 5, wantLimit: "diskGb"},
		{name: "only a worker's root disk is the cluster's: stale row of 5, 1 worker with a 30 and a 120 GiB disk, 4 x 30 more asked, limit 150",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				if _, err := rows.Insert(ctx, &cloud.CloudResource{ProjectID: p, ServiceID: "svc", Type: cloud.TypeVolume, ExternalID: "local:vm-100-disk-1",
					Data: map[string]any{"volume": map[string]any{"name": "data", "size": 120, "bootable": false, "vmid": 100}}}); err != nil {
					t.Fatal(err)
				}
			},
			row: cluster(5, 5), quota: map[string]any{"diskGb": 150}, to: 5, wantLimit: "diskGb"},
		{name: "a cluster whose id starts alike is another cluster: stale row of 4, 1 worker + 3 of pc-c-10, 3 more workers asked, limit 5",
			seed: func(p string) {
				seedWorkers(t, rows, p, "pc-c-1-w", 100, 1, 30)
				seedWorkers(t, rows, p, "pc-c-10-w", 200, 3, 30)
			},
			row: cluster(4, 4), quota: map[string]any{"servers": 5}, to: 4, wantLimit: "servers"},
	} {
		t.Run(c.name, func(t *testing.T) {
			projectID := fmt.Sprintf("p-%x", md5.Sum([]byte(c.name)))
			c.seed(projectID)
			err := h.KamajiCheckNodeGroups(ctx, &project.Project{ID: projectID, Quota: c.quota}, compute, d, c.row,
				[]kamaji.NodeGroup{{Name: "w", FlavorID: "f", Count: c.to}})
			if c.wantLimit == "" {
				if err != nil {
					t.Errorf("the edit to %d workers was refused: %v", c.to, err)
				}
				return
			}
			var he *httpx.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusConflict || !strings.Contains(he.Error(), "Quota exceeded for "+c.wantLimit) {
				t.Errorf("the edit to %d workers answered %v, want 409 Quota exceeded for %s", c.to, err, c.wantLimit)
			}
		})
	}
}
