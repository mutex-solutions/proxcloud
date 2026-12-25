//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// TestPlatformDatabaseEngines: spec.databases at the save. An unknown engine is refused; an installed platform whose
// BOM has no operator is refused with the upgrade that brings it; a PUT without the block keeps the engines; and an
// engine whose operator a run took on cannot be dropped.
func TestPlatformDatabaseEngines(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	enc := textcrypt.New("test-key")
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-pve", "name": "lab", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
		"provider": "proxmox", "region": "lab", "apiUrl": "https://127.0.0.1:1", "tokenId": "proxcloud@pve!platform", "importStorage": "nas-templates",
		"network": pgdoc.M{"cidrPool": "10.100.0.0/16"}}, "secret": pgdoc.M{"tokenSecret": enc.Encrypt(portalToken)}})
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "admin-sub", "role": "ADMIN"})
	store := platformlife.NewStore(db, enc)
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()),
		externalservice.NewService(externalservice.NewRepo(db), enc), "", "", "")
	h.SetPlatform(store)
	router := chi.NewRouter()
	h.Routes(router)
	const base = "/admin/platform/installations"
	body := func(rev int64, block string) string {
		return strings.Replace(platformBody("10.200.200.1", 2, rev), `"spec":{`, `"spec":{`+block, 1)
	}
	call := func(method, path, input string, status int, want string) platformlife.Installation {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(input))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub"})))
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: %d %s, want %d %q", method, path, w.Code, w.Body, status, want)
		}
		var a struct {
			Data platformlife.Installation `json:"data"`
		}
		if status == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
				t.Fatal(err)
			}
		}
		return a.Data
	}
	engines := func(in platformlife.Installation) []string {
		if in.Spec.Databases == nil {
			return nil
		}
		return in.Spec.Databases.Engines
	}
	const mariadb = `"databases":{"engines":["mariadb"]},`
	call(http.MethodPost, base, body(0, `"databases":{"engines":["oracle"]},`), http.StatusBadRequest, `is not one of mariadb`)
	in := call(http.MethodPost, base, body(0, ""), http.StatusOK, "")
	if in.Spec.Databases != nil {
		t.Fatalf("a spec without the block: %+v", in.Spec.Databases)
	}
	one := base + "/" + in.ID
	status := func(release, sha string, engines ...string) {
		t.Helper()
		if ok, err := db.C(platformlife.InstallationCollection).SetByID(ctx, in.ID, pgdoc.M{"status": pgdoc.M{"phase": "ready",
			"bom": pgdoc.M{"release": release, "sha256": sha}, "databaseEngines": engines}}, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	prev, err := platformlife.Previous()
	if err != nil {
		t.Fatal(err)
	}
	old := prev[slices.IndexFunc(prev, func(b platformlife.Embedded) bool { return b.Release == "0.15.3" })]
	status(old.Release, old.SHA256)
	call(http.MethodPut, one, body(1, mariadb), http.StatusBadRequest, "(release 0.15.3) has no operator for mariadb. Upgrade the platform to release")

	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	status(cur.Release, cur.SHA256)
	if got := engines(call(http.MethodPut, one, body(1, mariadb), http.StatusOK, "")); !slices.Equal(got, []string{"mariadb"}) {
		t.Fatalf("saved: %v", got)
	}
	if got := engines(call(http.MethodPut, one, body(2, ""), http.StatusOK, "")); !slices.Equal(got, []string{"mariadb"}) {
		t.Fatalf("a PUT without the block: %v", got)
	}
	status(cur.Release, cur.SHA256, "mariadb")
	call(http.MethodPut, one, body(3, `"databases":{},`), http.StatusConflict, "spec.databases.engines (mariadb")
	// Before a run took the engine on, an empty block takes it out.
	status(cur.Release, cur.SHA256)
	if got := engines(call(http.MethodPut, one, body(3, `"databases":{},`), http.StatusOK, "")); len(got) != 0 {
		t.Fatalf("an empty block: %v", got)
	}
}

// TestMariaDBRoomOfARunAndOfAnOperator: a run and an operator both write the databases provider, and neither takes back what
// the other one wrote about the room for a MariaDB backup, whichever commits first. A page that was open across an apply
// sends the figures it read, or none, and changes nothing; another figure is one set by hand; 0 or null takes it away.
func TestMariaDBRoomOfARunAndOfAnOperator(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	enc := textcrypt.New("test-key")
	repo := admin.NewRepo(db)
	h := admin.NewHandler(repo, nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()),
		externalservice.NewService(externalservice.NewRepo(db), enc), "", "", "")
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "admin-sub", "role": "ADMIN"})
	if err := db.C("externalService").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	h.Routes(router)
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	bom := cur.BOM.For(platformlife.Spec{Databases: &platformlife.DatabasesSpec{Engines: []string{"mariadb"}}})
	run := func(ctx context.Context, disk int) string {
		t.Helper()
		_, body := platformlife.ProviderBodies(bom, platformlife.RenderInput{ID: "pi-1", Name: "lab", Region: "lab", RegionName: "Lab",
			Cluster: platformlife.RenderCluster{NodeGroups: []platformlife.RenderNodeGroup{{Name: platformlife.GroupDBaaS, Count: 2, DiskGiB: disk}}}}, "kubeconfig-0123456789")
		id, err := h.PlatformRegister(ctx, body)
		if err != nil {
			t.Error(err)
		}
		return id
	}
	id := run(ctx, 160)
	config := func() map[string]any {
		t.Helper()
		doc, err := repo.FindDoc(ctx, "externalService", id)
		if err != nil || doc == nil {
			t.Fatal(doc, err)
		}
		return doc["config"].(map[string]any)["database"].(map[string]any)
	}
	want := func(when, figures string) {
		t.Helper()
		if c := config(); fmt.Sprint(c["mariadbStagingGi"], " ", c["mariadbStagingGiByRun"]) != figures {
			t.Errorf("%s: %v, the run's note %v, want %s", when, c["mariadbStagingGi"], c["mariadbStagingGiByRun"], figures)
		}
	}
	// save sends the database block that a page read, with these keys changed. before runs once the save has read the row.
	save := func(read, change map[string]any, before func()) {
		t.Helper()
		block := map[string]any{}
		for _, from := range []map[string]any{read, change} {
			for k, v := range from {
				if block[k] = v; v == "left out" {
					delete(block, k)
				}
			}
		}
		raw, err := json.Marshal(map[string]any{"name": "lab Databases", "config": map[string]any{"database": block}})
		if err != nil {
			t.Fatal(err)
		}
		body := io.MultiReader(readFunc(func([]byte) (int, error) { before(); return 0, io.EOF }), strings.NewReader(string(raw)))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/admin/service/"+id, body).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub"})))
		if w.Code != http.StatusOK {
			t.Fatalf("save: %d %s", w.Code, w.Body)
		}
	}
	nothing := func() {}
	want("an install with 160 GiB", "80 80")

	opened := config()
	run(ctx, 40)
	save(opened, map[string]any{"lbAddressPool": "other"}, nothing)
	want("a page open since before the disk shrank", "20 20")
	if config()["lbAddressPool"] != "other" {
		t.Error("the rest of that save is lost")
	}
	save(config(), map[string]any{"mariadbStagingGi": "left out", "mariadbStagingGiByRun": "left out"}, nothing)
	want("a save that says nothing of it", "20 20")
	save(config(), nil, func() { run(ctx, 160) })
	want("a run while a save is on its way", "80 80")
	save(config(), map[string]any{"mariadbStagingGi": 60}, func() { run(ctx, 40) })
	want("set by hand while a run writes", "60 20")
	run(ctx, 320)
	want("by hand, and an apply", "60 20")
	// The block sent back as it was read, with the figure that the last run wrote: meant, not left from an older page.
	save(config(), map[string]any{"mariadbStagingGi": 20}, nothing)
	want("the figure of the last run in the place of one by hand", "20 20")
	save(config(), map[string]any{"mariadbStagingGi": 60}, nothing)
	for _, none := range []any{0, nil} {
		save(config(), map[string]any{"mariadbStagingGi": none}, nothing)
		want("taken away", "<nil> 20")
		save(config(), map[string]any{"mariadbStagingGi": 60}, nothing)
	}
	save(config(), map[string]any{"mariadbStagingGi": 0}, nothing)
	run(ctx, 320)
	want("the apply after that", "160 160")

	// The operator's figure is committed while the run waits for the row.
	done := make(chan struct{})
	if err := db.WithTx(ctx, func(tx context.Context) error {
		var row pgdoc.M
		if _, err := db.C("externalService").GetForUpdate(tx, id, &row); err != nil {
			return err
		}
		go func() { defer close(done); run(ctx, 40) }()
		time.Sleep(300 * time.Millisecond) // the run has listed the providers by now
		row["config"].(map[string]any)["database"].(map[string]any)["mariadbStagingGi"] = 60
		return repo.ReplaceDoc(tx, "externalService", id, row)
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	want("set by hand just before a run", "60 160")
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }
