//go:build integration

package integration

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type standaloneSeeds struct {
	reads, writeChecks                atomic.Int32
	failRead, failWriteCheck          int32
	reused, replaced, replaceOnDenial bool
	denyDelete, templateOnly, noWrite bool
	// The rights that docs/proxmox-permissions.md gives the portal token, and no more: nothing on /access and /vms,
	// and Datastore.AllocateTemplate, not Datastore.Allocate, on the store.
	defaultGrants                 bool
	cluster, held, lock           bool // a named cluster; VM 101 is there and hidden from the token; VM 100 is locked
	configReads                   atomic.Int32
	onVMList, onISORead, onDelete func(context.Context)
	task                          func() (status int, exit string) // how a task's status reads
}

func artifactPVE(t *testing.T, db *pgdoc.DB, site *standaloneSeeds) (*pve.Service, *atomic.Int32, *atomic.Int32, func()) {
	t.Helper()
	deletes, uploads := new(atomic.Int32), new(atomic.Int32)
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/access/permissions", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		priv := "VM.Audit"
		if p == "/" || p == "/nodes" || p == "/access" {
			priv = "Sys.Audit"
		}
		if p == "/storage" {
			priv = "Datastore.Audit"
		}
		grants := map[string]int{priv: 1}
		if p == "/storage/iso" {
			if site != nil && site.writeChecks.Add(1) == site.failWriteCheck {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			// Non-propagating grants still apply on this store.
			grants = map[string]int{"Datastore.Audit": 0, "Datastore.AllocateTemplate": 0}
			if site != nil && !site.templateOnly && !site.defaultGrants && !(site.denyDelete && deletes.Load() > 0) {
				grants["Datastore.Allocate"] = 0
			}
			if site != nil && site.noWrite {
				grants = map[string]int{"Datastore.Audit": 0}
			}
		}
		if site != nil && site.defaultGrants && (p == "/access" || p == "/vms") {
			grants = map[string]int{}
		}
		reply(w, map[string]any{p: grants})
	})
	mux.HandleFunc("/api2/json/access/acl", func(w http.ResponseWriter, r *http.Request) { reply(w, []any{}) })
	mux.HandleFunc("GET /api2/json/cluster/nextid", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("vmid")
		if site != nil && (site.reused && id == "100" || site.held && id == "101") {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": map[string]string{"vmid": "VM " + id + " already exists"}})
			return
		}
		reply(w, id)
	})
	mux.HandleFunc("/api2/json/cluster/resources", func(w http.ResponseWriter, r *http.Request) {
		if site != nil && site.onVMList != nil {
			site.onVMList(r.Context())
		}
		if site != nil && site.reused {
			vm := pve.ClusterResource{VMID: 100, Node: "n1", Type: "qemu"}
			if site.lock {
				vm.Lock = "backup"
			}
			reply(w, []pve.ClusterResource{vm})
			return
		}
		reply(w, []any{})
	})
	mux.HandleFunc("/api2/json/nodes/n1/qemu/100/config", func(w http.ResponseWriter, r *http.Request) {
		if site != nil {
			site.configReads.Add(1)
		}
		reply(w, pve.VMConfig{"smbios1": "uuid=8c2283ec-00a2-42d0-8f84-336548126b8b"})
	})
	for _, path := range []string{"pending", "snapshot"} {
		mux.HandleFunc("/api2/json/nodes/n1/qemu/100/"+path, func(w http.ResponseWriter, r *http.Request) { reply(w, []any{}) })
	}
	mux.HandleFunc("/api2/json/nodes/n1/certificates/info", func(w http.ResponseWriter, r *http.Request) {
		reply(w, []map[string]string{{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}})
	})
	mux.HandleFunc("/api2/json/cluster/status", func(w http.ResponseWriter, r *http.Request) {
		if site != nil && !site.cluster {
			reply(w, []map[string]any{{"type": "node", "name": "n1", "local": 1, "online": 1, "ip": "192.0.2.10"}})
			return
		}
		reply(w, []map[string]any{{"type": "cluster", "name": "test", "quorate": 1}, {"type": "node", "name": "n1", "nodeid": 1, "ip": "192.0.2.10"}})
	})
	mux.HandleFunc("/api2/json/storage/iso", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"type": "nfs", "shared": 1, "server": "192.0.2.1", "export": "/seeds"})
	})
	mux.HandleFunc("/api2/json/storage", func(w http.ResponseWriter, r *http.Request) {
		reply(w, []map[string]any{{"storage": "iso", "type": "nfs", "shared": 1, "content": "iso"}})
	})
	mux.HandleFunc("/api2/json/nodes", func(w http.ResponseWriter, r *http.Request) { reply(w, []pve.Node{{Node: "n1", Status: "online"}}) })
	mux.HandleFunc("/api2/json/nodes/n1/storage/iso/content", func(w http.ResponseWriter, r *http.Request) {
		var rows []pve.SeedArtifact
		if err := db.C("pveSeedArtifact").Find(r.Context(), pgdoc.M{}, &rows); err != nil {
			t.Error(err)
		}
		size := int64(65536)
		if site != nil {
			if site.onISORead != nil {
				site.onISORead(r.Context())
			}
			if site.reads.Add(1) == site.failRead {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			if site.replaced || (site.replaceOnDenial && deletes.Load() > 0) {
				size += 2048 // same path and old ctime, not the upload
			}
		}
		var files []pve.StorageContent
		for _, a := range rows {
			files = append(files, pve.StorageContent{VolID: a.Volume, Content: "iso", Size: size, CTime: 1000})
		}
		reply(w, files)
	})
	mux.HandleFunc("/api2/json/nodes/n1/storage/iso/content/", func(w http.ResponseWriter, r *http.Request) {
		deletes.Add(1)
		if site != nil {
			if site.onDelete != nil {
				site.onDelete(r.Context())
			}
			if r.Method != http.MethodDelete || !strings.HasPrefix(r.URL.Path, "/api2/json/nodes/n1/storage/iso/content/iso/pcseed-v1-") {
				t.Errorf("unexpected seed removal: %s %s", r.Method, r.URL.Path)
			}
			if site.replaceOnDenial || site.denyDelete {
				http.Error(w, "denied", http.StatusForbidden)
				return
			}
			reply(w, "UPID:n1:0:0:0:imgdel::t:")
			return
		}
		http.Error(w, "denied", 403)
	})
	mux.HandleFunc("/api2/json/nodes/n1/storage/iso/upload", func(w http.ResponseWriter, r *http.Request) {
		f, h, err := r.FormFile("filename")
		if err != nil {
			http.Error(w, "bad multipart", 400)
			return
		}
		defer f.Close()
		// Every upload must already have its exact artifact journal committed.
		var rows []pve.SeedArtifact
		if err := db.C("pveSeedArtifact").Find(r.Context(), pgdoc.M{"volume": "iso:iso/" + h.Filename}, &rows); err != nil || len(rows) != 1 {
			t.Error("upload preceded journal")
			http.Error(w, "no journal", 500)
			return
		}
		uploads.Add(1)
		reply(w, "UPID:n1:0:0:0:imgcopy::t:")
	})
	mux.HandleFunc("/api2/json/nodes/n1/tasks/", func(w http.ResponseWriter, r *http.Request) {
		exit := "OK"
		if site != nil && site.task != nil {
			var status int
			if status, exit = site.task(); status != 0 {
				http.Error(w, "no answer", status)
				return
			}
		}
		reply(w, map[string]any{"status": "stopped", "exitstatus": exit})
	})
	srv := httptest.NewServer(mux)
	svc, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	svc.SeedReader = svc.C
	svc.SeedArtifacts = pve.NewSeedArtifactRepo(db)
	return svc, deletes, uploads, srv.Close
}
func TestSeedJournalBeforeUploadAndGuardedFallback(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	svc, deletes, uploads, done := artifactPVE(t, db, nil)
	defer done()
	svc.SeedReader = nil
	a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", SeedID: "source", ServerID: "7", InstanceID: "iid-a", VMUUID: "142a9407-bb39-4159-b3a1-da7c0c01ae38"}, "iso")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.Volume, "-7-") || len(a.ID) != 32 || a.InstallationID == "" {
		t.Fatal("artifact lacks immutable random ownership")
	}
	if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"isoSize": 65536, "isoCTime": 1000}, nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteSeedVolume(ctx, "n1", a.Volume); !errors.Is(err, pve.ErrSeedCleanupPending) {
		t.Fatal("first no-ref scan must wait")
	}
	if deletes.Load() != 0 || uploads.Load() != 0 {
		t.Fatal("grace was bypassed")
	}
	old := time.Now().Add(-25 * time.Hour)
	if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"createdAt": old.Add(-time.Hour), "noRefsAt": old}, nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteSeedVolume(ctx, "n1", a.Volume); err != nil {
		t.Fatal(err)
	}
	if deletes.Load() != 0 || uploads.Load() != 1 {
		t.Fatal("a template-only writer should empty the CD without attempting DELETE")
	}
	var saved pve.SeedArtifact
	if ok, err := db.C("pveSeedArtifact").Get(ctx, a.ID, &saved); err != nil || !ok || saved.State != "emptied" {
		t.Fatal("empty stub lost durable status")
	}
}

func TestSeedSweepSkipsIdleAndBusyProviders(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	svc, deletes, uploads, done := artifactPVE(t, db, &standaloneSeeds{})
	defer done()
	h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, cloud.NewRepo(db), nil, nil, nil, "r")
	h.SetSeeds(project.NewSeedRepo(db, textcrypt.New("test-key")))
	es := &externalservice.ExternalService{ID: svc.ServiceID}

	t.Run("empty", func(t *testing.T) {
		// If the pass takes the free lock, the unfinished claim makes it fail.
		mustInsert(t, db, "pveSeedOperation", pgdoc.M{"_id": svc.ServiceID, "claim": "unfinished"})
		if err := h.DropStaleSeeds(ctx, svc, es); err != nil {
			t.Fatalf("empty pass entered the lock callback: %v", err)
		}
		if _, err := db.C("pveSeedOperation").DeleteByID(ctx, svc.ServiceID); err != nil {
			t.Fatal(err)
		}
	})

	mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": "source", "serviceId": svc.ServiceID, "mode": "url", "retired": true})
	t.Run("busy", func(t *testing.T) {
		if err := svc.SeedArtifacts.Locked(ctx, svc.ServiceID, func(context.Context) error {
			pass, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			return h.DropStaleSeeds(pass, svc, es)
		}); err != nil {
			t.Fatalf("the sweep waited on a busy provider: %v", err)
		}
		kept, err := db.C("pveServerSeed").Exists(ctx, pgdoc.M{"_id": "source"})
		if err != nil || !kept || deletes.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("busy sweep changed a seed: retained=%v, err=%v", kept, err)
		}
	})
	t.Run("unfinished writer", func(t *testing.T) {
		mustInsert(t, db, "pveSeedOperation", pgdoc.M{"_id": svc.ServiceID, "claim": "unfinished"})
		if err := h.DropStaleSeeds(ctx, svc, es); !errors.Is(err, pve.ErrSeedCleanupPending) {
			t.Fatalf("the sweep ignored an unfinished writer: %v", err)
		}
	})
}

func TestSeedSweepRefreshesOwnershipUnderLock(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	repo := cloud.NewRepo(db)
	var reads atomic.Int32
	site := &standaloneSeeds{onVMList: func(ctx context.Context) {
		if reads.Add(1) != 1 {
			return
		}
		acquired, err := db.WithAdvisoryLock(ctx, "pve-seed:svc", true, func() error {
			// The inventory listed this source as a candidate before the VM row arrived.
			_, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeServer, ExternalID: "100"})
			return err
		})
		if err != nil || !acquired {
			t.Errorf("candidate discovery held the writer lock: %v", err)
		}
	}}
	svc, _, _, done := artifactPVE(t, db, site)
	defer done()
	h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, repo, nil, nil, nil, "r")
	h.SetSeeds(project.NewSeedRepo(db, textcrypt.New("test-key")))
	mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": "source", "serviceId": svc.ServiceID, "projectId": "p", "serverId": "100", "mode": "url"})
	if err := h.DropStaleSeeds(ctx, svc, &externalservice.ExternalService{ID: svc.ServiceID}); err != nil {
		t.Fatal(err)
	}
	var source project.ServerSeed
	if found, err := db.C("pveServerSeed").Get(ctx, "source", &source); err != nil || !found || source.Retired || reads.Load() != 1 {
		t.Fatalf("the old inventory plan was used: found=%v, retired=%v, reads=%d, err=%v", found, source.Retired, reads.Load(), err)
	}
}

func TestSeedSweepFencesOnlyRemoval(t *testing.T) {
	for _, name := range []string{"delete", "lost lock", "lock lost before claim", "lock lost during delete"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := freshPG(t)
			ops := db.C("pveSeedOperation")
			dropLock := func(ctx context.Context) {
				var terminated bool
				err := db.Pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid, 5000) FROM pg_locks WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND locktype='advisory' AND granted`).Scan(&terminated)
				if err != nil || !terminated {
					t.Errorf("could not drop the lock session: terminated=%v, err=%v", terminated, err)
				}
			}
			site := &standaloneSeeds{}
			site.onISORead = func(ctx context.Context) {
				acquired, err := db.WithAdvisoryLock(ctx, "pve-seed:svc", true, func() error { return nil })
				if err != nil || acquired {
					t.Errorf("reference check did not hold the writer lock: %v", err)
				}
				if found, err := ops.Exists(ctx, pgdoc.M{"_id": "svc"}); err != nil || found {
					t.Errorf("reference check wrote a durable claim: found=%v, err=%v", found, err)
				}
				// The third ISO read is in the final scan, immediately before the claim.
				if name == "lost lock" || (name == "lock lost before claim" && site.reads.Load() == 2) {
					dropLock(ctx)
				}
			}
			site.onDelete = func(ctx context.Context) {
				if found, err := ops.Exists(ctx, pgdoc.M{"_id": "svc"}); err != nil || !found || site.reads.Load() != 3 {
					t.Errorf("DELETE without a durable claim or fresh checks: claim=%v, reads=%d, err=%v", found, site.reads.Load(), err)
				}
				if name == "lock lost during delete" {
					dropLock(ctx)
				}
			}
			svc, deletes, _, done := artifactPVE(t, db, site)
			defer done()
			h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, cloud.NewRepo(db), nil, nil, nil, "r")
			h.SetSeeds(project.NewSeedRepo(db, textcrypt.New("test-key")))
			es := &externalservice.ExternalService{ID: svc.ServiceID}
			a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: svc.ServiceID, Node: "n1", ServerID: "100", SeedID: "source", ProjectID: "p", VMUUID: "142a9407-bb39-4159-b3a1-da7c0c01a100"}, "iso")
			if err != nil {
				t.Fatal(err)
			}
			mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": "source", "serviceId": svc.ServiceID, "projectId": "p", "serverId": "100", "mode": "iso", "iso": a.Volume})
			artifacts := db.C("pveSeedArtifact")
			if _, err := artifacts.SetByID(ctx, a.ID, pgdoc.M{"isoSize": 65536, "isoCTime": 1000}, nil); err != nil {
				t.Fatal(err)
			}
			err = h.DropStaleSeeds(ctx, svc, es)
			if name == "lost lock" {
				var source project.ServerSeed
				found, readErr := db.C("pveServerSeed").Get(ctx, "source", &source)
				if err == nil || readErr != nil || !found || source.Retired || deletes.Load() != 0 {
					t.Fatalf("sweep did not stop after lock loss: err=%v, found=%v, retired=%v, read err=%v", err, found, source.Retired, readErr)
				}
				return
			}
			var first pve.SeedArtifact
			if found, readErr := artifacts.Get(ctx, a.ID, &first); err != nil || readErr != nil || !found || first.NoRefsAt == nil || deletes.Load() != 0 {
				t.Fatalf("first check did not start grace without deletion: found=%v, err=%v, read err=%v", found, err, readErr)
			}
			old := time.Now().Add(-48 * time.Hour)
			if _, err := artifacts.SetByID(ctx, a.ID, pgdoc.M{"createdAt": old, "noRefsAt": old.Add(time.Hour)}, nil); err != nil {
				t.Fatal(err)
			}
			err = h.DropStaleSeeds(ctx, svc, es)
			if name == "lock lost before claim" {
				if err == nil || deletes.Load() != 0 || site.reads.Load() != 3 {
					t.Fatalf("sweep did not stop at the claim: deletes=%d, reads=%d, err=%v", deletes.Load(), site.reads.Load(), err)
				}
				return
			}
			if err != nil || deletes.Load() != 1 {
				t.Errorf("ready seed was not removed: deletes=%d, err=%v", deletes.Load(), err)
			}
			var saved pve.SeedArtifact
			if found, err := artifacts.Get(ctx, a.ID, &saved); err != nil || !found || saved.State != "deleted" {
				t.Errorf("deletion was not recorded: found=%v, state=%q, err=%v", found, saved.State, err)
			}
			if found, err := db.C("pveServerSeed").Exists(ctx, pgdoc.M{"_id": "source"}); err != nil || found {
				t.Errorf("source was not removed: found=%v, err=%v", found, err)
			}
			if found, err := ops.Exists(ctx, pgdoc.M{"_id": "svc"}); err != nil || found {
				t.Errorf("operation claim was not released: found=%v, err=%v", found, err)
			}
		})
	}
}

func TestStandaloneSeedCleanupOnSync(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	svc, deletes, uploads, done := artifactPVE(t, db, &standaloneSeeds{})
	defer done()
	h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, cloud.NewRepo(db), nil, nil, nil, "r")
	h.SetSeeds(project.NewSeedRepo(db, textcrypt.New("test-key")))
	syncSeeds := func(want int32) {
		t.Helper()
		if err := h.DropStaleSeeds(ctx, svc, &externalservice.ExternalService{ID: "svc"}); err != nil {
			t.Fatal(err)
		}
		if deletes.Load() != want || uploads.Load() != 0 {
			t.Fatalf("deletes %d, want %d; overwrites %d", deletes.Load(), want, uploads.Load())
		}
	}
	var artifacts []*pve.SeedArtifact
	for i := range 7 {
		id := fmt.Sprint(100 + i)
		a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", ServerID: id, SeedID: id, ProjectID: "p", InstanceID: "iid-" + id, VMUUID: "142a9407-bb39-4159-b3a1-da7c0c01a" + id}, "iso")
		if err != nil || a.Cluster == "" {
			t.Fatalf("standalone preparation failed: %v", err)
		}
		if err := svc.SeedArtifacts.Attached(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"isoSize": 65536, "isoCTime": 1000}, nil); err != nil {
			t.Fatal(err)
		}
		mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": id, "serviceId": "svc", "projectId": "p", "serverId": id, "mode": "iso", "instanceId": a.InstanceID, "iso": a.Volume, "retired": i != 0})
		artifacts = append(artifacts, a)
	}
	// The first seed has no server row, but was not explicitly retired. A
	// failed absence check for it should stop the pass before any other CD.
	denied := httptest.NewServer(http.NotFoundHandler())
	defer denied.Close()
	unreadable, err := pve.New(pve.Config{APIURL: denied.URL, TokenID: "t", Secret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	svc.SeedReader = unreadable
	if err := h.DropStaleSeeds(ctx, svc, &externalservice.ExternalService{ID: "svc"}); err == nil {
		t.Fatal("incomplete inventory did not stop the pass")
	}
	svc.SeedReader = nil // no separate reader: the portal token can prove the same facts
	syncSeeds(0)         // first complete observation starts the grace
	// A new create can take this VMID during the grace. It must never find
	// the old source as its active rebuild data.
	var source project.ServerSeed
	if ok, err := db.C("pveServerSeed").Get(ctx, "100", &source); err != nil || !ok || !source.Retired {
		t.Fatalf("the source must be retained but retired during the grace: %+v, %v", source, err)
	}
	for i, a := range artifacts {
		var row pve.SeedArtifact
		if ok, err := db.C("pveSeedArtifact").Get(ctx, a.ID, &row); err != nil || !ok || row.NoRefsAt == nil || row.VMUUID != a.VMUUID {
			t.Fatalf("missing VM identity or first scan: %+v, %v", row, err)
		}
		set := pgdoc.M{"createdAt": time.Now().Add(-48 * time.Hour), "noRefsAt": time.Now().Add(-25 * time.Hour)}
		switch i {
		case 5:
			set["cluster"] = "" // never substitute today's identity for a missing original
		case 6:
			delete(set, "createdAt") // recent upload despite stale absence evidence
		}
		if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, set, nil); err != nil {
			t.Fatal(err)
		}
	}
	syncSeeds(4)
	syncSeeds(5)
	syncSeeds(5)
	for i, a := range artifacts {
		var row pve.SeedArtifact
		if ok, err := db.C("pveSeedArtifact").Get(ctx, a.ID, &row); err != nil || !ok || (row.State == "deleted") != (i < 5) {
			t.Fatalf("artifact %d: %+v, %v", i, row, err)
		}
		if kept, err := db.C("pveServerSeed").Exists(ctx, pgdoc.M{"_id": a.SeedID}); err != nil || kept != (i >= 5) {
			t.Fatalf("unexpected source retention for artifact %d: %t, %v", i, kept, err)
		}
	}
	report, err := svc.SeedArtifacts.Report(ctx, "svc")
	if err != nil || report["pendingCount"] != 2 {
		t.Fatalf("pending seed report: %v, %v", report, err)
	}
	for _, a := range report["pending"].([]pve.SeedArtifact) {
		if a.VMUUID != "" || a.ISOSize != 0 || a.ISOCTime != 0 || a.ISOSHA256 != "" {
			t.Fatal("operator report exposes internal identity evidence")
		}
	}
}

func TestStandaloneSeedCleanupEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		failRead, want                    int32
		replaced, firstScan, noTime, deny bool
		reused, sameProject, original     bool
		terminal                          string
	}{
		{name: "unreadable first ISO", failRead: 1},
		{name: "unreadable second ISO", failRead: 2},
		{name: "unreadable last recheck", failRead: 4},
		{name: "replacement before first scan", replaced: true, firstScan: true},
		{name: "replacement after grace", replaced: true},
		{name: "replacement before overwrite", deny: true, want: 1},
		{name: "missing upload evidence", noTime: true},
		{name: "reused number", reused: true, want: 1},
		{name: "reused in same project", reused: true, sameProject: true, want: 1},
		{name: "reuse after removal", reused: true, sameProject: true, terminal: "deleted"},
		{name: "reuse after emptying", reused: true, sameProject: true, terminal: "emptied"},
		{name: "original still present", reused: true, original: true},
		{name: "unreferenced", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			site := &standaloneSeeds{reused: tc.reused, failRead: tc.failRead, replaced: tc.replaced, replaceOnDenial: tc.deny}
			svc, deletes, uploads, done := artifactPVE(t, db, site)
			defer done()
			repo := cloud.NewRepo(db)
			h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, repo, nil, nil, nil, "r")
			h.SetSeeds(project.NewSeedRepo(db, textcrypt.New("test-key")))
			es := &externalservice.ExternalService{ID: "svc"}
			old := time.Now().UTC().Add(-48 * time.Hour)
			const live = "8c2283ec-00a2-42d0-8f84-336548126b8b"
			if tc.sameProject {
				if _, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeServer, ExternalID: "100", Data: pgdoc.M{"pveUUID": live}}); err != nil {
					t.Fatal(err)
				}
			}
			if site.reused {
				for _, mode := range []string{"url", "iso"} {
					mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": mode, "mode": mode, "serviceId": "svc", "serverId": "100", "projectId": "other", "createdAt": old})
				}
			}
			count := 1
			if tc.failRead != 0 {
				count = 2
			}
			for i := range count {
				id := fmt.Sprint(100 + i)
				uuid := "142a9407-bb39-4159-b3a1-da7c0c01a" + id
				if tc.original {
					uuid = live
				}
				a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", ServerID: id, SeedID: id, ProjectID: "p", VMUUID: uuid}, "iso")
				if err != nil {
					t.Fatal(err)
				}
				set := pgdoc.M{"state": "attached", "isoSize": 65536, "isoCTime": 1000, "createdAt": old, "noRefsAt": old.Add(time.Hour)}
				if tc.terminal != "" {
					set["state"] = tc.terminal
				}
				if tc.noTime {
					delete(set, "isoCTime")
				}
				if tc.firstScan {
					delete(set, "noRefsAt")
				}
				if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, set, nil); err != nil {
					t.Fatal(err)
				}
				mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": id, "serviceId": "svc", "projectId": "p", "serverId": id, "mode": "iso", "iso": a.Volume, "createdAt": old, "retired": !site.reused})
			}
			err := h.DropStaleSeeds(ctx, svc, es)
			if (err != nil) != (tc.failRead != 0 || tc.deny) || deletes.Load() != tc.want || uploads.Load() != 0 {
				t.Fatalf("sync error %v, deletes %d, overwrites %d", err, deletes.Load(), uploads.Load())
			}
			if tc.firstScan {
				rows, err := svc.SeedArtifacts.ForSeed(ctx, "svc", "100")
				if err != nil || len(rows) != 1 || rows[0].NoRefsAt != nil {
					t.Fatalf("a replacement started a new grace: %+v, %v", rows, err)
				}
			}
			if site.reused {
				for _, id := range []string{"100", "url", "iso"} {
					var s project.ServerSeed
					found, err := db.C("pveServerSeed").Get(ctx, id, &s)
					if err != nil || s.Retired || found != (id != "100" || tc.original) {
						t.Fatalf("wrong source retained or retired: %s, found %t, retired %t, %v", id, found, s.Retired, err)
					}
				}
			}
		})
	}
}

func TestStandaloneSeedBatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		site    *standaloneSeeds
		retired int
		deletes int32
		reason  string
	}{
		{"later read fails", &standaloneSeeds{failRead: 2}, 1, 0, ""},
		{"last overwrite check fails", &standaloneSeeds{templateOnly: true, failRead: 4}, 2, 0, ""},
		{"second writer check fails", &standaloneSeeds{templateOnly: true, failWriteCheck: 2}, 2, 0, ""},
		{"unexpected denial", &standaloneSeeds{denyDelete: true, failRead: 6}, 2, 1, "Datastore.Allocate on /storage/iso"},
		{"a separate reader that misses a grant", &standaloneSeeds{defaultGrants: true}, 0, 0, "Sys.Audit on /access"},
		{"read-only writer", &standaloneSeeds{noWrite: true}, 2, 0, "Datastore.AllocateTemplate on /storage/iso"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			tc.site.reused = true
			svc, deletes, uploads, done := artifactPVE(t, db, tc.site)
			defer done()
			repo := cloud.NewRepo(db)
			enc := textcrypt.New("test-key")
			seeds := project.NewSeedRepo(db, enc)
			h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, repo, nil, nil, nil, "r")
			h.SetSeeds(seeds)
			old := time.Now().UTC().Add(-48 * time.Hour)
			for _, id := range []string{"100", "101"} {
				if _, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeServer, ExternalID: id, Data: pgdoc.M{"pveUUID": "8c2283ec-00a2-42d0-8f84-336548126b8b"}}); err != nil {
					t.Fatal(err)
				}
				a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", ServerID: id, SeedID: id, ProjectID: "p", VMUUID: "142a9407-bb39-4159-b3a1-da7c0c01a" + id}, "iso")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"state": "attached", "createdAt": old, "noRefsAt": old.Add(time.Hour), "isoSize": 65536, "isoCTime": 1000}, nil); err != nil {
					t.Fatal(err)
				}
				mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": id, "serviceId": "svc", "projectId": "p", "serverId": id, "mode": "iso", "iso": a.Volume, "createdAt": old, "userData": enc.Encrypt("original")})
			}
			err := h.DropStaleSeeds(ctx, svc, &externalservice.ExternalService{ID: "svc"})
			if (err == nil && !tc.site.noWrite) || deletes.Load() != tc.deletes || uploads.Load() != 0 || tc.site.reads.Load() > 4 {
				t.Fatalf("error %v, %d reads, %d deletes, %d uploads", err, tc.site.reads.Load(), deletes.Load(), uploads.Load())
			}
			var sources []project.ServerSeed
			if err := db.C("pveServerSeed").Find(ctx, pgdoc.M{}, &sources); err != nil || len(sources) != 2 {
				t.Fatalf("sources: %d, %v", len(sources), err)
			}
			retired := 0
			for _, s := range sources {
				active, err := seeds.ForServer(ctx, "svc", "p", s.ServerID)
				if err != nil || (active == nil) != s.Retired || enc.Decrypt(s.UserData) != "original" {
					t.Fatalf("rebuild source for %s: %v", s.ServerID, err)
				}
				if s.Retired {
					retired++
				}
			}
			if retired != tc.retired {
				t.Fatalf("retired %d sources, want %d", retired, tc.retired)
			}
			rows, err := svc.SeedArtifacts.Pending(ctx, "svc")
			if err != nil || len(rows) != 2 || !slices.ContainsFunc(rows, func(a pve.SeedArtifact) bool { return strings.Contains(a.LastReason, tc.reason) && !a.MutationPending }) {
				t.Fatalf("missing reason %q in %+v: %v", tc.reason, rows, err)
			}
			if tc.site.denyDelete {
				// The next pass sees the changed grant. Both CDs must pass both scans again.
				tc.site.reads.Store(0)
				err := h.DropStaleSeeds(ctx, svc, &externalservice.ExternalService{ID: "svc"})
				if err != nil || tc.site.reads.Load() != 4 || deletes.Load() != 1 || uploads.Load() != 2 {
					t.Fatalf("retry: %v, %d reads, %d deletes, %d uploads", err, tc.site.reads.Load(), deletes.Load(), uploads.Load())
				}
			}
		})
	}
}

// A site with the documented grants and no separate reader. The delete of a server starts the wait of its CD, also for
// a CD that v0.19.0 or later left behind, and the sync takes its content away a day later, four in each run. A CD from
// before that has no evidence of its VM and upload in the journal and stays for an operator.
func TestSeedCleanupWithTheDefaultGrants(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		t.Run(fmt.Sprintf("cluster=%t", cluster), func(t *testing.T) {
			ctx := t.Context()
			db := freshPG(t)
			site := &standaloneSeeds{defaultGrants: true, cluster: cluster, reused: true, held: true}
			svc, deletes, uploads, done := artifactPVE(t, db, site)
			defer done()
			svc.SeedReader = nil
			h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, cloud.NewRepo(db), nil, nil, nil, "r")
			h.SetSeeds(project.NewSeedRepo(db, textcrypt.New("test-key")))
			es := &externalservice.ExternalService{ID: "svc"}
			set := func(id string, m pgdoc.M) {
				t.Helper()
				if _, err := db.C("pveSeedArtifact").SetByID(ctx, id, m, nil); err != nil {
					t.Fatal(err)
				}
			}
			get := func(id string) (a pve.SeedArtifact) {
				t.Helper()
				if ok, err := db.C("pveSeedArtifact").Get(ctx, id, &a); err != nil || !ok {
					t.Fatal(ok, err)
				}
				return a
			}
			old := time.Now().UTC().Add(-48 * time.Hour)
			// 100: another server has the number now. 101: a guest the token cannot see has it. 106 was destroyed in
			// Proxmox: its source is not retired, and there is no row of it. 107 is from before v0.19.0.
			stays := map[int]string{1: "cannot see", 7: "original seed VM identity is unavailable"}
			if !cluster {
				stays[7] = "original cluster/storage identity was not available"
			}
			var cds []*pve.SeedArtifact
			for i := range 8 {
				id := fmt.Sprint(100 + i)
				a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", ServerID: id, SeedID: id, ProjectID: "p", InstanceID: "iid-" + id, VMUUID: "142a9407-bb39-4159-b3a1-da7c0c01a" + id}, "iso")
				if err != nil {
					t.Fatal(err)
				}
				set(a.ID, pgdoc.M{"state": "cleanup-pending", "lastReason": "cannot verify Sys.Audit on /access", "isoSize": 65536, "isoCTime": 1000, "createdAt": old})
				if i == 7 {
					set(a.ID, pgdoc.M{"vmUuid": "", "isoSize": 0, "isoCTime": 0})
					if !cluster { // the identity of a standalone node was not recorded either
						set(a.ID, pgdoc.M{"cluster": ""})
					}
				}
				mustInsert(t, db, "pveServerSeed", pgdoc.M{"_id": id, "serviceId": "svc", "projectId": "p", "serverId": id, "mode": "iso", "instanceId": a.InstanceID, "iso": a.Volume, "createdAt": old, "retired": i != 6})
				cds = append(cds, a)
			}
			// What the delete of a server asks for, with every other CD left to the sync.
			if err := svc.DeleteSeedVolume(ctx, "n1", cds[2].Volume); !errors.Is(err, pve.ErrSeedCleanupPending) || get(cds[2].ID).NoRefsAt == nil {
				t.Fatalf("the delete of the server did not start the wait: %v", err)
			}
			site.configReads.Store(0)
			if err := h.DropStaleSeeds(ctx, svc, es); err != nil {
				t.Fatal(err)
			}
			if n := site.configReads.Load(); n != 2 {
				t.Fatalf("%d config reads of one VM in a run with eight CDs, want its two views once", n)
			}
			for i, a := range cds {
				why, kept := stays[i]
				if row := get(a.ID); (row.NoRefsAt == nil) != kept || !strings.Contains(row.LastReason, why) {
					t.Fatalf("CD %d after the first run: %+v", i, row)
				}
				if !kept {
					set(a.ID, pgdoc.M{"noRefsAt": old.Add(time.Hour)})
				}
			}
			if ok, err := db.C("pveServerSeed").Exists(ctx, pgdoc.M{"_id": "106", "retired": true}); err != nil || !ok {
				t.Fatalf("the source of a server destroyed in Proxmox is still offered: %v", err)
			}
			// A backup of any server at that moment only puts it off.
			site.lock = true
			if err := h.DropStaleSeeds(ctx, svc, es); err == nil || get(cds[0].ID).NoRefsAt == nil || uploads.Load() != 0 {
				t.Fatalf("a locked guest: %v, %+v, %d emptied", err, get(cds[0].ID), uploads.Load())
			}
			site.lock = false
			for _, want := range []int32{4, 6, 6} {
				if err := h.DropStaleSeeds(ctx, svc, es); err != nil || uploads.Load() != want || deletes.Load() != 0 {
					t.Fatalf("%v: %d emptied, want %d; %d deletes", err, uploads.Load(), want, deletes.Load())
				}
			}
			for i, a := range cds {
				_, stay := stays[i]
				kept, err := db.C("pveServerSeed").Exists(ctx, pgdoc.M{"_id": a.SeedID})
				if row := get(a.ID); err != nil || kept != stay || (row.State == "emptied") == stay || stay && row.NoRefsAt != nil {
					t.Fatalf("CD %d: %+v, source kept %t, %v", i, row, kept, err)
				}
			}
			// The operator removed the file of the old CD and ran the statement of docs/server-seed-safety.md.
			if n, err := db.Pool.Exec(ctx, `UPDATE "pveSeedArtifact" SET doc = jsonb_set(doc, '{state}', '"deleted"')
				WHERE id = $1 AND doc->>'volume' = $2 AND doc->>'state' = 'cleanup-pending'`, cds[7].ID, cds[7].Volume); err != nil || n.RowsAffected() != 1 {
				t.Fatal(n, err)
			}
			if err := h.DropStaleSeeds(ctx, svc, es); err != nil || uploads.Load() != 6 || deletes.Load() != 0 {
				t.Fatal(err, uploads.Load(), deletes.Load())
			}
			if kept, err := db.C("pveServerSeed").Exists(ctx, pgdoc.M{"_id": "107"}); err != nil || kept {
				t.Fatalf("the source of the CD that the operator removed is still there: %v", err)
			}
		})
	}
}

func TestSeedJournalUnknownMutationAndForeignRowsNeverErase(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	svc, deletes, uploads, done := artifactPVE(t, db, nil)
	defer done()
	a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1"}, "iso")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"noRefsAt": old, "mutationPending": true}, nil); err != nil {
		t.Fatal(err)
	}
	for _, vol := range []string{a.Volume, "iso:iso/pcseed-7-x.iso", strings.Replace(a.Volume, a.InstallationID, strings.Repeat("f", 32), 1)} {
		if err := svc.DeleteSeedVolume(ctx, "n1", vol); err == nil {
			t.Fatal("unsafe candidate accepted")
		}
	}
	if deletes.Load() != 0 || uploads.Load() != 0 {
		t.Fatal("unproven candidate mutated PVE")
	}
}

// Simulate crashes between prepared source and upload/attach or final source
// pointer persistence: ISO=""/old cannot authorize destroying the only source.
func TestSeedSourceSurvivesAllLinkedArtifactFailures(t *testing.T) {
	for _, oldPointer := range []bool{false, true} {
		t.Run(fmt.Sprint(oldPointer), func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			svc, deletes, uploads, done := artifactPVE(t, db, nil)
			defer done()
			enc := textcrypt.New("test-key")
			source := pgdoc.M{"_id": "source", "serviceId": "svc", "projectId": "p", "serverId": "7", "instanceId": "iid-current", "retired": true, "mode": "iso", "userData": enc.Encrypt("source-sentinel")}
			if oldPointer {
				source["iso"] = "iso:iso/pcseed-7-old.iso"
			}
			mustInsert(t, db, "pveServerSeed", source)
			for _, iid := range []string{"iid-old", "iid-current"} {
				a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", SeedID: "source", ServerID: "7", InstanceID: iid}, "iso")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"mutationPending": true}, nil); err != nil {
					t.Fatal(err)
				}
			}
			h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, cloud.NewRepo(db), nil, nil, nil, "r")
			h.SetSeeds(project.NewSeedRepo(db, enc))
			if err := h.DropStaleSeeds(ctx, svc, &externalservice.ExternalService{ID: "svc"}); err != nil {
				t.Fatal(err)
			}
			var kept project.ServerSeed
			found, err := db.C("pveServerSeed").Get(ctx, "source", &kept)
			if err != nil || !found || enc.Decrypt(kept.UserData) != "source-sentinel" {
				t.Fatal("encrypted source lost after upload/final-pointer crash")
			}
			if rows, err := svc.SeedArtifacts.ForSeed(ctx, "svc", "source"); err != nil || len(rows) != 2 {
				t.Fatal("superseded artifact generation lost")
			}
			if deletes.Load() != 0 || uploads.Load() != 0 {
				t.Fatal("unknown task race erased an artifact")
			}
		})
	}
}

// The sync records how the removal of a CD ended whose wait was cut, also after the process died in it, and the open write
// of another VM with the number keeps no CD. replica: the removal lost its lock, and the sync of another replica records the
// end before the wait fails. The late failure changes nothing then.
func TestReconcileInterruptedSeedRemoval(t *testing.T) {
	const ours, theirs = "142a9407-bb39-4159-b3a1-da7c0c01a100", "142A9407-BB39-4159-B3A1-DA7C0C01A999"
	for _, tc := range []struct {
		name, exit, state string
		template, replica bool
	}{
		{name: "deleted", exit: "OK", state: "deleted"},
		{name: "emptied", exit: "OK", state: "emptied", template: true},
		{name: "failed", exit: "unable to unlink", state: "cleanup-pending"},
		{name: "deleted, by another replica", exit: "OK", state: "deleted", replica: true},
		{name: "emptied, by another replica", exit: "OK", state: "emptied", template: true, replica: true},
		{name: "failed, seen by another replica", exit: "unable to unlink", state: "prepared", replica: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := freshPG(t)
			var syncing atomic.Bool
			var other func()
			site := &standaloneSeeds{templateOnly: tc.template, task: func() (int, string) {
				if syncing.Load() {
					return 0, tc.exit
				}
				if tc.replica {
					other()
				}
				return http.StatusInternalServerError, ""
			}}
			svc, deletes, uploads, done := artifactPVE(t, db, site)
			sync := func() {
				syncing.Store(true)
				defer syncing.Store(false)
				if err := svc.ReconcileSeedUploads(ctx); err != nil {
					t.Error(err)
				}
			}
			other = func() {
				if _, err := db.Pool.Exec(ctx, `SELECT pg_terminate_backend(a.pid) FROM pg_stat_activity a JOIN pg_locks l ON a.pid=l.pid WHERE a.datname=current_database() AND a.pid<>pg_backend_pid() AND l.locktype='advisory' AND l.granted`); err != nil {
					t.Error(err)
				}
				sync()
			}
			defer done()
			a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", ServerID: "100", VMUUID: ours}, "iso")
			if err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-48 * time.Hour)
			if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"isoSize": 65536, "isoCTime": 1000, "createdAt": old, "noRefsAt": old.Add(time.Hour)}, nil); err != nil {
				t.Fatal(err)
			}
			mustInsert(t, db, "pveSeedArtifact", pgdoc.M{"_id": "next", "serviceId": "svc", "serverId": "100", "vmUuid": theirs, "mutationPending": true, "state": "prepared"})
			if err := svc.DeleteSeedVolume(ctx, "n1", a.Volume); !errors.Is(err, pve.ErrSeedCleanupPending) || deletes.Load()+uploads.Load() != 1 {
				t.Fatalf("removal: %v, %d deletes, %d uploads", err, deletes.Load(), uploads.Load())
			}
			get := func() (row pve.SeedArtifact) {
				t.Helper()
				if ok, err := db.C("pveSeedArtifact").Get(ctx, a.ID, &row); err != nil || !ok {
					t.Fatal(ok, err)
				}
				return row
			}
			if !tc.replica {
				left := get()
				if !left.MutationPending || left.RemoveTask == "" || left.Claim == "" {
					t.Fatalf("the journal does not hold the removal: %+v", left)
				}
				mustInsert(t, db, "pveSeedOperation", pgdoc.M{"_id": "svc", "serviceId": "svc", "claim": left.Claim, "owner": ""})
				sync()
			}
			if row := get(); row.MutationPending || row.RemoveTask != "" || row.State != tc.state || row.NoRefsAt != nil || strings.Contains(row.LastReason, "operator") {
				t.Fatalf("after the sync: %+v", row)
			}
			if err := svc.SeedArtifacts.Locked(ctx, "svc", func(context.Context) error { return nil }); err != nil {
				t.Fatalf("the next seed write of the provider: %v", err)
			}
			for uuid, want := range map[string]bool{ours: false, strings.ToLower(theirs): true, "": true} {
				if held, err := svc.SeedArtifacts.ServerMutationUnknown(ctx, "svc", "100", uuid); err != nil || held != want {
					t.Errorf("VM %q held: %v, want %v, %v", uuid, held, want, err)
				}
			}
		})
	}
}

func TestSeedRecoveryPinBlocksEarlierAndLaterGenerations(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	svc, deletes, uploads, done := artifactPVE(t, db, &standaloneSeeds{})
	defer done()
	prepare := func(id string) string {
		t.Helper()
		a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{ServiceID: "svc", Node: "n1", ServerID: id, VMUUID: "142a9407-bb39-4159-b3a1-da7c0c01a" + id}, "iso")
		if err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-48 * time.Hour)
		if _, err := db.C("pveSeedArtifact").SetByID(ctx, a.ID, pgdoc.M{"isoSize": 65536, "isoCTime": 1000, "createdAt": old, "noRefsAt": old.Add(time.Hour)}, nil); err != nil {
			t.Fatal(err)
		}
		return a.Volume
	}
	before := prepare("100")
	// Even a dispatch lost before PVE replies leaves the pin committed.
	if err := svc.SeedArtifacts.PinRecovery(ctx, "svc", "100"); err != nil {
		t.Fatal(err)
	}
	for _, vol := range []string{before, prepare("100")} {
		if err := svc.DeleteSeedVolume(ctx, "n1", vol); !errors.Is(err, pve.ErrSeedCleanupPending) || !strings.Contains(err.Error(), "recovery pin") {
			t.Fatalf("recovery pin did not retain generation: %v", err)
		}
	}
	if err := svc.DeleteSeedVolume(ctx, "n1", prepare("101")); err != nil || deletes.Load() != 1 || uploads.Load() != 0 {
		t.Fatalf("a pin must hold only its server's CDs: %v", err)
	}
}

func TestSeedLockConnectionLossKeepsDurableFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	db := freshPG(t)
	r := pve.NewSeedArtifactRepo(db)
	started, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- r.Locked(ctx, "svc", func(context.Context) error { close(started); <-release; return nil })
	}()
	<-started
	// Only the session advisory holder on this test's unique DB; callbacks use
	// independent primary connections, exactly like a transport loss in production.
	_, err := db.Pool.Exec(ctx, `SELECT pg_terminate_backend(a.pid) FROM pg_stat_activity a JOIN pg_locks l ON a.pid=l.pid WHERE a.datname=current_database() AND a.pid<>pg_backend_pid() AND l.locktype='advisory' AND l.granted`)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	called := false
	err = r.Locked(ctx, "svc", func(context.Context) error { called = true; return nil })
	close(release)
	if first := <-finished; first != nil {
		t.Fatal(first)
	}
	if err == nil || called {
		t.Fatal("lost session lock allowed another callback through durable operation fence")
	}
	if err := r.Locked(ctx, "svc", func(context.Context) error { return nil }); err != nil {
		t.Fatal("known completed operation did not release durable claim")
	}
}

func TestSeedAttachWriteAheadCrashBoundaries(t *testing.T) {
	for _, failAt := range []string{"success", "upload-refused", "attach-refused", "attach-500", "upload-null", "attach-null", "other-vm", "disk-in-slot", "disk-in-each-slot", "only-the-cloud-init-slot", "disk-in-freed-slot"} {
		t.Run(failAt, func(t *testing.T) {
			ctx := context.Background()
			db := freshPG(t)
			var cfg = pve.VMConfig{"name": "fresh", "digest": "d", "smbios1": "uuid=ours"}
			switch failAt {
			case "only-the-cloud-init-slot": // Proxmox's own drive on scsi1, a disk on every slot a CD is offered
				cfg["scsi1"] = "local:vm-7-cloudinit,media=cdrom"
				for _, slot := range []string{"ide2", "ide0", "ide1", "ide3", "sata0", "scsi30"} {
					cfg[slot] = "local:vm-7-disk-1,size=8G"
				}
			case "disk-in-freed-slot":
				cfg["ide2"] = "local:vm-7-cloudinit,media=cdrom"
			}
			reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
			mux := http.NewServeMux()
			mux.HandleFunc("/api2/json/cluster/status", func(w http.ResponseWriter, r *http.Request) {
				reply(w, []map[string]any{{"type": "cluster", "name": "test", "quorate": 1}, {"type": "node", "name": "n1", "nodeid": 1, "ip": "192.0.2.10"}})
			})
			mux.HandleFunc("/api2/json/storage/iso", func(w http.ResponseWriter, r *http.Request) { reply(w, map[string]any{"type": "dir", "path": "/test"}) })
			mux.HandleFunc("/api2/json/nodes/n1/storage/iso/upload", func(w http.ResponseWriter, r *http.Request) {
				f, h, err := r.FormFile("filename")
				if err != nil {
					t.Error(err)
					http.Error(w, "bad multipart", 400)
					return
				}
				defer f.Close()
				var rows []pve.SeedArtifact
				if err := db.C("pveSeedArtifact").Find(ctx, pgdoc.M{"volume": "iso:iso/" + h.Filename}, &rows); err != nil || len(rows) != 1 || !rows[0].MutationPending {
					t.Error("upload before durable journal+mutation fence")
				}
				if failAt == "upload-refused" {
					http.Error(w, "refused", http.StatusForbidden)
					return
				}
				if failAt == "upload-null" {
					reply(w, nil)
					return
				}
				if failAt == "other-vm" { // the number is another server's by the time the file is there
					cfg["smbios1"] = "uuid=theirs"
				}
				if failAt == "disk-in-slot" || failAt == "disk-in-each-slot" { // disks added in Proxmox meanwhile
					cfg["ide2"] = "local:vm-7-disk-1,size=8G"
				}
				if failAt == "disk-in-each-slot" {
					for _, slot := range []string{"ide0", "ide1", "ide3", "sata0", "scsi30"} {
						cfg[slot] = "local:vm-7-disk-1,size=8G"
					}
				}
				reply(w, "UPID:n1:0:0:0:imgcopy::t:")
			})
			mux.HandleFunc("/api2/json/nodes/n1/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					reply(w, cfg)
					return
				}
				if failAt == "other-vm" || failAt == "disk-in-each-slot" {
					t.Error("a write to another server, or over a disk")
				}
				var rows []pve.SeedArtifact
				if err := db.C("pveSeedArtifact").Find(ctx, pgdoc.M{"seedId": "source"}, &rows); err != nil || len(rows) != 1 || !rows[0].MutationPending {
					t.Error("attach before durable journal")
				}
				if failAt == "attach-refused" {
					http.Error(w, "refused", 403)
					return
				}
				if failAt == "attach-500" {
					http.Error(w, "no answer from the worker", 500)
					return
				}
				if failAt == "attach-null" {
					reply(w, nil)
					return
				}
				_ = r.ParseForm()
				if slot := r.Form.Get("delete"); slot != "" {
					delete(cfg, slot)
					if failAt == "disk-in-freed-slot" { // a disk added in Proxmox right after the drop
						cfg[slot] = "local:vm-7-disk-1,size=8G"
					}
				}
				for _, slot := range []string{"ide2", "ide0", "scsi1"} {
					if cd := r.Form.Get(slot); cd != "" {
						cfg[slot] = cd
					}
				}
				reply(w, "UPID:n1:0:0:0:qmconfig:7:t:")
			})
			mux.HandleFunc("/api2/json/nodes/n1/tasks/", func(w http.ResponseWriter, r *http.Request) {
				reply(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			svc, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			svc.SeedArtifacts = pve.NewSeedArtifactRepo(db)
			volume, err := svc.AttachSeedISO(ctx, "n1", 7, "iso", pve.Seed{MetaData: `{"instance-id":"iid-a"}`, UserData: "#cloud-config\n{}\n"}, pve.SeedArtifact{SeedID: "source", ProjectID: "p", InstanceID: "iid-a", VMUUID: "ours"})
			attached := slices.Contains([]string{"success", "disk-in-slot", "only-the-cloud-init-slot", "disk-in-freed-slot"}, failAt)
			var noSlot *pve.ConflictError
			if (err == nil) != attached || errors.Is(err, pve.ErrOtherVM) != (failAt == "other-vm") || errors.As(err, &noSlot) != (failAt == "disk-in-each-slot") {
				t.Fatalf("unexpected attach outcome: %v", err)
			}
			if failAt == "only-the-cloud-init-slot" && cfg.Str("scsi1") != volume+",media=cdrom" {
				t.Fatalf("the CD did not take the slot of the cloud-init drive: %v", cfg)
			}
			if (failAt == "disk-in-slot" || failAt == "disk-in-freed-slot") && (cfg.Str("ide2") != "local:vm-7-disk-1,size=8G" || cfg.Str("ide0") != volume+",media=cdrom") {
				t.Fatalf("the CD took a disk's slot: %v", cfg)
			}
			rows, err := svc.SeedArtifacts.ForSeed(ctx, "svc", "source")
			if err != nil || len(rows) != 1 || rows[0].Volume != volume {
				t.Fatal("artifact lost at crash boundary")
			}
			if attached {
				if rows[0].State != "attached" || rows[0].MutationPending {
					t.Fatal("successful task not committed")
				}
			} else if rows[0].MutationPending != (failAt != "upload-refused" && failAt != "attach-refused" && failAt != "other-vm" && failAt != "disk-in-each-slot") {
				t.Fatal("an uncertain mutation, and only that, must require reconciliation")
			}
		})
	}
}

// PVE upload is not proxyto=node: an API on pve1 runs imgcopy and copies the
// seed to pve2. Only after that pve1 task completes may pve2's config attach it.
func TestSeedAttachCrossNodeUploadWorker(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	// ide2 has a disk, which the CD must not replace: it goes on ide0.
	const disk = "local-zfs:vm-7-disk-0,size=10G"
	cfg := pve.VMConfig{"name": "fixture", "digest": "d", "boot": "order=ide2", "ide2": disk}
	var events []string
	polls := 0
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	mux := http.NewServeMux()
	mux.HandleFunc("/api2/json/nodes/pve2/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reply(w, cfg)
			return
		}
		if polls < 2 {
			t.Error("attach before upload task completed")
		}
		_ = r.ParseForm()
		for k, v := range r.Form {
			cfg[k] = v[0]
		}
		events = append(events, "attach-pve2")
		reply(w, "UPID:pve2:0:0:0:qmconfig:7:t:")
	})
	mux.HandleFunc("/api2/json/nodes/pve2/storage/iso/upload", func(w http.ResponseWriter, r *http.Request) {
		f, h, err := r.FormFile("filename")
		if err != nil {
			t.Error(err)
			http.Error(w, "bad multipart", 400)
			return
		}
		defer f.Close()
		var rows []pve.SeedArtifact
		if err := db.C("pveSeedArtifact").Find(ctx, pgdoc.M{"volume": "iso:iso/" + h.Filename}, &rows); err != nil || len(rows) != 1 || !rows[0].MutationPending {
			t.Error("upload before durable journal")
		}
		events = append(events, "upload-target-pve2")
		reply(w, "UPID:pve1:0020BF34:01544F11:6AF17B5C:imgcopy::proxcloud@pve!platform:")
	})
	mux.HandleFunc("/api2/json/nodes/pve1/tasks/", func(w http.ResponseWriter, r *http.Request) {
		polls++
		if polls == 1 {
			events = append(events, "poll-pve1-running")
			reply(w, map[string]any{"status": "running"})
			return
		}
		events = append(events, "poll-pve1-OK")
		reply(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
	})
	mux.HandleFunc("/api2/json/nodes/pve2/tasks/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "imgcopy") {
			t.Error("upload task polled on target instead of worker")
		}
		events = append(events, "config-pve2-OK")
		reply(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	svc, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	svc.SeedArtifacts = pve.NewSeedArtifactRepo(db)
	volume, err := svc.AttachSeedISO(ctx, "pve2", 7, "iso", pve.Seed{MetaData: `{"instance-id":"iid-a"}`, UserData: "#cloud-config\n{}\n"}, pve.SeedArtifact{SeedID: "source", ProjectID: "p", InstanceID: "iid-a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(events, ",") != "upload-target-pve2,poll-pve1-running,poll-pve1-OK,attach-pve2,config-pve2-OK" {
		t.Fatalf("unexpected ordering: %v", events)
	}
	if cfg.Str("ide2") != disk || cfg.Str("ide0") != volume+",media=cdrom" {
		t.Fatalf("config %v: want the disk still on ide2 and the CD on ide0", cfg)
	}
	rows, err := svc.SeedArtifacts.ForSeed(ctx, "svc", "source")
	if err != nil || len(rows) != 1 || rows[0].Volume != volume || rows[0].State != "attached" || rows[0].MutationPending {
		t.Fatal("cross-node attachment not committed")
	}
}

func TestReconcileInterruptedSeedUpload(t *testing.T) {
	for _, tc := range []struct {
		name, uuid, listLock, configLock             string
		uploadStatus                                 int
		noRecordedUUID, otherCluster                 bool
		free, running, lostReply, refused, wantClear bool
	}{
		{name: "gone", free: true, wantClear: true},
		{name: "replaced", uuid: "theirs", wantClear: true},
		{name: "still alive on another node", uuid: "ours"},
		{name: "no readable identity"},
		{name: "no recorded identity", noRecordedUUID: true, uuid: "theirs"},
		{name: "replacement locked in list", uuid: "theirs", listLock: "backup"},
		{name: "replacement locked in config", uuid: "theirs", configLock: "backup"},
		{name: "another cluster", otherCluster: true, free: true},
		{name: "upload worker still running", free: true, running: true},
		{name: "upload reply lost", free: true, lostReply: true},
		{name: "upload outcome uncertain after 500", free: true, uploadStatus: http.StatusInternalServerError},
		{name: "upload validation rejected", free: true, uploadStatus: http.StatusBadRequest, refused: true, wantClear: true},
		{name: "upload unauthorized", free: true, uploadStatus: http.StatusUnauthorized, refused: true, wantClear: true},
		{name: "upload forbidden", free: true, uploadStatus: http.StatusForbidden, refused: true, wantClear: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := freshPG(t)
			var reconciling atomic.Bool
			initialUUID := "ours"
			if tc.noRecordedUUID {
				initialUUID = ""
			}
			const upload = "UPID:n2:0:0:0:imgcopy::t:"
			reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api2/json/cluster/status", func(w http.ResponseWriter, r *http.Request) {
				cluster := "test"
				if tc.otherCluster && reconciling.Load() {
					cluster = "other"
				}
				reply(w, []map[string]any{{"type": "cluster", "name": cluster, "quorate": 1}, {"type": "node", "name": "n1", "nodeid": 1, "ip": "192.0.2.10"}, {"type": "node", "name": "n2", "nodeid": 2, "ip": "192.0.2.11"}})
			})
			mux.HandleFunc("GET /api2/json/cluster/nextid", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("vmid") != "7" {
					t.Error("did not check the journaled VM ID")
				}
				if tc.free {
					reply(w, "7")
				} else {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"errors":{"vmid":"VM 7 already exists"}}`)
				}
			})
			mux.HandleFunc("GET /api2/json/cluster/resources", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("type") == "node" {
					reply(w, []pve.ClusterResource{{Type: "node", Node: "n2", Status: "online"}})
					return
				}
				reply(w, []pve.ClusterResource{{Type: "qemu", VMID: 7, Node: "n2", Name: "same-name", Lock: tc.listLock}})
			})
			mux.HandleFunc("GET /api2/json/storage", func(w http.ResponseWriter, r *http.Request) {
				reply(w, []map[string]any{{"storage": "iso", "type": "dir", "path": "/test"}})
			})
			mux.HandleFunc("GET /api2/json/nodes/n1/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
				if reconciling.Load() {
					t.Error("read the old VM node instead of the live one")
				}
				reply(w, pve.VMConfig{"name": "same-name", "smbios1": "uuid=" + initialUUID})
			})
			mux.HandleFunc("GET /api2/json/nodes/n2/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
				reply(w, pve.VMConfig{"name": "same-name", "smbios1": "uuid=" + tc.uuid, "lock": tc.configLock})
			})
			mux.HandleFunc("POST /api2/json/nodes/n1/storage/iso/upload", func(w http.ResponseWriter, r *http.Request) {
				if tc.uploadStatus != 0 {
					w.WriteHeader(tc.uploadStatus)
					fmt.Fprint(w, `{"errors":{"storage":"upload rejected"}}`)
				} else if tc.lostReply {
					reply(w, nil)
				} else {
					reply(w, upload)
				}
			})
			mux.HandleFunc("GET /api2/json/nodes/n2/tasks/"+upload+"/status", func(w http.ResponseWriter, r *http.Request) {
				if !reconciling.Load() {
					http.Error(w, "status unavailable", http.StatusInternalServerError)
				} else if tc.running {
					reply(w, pve.TaskStatus{Status: "running"})
				} else {
					reply(w, pve.TaskStatus{Status: "stopped", ExitStatus: "copy failed"})
				}
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			svc, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			svc.SeedArtifacts = pve.NewSeedArtifactRepo(db)
			if _, err := svc.AttachSeedISO(ctx, "n1", 7, "iso", pve.Seed{MetaData: "instance-id: test"}, pve.SeedArtifact{VMUUID: initialUUID}); err == nil {
				t.Fatal("upload unexpectedly finished")
			}
			if pending, err := svc.SeedArtifacts.ServerMutationUnknown(ctx, "svc", "7", "ours"); err != nil || pending == tc.refused {
				t.Fatalf("after upload: pending=%v, want %v, err=%v", pending, !tc.refused, err)
			}
			reconciling.Store(true)
			if err := svc.ReconcileSeedUploads(ctx); err != nil {
				t.Fatal(err)
			}
			if pending, err := svc.SeedArtifacts.ServerMutationUnknown(ctx, "svc", "7", "ours"); err != nil || pending == tc.wantClear {
				t.Fatalf("after sync: pending=%v, want %v, err=%v", pending, !tc.wantClear, err)
			}
		})
	}
}

// The sync ends the fence of a config write that failed or whose wait was cut, on the task's own end and the VM's config.
// It never touches the ISO: any request but the ones below fails the test.
func TestReconcileInterruptedSeedAttachment(t *testing.T) {
	for _, tc := range []struct {
		name, uuid, lock              string // of the VM the number holds at the sync, "" = none
		effectiveUUID                 string // while its pending change of the identity is uuid
		landed                        string // the views of the config that name the CD
		owner                         string // of the claim: a durable operation's stays its own
		drop, running, lost           bool
		alive                         bool // the holder still runs, without its lock
		wantClear                     bool
		configStatus, effectiveStatus int
	}{
		{name: "failed, VM gone", wantClear: true},
		{name: "failed, number reused", uuid: "theirs", wantClear: true},
		{name: "failed, CD not in the config", uuid: "ours", wantClear: true},
		{name: "failed drop of the old drive", drop: true, uuid: "ours", wantClear: true},
		{name: "CD in the config", uuid: "ours", landed: "pending effective"},
		{name: "CD attached, its removal pending", uuid: "ours", landed: "effective"},
		{name: "CD pending", uuid: "ours", landed: "pending"},
		{name: "new identity pending", uuid: "theirs", effectiveUUID: "ours", landed: "effective"},
		{name: "effective config unreadable", uuid: "ours", effectiveStatus: http.StatusInternalServerError},
		{name: "holder without its lock", uuid: "ours", drop: true, alive: true, wantClear: true},
		{name: "durable operation", owner: "rebuild:1", wantClear: true},
		{name: "VM locked", uuid: "ours", lock: "backup"},
		{name: "config unreadable", uuid: "ours", configStatus: http.StatusInternalServerError},
		{name: "still running", running: true},
		{name: "reply lost", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := freshPG(t)
			var syncing atomic.Bool
			var volume string
			var svc *pve.Service
			const upload, config = "UPID:n1:0:0:0:imgcopy::t:", "UPID:n1:0:0:0:qmconfig:7:t:"
			reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api2/json/cluster/status", func(w http.ResponseWriter, r *http.Request) {
				reply(w, []map[string]any{{"type": "cluster", "name": "test", "quorate": 1}, {"type": "node", "name": "n1", "nodeid": 1, "ip": "192.0.2.10"}})
			})
			mux.HandleFunc("GET /api2/json/storage", func(w http.ResponseWriter, r *http.Request) {
				reply(w, []map[string]any{{"storage": "iso", "type": "dir", "path": "/test"}})
			})
			mux.HandleFunc("GET /api2/json/nodes/n1/storage/iso/content", func(w http.ResponseWriter, r *http.Request) { reply(w, []any{}) })
			mux.HandleFunc("GET /api2/json/cluster/nextid", func(w http.ResponseWriter, r *http.Request) {
				if tc.uuid == "" {
					reply(w, "7")
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":{"vmid":"VM 7 already exists"}}`)
			})
			mux.HandleFunc("GET /api2/json/cluster/resources", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("type") == "node" {
					reply(w, []pve.ClusterResource{{Type: "node", Node: "n1", Status: "online"}})
					return
				}
				reply(w, []pve.ClusterResource{{Type: "qemu", VMID: 7, Node: "n1"}})
			})
			mux.HandleFunc("GET /api2/json/nodes/n1/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
				if !syncing.Load() {
					cfg := pve.VMConfig{"digest": "d", "smbios1": "uuid=ours"}
					if tc.drop {
						cfg["ide2"] = "local:vm-7-cloudinit,media=cdrom"
					}
					reply(w, cfg)
					return
				}
				view, status, uuid := "pending", tc.configStatus, tc.uuid
				if r.URL.Query().Get("current") == "1" {
					view, status, uuid = "effective", tc.effectiveStatus, cmp.Or(tc.effectiveUUID, tc.uuid)
				}
				if status != 0 {
					http.Error(w, "unreadable", status)
					return
				}
				cfg := pve.VMConfig{"smbios1": "uuid=" + uuid, "lock": tc.lock}
				if strings.Contains(tc.landed, view) {
					cfg["ide2"] = volume + ",media=cdrom"
				}
				reply(w, cfg)
			})
			mux.HandleFunc("POST /api2/json/nodes/n1/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
				if (r.FormValue("delete") != "") != tc.drop {
					t.Error("not the write of this case")
				}
				if tc.lost {
					reply(w, nil)
					return
				}
				reply(w, config)
			})
			mux.HandleFunc("POST /api2/json/nodes/n1/storage/iso/upload", func(w http.ResponseWriter, r *http.Request) { reply(w, upload) })
			mux.HandleFunc("GET /api2/json/nodes/n1/tasks/"+upload+"/status", func(w http.ResponseWriter, r *http.Request) {
				reply(w, pve.TaskStatus{Status: "stopped", ExitStatus: "OK"})
			})
			mux.HandleFunc("GET /api2/json/nodes/n1/tasks/"+config+"/status", func(w http.ResponseWriter, r *http.Request) {
				if syncing.Load() && tc.running {
					reply(w, pve.TaskStatus{Status: "running"})
					return
				}
				if tc.alive {
					if syncing.CompareAndSwap(false, true) { // the drive is dropped; the next write of the holder is the CD's
						if _, err := db.Pool.Exec(ctx, `SELECT pg_terminate_backend(a.pid) FROM pg_stat_activity a JOIN pg_locks l ON a.pid=l.pid WHERE a.datname=current_database() AND a.pid<>pg_backend_pid() AND l.locktype='advisory' AND l.granted`); err != nil {
							t.Error(err)
						}
						if err := svc.ReconcileSeedUploads(ctx); err != nil {
							t.Error(err)
						}
					}
					reply(w, pve.TaskStatus{Status: "stopped", ExitStatus: "OK"})
					return
				}
				reply(w, pve.TaskStatus{Status: "stopped", ExitStatus: "unable to open file"})
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			var err error
			svc, err = pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			svc.SeedArtifacts = pve.NewSeedArtifactRepo(db)
			volume, err = svc.AttachSeedISO(ctx, "n1", 7, "iso", pve.Seed{MetaData: "instance-id: test"}, pve.SeedArtifact{SeedID: "source", VMUUID: "ours"})
			if err == nil {
				t.Fatal("the attachment unexpectedly finished")
			}
			if pending, err := svc.SeedArtifacts.ServerMutationUnknown(ctx, "svc", "7", "ours"); err != nil || pending == tc.alive {
				t.Fatalf("before the sync: pending=%v, err=%v", pending, err)
			}
			if !tc.alive { // a holder that died there leaves its claim too
				rows, err := svc.SeedArtifacts.ForSeed(ctx, "svc", "source")
				if err != nil || len(rows) != 1 || rows[0].Claim == "" {
					t.Fatalf("the journal does not name the claim: %+v, %v", rows, err)
				}
				mustInsert(t, db, "pveSeedOperation", pgdoc.M{"_id": "svc", "serviceId": "svc", "claim": rows[0].Claim, "owner": tc.owner})
			}
			syncing.Store(true)
			if err := svc.ReconcileSeedUploads(ctx); (err != nil) != (tc.configStatus+tc.effectiveStatus != 0) {
				t.Fatal(err)
			}
			free := svc.SeedArtifacts.Locked(ctx, "svc", func(context.Context) error { return nil })
			if tc.wantClear && tc.owner == "" && free != nil || (!tc.wantClear || tc.owner != "") && !errors.Is(free, pve.ErrSeedOperationPending) {
				t.Fatalf("the next seed write of the provider: %v", free)
			}
			if pending, err := svc.SeedArtifacts.ServerMutationUnknown(ctx, "svc", "7", "ours"); err != nil || pending == tc.wantClear {
				t.Fatalf("after the sync: pending=%v, want %v, err=%v", pending, !tc.wantClear, err)
			}
			rows, err := svc.SeedArtifacts.ForSeed(ctx, "svc", "source")
			if err != nil || len(rows) != 1 || rows[0].State != "uploaded" || (rows[0].ConfigTask == "") != (tc.wantClear || tc.lost) {
				t.Fatalf("journal after the sync: %+v, %v", rows, err)
			}
		})
	}
}

func TestSyncJobReconcilesInterruptedSeedUpload(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	svc, _, _, done := artifactPVE(t, db, nil)
	defer done()
	mustInsert(t, db, "externalService", pgdoc.M{"_id": svc.ServiceID, "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "proxmox"}})
	a, err := svc.SeedArtifacts.Prepare(ctx, svc.C, pve.SeedArtifact{
		ServiceID: svc.ServiceID, Node: "n1", ServerID: "7",
		MutationPending: true, UploadTask: "UPID:n1:0:0:0:imgcopy::t:",
	}, "iso")
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := svc.SeedArtifacts.ServerMutationUnknown(ctx, svc.ServiceID, "7", ""); err != nil || !pending {
		t.Fatalf("before sync: pending=%v, want true, err=%v", pending, err)
	}
	es := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))
	job := syncjob.New(project.NewRepo(db), es, cloud.NewRepo(db), nil).
		WithProxmoxFactory(func(*externalservice.ExternalService) (*pve.Service, error) { return svc, nil })
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	var saved pve.SeedArtifact
	if ok, err := db.C("pveSeedArtifact").Get(ctx, a.ID, &saved); err != nil || !ok || saved.MutationPending || saved.UploadTask != "" {
		t.Fatalf("after sync: found=%v, pending=%v, task=%q, err=%v", ok, saved.MutationPending, saved.UploadTask, err)
	}
}

func TestSeedArtifactLocksCommitIndependentlyAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	r1, r2 := pve.NewSeedArtifactRepo(db), pve.NewSeedArtifactRepo(db)
	var inside atomic.Int32
	errs := make(chan error, 12)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := r1
			if i%2 == 0 {
				r = r2
			}
			errs <- r.Locked(ctx, "svc", func(ctx context.Context) error {
				if inside.Add(1) != 1 {
					return fmt.Errorf("seed operations overlapped")
				}
				defer inside.Add(-1)
				return r.Locked(ctx, "svc", func(ctx context.Context) error {
					return db.C("seedLockProgress").Upsert(ctx, fmt.Sprint(i), pgdoc.M{"done": true})
				})
			})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if count, err := db.C("seedLockProgress").Count(ctx, pgdoc.M{}); err != nil || count != 12 {
		t.Fatal("progress was not committed under advisory lock")
	}
}
