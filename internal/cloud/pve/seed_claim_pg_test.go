//go:build integration

package pve

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A backup and a restore can take hours. The seeds of the provider's other servers go on meanwhile, the pin that keeps this
// server's old CDs is there before Proxmox is asked, and a claim that another process left stops neither.
func TestBackupAndRestoreLeaveTheProvidersSeedsFree(t *testing.T) {
	db := holderPG(t)
	repo := NewSeedArtifactRepo(db)
	for _, action := range []string{"backup", "restore"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			b := newBackupCluster(t)
			b.s.SeedArtifacts = repo
			asked := false
			b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || r.URL.Path != "/api2/json/nodes/pve1/vzdump" && r.URL.Path != "/api2/json/nodes/pve1/qemu" {
					return false
				}
				asked = true
				if pinned, err := repo.recoveryPinned(ctx, "svc", "101"); err != nil || !pinned {
					t.Errorf("Proxmox was asked without the recovery pin: %v", err)
				}
				other, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if err := repo.Locked(other, "svc", func(context.Context) error { return nil }); err != nil {
					t.Errorf("another server's seed waits for the %s: %v", action, err)
				}
				return false
			}
			run := func() error {
				if action == "restore" {
					return restoreOld(b)
				}
				return b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", goodStore, 10)
			}
			if err := run(); err != nil || !asked {
				t.Fatalf("%s: %v, asked %v", action, err, asked)
			}
			b.requestHook = nil
			if err := repo.operations.Upsert(ctx, "svc", pgdoc.M{"claim": "left", "serviceId": "svc", "startedAt": time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err := run(); err != nil {
				t.Fatalf("%s beside a claim that was left: %v", action, err)
			}
			if _, err := repo.operations.DeleteByID(ctx, "svc"); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.pins.DeleteByID(ctx, "svc:101"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The sync ends a claim whose process is gone, as an earlier version left it during a backup, and no other one.
func TestSyncEndsADeadSeedClaim(t *testing.T) {
	db := holderPG(t)
	repo := NewSeedArtifactRepo(db)
	s := &Service{ServiceID: "svc", SeedArtifacts: repo}
	old := time.Now().UTC().Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		row   pgdoc.M
		write pgdoc.M // a write to a CD without a known end
		held  bool
		ends  bool
	}{
		{name: "left by an earlier version", row: pgdoc.M{"startedAt": old}, ends: true},
		{name: "left by this version", row: pgdoc.M{"startedAt": old, "owner": ""}, ends: true},
		{name: "beside another claim's open write", row: pgdoc.M{"startedAt": old, "owner": ""}, write: pgdoc.M{"claim": "other"}, ends: true},
		{name: "with an open write", row: pgdoc.M{"startedAt": old, "owner": ""}, write: pgdoc.M{"claim": "left"}},
		{name: "just begun", row: pgdoc.M{"startedAt": time.Now().UTC(), "owner": ""}},
		{name: "of a rebuild", row: pgdoc.M{"startedAt": old, "owner": "rebuild:1"}},
		{name: "its process holds the lock", row: pgdoc.M{"startedAt": old, "owner": ""}, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tc.row["claim"], tc.row["serviceId"] = "left", "svc"
			if err := repo.operations.Upsert(ctx, "svc", tc.row); err != nil {
				t.Fatal(err)
			}
			if err := repo.col.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.write != nil {
				tc.write["serviceId"], tc.write["mutationPending"], tc.write["state"] = "svc", true, "prepared"
				if err := repo.col.Upsert(ctx, "a", tc.write); err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = repo.col.DeleteByID(context.Background(), "a") }()
			}
			sync := func() error { return s.ReconcileSeedUploads(ctx) }
			if tc.held {
				if _, err := db.WithAdvisoryLock(ctx, "pve-seed:svc", false, sync); err != nil {
					t.Fatal(err)
				}
			} else if err := sync(); err != nil {
				t.Fatal(err)
			}
			if left, err := repo.operations.Exists(ctx, pgdoc.M{"serviceId": "svc"}); err != nil || left == tc.ends {
				t.Fatalf("the claim is left: %v, want %v, %v", left, !tc.ends, err)
			}
		})
	}
}

// The CD of a deleted server goes although Proxmox lists the content types and nodes of its store in another order than
// when the CD was made, and its journal then holds the fingerprint that no order changes. A store that changed keeps it.
func TestSeedCDGoesInAnyOrderOfTheStoresLists(t *testing.T) {
	repo := NewSeedArtifactRepo(holderPG(t))
	const made = `{"content":"vztmpl,iso,backup,snippets,images","export":"/seeds","nodes":"n2,n3,n1","server":"192.0.2.1","shared":1,"type":"nfs"}`
	for name, tc := range map[string]struct {
		made string
		gone bool
	}{
		"same store":           {made, true},
		"another export":       {strings.Replace(made, "/seeds", "/other", 1), false},
		"a content type added": {strings.Replace(made, ",images", "", 1), false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c, a, done := seedInventoryFake(t, "clear")
			defer done()
			today := a.Backing
			base, deleted := c.http.Transport, 0
			c.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
				body := ""
				switch {
				case r.Method == http.MethodDelete:
					deleted++
					body = `{"data":"UPID:n1:0:0:0:imgdel:iso:u:"}`
				case strings.Contains(r.URL.Path, "/tasks/"):
					body = `{"data":{"status":"stopped","exitstatus":"OK"}}`
				case r.URL.Query().Get("path") == "/storage/iso":
					body = `{"data":{"/storage/iso":{"Datastore.Audit":1,"Datastore.Allocate":1}}}`
				default:
					return base.RoundTrip(r)
				}
				return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			_, _, owner, id, _ := ownedSeedVolume(a.Volume)
			if err := repo.identity.Upsert(ctx, "installation", pgdoc.M{"owner": owner}); err != nil {
				t.Fatal(err)
			}
			old := time.Now().UTC().Add(-25 * time.Hour)
			a.ID, a.InstallationID, a.ServiceID, a.ServerID, a.State = id, owner, "svc", "8", "cleanup-pending"
			a.CreatedAt, a.NoRefsAt, a.Backing = old, &old, recordedBacking(tc.made)
			if err := repo.col.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.col.DeleteByID(ctx, id); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.col.InsertOne(ctx, a); err != nil {
				t.Fatal(err)
			}
			s := &Service{C: c, SeedReader: c, ServiceID: "svc", PoolPrefix: "pc-", SeedArtifacts: repo}
			err := s.DeleteSeedVolume(ctx, a.Node, a.Volume)
			var row SeedArtifact
			if _, gerr := repo.col.Get(ctx, id, &row); gerr != nil {
				t.Fatal(gerr)
			}
			if tc.gone && (err != nil || deleted != 1 || row.State != "deleted" || row.Backing != today) {
				t.Fatalf("the CD stays: %v, %d deletes, %+v", err, deleted, row)
			}
			if !tc.gone && (err == nil || deleted != 0 || row.LastReason != "seed storage definition changed" || row.Backing != recordedBacking(tc.made)) {
				t.Fatalf("a changed store: %v, %d deletes, %+v", err, deleted, row)
			}
		})
	}
}

// An address is not given back while a start-up CD write of a VM in the cluster is open. The write of an earlier VM of that
// number is none of them.
func TestAddressReleaseWaitsForTheVMsOwnSeedWrite(t *testing.T) {
	repo := NewSeedArtifactRepo(holderPG(t))
	old := &cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{vmUUIDKey: "00000000-0000-4000-8000-000000000101"}}
	for uuid, free := range map[string]bool{
		"00000000-0000-4000-8000-0000000000ff": true,
		"00000000-0000-4000-8000-000000000103": false,
		"":                                     false,
	} {
		if err := repo.col.Upsert(t.Context(), "a", pgdoc.M{"serviceId": "svc", "serverId": "103", "vmUuid": uuid, "mutationPending": true, "state": "prepared"}); err != nil {
			t.Fatal(err)
		}
		s, _ := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 103, Node: "n1", Pool: "pc-p1", Name: "own"}}, map[int]VMConfig{}, wholeClusterRoutes)
		s.SeedArtifacts = repo
		if err := s.ProveVMAndAddressUnused(t.Context(), "p1", old, "198.51.100.3"); (err == nil) != free {
			t.Errorf("open write of VM %q: %v", uuid, err)
		}
	}
}

// Proxmox took the attach on, and then its node stopped answering. That write can still land: the journal keeps it with its
// task until the task is seen to end, and the next try puts the same CD on the VM.
func TestSeedAttachWhoseTaskIsOutOfSight(t *testing.T) {
	ctx := t.Context()
	was := taskPollTolerance
	taskPollTolerance = 0
	t.Cleanup(func() { taskPollTolerance = was })
	const uploadTask, configTask = "UPID:pve1:0:0:0:imgcopy::t:", "UPID:pve1:0:0:0:qmconfig:500:t:"
	lost, uploads, cd := true, 0, ""
	_, c := fakePVE(t, fakeRoutes{
		"POST /api2/json/nodes/pve1/storage/iso/upload": func(w http.ResponseWriter, _ *http.Request) {
			uploads++
			fmt.Fprintf(w, `{"data":%q}`, uploadTask)
		},
		"GET /api2/json/nodes/pve1/tasks/" + uploadTask + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
		"GET /api2/json/nodes/pve1/tasks/" + configTask + "/status": func(w http.ResponseWriter, r *http.Request) {
			if lost {
				w.WriteHeader(595)
				return
			}
			say(`{"data":{"status":"stopped","exitstatus":"OK"}}`)(w, r)
		},
		"GET /api2/json/nodes/pve1/qemu/500/config": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":{"smbios1":"uuid=ours","digest":"d","ide2":%q}}`, cd)
		},
		"POST /api2/json/nodes/pve1/qemu/500/config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			cd = r.PostForm.Get("ide2")
			fmt.Fprintf(w, `{"data":%q}`, configTask)
		},
	})
	repo := NewSeedArtifactRepo(holderPG(t))
	if err := repo.col.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	s := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-", SeedArtifacts: repo}
	attach := func() error {
		_, err := s.AttachSeedISO(ctx, "pve1", 500, "iso", Seed{UserData: "#cloud-config"}, SeedArtifact{SeedID: "s1", ProjectID: "p1", InstanceID: "i1", VMUUID: "ours"})
		return err
	}
	row := func() SeedArtifact {
		t.Helper()
		rows, err := repo.ForSeed(ctx, "svc", "s1")
		if err != nil || len(rows) != 1 {
			t.Fatalf("%d CDs, %v; want one", len(rows), err)
		}
		return rows[0]
	}
	for i, try := range []func() error{attach, func() error { return s.EndSeedWrites(ctx, "s1") }} {
		if err := try(); !IsNodeUnreachable(err) && !Busy(err) {
			t.Fatalf("look %d: %v", i, err)
		}
		if a := row(); !a.MutationPending || a.ConfigTask != configTask {
			t.Fatalf("look %d: %+v; want the write open, with its task", i, a)
		}
	}
	lost = false
	if err := s.EndSeedWrites(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := attach(); err != nil {
		t.Fatal(err)
	}
	if a := row(); uploads != 1 || a.State != "attached" || a.MutationPending || a.Content != "" || !strings.HasPrefix(cd, a.Volume+",") {
		t.Fatalf("%d uploads, %+v, CD %q; want the one CD attached", uploads, a, cd)
	}
}
