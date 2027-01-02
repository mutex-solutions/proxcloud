//go:build integration

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

func TestMediaRecovery(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, nil)
	const up = "UPID:entry:1:2:3:imgcopy::portal@pve!media:"
	const lostUP = "UPID:dest:1:2:3:imgcopy::portal@pve!media:"
	cluster := strings.Repeat("b", 64)
	file := ""
	fault := ""
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("recovery repeated a provider mutation: %s %s", r.Method, r.URL.Path)
		}
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		removed := strings.HasPrefix(fault, "node-lost")
		offline := fault == "node-offline"
		if (removed || offline) && strings.HasPrefix(path, "/nodes/dest/") {
			w.WriteHeader(595)
			return
		}
		var data any
		switch path {
		case "/nodes":
			nodes := []pgdoc.M{{"node": "entry", "status": "online"}}
			if !removed {
				status := "online"
				if offline {
					status = "offline"
				}
				nodes = append(nodes, pgdoc.M{"node": "dest", "status": status})
			}
			data = nodes
		case "/cluster/status":
			members := []pgdoc.M{{"name": "entry", "type": "node"}}
			if !removed || fault == "node-lost-inconsistent" {
				members = append(members, pgdoc.M{"name": "dest", "type": "node"})
			}
			data = members
		case "/cluster/resources":
			data = []pgdoc.M{{"type": "qemu", "vmid": 9, "node": "dest", "pool": "pc-project", "lock": "rollback"}}
		case "/nodes/dest/qemu/9/config":
			data = pgdoc.M{"name": "web", "lock": "rollback"}
		case "/nodes/dest/qemu/9/pending":
			data = []pgdoc.M{}
		case "/access/permissions":
			path := r.URL.Query().Get("path")
			data = pgdoc.M{path: pgdoc.M{"Sys.Audit": 1, "Datastore.Audit": 1}}
			if fault == "storage-forbidden" && path == "/storage/iso" || fault == "node-lost-forbidden" && path == "/nodes/entry" {
				data = pgdoc.M{path: pgdoc.M{}}
			}
		case "/nodes/dest/certificates/info", "/nodes/entry/certificates/info":
			fp := cluster
			if fault == "node-lost-other-ca" {
				fp = strings.Repeat("c", 64)
			}
			data = []pgdoc.M{{"filename": "pve-root-ca.pem", "fingerprint": fp}}
		case "/storage":
			data = []pgdoc.M{{"storage": "iso", "type": "dir", "path": "/media", "nodes": "dest"}}
			if strings.HasPrefix(fault, "storage-") || offline || removed {
				data = []pgdoc.M{}
			}
			if fault == "backing" || fault == "backing-running" || fault == "node-lost-repointed" {
				data = []pgdoc.M{{"storage": "iso", "type": "dir", "path": "/other", "nodes": "dest"}}
			}
		case "/storage/iso": // the portal has Datastore.Audit, not Datastore.Allocate
			w.WriteHeader(http.StatusForbidden)
			return
		case "/nodes/entry/tasks", "/nodes/dest/tasks":
			data = []pgdoc.M{}
			if (fault == "tasks" || fault == "node-lost-tasks") && path == "/nodes/entry/tasks" {
				data = nil
			}
		case "/nodes/entry/tasks/" + up + "/status":
			data = pgdoc.M{"status": "stopped", "exitstatus": "OK", "type": "imgcopy"}
			if fault == "running" || fault == "backing-running" || fault == "node-lost-running" {
				data = pgdoc.M{"status": "running"}
			}
		case "/nodes/dest/storage":
			data = []pgdoc.M{{"storage": "iso", "active": 1, "enabled": 1, "content": "iso"}}
			if fault == "inactive" {
				data = []pgdoc.M{}
			}
		case "/nodes/dest/storage/iso/content":
			data = []pgdoc.M{}
			if file != "" {
				data = []pgdoc.M{{"volid": "iso:iso/" + file, "content": "iso", "size": 42, "ctime": 1234}}
			}
			if fault == "older" {
				data = []pgdoc.M{{"volid": "iso:iso/" + file, "content": "iso", "size": 42, "ctime": 999}}
			}
			if fault == "inventory" {
				data = []pgdoc.M{{"content": "iso"}}
			}
		default:
			t.Errorf("unexpected read %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(pgdoc.M{"data": data})
	}))
	defer site.Close()
	h := serverJobHandler(ctx, t, db, jobs, site.URL)
	repo := media.NewRepo(db)
	if err := repo.Ensure(ctx); err != nil { // as cmd/api does at startup
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h.SetPVEMedia(repo, dir)
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := h.pveFor(es)
	if err != nil {
		t.Fatal(err)
	}
	ps.WorkLocks = db
	ps.UploadHold = func(ctx context.Context) error { return repo.UploadHold(ctx, es.ID) }
	backing, err := ps.C.MediaBacking(ctx, "dest", "iso")
	if err != nil {
		t.Fatal(err)
	}
	root, volume, err := media.UploadVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	newStage := func(source, state, task string) media.Row {
		t.Helper()
		id := pgdoc.NewID()
		name := "pc-iso-" + id
		if err := root.WriteFile(name, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		fi, err := root.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		row := media.Row{ID: id, ServiceID: es.ID, ProjectID: "project", State: state, Source: source, Size: 42, StagingBytes: 64, StageVolume: volume, StageInode: fmt.Sprintf("%x", fi.Sys().(*syscall.Stat_t).Ino)}
		if source == media.CatalogSource {
			row.ProjectID = ""
		}
		if state == media.Checking {
			row.ClusterKey, row.SHA256 = cluster, strings.Repeat("a", 64)
			row.Attempts = []media.Attempt{{Name: "pc-" + id + "-1.iso", Node: "dest", Storage: "iso", Size: 42, Backing: backing, StartedAt: time.Unix(1000, 0).UTC(), UPID: task, TaskNodes: "dest,entry"}}
		}
		if err := repo.Insert(ctx, &row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	get := func(row media.Row) media.Row {
		t.Helper()
		got, err := repo.Get(ctx, es.ID, row.ProjectID, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	t.Run("eject requires attached or reserved media", func(t *testing.T) {
		caps := map[string]any{"ejectMedia": map[string]any{"available": true}}
		srv := map[string]any{"capabilities": caps}
		cr := &cloud.CloudResource{ID: pgdoc.NewID(), ServiceID: es.ID, ProjectID: "project", Data: map[string]any{"server": srv}}
		vm := &pve.ClusterResource{Status: "stopped"}
		for _, owner := range []string{"other-project", ""} {
			row := &media.Row{ID: pgdoc.NewID(), ServiceID: es.ID, ProjectID: owner, State: media.Ready,
				UsedBy: []string{cr.ID}, PendingAttach: map[string]string{cr.ID: "attempt"}}
			if err := repo.Insert(ctx, row); err != nil {
				t.Fatal(err)
			}
			h.stampReservedMediaEject(ctx, cr, vm)
			if _, got := caps["ejectMedia"]; got != (owner == "") {
				t.Fatalf("eject capability = %t for owner %q", got, owner)
			}
		}
	})
	recover := func() { h.recoverMedia(ctx, slog.Default(), "") }
	orphan := newStage(media.URLSource, media.Fetching, "")
	known := newStage(media.URLSource, media.Checking, up)
	lost := newStage(media.CatalogSource, media.Checking, "")
	file = known.Attempts[0].Name
	fault = "running"
	h.mediaDir = t.TempDir()
	if err := os.Chmod(h.mediaDir, 0700); err != nil {
		t.Fatal(err)
	}
	recover()
	if get(orphan).StagingBytes != 64 || get(lost).StagingBytes != 64 || get(known).State != media.Checking {
		t.Fatal("other volume or running task was accepted")
	}
	h.mediaDir = dir
	if err := h.withMediaLock(ctx, orphan.ID, func(context.Context) error { recover(); return nil }); err != nil {
		t.Fatal(err)
	}
	if get(orphan).State != media.Fetching {
		t.Fatal("recovery ignored the media lock")
	}
	t.Run("live URL fetch", func(t *testing.T) {
		f, err := root.OpenFile("pc-iso-"+orphan.ID, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close() // simulate process loss before cleanup
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		fetch := func(ctx context.Context) (media.Staged, func(context.Context) error, error) {
			var held int
			if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND granted`).Scan(&held); err != nil || held != 0 {
				t.Fatalf("download held %d advisory locks: %v", held, err)
			}
			recover()
			if err := h.removeMedia(ctx, es, orphan.ProjectID, orphan.ID); !errors.Is(err, media.ErrState) {
				t.Fatalf("DELETE during fetch: %v", err)
			}
			now, err := repo.Get(ctx, es.ID, orphan.ProjectID, orphan.ID)
			if err != nil || now.State != media.Fetching || now.StagingBytes != orphan.StagingBytes {
				t.Fatalf("interrupted live fetch: %+v, %v", now, err)
			}
			return media.Staged{File: f}, nil, nil
		}
		err = h.stageAndPushURL(ctx, orphan.ID, fetch, func(ctx context.Context, staged media.Staged) error {
			if err := h.withMediaLock(ctx, orphan.ID, func(context.Context) error { return nil }); !errors.Is(err, media.ErrState) {
				t.Fatalf("provider push missing media lock: %v", err)
			}
			// Seven other completions took the remaining lock sessions.
			life, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			for i := range 7 {
				unlock, ok, err := db.TryAdvisoryLock(life, fmt.Sprint("completion-", i))
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
				defer unlock()
			}
			h.mediaUploadLife = life
			defer func() { h.mediaUploadLife = nil }()
			if _, err := h.pushMedia(ctx, ps, es, orphan, staged, h.mediaNode); err == nil || life.Err() != nil {
				t.Fatalf("provider lock did not fail promptly: %v, %v", err, life.Err())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	if now := get(lost); now.StagingBytes != 0 || now.QuotaBytes() != 42 || !now.InFlight() || now.State != media.Checking {
		t.Fatalf("lost provider hold: %+v", now)
	}
	if _, err := root.Stat("pc-iso-" + lost.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("catalog stage left: %v", err)
	}
	fault = ""
	_, release, err := ps.LockMediaRecovery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recover()
	release()
	if get(known).State != media.Checking {
		t.Fatal("recovery did not serialize with uploads")
	}
	if now := get(orphan); now.State != media.Failed || now.Size != 0 || now.StagingBytes != 0 || now.QuotaBytes() != 0 {
		t.Fatalf("orphan quota not released: %+v", now)
	}
	recover()
	if now := get(known); now.State != media.Ready || now.Volume != "iso:iso/"+file || now.Attempts[0].CTime != 1234 || now.QuotaBytes() != 42 {
		t.Fatalf("known task not recovered: %+v", now)
	}
	file = ""
	in := MediaResolution{Attempt: lost.Attempts[0].Name, ClusterKey: cluster, Backing: backing, Outcome: "absent", Actor: "manager"}
	for _, f := range []string{"tasks", "inventory", "inactive", "backing", "attempt", "present"} {
		fault = f
		request := in
		if f == "attempt" {
			request.Attempt = "stale"
		}
		if f == "present" {
			file = in.Attempt
		}
		if _, err := h.ResolveMedia(ctx, es, lost.ID, request); !errors.Is(err, media.ErrState) || !errors.Is(repo.UploadHold(ctx, es.ID), media.ErrUploadHold) {
			t.Fatalf("%s released fence: %v", f, err)
		}
	}
	fault, file = "", ""
	if state, err := h.ResolveMedia(ctx, es, lost.ID, in); err != nil || state != media.Failed || get(lost).QuotaBytes() != 0 || repo.UploadHold(ctx, es.ID) != nil {
		t.Fatalf("absent not resolved: %s, %v", state, err)
	}
	if n, err := h.audit.Count(ctx, audit.Filter{ActorID: in.Actor, Action: "RESOLVE_ISO_COPY", ResourceID: lost.ID}); err != nil || n != 1 {
		t.Fatalf("audit count %d: %v", n, err)
	}
	present := newStage(media.URLSource, media.Checking, "")
	in.ProjectID, in.Attempt, in.Outcome = present.ProjectID, present.Attempts[0].Name, "present"
	file = in.Attempt
	fault = "older"
	if _, err := h.ResolveMedia(ctx, es, present.ID, in); !errors.Is(err, media.ErrState) {
		t.Fatalf("accepted file predating this attempt: %v", err)
	}
	fault = ""
	if state, err := h.ResolveMedia(ctx, es, present.ID, in); err != nil || state != media.Ready {
		t.Fatalf("present not verified: %s %v", state, err)
	}
	recover()
	if now := get(present); now.QuotaBytes() != 42 || now.Volume != "iso:iso/"+file || now.StagingBytes != 0 {
		t.Fatalf("provider file not retained: %+v", now)
	}
	// A guest is in the way: the operator reads which one, in every pass.
	var held *pve.MediaHeldError
	if err := h.removeMedia(ctx, es, present.ProjectID, present.ID); !errors.Is(err, media.ErrState) || !errors.As(err, &held) || held.VMID != 9 {
		t.Fatalf("removal with a locked server: %v", err)
	}
	var logged bytes.Buffer
	h.recoverMedia(ctx, slog.New(slog.NewTextHandler(&logged, nil)), "")
	if got := logged.String(); !strings.Contains(got, "vmid=9") || !strings.Contains(got, "qm unlock 9") || !strings.Contains(got, present.ID) {
		t.Fatalf("recovery does not name the guest: %q", got)
	}
	// The storage delete finished, but the API died before clearing the row.
	file = ""
	recover()
	if _, err := repo.Get(ctx, es.ID, present.ProjectID, present.ID); !errors.Is(err, media.ErrNotFound) {
		t.Fatalf("delete not resumed: %v", err)
	}
	// The storage was repointed while a removal was pending: only the operator can say that the copy is gone.
	for _, source := range []string{media.URLSource, media.CatalogSource} {
		stuck := newStage(source, media.Checking, up)
		a := stuck.Attempts[0]
		stuck, err := repo.Edit(ctx, es.ID, stuck.ProjectID, stuck.ID, func(r *media.Row) error {
			r.State, r.StagingBytes, r.Volume, r.Node, r.ReadyAt = media.Deleting, 0, "iso:iso/"+a.Name, a.Node, time.Now().Add(-time.Hour).UTC()
			r.Attempts[0].Settled, r.Attempts[0].CTime = true, 1234
			if source == media.CatalogSource {
				r.AcceptedBy, r.AcceptedAt, r.CatalogReleaseID, r.CatalogProvenance = "operator", time.Now(), "release", &media.CatalogProvenance{ReleaseID: "release"}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		gone := MediaResolution{ProjectID: stuck.ProjectID, Attempt: a.Name, ClusterKey: cluster, Backing: backing, Outcome: "gone", Actor: "manager"}
		file, fault = a.Name, ""
		if _, err := h.ResolveMedia(ctx, es, stuck.ID, gone); !errors.Is(err, media.ErrState) {
			t.Fatalf("%s: wrote off a file that is still there: %v", source, err)
		}
		fault = "backing"
		if err := h.withMediaLock(ctx, stuck.ID, func(ctx context.Context) error {
			return h.removeMediaLocked(ctx, es, stuck.ProjectID, stuck.ID)
		}); !errors.Is(err, media.ErrState) || get(stuck).State != media.Deleting {
			t.Fatalf("%s: removal on another storage: %v", source, err)
		}
		other := gone
		other.Backing = "other"
		if _, err := h.ResolveMedia(ctx, es, stuck.ID, other); !errors.Is(err, media.ErrState) {
			t.Fatalf("%s: wrong backing accepted: %v", source, err)
		}
		if state, err := h.ResolveMedia(ctx, es, stuck.ID, gone); err != nil || state != "deleted" {
			t.Fatalf("%s: %s, %v", source, state, err)
		}
		if _, err := repo.Get(ctx, es.ID, stuck.ProjectID, stuck.ID); !errors.Is(err, media.ErrNotFound) {
			t.Fatalf("%s: row left: %v", source, err)
		}
		if n, err := h.audit.Count(ctx, audit.Filter{ActorID: "manager", Action: "RESOLVE_ISO_COPY", ResourceID: stuck.ID}); err != nil || n != 1 {
			t.Fatalf("%s: audit count %d: %v", source, n, err)
		}
		charges := int64(1)
		if source == media.CatalogSource {
			charges = 0
		}
		if n, err := db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": "media-" + stuck.ID}); err != nil || n != charges {
			t.Fatalf("%s: final storage charge recorded %d times: %v", source, n, err)
		}
	}
	for _, tc := range []struct {
		source, task, gone string
		refuse             []string
	}{
		{media.URLSource, up, "storage-removed", []string{"backing-running"}},
		{media.CatalogSource, "", "backing", nil},
		{media.URLSource, up, "node-lost", []string{"node-offline", "node-lost-running", "node-lost-other-ca", "node-lost-repointed"}},
		{media.URLSource, lostUP, "node-lost", []string{"node-offline", "node-lost-inconsistent"}},
		{media.CatalogSource, "", "node-lost", []string{"node-offline", "node-lost-forbidden", "node-lost-tasks"}},
	} {
		stuck := newStage(tc.source, media.Checking, tc.task)
		a := stuck.Attempts[0]
		gone := MediaResolution{ProjectID: stuck.ProjectID, Attempt: a.Name, ClusterKey: cluster, Backing: backing, Outcome: "gone", Actor: "manager"}
		fault, file = tc.gone, ""
		if _, err := h.ResolveMedia(ctx, es, stuck.ID, gone); !errors.Is(err, media.ErrState) {
			t.Fatalf("wrote off a row while its staging hold remained: %v", err)
		}
		if err := h.cleanURLStage(ctx, stuck); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"", "inactive", "storage-forbidden"} {
			fault = f
			if _, err := h.ResolveMedia(ctx, es, stuck.ID, gone); !errors.Is(err, media.ErrState) {
				t.Fatalf("wrote off a row without confirmed storage loss (%q): %v", f, err)
			}
		}
		for _, f := range tc.refuse {
			fault = f
			if _, err := h.ResolveMedia(ctx, es, stuck.ID, gone); !errors.Is(err, media.ErrState) || !errors.Is(repo.UploadHold(ctx, es.ID), media.ErrUploadHold) {
				t.Fatalf("%s released upload hold: %v", f, err)
			}
		}
		fault = tc.gone
		if state, err := h.ResolveMedia(ctx, es, stuck.ID, gone); err != nil || state != "deleted" {
			t.Fatalf("%s (%s): %s, %v", tc.source, tc.gone, state, err)
		}
		if _, err := repo.Get(ctx, es.ID, stuck.ProjectID, stuck.ID); !errors.Is(err, media.ErrNotFound) || repo.UploadHold(ctx, es.ID) != nil {
			t.Fatalf("checking row or upload hold remains: %v", err)
		}
		if n, err := h.audit.Count(ctx, audit.Filter{ActorID: gone.Actor, Action: "RESOLVE_ISO_COPY", ResourceID: stuck.ID}); err != nil || n != 1 {
			t.Fatalf("%s: audit count %d: %v", tc.source, n, err)
		}
	}
	fault, file = "", ""
	// Both files were stored, but only the removed one has an end to bill.
	if get(known).Meter() == nil {
		t.Fatal("recovered copy is not billed")
	}
	if n, err := db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": "media-" + present.ID}); err != nil || n != 1 {
		t.Fatalf("final storage charge recorded %d times: %v", n, err)
	}
}

// The import read its provider before the lock that the provider's removal takes too.
func TestMediaIsNotAdmittedForARemovedProvider(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, nil)
	h := serverJobHandler(ctx, t, db, jobs, "http://127.0.0.1:1")
	repo := media.NewRepo(db)
	if err := repo.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h.SetPVEMedia(repo, t.TempDir())
	services := db.C("externalService")
	if err := services.Upsert(ctx, "iso", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "proxmox", "media": pgdoc.M{"offered": true, "storage": "iso", "stagingGiB": 1}}}); err != nil {
		t.Fatal(err)
	}
	es, err := h.esSvc.Get(ctx, "iso")
	if err != nil {
		t.Fatal(err)
	}
	admit := func(release string) error {
		return h.reserveMedia(ctx, nil, es, &media.Row{ID: pgdoc.NewID(), ServiceID: "iso", Source: media.CatalogSource, CatalogReleaseID: release, State: media.Fetching}, h.mediaDir, 42)
	}
	if err := admit("one"); err != nil {
		t.Fatalf("a provider that is there: %v", err)
	}
	if _, err := services.DeleteByID(ctx, "iso"); err != nil {
		t.Fatal(err)
	}
	if err := admit("two"); err == nil {
		t.Fatal("an ISO row for a removed provider")
	}
	if rows, err := repo.ListCatalog(ctx, "iso"); err != nil || len(rows) != 1 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
}
