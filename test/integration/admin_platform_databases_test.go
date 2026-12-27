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
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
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

// sellMariaDBFixture is what the operator console's own functions read and send, which
// web/admin/e2e-smoke/platform-sell-mariadb.mock.spec.ts holds them to: the settings of a platform as the API answers them, with MariaDB's
// operator set through the API of 0.17, the settings with the tick "Sell MariaDB" set and taken away, and the two entries of
// the databases provider by which the page says what customers can create now.
type sellMariaDBFixture struct {
	Stored  json.RawMessage `json:"stored"`
	Tick    json.RawMessage `json:"tick"`
	Untick  json.RawMessage `json:"untick"`
	OnSale  map[string]any  `json:"onSale"`
	OffSale map[string]any  `json:"offSale"`
}

// TestSellMariaDBFromTheConsoleToTheCustomer follows the tick "Sell MariaDB" the whole way: the JSON of the console through the
// save, the Check and the plan, the settings that were stored through the renderer onto the row of the databases provider, and
// the customer's create of a MariaDB database, which is taken with the tick and refused without it. The platform starts on
// 0.17.1 with the operator set through the API, where nothing is on sale and nothing goes on sale by the upgrade. What a
// run hands the renderer is TestApplyAddsADatabaseOperator (internal/platformlife).
func TestSellMariaDBFromTheConsoleToTheCustomer(t *testing.T) {
	ctx := t.Context()
	raw, err := os.ReadFile("../../web/admin/e2e-smoke/platform-sell-mariadb.json")
	if err != nil {
		t.Fatal(err)
	}
	var console sellMariaDBFixture
	if err := json.Unmarshal(raw, &console); err != nil {
		t.Fatal(err)
	}

	// This build's BOM with the database chart MariaDB is sold with, whatever it pins today.
	saved := platformlife.Current
	t.Cleanup(func() { platformlife.Current = saved })
	cur, err := saved()
	if err != nil {
		t.Fatal(err)
	}
	pin := func(version string) {
		b := *cur.BOM
		b.TenantCharts.Database.Version = version
		platformlife.Current = func() (platformlife.Embedded, error) { return platformlife.Embedded{SHA256: cur.SHA256, BOM: &b}, nil }
	}
	pin("0.7.0")

	customer, kubes, rows := dbRig(t, "db")
	db := rows.DB()
	enc := textcrypt.New("test-key")
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-pve", "name": "lab", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
		"provider": "proxmox", "region": "r1", "apiUrl": "https://127.0.0.1:1", "tokenId": "proxcloud@pve!platform", "importStorage": "nas-templates",
		"network": pgdoc.M{"cidrPool": "10.100.0.0/16"}}, "secret": pgdoc.M{"tokenSecret": enc.Encrypt(portalToken)}})
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "admin-sub", "role": "ADMIN"})
	mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "all", "name": "Everywhere", "enabled": true, "accessMode": "PUBLIC"})
	if err := db.C("pricePlanRule").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	store := platformlife.NewStore(db, enc)
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, pricing.NewRepo(db), nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()),
		externalservice.NewService(externalservice.NewRepo(db), enc), "", "", "")
	h.SetPlatform(store)
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		c, err := pve.New(es.PVEConfig())
		return &pve.Service{C: c, ServiceID: es.ID}, err
	})
	router := chi.NewRouter()
	h.Routes(router)
	operator := func(method, path, body string, want int, out any) string {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub"})))
		if w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), &struct {
				Data any `json:"data"`
			}{out}); err != nil {
				t.Fatal(err)
			}
		}
		return w.Body.String()
	}

	// A platform that 0.17.1 installed, with the operator set through the API.
	var in platformlife.Installation
	operator(http.MethodPost, "/admin/platform/installations", strings.Replace(platformBody("10.200.200.1", 2, 0), `"spec":{`, `"spec":{"databases":{"engines":["mariadb"]},`, 1), http.StatusOK, &in)
	one := "/admin/platform/installations/" + in.ID
	previous, err := platformlife.Previous()
	if err != nil {
		t.Fatal(err)
	}
	v0171 := previous[slices.IndexFunc(previous, func(b platformlife.Embedded) bool { return b.Release == "0.17.1" })]
	runs := func(b platformlife.Embedded) { // what a run records at its end
		t.Helper()
		if ok, err := db.C(platformlife.InstallationCollection).SetByID(ctx, in.ID, pgdoc.M{"status": pgdoc.M{"phase": "ready", "bom": pgdoc.M{"release": b.Release, "sha256": b.SHA256},
			"databaseEngines": []string{"mariadb"}, "components": []any{pgdoc.M{"name": "mariadb-operator", "cluster": "workload"}}, "providers": pgdoc.M{"database": "db"}}}, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	runs(v0171)
	if ok, err := db.C("externalService").SetByID(ctx, "db", pgdoc.M{"config.platformInstallationId": in.ID}, nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var stored map[string]any
	if err := json.Unmarshal(console.Stored, &stored); err != nil {
		t.Fatal(err)
	}
	// The settings now are those the console started from, with this in the place of the databases block.
	databases := func(when string, want map[string]any) {
		t.Helper()
		stored["databases"] = want
		var got struct {
			Spec map[string]any `json:"spec"`
		}
		if operator(http.MethodGet, one, "", http.StatusOK, &got); !reflect.DeepEqual(got.Spec, stored) {
			a, _ := json.Marshal(got.Spec)
			b, _ := json.Marshal(stored)
			t.Fatalf("%s the API answers\n%s\nwant\n%s", when, a, b)
		}
	}
	databases("before the first save", map[string]any{"engines": []any{"mariadb"}})
	save := func(spec json.RawMessage, want int) string { // InstallSteps.tsx, the body of a save
		t.Helper()
		in, err := store.Get(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(map[string]any{"name": in.Name, "spec": spec, "rev": in.Rev})
		if err != nil {
			t.Fatal(err)
		}
		return operator(http.MethodPut, one, string(body), want, nil)
	}
	// apply is stage register of a run: the settings that are stored, rendered on the BOM the platform is on.
	apply := func(b platformlife.Embedded) {
		t.Helper()
		in, err := store.Get(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, body := platformlife.ProviderBodies(b.BOM.For(in.Spec), platformlife.RenderInput{ID: in.ID, ServiceID: "svc-pve", Name: in.Name, Region: "r1", RegionName: "r1", Databases: in.Spec.Databases,
			Cluster: platformlife.RenderCluster{NodeGroups: []platformlife.RenderNodeGroup{{Name: platformlife.GroupDBaaS, Nodes: []string{"pve1"}, Count: 1, DiskGiB: 40}}}}, clusterAt(platformlife.WorkloadServer(in.Spec.Clusters[0].Endpoint)))
		if id, err := h.PlatformRegister(ctx, body); err != nil || id != "db" {
			t.Fatal(id, err)
		}
	}
	entry := func() any { // what the page reads for "On sale now" and "Installed, not on sale"
		t.Helper()
		var es struct {
			Config struct {
				Database struct {
					Engines map[string]any `json:"engines"`
				} `json:"database"`
			} `json:"config"`
		}
		operator(http.MethodGet, "/admin/service/db", "", http.StatusOK, &es)
		return es.Config.Database.Engines["mariadb"]
	}
	// page is what the provider's page sends when it was opened now (web/admin/src/pages/system/dbaasForm.ts): the chart, and the
	// database block without what a run owns. without is an engine that was not there yet.
	page := func(without string) string {
		t.Helper()
		var es struct {
			Config map[string]any `json:"config"`
		}
		operator(http.MethodGet, "/admin/service/db", "", http.StatusOK, &es)
		database := es.Config["database"].(map[string]any)
		delete(database, platformlife.StagingKey)
		delete(database, platformlife.StagingRunKey)
		engines := database["engines"].(map[string]any)
		delete(engines, without)
		for _, e := range engines {
			delete(e.(map[string]any), "closed")
		}
		raw, err := json.Marshal(map[string]any{"name": "db", "config": map[string]any{"argocd": es.Config["argocd"], "database": database}})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	row := func() string {
		t.Helper()
		var plan platformlife.Plan
		operator(http.MethodGet, one+"/plan", "", http.StatusOK, &plan)
		for _, c := range plan.Changes {
			if c.Name == "databases.mariadb" {
				return c.From + " > " + c.To + ": " + c.Impact
			}
		}
		return ""
	}
	check := func(id string) string {
		t.Helper()
		var got struct {
			Checks []platformlife.Check `json:"checks"`
		}
		operator(http.MethodPost, one+"/preflight", "", http.StatusOK, &got)
		for _, c := range got.Checks {
			if c.ID == id {
				return c.Status + ": " + c.Message
			}
		}
		return ""
	}
	create := func(name string, want int, says string) {
		t.Helper()
		if code, body := customer(http.MethodPost, "/project/p1/cloud?serviceId=db", mariaRequest(t, name, 1, nil)); code != want || !strings.Contains(body, says) {
			t.Fatalf("the customer creates %s: %d %s, want %d %q", name, code, body, want, says)
		}
	}

	// On 0.17.1 the tick is refused with the way out, and an apply sells nothing.
	if got := save(console.Tick, http.StatusBadRequest); !strings.Contains(got, "pins database chart 0.6.2, and MariaDB is sold from chart 0.7.0 on. Upgrade the platform to release "+cur.Release+" first") {
		t.Fatalf("the tick on 0.17.1: %s", got)
	}
	create("before", http.StatusBadRequest, "is not offered by this provider")
	// The first registration of the engine, while a save of the provider that had read the row before is on its way.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/admin/service/db", io.MultiReader(readFunc(func([]byte) (int, error) { apply(v0171); return 0, io.EOF }), strings.NewReader(`{"name":"db"}`))).
		WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub"})))
	if w.Code != http.StatusOK {
		t.Fatalf("the save: %d %s", w.Code, w.Body)
	}
	beforeUpgrade := page("")
	if !strings.Contains(beforeUpgrade, `"chartVersion":"0.6.2"`) {
		t.Fatalf("that save took back the chart of the run: %s", beforeUpgrade)
	}
	if got := entry(); !reflect.DeepEqual(got, console.OffSale) {
		t.Fatalf("after an apply on 0.17.1: %v, the console expects %v", got, console.OffSale)
	}
	// The upgrade alone puts nothing on sale.
	now, _ := platformlife.Current()
	runs(now)
	apply(now)
	if got := entry(); !reflect.DeepEqual(got, console.OffSale) || row() != "" || check("database-price") != "" {
		t.Fatalf("after the upgrade: %v, the plan %q, the Check %q", got, row(), check("database-price"))
	}
	create("upgraded", http.StatusBadRequest, "is not offered for new databases here")

	// The tick, saved: the plan and the Check say what comes and that nobody would pay for it, and nothing is on sale yet.
	save(console.Tick, http.StatusOK)
	databases("with the tick", map[string]any{"engines": []any{"mariadb"}, "offer": []any{"mariadb"}})
	if got := row(); !strings.HasPrefix(got, "not on sale > on sale: ") || !strings.Contains(got, "billed as zero") {
		t.Errorf("the plan without a price rule: %q", got)
	}
	if got := check("database-price"); !strings.HasPrefix(got, "warn: No price rule") {
		t.Errorf("the Check without a price rule: %q", got)
	}
	create("saved", http.StatusBadRequest, "is not offered for new databases here")
	mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "r1", "pricePlanId": "all", "name": "databases", "resourceType": "database_cluster", "timeUnit": "hour",
		"prices": []any{pgdoc.M{"attributeName": "vcpus_total", "tiers": []any{pgdoc.M{"value": "0.01"}}}}})
	if got := row(); !strings.HasPrefix(got, "not on sale > on sale: ") || strings.Contains(got, "price") {
		t.Errorf("the plan with a price rule: %q", got)
	}
	if got := check("database-price"); !strings.HasPrefix(got, "ok: ") {
		t.Errorf("the Check with a price rule: %q", got)
	}

	// The apply puts it on sale, and the customer's database runs on the chart that the release pins.
	apply(now)
	if got := entry(); !reflect.DeepEqual(got, console.OnSale) || row() != "" {
		t.Fatalf("on sale: %v, the console expects %v; the plan after it %q", got, console.OnSale, row())
	}
	// The provider's page, opened before the upgrade and saved now: it would move the next database to the chart from then.
	if got := operator(http.MethodPut, "/admin/service/db", beforeUpgrade, http.StatusConflict, nil); !strings.Contains(got, "opened before an upgrade of the platform") {
		t.Fatalf("a page from before the upgrade: %s", got)
	}
	// And one opened before the engine was there, which sends the catalog without it.
	operator(http.MethodPut, "/admin/service/db", page("mariadb"), http.StatusOK, nil)
	if got := entry(); !reflect.DeepEqual(got, console.OnSale) {
		t.Fatalf("after a save of a page without the engine: %v", got)
	}
	create("sold", http.StatusOK, `"engine":"mariadb"`)
	apps := kubes["db"].apps
	if len(apps) != 1 {
		t.Fatalf("%d Applications", len(apps))
	}
	for _, app := range apps {
		source := app["spec"].(map[string]any)["source"].(map[string]any)
		if source["targetRevision"] != "0.7.0" || source["helm"].(map[string]any)["valuesObject"].(map[string]any)["engine"] != "mariadb" {
			t.Errorf("the customer's Application: %v", source)
		}
	}

	// The tick taken away stops the next create, after its apply and not before, and the customer's database stays.
	save(console.Untick, http.StatusOK)
	databases("without the tick", map[string]any{"engines": []any{"mariadb"}}) // no engine on sale is stored as none
	if got := row(); !strings.HasPrefix(got, "on sale > not on sale: ") {
		t.Errorf("the plan of the sale's end: %q", got)
	}
	create("not yet applied", http.StatusOK, "")
	apply(now)
	if got := entry(); !reflect.DeepEqual(got, console.OffSale) || row() != "" {
		t.Fatalf("off sale: %v, the plan after it %q", got, row())
	}
	create("off sale", http.StatusBadRequest, "is not offered for new databases here")
	// The provider's page sends no word about the sale, so a save of it puts nothing on sale again.
	operator(http.MethodPut, "/admin/service/db", `{"config":{"database":{"storageClasses":["std"],"engines":{"postgresql":{"versions":["18"],"default":"18"},"mariadb":{"versions":["11.8"],"default":"11.8","replicas":[1,3]}}}}}`, http.StatusOK, nil)
	if got := entry(); !reflect.DeepEqual(got, console.OffSale) {
		t.Fatalf("after a save of the provider's page: %v", got)
	}
	create("off sale still", http.StatusBadRequest, "is not offered for new databases here")
	if len(kubes["db"].apps) != 2 {
		t.Errorf("the customer's databases: %d", len(kubes["db"].apps))
	}
	// And put back.
	save(console.Tick, http.StatusOK)
	apply(now)
	create("again", http.StatusOK, "")

	// The versions in the entry are the operator's. The price is asked of those that customers can create, and with none of them
	// nobody is told that the engine is on sale.
	if ok, err := db.C("pricePlanRule").SetByID(ctx, "r1", pgdoc.M{"filters": []any{pgdoc.M{"attributeName": "version", "operator": "eq", "value": "11.8"}}}, nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	versions := func(list string) {
		t.Helper()
		operator(http.MethodPut, "/admin/service/db", `{"config":{"database":{"storageClasses":["std"],"engines":{"postgresql":{"versions":["18"]},"mariadb":{"versions":`+list+`,"default":"11.8","replicas":[1,3]}}}}}`, http.StatusOK, nil)
	}
	for list, want := range map[string]string{`["11.8"]`: "ok: ", `["11.8","10.6"]`: "ok: ", `["11.4","11.8"]`: "warn: No price rule of an enabled public price plan matches MariaDB 11.4 databases"} {
		if versions(list); !strings.HasPrefix(check("database-price"), want) || row() != "" || check("database-versions") != "" {
			t.Errorf("versions %s: %q %q, the plan %q", list, check("database-price"), check("database-versions"), row())
		}
	}
	versions(`["10.6"]`)
	if got := row(); !strings.HasPrefix(got, "not on sale > not on sale: ") || !strings.Contains(got, "out of support (10.6)") {
		t.Errorf("the plan with a retired version only: %q", got)
	}
	if got := check("database-versions"); !strings.HasPrefix(got, "warn: ") || check("database-price") != "" {
		t.Errorf("the Check with a retired version only: %q %q", got, check("database-price"))
	}
	if got := operator(http.MethodGet, "/admin/setup/status", "", http.StatusOK, nil); !strings.Contains(got, `"restoreOnlyDatabaseEngines":["mariadb"],"unpricedDatabaseEngines":[]`) {
		t.Errorf("the setup status with a retired version only: %s", got)
	}
	create("retired", http.StatusBadRequest, "is not offered for engine mariadb")
	versions(`["11.8"]`)
	create("corrected", http.StatusOK, "")

	// FerretDB needs no operator, so no run writes its entry: here too its line taken out ends its sale, also where it was closed
	// and opened again before. The entry of MariaDB, which that save leaves out as well, is the runs' and stays.
	ferretdb := strings.NewReplacer(`"mariadb"`, `"ferretdb"`, `"11.8"`, `"2.7"`).Replace(mariaRequest(t, "documents", 1, nil))
	for _, tc := range []struct {
		entry string
		want  int
		says  string
	}{
		{`,"ferretdb":{"versions":["2.7"],"default":"2.7","replicas":[1],"closed":true}`, http.StatusBadRequest, "is not offered for new databases here"},
		{``, http.StatusBadRequest, "is not offered by this provider"},
		{`,"ferretdb":{"versions":["2.7"],"default":"2.7","replicas":[1],"closed":false}`, http.StatusOK, ""},
		{``, http.StatusBadRequest, "is not offered by this provider"},
	} {
		operator(http.MethodPut, "/admin/service/db", `{"config":{"database":{"storageClasses":["std"],"engines":{"postgresql":{"versions":["18"]}`+tc.entry+`}}}}`, http.StatusOK, nil)
		if code, body := customer(http.MethodPost, "/project/p1/cloud?serviceId=db", ferretdb); code != tc.want || !strings.Contains(body, tc.says) {
			t.Fatalf("FerretDB with the entry %q: %d %s, want %d %q", tc.entry, code, body, tc.want, tc.says)
		}
		if got := entry(); !reflect.DeepEqual(got, console.OnSale) {
			t.Fatalf("a save that leaves MariaDB out: %v", got)
		}
	}

	// A databases provider that cannot be read is an error, not a plan that changes nothing.
	for id, code := range map[string]int{"not an id": http.StatusInternalServerError, "db": http.StatusOK} {
		if ok, err := db.C(platformlife.InstallationCollection).SetByID(ctx, in.ID, pgdoc.M{"status.providers.database": id}, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
		operator(http.MethodGet, one+"/plan", "", code, nil)
	}
	if ok, err := db.C(platformlife.InstallationCollection).SetByID(ctx, in.ID, pgdoc.M{"status.providers.database": "db"}, nil); err != nil || !ok {
		t.Fatal(ok, err)
	}

	// A release with an older chart does not take the tick, and its run would not sell either.
	pin("0.6.4")
	if got := save(console.Tick, http.StatusBadRequest); !strings.Contains(got, "pins database chart 0.6.4") {
		t.Fatalf("the tick on a release with chart 0.6.4: %s", got)
	}
	old, _ := platformlife.Current()
	apply(old)
	if got := entry(); !reflect.DeepEqual(got, console.OffSale) {
		t.Errorf("a run on a release with chart 0.6.4: %v", got)
	}

	// The platform is removed while the engine is on sale, and installed again without it: no operator, and no sale.
	pin("0.7.0")
	apply(now)
	create("before the Remove", http.StatusOK, "")
	if _, err := h.PlatformDisable(ctx, &in, &platformlife.Secrets{SeedKubeconfig: &platformlife.SeedKubeconfig{}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.C(platformlife.InstallationCollection).SetByID(ctx, in.ID, pgdoc.M{"status": pgdoc.M{"phase": "removed", "providers": pgdoc.M{"database": "db"}}}, nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var without map[string]any
	if err := json.Unmarshal(console.Tick, &without); err != nil {
		t.Fatal(err)
	}
	delete(without, "databases")
	raw, _ = json.Marshal(without)
	save(raw, http.StatusOK)
	if got := row(); got != "" {
		t.Errorf("the plan of the new installation: %q", got)
	}
	apply(now)
	if got := entry().(map[string]any); got["closed"] != true {
		t.Errorf("installed again without the engine: %v", got)
	}
	create("without the operator", http.StatusBadRequest, "is not offered for new databases here")
	// With an operator that was installed by hand the entry is not the runs' any more: it is opened there and goes with its line.
	operator(http.MethodPut, "/admin/service/db", `{"config":{"database":{"storageClasses":["std"],"engines":{"postgresql":{"versions":["18"]},"mariadb":{"versions":["11.8"],"default":"11.8","replicas":[1,3],"closed":false}}}}}`, http.StatusOK, nil)
	create("with an operator by hand", http.StatusOK, "")
	operator(http.MethodPut, "/admin/service/db", page("mariadb"), http.StatusOK, nil)
	if got := entry(); got != nil {
		t.Errorf("after the line of an engine that no run installed was taken out: %v", got)
	}
	create("without the line", http.StatusBadRequest, "is not offered by this provider")
	// A new line on the provider's page sells by itself where no run installed the operator, and an apply leaves it. The console says
	// so on that page and beside the tick (dbaasProvider.tsx, mariadbNow in model.ts).
	versions(`["11.8"]`)
	create("by the line", http.StatusOK, "")
	apply(now)
	create("by the line after an apply", http.StatusOK, "")
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }
