//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func gatewayClient(url string) func(context.Context, string) (*pve.Client, error) {
	return func(context.Context, string) (*pve.Client, error) {
		return pve.New(pve.Config{APIURL: url, TokenID: "csi@pve!gateway", Secret: "x"})
	}
}

func portalClient(url string) func(context.Context, string) (*pve.Client, error) {
	return func(context.Context, string) (*pve.Client, error) {
		return pve.New(pve.Config{APIURL: url, TokenID: fakePortalToken, Secret: "x"})
	}
}

func fileVol(name, state string, at time.Time) *csigw.Volume {
	return &csigw.Volume{ID: csigw.VolumeID("svc", "nfs", name), ClusterID: "c1", ProjectID: "p1", ComputeServiceID: "svc",
		Storage: "nfs", Node: "pve1", VolID: "nfs:" + name, SizeBytes: 1 << 30, State: state, CreatedAt: &at}
}

// A create whose PVE answer and confirm read were both lost leaves a creating row (createFailed) while its disk exists.
// Past the grace the reconciler makes it ready and bills it, also on a file store, where PVE lists the disk under
// "<vmid>/" and the row takes that volid. A creating row inside the grace is its create's, and is left alone.
func TestCSIGatewayCreatingWithDiskSettles(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	st := csigw.NewStore(db)
	repo := cloud.NewRepo(db)
	now := time.Now().UTC()
	old := now.Add(-time.Hour)
	for _, v := range []*csigw.Volume{
		csiVol("c1", "p1", "vm-9999-pvc-orphan", csigw.StateCreating, 1<<30, old),
		fileVol("vm-9999-pvc-f.raw", csigw.StateCreating, old),
		csiVol("c1", "p1", "vm-9999-pvc-young", csigw.StateCreating, 1<<30, now),
	} {
		if err := st.InsertVolume(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeStore{disks: map[string]int64{"local-zfs:vm-9999-pvc-orphan": 1 << 30, "nfs:9999/vm-9999-pvc-f.raw": 2 << 30,
		"local-zfs:vm-9999-pvc-young": 1 << 30}}
	srv := fs.server()
	defer srv.Close()
	rows := &csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", Region: "r", GW: gatewayClient(srv.URL)}
	for i := 0; i < 2; i++ {
		if _, err := providers.Reconcile(ctx, rows, repo, "svc", now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if v, _ := st.Volume(ctx, csigw.VolumeID("svc", "local-zfs", "vm-9999-pvc-orphan")); v == nil || v.State != csigw.StateReady {
		t.Errorf("creating row an hour old with its disk on PVE: %+v, want ready", v)
	}
	if v, _ := st.Volume(ctx, csigw.VolumeID("svc", "nfs", "vm-9999-pvc-f.raw")); v == nil || v.State != csigw.StateReady ||
		v.VolID != "nfs:9999/vm-9999-pvc-f.raw" || v.SizeBytes != 2<<30 {
		t.Errorf("file store row: %+v, want ready with PVE's volid and size", v)
	}
	if v, _ := st.Volume(ctx, csigw.VolumeID("svc", "local-zfs", "vm-9999-pvc-young")); v == nil || v.State != csigw.StateCreating {
		t.Errorf("creating row inside the grace: %+v, want creating", v)
	}
	cached, _ := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
	if len(cached) != 2 {
		t.Errorf("billed rows %d, want 2", len(cached))
	}
}

// On a file store a creating row holds "<s>:<name>" and PVE lists "<s>:9999/<name>": the release must find and delete
// that disk, not close the row and leave it on the store with no owner.
func TestCSIGatewayReleaseFileStoreCreating(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	v := fileVol("vm-9999-pvc-f.raw", csigw.StateCreating, time.Now().UTC().Add(-time.Hour))
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{disks: map[string]int64{"nfs:9999/vm-9999-pvc-f.raw": 1 << 30}}
	srv := fs.server()
	defer srv.Close()
	if err := st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if _, left := fs.disks["nfs:9999/vm-9999-pvc-f.raw"]; left {
		t.Errorf("release closed the row but the disk stays on the store: deletes %v", fs.deletes)
	}
	if got, _ := st.Volume(ctx, v.ID); got == nil || got.State != csigw.StateDeleted {
		t.Errorf("row after the release: %+v, want deleted", got)
	}
}

// A disk counts as gone only on proof: one empty or unusable answer closes no row and ends no charge, and a release
// neither forgets the disk nor asks the blind node to delete it. Where the store is readable and lists no disk, the row
// closes as before.
func TestCSIGatewayAbsenceNeedsProof(t *testing.T) {
	old := time.Now().UTC().Add(-time.Hour)
	for _, c := range []struct {
		name    string
		down    map[string]string
		offline map[string]bool
		nodes   string
		members string
		noRight bool   // the gateway's token lost its right with the store
		defs    string // the stores that Proxmox has
		noDisk  bool
		closed  bool // the sync closes the row, and a release without a sync does too
		held    bool // the release cannot tell and comes back
	}{
		{name: "the row's node lists nothing, another lists the disk", down: map[string]string{"pve1/nfs": "empty"}},
		{name: "inactive on the row's node, another lists the disk", down: map[string]string{"pve1/nfs": "inactive"}},
		{name: "the row's node is offline, another lists the disk", offline: map[string]bool{"pve1": true}},
		{name: "inactive on the row's node, no list has it", down: map[string]string{"pve1/nfs": "inactive"}, noDisk: true, held: true},
		{name: "inactive on every node", down: map[string]string{"pve1/nfs": "inactive", "pve2/nfs": "inactive"}, held: true},
		{name: "the other node cannot be read", down: map[string]string{"pve1/nfs": "empty", "pve2/nfs": "error"}, held: true},
		{name: "no node is online", offline: map[string]bool{"pve1": true, "pve2": true}, held: true},
		{name: "no list of the nodes", down: map[string]string{"pve1/nfs": "empty"}, nodes: `null`, held: true},
		{name: "an empty list of the nodes", down: map[string]string{"pve1/nfs": "empty"}, nodes: `[]`, held: true},
		{name: "a list of the nodes without the one that answered", down: map[string]string{"pve1/nfs": "empty"}, nodes: `[{"node":"pve2","status":"offline"}]`, held: true},
		{name: "a node of unknown status lists the disk", down: map[string]string{"pve1/nfs": "empty"}, nodes: `[{"node":"pve1","status":"online"},{"node":"pve2","status":"unknown"}]`},
		{name: "a node of unknown status cannot be read", down: map[string]string{"pve1/nfs": "empty", "pve2/nfs": "error"}, nodes: `[{"node":"pve1","status":"online"},{"node":"pve2","status":"unknown"}]`, held: true},
		{name: "the row's node is of unknown status and cannot be read", down: map[string]string{"pve1/nfs": "error"}, nodes: `[{"node":"pve1","status":"unknown"},{"node":"pve2","status":"online"}]`, noDisk: true, held: true},
		{name: "the other node gives no list of its stores", down: map[string]string{"pve1/nfs": "empty", "pve2/nfs": "null"}, held: true},
		{name: "the row's node gives no list of its stores", down: map[string]string{"pve1/nfs": "null"}, noDisk: true, held: true},
		{name: "every node says gone", noDisk: true, closed: true},
		{name: "the store is for the row's node alone", down: map[string]string{"pve2/nfs": "absent"}, noDisk: true, closed: true},
		{name: "the row's node is offline and the other says gone", offline: map[string]bool{"pve1": true}, noDisk: true, closed: true},
		{name: "the row's node has the store no more and the other says gone", down: map[string]string{"pve1/nfs": "absent"}, noDisk: true, closed: true},
		{name: "the node left the provider", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "absent"}, nodes: `[{"node":"pve2","status":"online"}]`, members: statusWithoutPVE1, noDisk: true, closed: true},
		{name: "the node left the provider and the other says gone", down: map[string]string{"pve1/nfs": "error"}, nodes: `[{"node":"pve2","status":"online"}]`, members: statusWithoutPVE1, noDisk: true, closed: true},
		// A node that is not connected to its cluster lists itself alone.
		{name: "only the node that answers is listed", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "absent"}, nodes: `[{"node":"pve2","status":"online"}]`, members: statusAlone, held: true},
		{name: "only the node that answers is listed, and its list is empty", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "empty"}, nodes: `[{"node":"pve2","status":"online"}]`, members: statusAlone, held: true},
		{name: "the node is not listed, and there is no quorum", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "absent"}, nodes: `[{"node":"pve2","status":"online"}]`, members: strings.Replace(statusWithoutPVE1, `"quorate":1`, `"quorate":0`, 1), held: true},
		{name: "the node is not listed, and still a member", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "absent"}, nodes: `[{"node":"pve2","status":"online"}]`, held: true},
		{name: "the node is not listed, and the cluster gives no status", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "absent"}, nodes: `[{"node":"pve2","status":"online"}]`, members: `null`, held: true},
		{name: "the node left the provider, another one is offline", down: map[string]string{"pve1/nfs": "error"}, offline: map[string]bool{"pve2": true}, nodes: `[{"node":"pve2","status":"offline"}]`, noDisk: true, held: true},
		{name: "the store left the provider", down: map[string]string{"pve1/nfs": "absent", "pve2/nfs": "absent"}, defs: `[{"storage":"local-zfs"}]`, noDisk: true, closed: true},
		{name: "the store left the provider, and the token's right with it", noRight: true, defs: `[{"storage":"local-zfs"}]`, noDisk: true, closed: true},
		{name: "no node offers the store for now", down: map[string]string{"pve1/nfs": "absent", "pve2/nfs": "absent"}, held: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			st, repo := csigw.NewStore(db), cloud.NewRepo(db)
			v := fileVol("vm-9999-pvc-f.raw", csigw.StateReady, old)
			v.VolID = "nfs:9999/vm-9999-pvc-f.raw"
			if err := st.InsertVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
			fs := &fakeStore{disks: map[string]int64{}, down: c.down, offline: c.offline, nodes: c.nodes, members: c.members, noRight: c.noRight, defs: c.defs}
			if !c.noDisk {
				fs.disks[v.VolID] = 1 << 30
			}
			srv := fs.server()
			defer srv.Close()
			rows := &csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", Region: "r", GW: gatewayClient(srv.URL), Portal: portalClient(srv.URL)}
			if _, err := providers.Reconcile(ctx, rows, repo, "svc", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			state, billed := csigw.StateReady, 1
			if c.closed {
				state, billed = csigw.StateDeleted, 0
			}
			if got, _ := st.Volume(ctx, v.ID); got == nil || got.State != state {
				t.Errorf("row after the sync: %+v, want %s", got, state)
			}
			if cached, _ := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume); len(cached) != billed {
				t.Errorf("billed rows %d, want %d", len(cached), billed)
			}
			if c.closed {
				if err := st.UpdateVolume(ctx, v.ID, pgdoc.M{"state": csigw.StateReady, "deletedAt": nil}); err != nil {
					t.Fatal(err)
				}
			}
			err := st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL))
			got, _ := st.Volume(ctx, v.ID)
			if c.held && (err == nil || got.State != csigw.StateReady || len(fs.deletes) != 0) {
				t.Errorf("release without proof: %v, row %s, deletes %v", err, got.State, fs.deletes)
			}
			if !c.held && (err != nil || got.State != csigw.StateDeleted || len(fs.disks) != 0) {
				t.Errorf("release: %v, row %s, disks left %v", err, got.State, fs.disks)
			}
		})
	}
}

// The node of a cluster's local volumes is taken out of Proxmox for good. Another node has a local store of the same name,
// which says nothing of these disks. While only the list of the nodes lacks it, nothing changes. Once the cluster's status shows
// that it was removed, the volumes end with the next sync, whatever they were doing, and a create that was never confirmed
// frees its name. A create that may still run holds the release. When the node comes back with its disks, the rows
// open again.
func TestCSIGatewayLocalVolumesOfARemovedNode(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", Storages: []string{"local-zfs"}, ControllerVMID: 9999}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-time.Hour)
	ids := map[string]string{}
	for _, state := range []string{csigw.StateReady, csigw.StateDeleting, csigw.StateCreating} {
		v := csiVol("c1", "p1", "vm-9999-pvc-"+state, state, 1<<30, old)
		ids[state] = v.ID
		if err := st.InsertVolume(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	young := csiVol("c2", "p1", "vm-9999-pvc-young", csigw.StateCreating, 1<<30, time.Now().UTC())
	if err := st.InsertVolume(ctx, young); err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{disks: map[string]int64{}, down: map[string]string{"pve1/local-zfs": "error"}, nodes: `[{"node":"pve2","status":"online"}]`, members: statusAlone}
	srv := fs.server()
	defer srv.Close()
	now := time.Now().UTC()
	list := func() int {
		t.Helper()
		rows, err := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gatewayClient(srv.URL), Portal: portalClient(srv.URL), Now: func() time.Time { return now }}).List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if n := list(); n != 2 {
		t.Errorf("the node is only missing from the list: %d volumes bill, want 2", n)
	}
	for state, id := range ids {
		if v, _ := st.Volume(ctx, id); v == nil || v.State != state {
			t.Errorf("the node is only missing from the list, and the %s row turned %+v", state, v)
		}
	}
	fs.mu.Lock()
	fs.members = statusWithoutPVE1
	fs.mu.Unlock()
	if n := list(); n != 0 {
		t.Errorf("%d volumes still bill", n)
	}
	for _, state := range []string{csigw.StateReady, csigw.StateDeleting} {
		if v, _ := st.Volume(ctx, ids[state]); v == nil || v.State != csigw.StateDeleted || v.DeletedAt == nil {
			t.Errorf("the %s row: %+v, want deleted", state, v)
		}
	}
	if v, _ := st.Volume(ctx, ids[csigw.StateCreating]); v != nil {
		t.Errorf("the create that was never confirmed keeps its name: %+v", v)
	}
	if err := st.ReleaseCluster(ctx, "c2", gatewayClient(srv.URL), portalClient(srv.URL)); err == nil {
		t.Error("a create that may still run does not hold the release")
	}

	fs.mu.Lock()
	fs.down, fs.nodes, fs.members, fs.disks = nil, "", "", map[string]int64{"local-zfs:vm-9999-pvc-ready": 1 << 30}
	fs.mu.Unlock()
	now = now.Add(time.Hour)
	if n := list(); n != 1 {
		t.Errorf("the node is back with a disk: %d volumes bill, want 1", n)
	}
}

// Proxmox takes a create, the answer is lost, and the disk shows up only after the gateway looked for it: the sync gives
// the disk to its row past the grace, and the provisioner's retry gets that disk without a second create.
func TestCSIGatewayLateDiskOfLostCreate(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	fs := &fakeStore{disks: map[string]int64{}}
	srv := fs.server()
	defer srv.Close()
	gw := gatewayClient(srv.URL)
	const disk = "vm-9999-pvc-33333333-3333-4333-8333-333333333333"
	create := csiCreate(t, st, srv.URL, "local-zfs")
	if w := create(disk); w.Code != 502 {
		t.Fatalf("lost answer: %d %s", w.Code, w.Body)
	}
	fs.disks["local-zfs:"+disk] = 1 << 30
	rows := &csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", Region: "r", GW: gw, Now: func() time.Time { return time.Now().UTC().Add(time.Hour) }}
	if billed, err := rows.List(ctx); err != nil || len(billed) != 1 {
		t.Fatalf("billed %v %v", billed, err)
	}
	if w := create(disk); w.Code != 200 || !strings.Contains(w.Body.String(), "local-zfs:"+disk) {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	if fs.creates != 1 {
		t.Errorf("Proxmox was asked to create %d times", fs.creates)
	}
}

// An earlier release closed the row of a live disk after one empty list. The next sync opens it again, so the disk can
// be attached, counts and bills, from now on and not twice. A row closed a moment ago, one whose disk is gone and one of
// a released cluster stay closed.
func TestCSIGatewayClosedRowOfLiveDiskReopens(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	st, repo := csigw.NewStore(db), cloud.NewRepo(db)
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	for _, id := range []string{"c1", "c2"} {
		if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: id, ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", Storages: []string{"local-zfs"}, ControllerVMID: 9999}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RevokeCredential(ctx, "c2"); err != nil {
		t.Fatal(err)
	}
	insert := func(cluster, name string, closed time.Time) string {
		v := csiVol(cluster, "p1", name, csigw.StateDeleted, 1<<30, old)
		v.DeletedAt = &closed
		if err := st.InsertVolume(ctx, v); err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	live := insert("c1", "vm-9999-pvc-live", now.Add(-time.Hour))
	closed := []string{insert("c1", "vm-9999-pvc-fresh", now.Add(-time.Minute)), insert("c1", "vm-9999-pvc-gone", now.Add(-time.Hour)),
		insert("c2", "vm-9999-pvc-released", now.Add(-time.Hour))}
	fs := &fakeStore{disks: map[string]int64{"local-zfs:vm-9999-pvc-live": 2 << 30, "local-zfs:vm-9999-pvc-fresh": 1 << 30,
		"local-zfs:vm-9999-pvc-released": 1 << 30}}
	srv := fs.server()
	defer srv.Close()
	rows := &csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", Region: "r", GW: gatewayClient(srv.URL), Now: func() time.Time { return now }}
	for i := range 2 {
		if _, err := providers.Reconcile(ctx, rows, repo, "svc", now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if v, _ := st.Volume(ctx, live); v.State != csigw.StateReady || v.DeletedAt != nil || v.SizeBytes != 2<<30 || v.CreatedAt.Before(now.Add(-time.Second)) {
		t.Errorf("the live disk's row: %+v, want ready, its real size, billed from now", v)
	}
	for _, id := range closed {
		if v, _ := st.Volume(ctx, id); v.State != csigw.StateDeleted {
			t.Errorf("%s came back: %s", id, v.State)
		}
	}
	cached, _ := repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
	if len(cached) != 1 || cached[0].ExternalID != "local-zfs:vm-9999-pvc-live" || cached[0].CreatedAt == nil || cached[0].CreatedAt.Before(now.Add(-time.Second)) {
		t.Errorf("billed rows %+v", cached)
	}
}

// A registered cluster's delete is held by a task that runs, and by no other: one that ended without a poll is finished
// with its result, also past its hour, and so is one whose log Proxmox no longer has.
func TestCSIGatewaySettleTasks(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", ControllerVMID: 9999}); err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{disks: map[string]int64{}, task: "running"}
	srv := fs.server()
	defer srv.Close()
	v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateDeleting, 1<<30, time.Now().UTC())
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	put := func(n, kind, volume string) {
		if err := st.PutTask(ctx, &csigw.Task{ID: "UPID:pve1:" + n + ":", ClusterID: "c1", Kind: kind, VolumeID: volume, ExpiresAt: time.Now().UTC().Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	drained := func() error {
		if err := st.SettleTasks(ctx, "c1", "svc", gatewayClient(srv.URL)); err != nil {
			t.Fatal(err)
		}
		return st.CheckClusterDrained(ctx, "c1", "p1", "svc", "pc-p1", true)
	}
	put("1", "delete", v.ID)
	if drained() == nil {
		t.Fatal("a running task does not hold the delete")
	}
	fs.task = ""
	if err := drained(); err != nil {
		t.Fatalf("a delete that ended without a poll: %v", err)
	}
	for _, answer := range []string{"", "gone"} {
		put("2"+answer, "attach", "")
		fs.task = answer
		if err := drained(); err != nil {
			t.Fatalf("an attach that ended without a poll (%q): %v", answer, err)
		}
	}
}

// Nobody can ask about a task of a node that left the Proxmox cluster. Once its hour is over it holds the delete no more,
// and its result changes no volume. While the node is listed, offline or not, or no list of the nodes names any, it holds.
func TestCSIGatewayTaskOfARemovedNode(t *testing.T) {
	const left, offline = `[{"node":"pve1","status":"online"}]`, `[{"node":"pve1","status":"online"},{"node":"pve2","status":"offline"}]`
	for _, c := range []struct {
		name, nodes string
		expires     time.Duration
		done        bool
	}{
		{name: "the node left", nodes: left, expires: -time.Minute, done: true},
		{name: "the node left a moment ago", nodes: left, expires: time.Minute},
		{name: "the node is offline", nodes: offline, expires: -time.Minute},
		{name: "an empty list of the nodes", nodes: `[]`, expires: -time.Minute},
		{name: "no list of the nodes", nodes: `null`, expires: -time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := csigw.NewStore(freshPG(t))
			if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", ControllerVMID: 9999}); err != nil {
				t.Fatal(err)
			}
			v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateReady, 1<<30, time.Now().UTC())
			if err := st.InsertVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
			const upid = "UPID:pve2:1:"
			for _, task := range []csigw.Task{{ID: upid, ClusterID: "c1", Kind: "resize", VolumeID: v.ID, SizeBytes: 3 << 30, ExpiresAt: time.Now().UTC().Add(c.expires)},
				{ID: "UPID:pve1:2:", ClusterID: "c1", Kind: "attach", Done: true, ExpiresAt: time.Now().UTC().Add(time.Hour)}} {
				if err := st.PutTask(ctx, &task); err != nil {
					t.Fatal(err)
				}
			}
			srv := (&fakeStore{disks: map[string]int64{}, nodes: c.nodes, task: "error"}).server()
			defer srv.Close()
			if err := st.SettleTasks(ctx, "c1", "svc", gatewayClient(srv.URL), portalClient(srv.URL)); (err == nil) != c.done {
				t.Errorf("settle: %v", err)
			}
			if task, _ := st.Task(ctx, upid); task == nil || task.Done != c.done {
				t.Errorf("task %+v, want done %v", task, c.done)
			}
			if got, _ := st.Volume(ctx, v.ID); got.SizeBytes != 1<<30 || got.State != csigw.StateReady {
				t.Errorf("a task of unknown result changed the volume: %+v", got)
			}
		})
	}
}

// csiCreate asks the gateway for a disk of 1 GiB on pve1, as cluster c1's provisioner does.
func csiCreate(t *testing.T, st *csigw.Store, url, store string) func(disk string) *httptest.ResponseRecorder {
	t.Helper()
	token, secret, err := st.MintCredential(context.Background(), csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", Storages: []string{store}, ControllerVMID: 9999})
	if err != nil {
		t.Fatal(err)
	}
	gw := gatewayClient(url)
	h := &csigw.Handler{Reg: st, PVE: gw, Portal: gw, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return func(disk string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api2/json/nodes/pve1/storage/"+store+"/content?vmid=9999&size=1G&filename="+disk, nil)
		r.Header.Set("Authorization", "PVEAPIToken="+token+"="+secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
}

// A disk without a row is never taken over, also when the node of the create lists nothing and another node of the
// shared store has it. While a node cannot be read nothing is reserved or created.
func TestCSIGatewayRowlessDiskOnAnotherNode(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	const disk = "vm-9999-pvc-33333333-3333-4333-8333-333333333333"
	fs := &fakeStore{disks: map[string]int64{"nfs:9999/" + disk: 1 << 30}, down: map[string]string{"pve1/nfs": "empty"}}
	srv := fs.server()
	defer srv.Close()
	create := csiCreate(t, st, srv.URL, "nfs")
	refused := func(what string, codes ...int) {
		t.Helper()
		w := create(disk)
		if w.Code < codes[0] || w.Code > codes[1] || fs.creates != 0 {
			t.Errorf("%s: %d %s, %d creates", what, w.Code, w.Body, fs.creates)
		}
		if v, _ := st.Volume(ctx, csigw.VolumeID("svc", "nfs", disk)); v != nil {
			t.Errorf("%s: row %+v", what, v)
		}
	}
	refused("another node lists the disk", 409, 409)
	fs.down["pve2/nfs"] = "error"
	refused("another node cannot be read", 500, 599)
	delete(fs.down, "pve2/nfs")
	fs.nodes = "[]"
	refused("no node is known", 500, 599)
	fs.nodes, fs.disks = "", map[string]int64{"nfs:123/" + disk: 1 << 30}
	refused("another VM's directory has the name", 409, 409)
}

// A file store may hold the name of a cluster's disk under another VM's directory too. That file is not the cluster's: no
// sync opens or bills a row for it, and no release deletes it, also when the cluster's own disk lies beside it.
func TestCSIGatewayLeavesAnotherVMsFile(t *testing.T) {
	const name = "vm-9999-pvc-f.raw"
	const own, other = "nfs:9999/" + name, "nfs:123/" + name
	for _, c := range []struct {
		name, volid, state string
		disks              []string
		billed             int // after the sync
	}{
		{name: "closed row, only the other file", volid: own, state: csigw.StateDeleted, disks: []string{other}},
		{name: "closed row, both files", volid: own, state: csigw.StateDeleted, disks: []string{other, own}, billed: 1},
		{name: "closed row of a bare name, only the other file", volid: "nfs:" + name, state: csigw.StateDeleted, disks: []string{other}},
		{name: "closed row of a bare name, both files", volid: "nfs:" + name, state: csigw.StateDeleted, disks: []string{other, own}, billed: 1},
		{name: "reservation, only the other file", volid: "nfs:" + name, state: csigw.StateCreating, disks: []string{other}},
		{name: "ready row, only the other file", volid: own, state: csigw.StateReady, disks: []string{other}},
		{name: "ready row that names the other file", volid: other, state: csigw.StateReady, disks: []string{other}},
	} {
		for _, synced := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, sync first %v", c.name, synced), func(t *testing.T) {
				ctx := context.Background()
				st := csigw.NewStore(freshPG(t))
				v := closedLive(t, st)
				was := *v
				if v.VolID, v.State = c.volid, c.state; c.state != csigw.StateDeleted {
					v.DeletedAt = nil
				}
				if ok, err := st.SwapVolume(ctx, &was, v); err != nil || !ok {
					t.Fatal(ok, err)
				}
				fs := &fakeStore{disks: map[string]int64{}}
				for _, d := range c.disks {
					fs.disks[d] = 1 << 30
				}
				srv := fs.server()
				defer srv.Close()
				if synced {
					rows, err := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gatewayClient(srv.URL)}).List(ctx)
					if err != nil || len(rows) != c.billed || len(rows) == 1 && rows[0].ExternalID != own {
						t.Errorf("billed %+v, want %d: %v", rows, c.billed, err)
					}
				}
				if err := st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL)); err != nil {
					t.Error(err)
				}
				if _, left := fs.disks[other]; !left || len(fs.disks) != 1 || len(fs.deletes) != len(c.disks)-1 {
					t.Errorf("disks left %v, deletes %v", fs.disks, fs.deletes)
				}
			})
		}
	}
}

// The release of a cluster whose create may still be running keeps the row and comes back: the disk that shows up then
// goes with the cluster.
func TestCSIGatewayReleaseWaitsForACreate(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	v := csiVol("c1", "p1", "vm-9999-pvc-late", csigw.StateCreating, 1<<30, time.Now().UTC())
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{disks: map[string]int64{}}
	srv := fs.server()
	defer srv.Close()
	err := st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL))
	if got, _ := st.Volume(ctx, v.ID); err == nil || got.State != csigw.StateCreating {
		t.Fatalf("release while the create may run: %v, row %s", err, got.State)
	}
	fs.disks[v.VolID] = 1 << 30
	err = st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL))
	if got, _ := st.Volume(ctx, v.ID); err != nil || got.State != csigw.StateDeleted || len(fs.disks) != 0 {
		t.Fatalf("release once the disk is there: %v, row %s, disks left %v", err, got.State, fs.disks)
	}
}

// gate is srv with its first answer to a path that ends in suffix held back: read is closed when the request is there, and
// it goes on once goOn is. before: the answer is made after that, not ahead of it.
func gate(t *testing.T, srv *httptest.Server, suffix string, before bool) (url string, read, goOn chan struct{}) {
	read, goOn = make(chan struct{}), make(chan struct{})
	var once sync.Once
	wait := func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, suffix) {
			once.Do(func() {
				close(read)
				<-goOn
			})
		}
	}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before {
			wait(r)
		}
		answer := httptest.NewRecorder()
		srv.Config.Handler.ServeHTTP(answer, r)
		wait(r)
		maps.Copy(w.Header(), answer.Header())
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	}))
	t.Cleanup(slow.Close)
	return slow.URL, read, goOn
}

// A sync that read the rows and the store writes nothing over what happened since: another sync dropped the expired row
// and the claim's retry made the disk, and a resize raised the size of another one.
func TestCSIGatewaySyncKeepsNewerRows(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	now := time.Now().UTC()
	retried := csiVol("c1", "p1", "vm-9999-pvc-retried", csigw.StateCreating, 1<<30, now.Add(-time.Hour))
	grown := csiVol("c1", "p1", "vm-9999-pvc-grown", csigw.StateReady, 3<<30, now.Add(-time.Hour))
	for _, v := range []*csigw.Volume{retried, grown} {
		if err := st.InsertVolume(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeStore{disks: map[string]int64{grown.VolID: 2 << 30}}
	srv := fs.server()
	defer srv.Close()
	slow, read, goOn := gate(t, srv, "/content", false)
	syncWith := func(url string) ([]cloud.CloudResource, error) {
		return (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", Region: "r", GW: gatewayClient(url)}).List(ctx)
	}
	type result struct {
		rows []cloud.CloudResource
		err  error
	}
	first := make(chan result, 1)
	go func() {
		rows, err := syncWith(slow)
		first <- result{rows, err}
	}()
	<-read
	if _, err := syncWith(srv.URL); err != nil {
		t.Error(err)
	}
	if v, _ := st.Volume(ctx, retried.ID); v != nil {
		t.Errorf("the second sync kept the expired row: %+v", v)
	}
	if err := st.InsertVolume(ctx, csiVol("c1", "p1", "vm-9999-pvc-retried", csigw.StateReady, 1<<30, now)); err != nil {
		t.Error(err)
	}
	if err := st.UpdateVolume(ctx, grown.ID, pgdoc.M{"sizeBytes": int64(5 << 30)}); err != nil {
		t.Error(err)
	}
	close(goOn)
	got := <-first
	if got.err != nil || len(got.rows) != 2 {
		t.Errorf("the first sync bills %d rows, want 2: %v", len(got.rows), got.err)
	}
	if v, _ := st.Volume(ctx, retried.ID); v == nil || v.State != csigw.StateReady {
		t.Errorf("the retry's row: %+v, want ready", v)
	}
	if v, _ := st.Volume(ctx, grown.ID); v.SizeBytes != 5<<30 {
		t.Errorf("the resize's size: %d", v.SizeBytes)
	}
}

// dbWaits waits until n sessions wait for a lock in the database of the test, or stop says so.
func dbWaits(t *testing.T, db *pgdoc.DB, n int, stop func() bool) {
	t.Helper()
	waitFor(t, "a wait for a lock", func() bool {
		var now int
		err := db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&now)
		return stop() || err == nil && now >= n
	})
}

// An earlier release closed a live disk's row. Its node still cannot use the shared store, another node lists the disk:
// the row opens again. A cluster's release that meets such a sync halfway waits for it, and takes the disk along.
func TestCSIGatewayReopenedRowMeetsRelease(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	st := csigw.NewStore(db)
	if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", Storages: []string{"nfs"}, ControllerVMID: 9999}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-time.Hour)
	v := fileVol("vm-9999-pvc-f.raw", csigw.StateDeleted, old)
	v.VolID, v.DeletedAt = "nfs:9999/vm-9999-pvc-f.raw", &old
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{disks: map[string]int64{v.VolID: 1 << 30}, down: map[string]string{"pve1/nfs": "inactive"}}
	srv := fs.server()
	defer srv.Close()
	rows := &csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", Region: "r", GW: gatewayClient(srv.URL)}
	synced, released := make(chan int, 1), make(chan error, 1)
	if err := db.WithTx(ctx, func(tx context.Context) error {
		var held csigw.Volume
		if _, err := db.C("csiVolume").GetForUpdate(tx, v.ID, &held); err != nil {
			return err
		}
		go func() {
			billed, err := rows.List(ctx)
			if err != nil {
				t.Error(err)
			}
			synced <- len(billed)
		}()
		dbWaits(t, db, 1, func() bool { return false }) // the sync read the credential and is about to open the row
		go func() { released <- st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL)) }()
		dbWaits(t, db, 2, func() bool { return len(released) > 0 })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := <-synced; n != 1 {
		t.Errorf("the sync bills %d rows, want the disk", n)
	}
	err := <-released
	if got, _ := st.Volume(ctx, v.ID); err != nil || got.State != csigw.StateDeleted || len(fs.disks) != 0 {
		t.Errorf("release: %v, row %s, disks left %v", err, got.State, fs.disks)
	}
}

// Two deletes of one disk, one that failed and one that worked: the row ends closed, whichever result comes first, and
// also when the one that worked closes it while the other's result is being applied.
func TestCSIGatewayFailedDeleteKeepsAClosedRow(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	st := csigw.NewStore(db)
	fs := &fakeStore{disks: map[string]int64{}}
	srv := fs.server()
	defer srv.Close()
	v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateDeleting, 1<<30, time.Now().UTC())
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	settle := func(upid, answer string) error {
		if err := st.PutTask(ctx, &csigw.Task{ID: upid, ClusterID: "c1", Kind: "delete", VolumeID: v.ID, ExpiresAt: time.Now().UTC().Add(time.Hour)}); err != nil {
			return err
		}
		fs.mu.Lock()
		fs.task = answer
		fs.mu.Unlock()
		return st.SettleTasks(ctx, "c1", "svc", gatewayClient(srv.URL))
	}
	state := func(want string) {
		t.Helper()
		if got, _ := st.Volume(ctx, v.ID); got.State != want {
			t.Errorf("row %s, want %s", got.State, want)
		}
	}
	if err := settle("UPID:pve1:1:", "failed"); err != nil {
		t.Fatal(err)
	}
	state(csigw.StateReady)
	if err := settle("UPID:pve1:2:", ""); err != nil {
		t.Fatal(err)
	}
	state(csigw.StateDeleted)
	if err := st.UpdateVolume(ctx, v.ID, pgdoc.M{"state": csigw.StateDeleting}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	if err := db.WithTx(ctx, func(tx context.Context) error {
		if err := st.UpdateVolume(tx, v.ID, pgdoc.M{"state": csigw.StateDeleted}); err != nil {
			return err
		}
		go func() { done <- settle("UPID:pve1:3:", "failed") }()
		dbWaits(t, db, 1, func() bool { return len(done) > 0 })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state(csigw.StateDeleted)
}

// A task past its hour still holds a registered cluster's delete while it runs, also when a later one was recorded, and
// an old resize that nobody polled does not take a newer one's size back.
func TestCSIGatewayUnpolledTasksOfARunningCluster(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	st := csigw.NewStore(db)
	if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", ControllerVMID: 9999}); err != nil {
		t.Fatal(err)
	}
	fs := &fakeStore{disks: map[string]int64{}, task: "running"}
	srv := fs.server()
	defer srv.Close()
	now := time.Now().UTC()
	for _, task := range []csigw.Task{{ID: "UPID:pve1:1:", ClusterID: "c1", Kind: "attach", ExpiresAt: now.Add(-time.Minute)},
		{ID: "UPID:pve1:2:", ClusterID: "c1", Kind: "attach", Done: true, ExpiresAt: now.Add(time.Hour)}} {
		if err := st.PutTask(ctx, &task); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SettleTasks(ctx, "c1", "svc", gatewayClient(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if st.CheckClusterDrained(ctx, "c1", "p1", "svc", "pc-p1", true) == nil {
		t.Error("an expired task that runs does not hold the delete")
	}

	v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateReady, 3<<30, now)
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	// As an earlier release stored it, with the size.
	if _, err := db.C("csiTask").InsertOne(ctx, pgdoc.M{"_id": "UPID:pve1:3:", "clusterId": "c1", "kind": "resize", "volumeId": v.ID, "sizeBytes": int64(2 << 30), "expiresAt": now}); err != nil {
		t.Fatal(err)
	}
	fs.task = ""
	if err := st.SettleTasks(ctx, "c1", "svc", gatewayClient(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if n, err := st.ProjectBytes(ctx, "p1", "svc"); err != nil || n != 3<<30 {
		t.Errorf("the project holds %d bytes after an old resize was settled: %v", n, err)
	}
}

// A release that read an expired reservation stops there. A sync drops the reservation and another project's cluster takes
// the name: the release touches neither that row nor its disk, whether the disk is there yet or not.
func TestCSIGatewayReleaseLeavesAReusedName(t *testing.T) {
	for _, made := range []bool{true, false} {
		t.Run(map[bool]string{true: "its disk is there", false: "its disk is not there yet"}[made], func(t *testing.T) {
			ctx := context.Background()
			st := csigw.NewStore(freshPG(t))
			now := time.Now().UTC()
			v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateCreating, 1<<30, now.Add(-time.Hour))
			if err := st.InsertVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
			fs := &fakeStore{disks: map[string]int64{}}
			srv := fs.server()
			defer srv.Close()
			slow, read, goOn := gate(t, srv, "/access/permissions", true)
			released := make(chan error, 1)
			go func() { released <- st.ReleaseCluster(ctx, "c1", gatewayClient(slow), portalClient(srv.URL)) }()
			<-read
			if _, err := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gatewayClient(srv.URL)}).List(ctx); err != nil {
				t.Error(err)
			}
			if err := st.InsertVolume(ctx, csiVol("c2", "p2", "vm-9999-pvc-a", csigw.StateCreating, 1<<30, now)); err != nil {
				t.Error(err)
			}
			if made {
				fs.mu.Lock()
				fs.disks[v.VolID] = 1 << 30
				fs.mu.Unlock()
			}
			close(goOn)
			if err := <-released; err != nil {
				t.Errorf("release: %v", err)
			}
			if got, _ := st.Volume(ctx, v.ID); got == nil || got.ClusterID != "c2" || got.State != csigw.StateCreating || len(fs.deletes) != 0 {
				t.Errorf("the other cluster's row %+v, deletes %v", got, fs.deletes)
			}
		})
	}
}

// A sync whose expired reservation became another project's row bills that row to nobody of its own project.
func TestCSIGatewaySyncSkipsAnotherProjectsRow(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	now := time.Now().UTC()
	v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateCreating, 1<<30, now.Add(-time.Hour))
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	srv := (&fakeStore{disks: map[string]int64{}}).server()
	defer srv.Close()
	slow, read, goOn := gate(t, srv, "/content", false)
	billed := make(chan int, 1)
	go func() {
		rows, err := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gatewayClient(slow)}).List(ctx)
		if err != nil {
			t.Error(err)
		}
		billed <- len(rows)
	}()
	<-read
	if ok, err := st.DropVolume(ctx, v); err != nil || !ok {
		t.Errorf("drop: %v %v", ok, err)
	}
	if err := st.InsertVolume(ctx, csiVol("c2", "p2", "vm-9999-pvc-a", csigw.StateReady, 1<<30, now)); err != nil {
		t.Error(err)
	}
	close(goOn)
	if n := <-billed; n != 0 {
		t.Errorf("the first project is billed for %d volumes of the other", n)
	}
}

// closedLive is a row of c1 that an earlier release closed an hour ago after one empty list, on the shared store.
func closedLive(t *testing.T, st *csigw.Store) *csigw.Volume {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", Storages: []string{"nfs"}, ControllerVMID: 9999}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-time.Hour)
	v := fileVol("vm-9999-pvc-f.raw", csigw.StateDeleted, old)
	v.VolID, v.DeletedAt = "nfs:9999/vm-9999-pvc-f.raw", &old
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	return v
}

// A sync that saw the disk of a closed row stops there. Another one opens the row and the cluster deletes the disk: the
// first sync does not open the row that this delete closed.
func TestCSIGatewayStaleListOpensNoRow(t *testing.T) {
	ctx := context.Background()
	st := csigw.NewStore(freshPG(t))
	v := closedLive(t, st)
	fs := &fakeStore{disks: map[string]int64{v.VolID: 1 << 30}, down: map[string]string{"pve1/nfs": "inactive"}}
	srv := fs.server()
	defer srv.Close()
	list := func(url string) int {
		rows, err := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gatewayClient(url)}).List(ctx)
		if err != nil {
			t.Error(err)
		}
		return len(rows)
	}
	slow, read, goOn := gate(t, srv, "/content", false)
	first := make(chan int, 1)
	go func() { first <- list(slow) }()
	<-read
	if n := list(srv.URL); n != 1 {
		t.Errorf("the second sync bills %d rows, want the disk", n)
	}
	fs.mu.Lock()
	clear(fs.disks)
	fs.mu.Unlock()
	if err := st.UpdateVolume(ctx, v.ID, pgdoc.M{"state": csigw.StateDeleted, "deletedAt": time.Now().UTC()}); err != nil {
		t.Error(err)
	}
	close(goOn)
	if n := <-first; n != 0 {
		t.Errorf("the first sync bills %d rows", n)
	}
	if got, _ := st.Volume(ctx, v.ID); got.State != csigw.StateDeleted {
		t.Errorf("row %s, want deleted", got.State)
	}
}

// After an upgrade the release can come before the first sync. A disk whose row an earlier version closed goes with its
// cluster, and a registered cluster's delete waits until the cluster deleted it. A closed row holds neither when its disk
// is gone or the provider has no place left for it; it does while that cannot be told. Proxmox deletes the gateway token's
// right on a store with the store, so that missing right alone holds the cluster only while the store may still exist.
func TestCSIGatewayClosedRowBeforeTheFirstSync(t *testing.T) {
	for _, c := range []struct {
		name    string
		down    map[string]string
		nodes   string
		noRight bool
		blind   bool
		defs    string
		noDisk  bool
		held    bool
		deleted bool
	}{
		{name: "another node lists the disk", down: map[string]string{"pve1/nfs": "inactive"}, deleted: true},
		{name: "the disk is gone", noDisk: true},
		{name: "no node can tell", down: map[string]string{"pve1/nfs": "inactive", "pve2/nfs": "inactive"}, held: true},
		{name: "only another node has the store, and it is not active", down: map[string]string{"pve1/nfs": "absent", "pve2/nfs": "inactive"}, held: true},
		{name: "no node offers the store", down: map[string]string{"pve1/nfs": "absent", "pve2/nfs": "absent"}},
		{name: "the store left the provider", down: map[string]string{"pve1/nfs": "absent", "pve2/nfs": "absent"}, noRight: true, defs: `[{"storage":"local-zfs"}]`},
		{name: "the token has no right on a store that is there", noRight: true, held: true},
		{name: "the portal may not see the store either", noRight: true, blind: true, defs: `[{"storage":"local-zfs"}]`, held: true},
		{name: "no list of the stores", noRight: true, defs: `null`, held: true},
		{name: "the node left the provider", down: map[string]string{"pve1/nfs": "error", "pve2/nfs": "absent"}, nodes: `[{"node":"pve2","status":"online"}]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := csigw.NewStore(freshPG(t))
			v := closedLive(t, st)
			fs := &fakeStore{disks: map[string]int64{}, down: c.down, nodes: c.nodes, noRight: c.noRight, blind: c.blind, defs: c.defs}
			if !c.noDisk {
				fs.disks[v.VolID] = 1 << 30
			}
			srv := fs.server()
			defer srv.Close()
			err := st.RecoverVolumes(ctx, "c1", "svc", gatewayClient(srv.URL), portalClient(srv.URL))
			if (err != nil) != c.held {
				t.Errorf("recover: %v", err)
			}
			if drained := st.CheckClusterDrained(ctx, "c1", "p1", "svc", "pc-p1", true); (drained != nil) != c.deleted {
				t.Errorf("drained: %v", drained)
			}
			// The legacy release, from the row as the earlier version left it.
			if err := st.UpdateVolume(ctx, v.ID, pgdoc.M{"state": csigw.StateDeleted, "deletedAt": *v.DeletedAt}); err != nil {
				t.Fatal(err)
			}
			if err := st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL)); (err != nil) != c.held {
				t.Errorf("release: %v", err)
			}
			if got, _ := st.Volume(ctx, v.ID); got.State != csigw.StateDeleted || (len(fs.deletes) == 1) != c.deleted {
				t.Errorf("row %s, deletes %v", got.State, fs.deletes)
			}
		})
	}
}

// Proxmox answers a create after the cluster's release deleted its disk: the row stays closed, whatever the answer is.
func TestCSIGatewayLateAnswerAfterRelease(t *testing.T) {
	for _, code := range []int{200, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			ctx := context.Background()
			st := csigw.NewStore(freshPG(t))
			fs := &fakeStore{disks: map[string]int64{}}
			srv := fs.server()
			defer srv.Close()
			const disk = "vm-9999-pvc-33333333-3333-4333-8333-333333333333"
			made, answer := make(chan struct{}), make(chan struct{})
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					srv.Config.Handler.ServeHTTP(w, r)
					return
				}
				fs.mu.Lock()
				fs.disks["local-zfs:"+disk] = 1 << 30
				fs.mu.Unlock()
				close(made)
				<-answer
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `{"data":"local-zfs:`+disk+`"}`)
			}))
			defer slow.Close()
			create := csiCreate(t, st, slow.URL, "local-zfs")
			got := make(chan int, 1)
			go func() { got <- create(disk).Code }()
			<-made
			if err := st.ReleaseCluster(ctx, "c1", gatewayClient(srv.URL), portalClient(srv.URL)); err != nil {
				t.Error(err)
			}
			close(answer)
			if c := <-got; c < 400 {
				t.Errorf("the gateway reports the deleted disk as made: %d", c)
			}
			v, _ := st.Volume(ctx, csigw.VolumeID("svc", "local-zfs", disk))
			n, err := st.ProjectBytes(ctx, "p1", "svc")
			if v == nil || v.State != csigw.StateDeleted || n != 0 || err != nil || len(fs.disks) != 0 {
				t.Errorf("row %+v, %d bytes, disks %v, %v", v, n, fs.disks, err)
			}
		})
	}
}

// The size a resize reserved stays on the row until the disk has it: while the request is on its way, and while the task
// runs. After that the disk's own size counts, and a resize that worked gives back what a sync took from it.
func TestCSIGatewaySyncKeepsAResize(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	for _, c := range []struct {
		name    string
		let     time.Duration // since the resize was let through
		task    string        // "none" = no task is known
		expires time.Duration
		disk    int64
		want    int64
	}{
		{name: "on its way", task: "none", disk: 2, want: 3},
		{name: "no answer for long", let: time.Hour, task: "none", disk: 2, want: 2},
		{name: "running", let: time.Hour, task: "running", expires: time.Minute, disk: 2, want: 3},
		{name: "running past its hour", let: 2 * time.Hour, task: "running", expires: -time.Hour, disk: 2, want: 3},
		{name: "failed", let: time.Hour, task: "failed", expires: time.Minute, disk: 2, want: 2},
		{name: "done", let: time.Hour, task: "", expires: time.Minute, disk: 3, want: 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := csigw.NewStore(freshPG(t))
			let := now.Add(-c.let)
			v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateReady, 3<<30, now.Add(-24*time.Hour))
			v.ResizingAt = &let
			if err := st.InsertVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
			fs := &fakeStore{disks: map[string]int64{v.VolID: c.disk << 30}, task: c.task}
			srv := fs.server()
			defer srv.Close()
			if c.task != "none" {
				if err := st.PutTask(ctx, &csigw.Task{ID: "UPID:pve1:1:", ClusterID: "c1", Kind: "resize", VolumeID: v.ID, SizeBytes: 3 << 30, ExpiresAt: now.Add(c.expires)}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := (&csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gatewayClient(srv.URL)}).List(ctx); err != nil {
				t.Fatal(err)
			}
			if n, err := st.ProjectBytes(ctx, "p1", "svc"); err != nil || n != c.want<<30 {
				t.Errorf("the project holds %d bytes, want %d GiB: %v", n, c.want, err)
			}
		})
	}

	st := csigw.NewStore(freshPG(t))
	srv := (&fakeStore{disks: map[string]int64{}}).server()
	defer srv.Close()
	v := csiVol("c1", "p1", "vm-9999-pvc-a", csigw.StateReady, 2<<30, now)
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	for id, target := range map[string]int64{"UPID:pve1:1:": 3 << 30, "UPID:pve1:2:": 1 << 30} {
		if err := st.PutTask(ctx, &csigw.Task{ID: id, ClusterID: "c1", Kind: "resize", VolumeID: v.ID, SizeBytes: target, ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SettleTasks(ctx, "c1", "svc", gatewayClient(srv.URL)); err != nil {
		t.Fatal(err)
	}
	if n, err := st.ProjectBytes(ctx, "p1", "svc"); err != nil || n != 3<<30 {
		t.Errorf("after the resizes worked the project holds %d bytes, want 3 GiB: %v", n, err)
	}
}

// A resize to 5 GiB gets no answer, and a retry ten minutes later is refused. The refusal starts no new grace, so the sync
// takes the disk's own size 15 minutes after the first one.
func TestCSIGatewayRefusedRetryOfAResize(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	st := csigw.NewStore(freshPG(t))
	v := csiVol("c1", "p1", "vm-9999-pvc-44444444-4444-4444-8444-444444444444", csigw.StateReady, 1<<30, now.Add(-time.Hour))
	if err := st.InsertVolume(ctx, v); err != nil {
		t.Fatal(err)
	}
	stores := (&fakeStore{disks: map[string]int64{v.VolID: 1 << 30}}).server()
	defer stores.Close()
	answer := http.StatusGatewayTimeout
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/cluster/resources"):
			fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"pc-p1","tags":"pc-k8s-c1"}]}`)
		case strings.HasSuffix(p, "/qemu/101/config"):
			fmt.Fprintf(w, `{"data":{"tags":"pc-k8s-c1","scsi1":"%s,size=1G"}}`, v.VolID)
		case strings.HasSuffix(p, "/qemu/101/resize"):
			w.WriteHeader(answer)
		default:
			stores.Config.Handler.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	token, secret, err := st.MintCredential(ctx, csigw.Credential{ID: "c1", ProjectID: "p1", ComputeServiceID: "svc", Pool: "pc-p1", Storages: []string{"local-zfs"}, ControllerVMID: 9999})
	if err != nil {
		t.Fatal(err)
	}
	gw := gatewayClient(srv.URL)
	h := &csigw.Handler{Reg: st, PVE: gw, Portal: gw, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	resize := func() {
		t.Helper()
		r := httptest.NewRequest("PUT", "/api2/json/nodes/pve1/qemu/101/resize?disk=scsi1&size=5G", nil)
		r.Header.Set("Authorization", "PVEAPIToken="+token+"="+secret)
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != answer {
			t.Fatalf("resize: %d %s, want %d", w.Code, w.Body, answer)
		}
	}
	holds := func(at time.Time, gib int64) {
		t.Helper()
		rows := &csigw.VolumeRows{Reg: st, ServiceID: "svc", Project: "p1", GW: gw, Now: func() time.Time { return at }}
		if _, err := rows.List(ctx); err != nil {
			t.Fatal(err)
		}
		if n, err := st.ProjectBytes(ctx, "p1", "svc"); err != nil || n != gib<<30 {
			t.Errorf("the project holds %d bytes, want %d GiB: %v", n, gib, err)
		}
	}
	resize()
	was, err := st.Volume(ctx, v.ID)
	if err != nil || was.ResizingAt == nil {
		t.Fatalf("row %+v: %v", was, err)
	}
	first, aged := now.Add(-10*time.Minute), *was
	aged.ResizingAt = &first
	if ok, err := st.SwapVolume(ctx, was, &aged); err != nil || !ok {
		t.Fatal(ok, err)
	}
	answer = http.StatusInternalServerError
	resize()
	holds(first.Add(14*time.Minute), 5)
	holds(first.Add(20*time.Minute), 1)
}
