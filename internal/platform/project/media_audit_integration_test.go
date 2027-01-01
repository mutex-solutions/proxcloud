//go:build integration

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

// Who added, completed and deleted an ISO is in the audit log, once for each request that did it. A refused request is not,
// and no event names the URL an ISO came from.
func TestMediaAuditEvents(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	const task = "UPID:pve1:0020BF34:01544F11:6AF17B5C:imgcopy::portal@pve!test:"
	iso := make([]byte, 64<<10)
	copy(iso[16*2048+1:], "CD001")
	ctime := time.Now().Unix() + 60
	var stored atomic.Value
	stored.Store("")
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		switch path {
		case "/nodes":
			data = []pgdoc.M{{"node": "pve1", "status": "online"}}
		case "/nodes/pve1/version": // the build that customer ISOs are qualified on
			data = pgdoc.M{"version": "9.3.1", "release": "9.3", "repoid": "4cbab754a7da645d"}
		case "/nodes/pve1/apt/versions":
			data = []pgdoc.M{{"Package": "qemu-server", "CurrentState": "Installed", "Version": "9.2.24"}, {"Package": "libpve-storage-perl", "CurrentState": "Installed", "Version": "9.1.26"}}
		case "/nodes/pve1/storage":
			data = []pgdoc.M{{"storage": "media", "type": "dir", "content": "iso", "active": 1, "enabled": 1, "total": 1 << 40, "avail": 1 << 39}}
		case "/nodes/pve1/status":
			data = pgdoc.M{"rootfs": pgdoc.M{"total": 1 << 40, "avail": 1 << 39}}
		case "/storage":
			data = []pgdoc.M{{"storage": "media", "type": "dir", "content": "iso", "nodes": "pve1", "path": "/mnt/iso"}}
		case "/cluster/status":
			data = []pgdoc.M{{"name": "pve1", "type": "node", "local": 1}}
		case "/nodes/pve1/certificates/info":
			data = []pgdoc.M{{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}}
		case "/access/permissions":
			data = pgdoc.M{r.URL.Query().Get("path"): pgdoc.M{"Sys.Audit": 1, "Datastore.Audit": 1}}
		case "/nodes/pve1/tasks/" + task + "/status":
			data = pgdoc.M{"status": "stopped", "exitstatus": "OK"}
		case "/nodes/pve1/tasks", "/cluster/resources":
			data = []pgdoc.M{}
		case "/nodes/pve1/storage/media/upload":
			_, header, err := r.FormFile("filename")
			if err != nil {
				t.Error(err)
				return
			}
			stored.Store(header.Filename)
			data = task
		case "/nodes/pve1/storage/media/content":
			files := []pgdoc.M{}
			if name := stored.Load().(string); name != "" {
				files = append(files, pgdoc.M{"volid": "media:iso/" + name, "content": "iso", "size": len(iso), "ctime": ctime})
			}
			data = files
		default:
			if r.Method == http.MethodDelete && path == "/nodes/pve1/storage/media/content/iso/"+stored.Load().(string) {
				stored.Store("")
				data = task
				break
			}
			t.Errorf("unexpected request %s %s", r.Method, path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(pgdoc.M{"data": data})
	}))
	defer site.Close()
	if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config": pgdoc.M{"provider": "proxmox",
		"media": pgdoc.M{"offered": true, "storage": "media", "stagingGiB": 20, "maxGiB": 1}}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "svc", "provider": "proxmox"}}}, nil); err != nil {
		t.Fatal(err)
	}
	h := serverJobHandler(ctx, t, db, jobs, site.URL)
	powerReadHandler(t, ctx, db, h)
	repo, dir := media.NewRepo(db), t.TempDir()
	if err := repo.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h.SetPVEMedia(repo, dir)
	h.EnableMediaUploads(ctx, true)
	h.mediaOpen = func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error) {
		return &safeurl.Source{Size: int64(len(iso)), Body: io.NopCloser(strings.NewReader(string(iso)))}, nil
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := h.pveFor(es)
	if err != nil {
		t.Fatal(err)
	}
	ps.WorkLocks = db
	ps.UploadHold = func(ctx context.Context) error { return repo.UploadHold(ctx, "svc") }
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: r.Header.Get("sub"), Issuer: "test"})))
		})
	})
	h.Routes(router)
	api := httptest.NewServer(router)
	defer api.Close()
	call := func(sub, method, path, body string, want int) string {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, api.URL+"/project/p1/media"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("sub", sub)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s as %s: %d %s, want %d", method, path, sub, resp.StatusCode, b, want)
		}
		var out struct {
			Data struct{ ID string } `json:"data"`
		}
		_ = json.Unmarshal(b, &out)
		return out.Data.ID
	}
	type event struct{ action, id, source, outcome string }
	var want []event
	check := func() {
		t.Helper()
		evs := auditEvents(t, db, "p1", len(want))
		for i, ev := range evs {
			got := event{ev.Action, ev.ResourceID, fmt.Sprint(ev.ResourceMetadata["source"]), ev.Outcome}
			if got != want[i] || ev.ResourceType != "MEDIA" || ev.Actor == nil || ev.Actor.ID != "alice" || ev.EventContext != audit.ContextProject ||
				ev.ResourceMetadata["serviceId"] != "svc" || ev.ResourceDisplayName == "" {
				t.Errorf("event %d: %+v, want %+v", i, ev, want[i])
			}
		}
		if raw, _ := json.Marshal(evs); strings.Contains(string(raw), "example.org") || strings.Contains(string(raw), "signature") {
			t.Errorf("an event names the source URL: %s", raw)
		}
	}

	upload := fmt.Sprintf(`{"name":"Upload","sizeBytes":%d,"acceptedLicence":true}`, len(iso))
	call("mallory", http.MethodPost, "", upload, http.StatusNotFound)
	id := call("alice", http.MethodPost, "", upload, http.StatusCreated)
	want = append(want, event{"CREATE", id, media.UploadSource, audit.OutcomeSuccess})
	call("alice", http.MethodPost, "/"+id+"/complete", "", http.StatusConflict) // no bytes yet
	call("alice", http.MethodPut, "/"+id+"/content?offset=0", string(iso), http.StatusNoContent)
	check()
	call("alice", http.MethodPost, "/"+id+"/complete", "", http.StatusCreated)
	want = append(want, event{"COMPLETE_UPLOAD", id, media.UploadSource, audit.OutcomeSuccess})
	check()
	if _, err := repo.Edit(ctx, "svc", "p1", id, func(r *media.Row) error { r.UsedBy = []string{"server"}; return nil }); err != nil {
		t.Fatal(err)
	}
	call("alice", http.MethodDelete, "/"+id, "", http.StatusConflict)
	if _, err := repo.Edit(ctx, "svc", "p1", id, func(r *media.Row) error { r.UsedBy = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	call("alice", http.MethodDelete, "/"+id, "", http.StatusNoContent)
	want = append(want, event{"DELETE", id, media.UploadSource, audit.OutcomeSuccess})
	check()

	// While a copy may still occupy the spool a new import waits. Its source is not contacted.
	pending := media.Row{ID: pgdoc.NewID(), ServiceID: "svc", ProjectID: "p2", State: media.Checking, Source: media.URLSource}
	if err := repo.Insert(ctx, &pending); err != nil {
		t.Fatal(err)
	}
	open := h.mediaOpen
	h.mediaOpen = func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error) {
		t.Error("the source of a refused import was contacted")
		return nil, io.ErrUnexpectedEOF
	}
	call("alice", http.MethodPost, "", `{"name":"Import","url":"https://example.org/a.iso","acceptedLicence":true}`, http.StatusConflict)
	check()
	h.mediaOpen = open
	if _, err := repo.Edit(ctx, "svc", "p2", pending.ID, func(r *media.Row) error { r.State = media.Failed; return nil }); err != nil {
		t.Fatal(err)
	}

	id = call("alice", http.MethodPost, "", `{"name":"Import","url":"https://example.org/a.iso?signature=s3cr3t","acceptedLicence":true}`, http.StatusCreated)
	want = append(want, event{"CREATE", id, media.URLSource, audit.OutcomeSuccess})
	check()
}
