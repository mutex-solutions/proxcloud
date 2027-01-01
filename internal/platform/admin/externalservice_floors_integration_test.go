//go:build integration

package admin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// F2-b of the rc.1 drill, the operator's side: a save of a sandbox provider hands the project handler its functions
// block as it was and as it is now (SetFunctionFloors), after the save is stored, so the functions whose floor it
// lowers have the lowering on record. A refused save and another provider kind hand nothing.
func TestProviderSaveHandsOverTheFunctionFloors(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	if err := db.C(externalServiceCollection).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := &Handler{repo: NewRepo(db)}
	type handed struct {
		id        string
		was, next sandbox.FunctionsConfig
		stored    int // the provider's minInstances in the store when it was handed over
	}
	var got []handed
	// The strip of public marks a save takes away: handed the provider after the save was stored.
	var marked []string
	h.SetFunctionMarks(func(ctx context.Context, id string) error {
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil {
			return err
		}
		f, _ := functionsBlock(doc)
		marked = append(marked, fmt.Sprintf("%s public=%v", id, f.Public.Enabled))
		return nil
	})
	h.SetFunctionFloors(func(ctx context.Context, id string, was, next sandbox.FunctionsConfig) error {
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil {
			return err
		}
		f, _ := functionsBlock(doc)
		got = append(got, handed{id, was, next, f.MinInstances})
		return nil
	})
	for _, doc := range []pgdoc.M{
		{"_id": "sbx", "name": "s", "status": "DISABLED", "config": map[string]any{"provider": "sandbox", "sandbox": map[string]any{
			"domain": "fn.example", "functions": map[string]any{"enabled": false, "minInstances": 1, "maxMinInstances": 1}}}},
		{"_id": "pve", "name": "p", "status": "DISABLED", "config": map[string]any{"provider": "proxmox"}},
	} {
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, doc); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	r.Put("/service/{id}", h.externalServiceUpdate)
	rc := httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})
	put := func(id, body string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/service/"+id, strings.NewReader(body)).WithContext(rc))
		return w.Code
	}

	if code := put("sbx", `{"config":{"sandbox":{"domain":"fn.example","functions":{"enabled":false,"minInstances":0,"maxMinInstances":0}}}}`); code != 200 {
		t.Fatalf("save: %d", code)
	}
	if len(got) != 1 || got[0].id != "sbx" || got[0].was.MinInstances != 1 || got[0].was.MaxMinInstances != 1 ||
		got[0].next.MinInstances != 0 || got[0].next.MaxMinInstances != 0 || got[0].stored != 0 {
		t.Fatalf("handed over: %+v, want sbx from floor 1 / 1 to 0 / 0, after the save was stored", got)
	}
	if code := put("sbx", `{"config":{"sandbox":"not a block"`); code != 400 {
		t.Fatalf("a refused save: %d", code)
	}
	if code := put("pve", `{"name":"p2"}`); code != 200 {
		t.Fatalf("another provider kind: %d", code)
	}
	if len(got) != 1 {
		t.Fatalf("a refused save or another provider kind handed something over: %+v", got[1:])
	}
	if code := put("sbx", `{"config":{"sandbox":{"domain":"fn.example","functions":{"enabled":false,"public":{"enabled":true,"allowedProjects":["p1"]}}}}}`); code != 200 {
		t.Fatalf("a save with a public block: %d", code)
	}
	// A public block with no project list but "every project", or a rate limit out of bounds, is refused at the save,
	// on or off.
	for _, public := range []string{`{"enabled":true,"allowedProjects":["*"]}`, `{"enabled":true,"allowedProjects":["all"]}`, `{"enabled":true,"allowedProjects":["p1"],"rateLimit":{"rps":100001}}`,
		`{"enabled":true,"allowedProjects":["p1"],"rateLimit":{"rps":-1,"burst":5}}`, `{"enabled":false,"allowedProjects":["*"]}`, `{"enabled":false,"allowedProjects":["p1"],"rateLimit":{"burst":-1}}`} {
		if code := put("sbx", `{"config":{"sandbox":{"domain":"fn.example","functions":{"enabled":false,"public":`+public+`}}}}`); code != 400 {
			t.Errorf("public %s: %d, want 400", public, code)
		}
	}
	if want := []string{"sbx public=false", "sbx public=true"}; !slices.Equal(marked, want) {
		t.Fatalf("the marks were handed %v, want %v: after every stored save of the sandbox provider, and of no other", marked, want)
	}
}

// An operator's save of a provider keeps what a platform run wrote on it for its autoscaled groups, whatever the console
// read before: the page may be older than the run, and the run may write while the save is on its way.
func TestProviderSaveKeepsWhatARunWrote(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	if err := db.C(externalServiceCollection).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := &Handler{repo: NewRepo(db)}
	for _, doc := range []pgdoc.M{
		{"_id": "k8s", "name": "k", "config": map[string]any{"provider": "kamaji", "cluster": map[string]any{"controlPlaneRequests": true, "dnsZone": "a.example"}}},
		{"_id": "pve", "name": "p", "config": map[string]any{"provider": "proxmox", "sandbox": map[string]any{"pool": "sbx", "maxMachines": 6}}},
	} {
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, doc); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	r.Put("/service/{id}", h.externalServiceUpdate)
	send := func(ctx context.Context, id string, body io.Reader) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/service/"+id, body).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})))
		return w
	}
	put := func(id string, body io.Reader) map[string]any {
		t.Helper()
		w := send(ctx, id, body)
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if w.Code != http.StatusOK || err != nil {
			t.Fatalf("save of %s: %d %s, %v", id, w.Code, w.Body, err)
		}
		return doc["config"].(map[string]any)
	}
	t.Run("operator clears imported platform addresses", func(t *testing.T) {
		cfg := pgdoc.M{"provider": "proxmox", "platformAccessSource": "seed API sources", "platformAccess": pgdoc.M{"cidrs": []string{"192.0.2.20/32"}, "enabled": true}}
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": "location", "name": "location", "config": cfg}); err != nil {
			t.Fatal(err)
		}
		captured, event := audit.WithSnapshotCapture(ctx)
		w := send(captured, "location", strings.NewReader(`{"config":{"platformAccess":{"cidrs":[],"enabled":false}}}`))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"cidrs":[]`) || strings.Contains(w.Body.String(), "platformAccessSource") {
			t.Fatalf("clear: %d %s", w.Code, w.Body)
		}
		var fields []string
		for _, change := range event.Changes() {
			fields = append(fields, change.Field)
		}
		for _, key := range []string{"config.platformAccess.cidrs", "config.platformAccess.enabled"} {
			if !slices.Contains(fields, key) {
				t.Fatalf("missing %s in audit fields: %v", key, fields)
			}
		}
		if w := send(ctx, "location", strings.NewReader(`{"config":{"platformAccess":null}}`)); w.Code != http.StatusBadRequest {
			t.Fatalf("null setting: %d %s", w.Code, w.Body)
		}
	})
	t.Run("stale sandbox catalog", func(t *testing.T) {
		const original = `{"base":{"image":"old","cpu":1}}`
		const updated = `{"base":{"image":"new","startCmd":"start"},"custom":{"image":"mine"}}`
		const draft = `{"expectedSandboxTemplates":` + original + `,"config":{"sandbox":{"templates":{"base":{"image":"old","cpu":1},"browser":{"image":"release"}}}}}`
		for _, during := range []bool{false, true} {
			id := fmt.Sprintf("sandbox-%t", during)
			if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": id, "status": "DISABLED", "config": pgdoc.M{"provider": "sandbox"}}); err != nil {
				t.Fatal(err)
			}
			put(id, strings.NewReader(`{"config":{"sandbox":{"templates":`+original+`}}}`))
			edit := func() {
				put(id, strings.NewReader(`{"expectedSandboxTemplates":`+original+`,"config":{"sandbox":{"templates":`+updated+`}}}`))
			}
			var body io.Reader = strings.NewReader(draft)
			if during { // after the API read the row, before it locked it
				body = io.MultiReader(readerFunc(func([]byte) (int, error) { edit(); return 0, io.EOF }), body)
			} else { // after the page loaded, before the save
				edit()
			}
			w := send(ctx, id, body)
			doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
			if err != nil || w.Code != http.StatusConflict || asJSON(doc["config"].(pgdoc.M)["sandbox"].(pgdoc.M)["templates"]) != updated {
				t.Errorf("during save=%t: %d %s, stored %v, %v", during, w.Code, w.Body, doc, err)
			}
		}
	})
	t.Run("sandbox catalog across switch-off", func(t *testing.T) {
		const original = `{"base":{"image":"mine","startCmd":"start"}}`
		const appended = `{"base":{"image":"mine","startCmd":"start"},"browser":{"image":"release"}}`
		const draft = `{"expectedSandboxTemplates":` + original + `,"config":{"sandbox":{"templates":` + appended + `}}}`
		at := time.Now().UTC().Truncate(time.Second)
		for _, when := range []string{"before PUT", "during PUT", "during credential edit", "while PUT holds the row"} {
			id := "off-" + strings.ReplaceAll(when, " ", "-")
			if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": id, "status": "DISABLED",
				"config": pgdoc.M{"provider": "sandbox", platformlife.ProviderMarker: id},
				"secret": pgdoc.M{"kubeconfig": "old", "rotationKubeconfig": "old", "proxyWakeToken": "old", "registryMirror": "keep"}}); err != nil {
				t.Fatal(err)
			}
			put(id, strings.NewReader(`{"config":{"sandbox":{"templates":`+original+`}}}`))
			off := func() error { return h.PlatformSandboxOffRun(ctx, id, at) }
			want := appended
			switch when {
			case "before PUT":
				if err := off(); err != nil {
					t.Fatal(err)
				}
				put(id, strings.NewReader(draft))
			case "during PUT", "during credential edit":
				body, status := draft, http.StatusOK
				if when == "during credential edit" {
					body, status, want = `{"secret":{"kubeconfig":"new"},`+draft[1:], http.StatusConflict, original
				}
				turnOff := readerFunc(func([]byte) (int, error) {
					if err := off(); err != nil {
						t.Fatal(err)
					}
					return 0, io.EOF
				})
				if w := send(ctx, id, io.MultiReader(turnOff, strings.NewReader(body))); w.Code != status {
					t.Errorf("switch-off %s: got %d, want %d", when, w.Code, status)
				}
			case "while PUT holds the row":
				done := make(chan error, 1)
				if err := db.WithTx(ctx, func(tx context.Context) error {
					if w := send(tx, id, strings.NewReader(draft)); w.Code != http.StatusOK {
						return fmt.Errorf("save: %d %s", w.Code, w.Body)
					}
					go func() { done <- off() }()
					// Commit the PUT only after the run is waiting for its row.
					for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
						var waits bool
						if err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil || waits {
							return err
						}
					}
					return fmt.Errorf("switch-off did not wait for the provider")
				}); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
			if err != nil {
				t.Fatal(err)
			}
			es := h.sandboxOf(doc)
			if since, off := es.SandboxOffSince(); !off || !since.Equal(at) || asJSON(es.Secret) != `{"registryMirror":"keep"}` || asJSON(sandboxCatalog(es.Config)) != want {
				t.Errorf("switch-off %s: off=%t since=%v, catalog=%s", when, off, since, asJSON(sandboxCatalog(es.Config)))
			}
		}
	})
	// The form of a page opened before the run turned the requests on.
	cluster := put("k8s", strings.NewReader(`{"name":"k2","config":{"cluster":{"dnsZone":"b.example","controlPlaneRequests":false}}}`))["cluster"].(map[string]any)
	if cluster["controlPlaneRequests"] != true || cluster["dnsZone"] != "b.example" {
		t.Errorf("the cluster block after a save: %v", cluster)
	}
	// A run holds memory after the save has read the provider: the body is read only then.
	esSvc, applied := externalservice.NewService(externalservice.NewRepo(db), nil), time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	run := func(mib int) {
		// A customer's network change, and what the state sync saw after it, come at any moment too.
		if err := esSvc.NotePVENetworkApply(ctx, "pve", applied); err != nil {
			t.Error(err)
		}
		if err := esSvc.SetPVETenantPath(ctx, "pve", externalservice.PVETenantPath{Nodes: []string{"pve1"}, At: applied}); err != nil {
			t.Error(err)
		}
		in := &platformlife.Installation{ID: "pi-1", ServiceID: "pve"}
		if err := h.PlatformSandboxSite(ctx, in, &platformlife.SandboxSite{ReservedMemory: map[string]int{"pve1": mib}}); err != nil {
			t.Error(err)
		}
	}
	cfg := put("pve", io.MultiReader(readerFunc(func([]byte) (int, error) { run(8192); return 0, io.EOF }), strings.NewReader(`{"name":"p2","config":{"sandbox":{"pool":"sbx"}}}`)))
	if held, _ := cfg["reservedPlatformMemory"].(map[string]any); held["pve1"] != float64(8192) || cfg["sandbox"].(map[string]any)["maxMachines"] != float64(6) {
		t.Errorf("the Proxmox provider after a save beside a run: %v", cfg)
	}
	if es := (&externalservice.ExternalService{Config: cfg}); !es.PVENetworkApplied().At.Equal(applied) || len(es.PVETenantPath().Nodes) != 1 {
		t.Errorf("the save took back what is known of the tenants' path: %v", cfg)
	}
	// So does the save of an installation, which writes the provider's network settings: the run writes while it asks Proxmox
	// for the zones.
	held := func() any {
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "pve")
		if err != nil {
			t.Fatal(err)
		}
		return doc["config"].(map[string]any)["reservedPlatformMemory"]
	}
	if err := h.PlatformSandboxSite(ctx, &platformlife.Installation{ID: "pi-1", ServiceID: "pve"}, &platformlife.SandboxSite{ReservedMemory: map[string]int{}}); err != nil || held() != nil {
		t.Fatalf("nothing held: %v, %v", held(), err)
	}
	network := map[string]any{"defaultZone": "lan", "zones": map[string]any{"lan": map[string]any{"kind": "simple"}}}
	if _, err := h.repo.SetFields(ctx, externalServiceCollection, "pve", pgdoc.M{"config.network": network}); err != nil {
		t.Fatal(err)
	}
	h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { run(8192); return nil, io.EOF }
	in := &platformlife.Installation{ID: "pi-1", ServiceID: "pve"}
	in.Spec.Seed.Address = "192.0.2.5"
	ch := h.platformSiteDefaults(ctx, in, &externalservice.ExternalService{ID: "pve", Config: map[string]any{"network": network}})
	if ch == nil || len(ch.BlockedCIDRs) != 1 || held() == nil {
		t.Errorf("an installation saved beside a run: %+v, held %v", ch, held())
	}

	// And the run's write keeps what a save wrote that it waited for.
	done := make(chan struct{})
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := h.repo.SetFields(ctx, externalServiceCollection, "pve", pgdoc.M{"name": "p3"}); err != nil {
			return err
		}
		go func() { defer close(done); run(16384) }()
		time.Sleep(500 * time.Millisecond) // it has read the row by now, or waits for it
		return nil
	})
	<-done
	if doc, ferr := h.repo.FindDoc(ctx, externalServiceCollection, "pve"); err != nil || ferr != nil || doc["name"] != "p3" {
		t.Errorf("the provider after a run that wrote beside a save: %v, %v, %v", doc["name"], err, ferr)
	}
}

// Two saves of one provider at the same time, from two consoles or two API replicas: an operator turns a switch that says what customers
// get of GPUs, and another change of the row that began before it is written after it. Both stay, in either order.
func TestGPUSwitchesStayBesideAnotherSave(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	if err := db.C(externalServiceCollection).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := &Handler{repo: NewRepo(db)}
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	send := func(path string, body io.Reader) (int, string) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/service/"+path, body).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})))
		return w.Code, w.Body.String()
	}
	put := func(path, body string) {
		t.Helper()
		if code, answer := send(path, strings.NewReader(body)); code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", path, body, code, answer)
		}
	}
	// beside sends a save whose body arrives only after it has read the provider and first has been saved.
	beside := func(path, body, firstPath, first string) {
		t.Helper()
		late := io.MultiReader(readerFunc(func([]byte) (int, error) { put(firstPath, first); return 0, io.EOF }), strings.NewReader(body))
		if code, answer := send(path, late); code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", path, body, code, answer)
		}
	}
	stored := func(id string) (name string, cfg map[string]any) {
		t.Helper()
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil || doc == nil {
			t.Fatal(doc, err)
		}
		return str(doc["name"]), doc["config"].(map[string]any)
	}
	row := func(id string, cfg map[string]any) {
		t.Helper()
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": id, "name": "old", "config": cfg}); err != nil {
			t.Fatal(err)
		}
	}
	kamaji := func(cluster map[string]any) map[string]any {
		return map[string]any{"provider": "kamaji", "cluster": cluster}
	}
	row("k8s", kamaji(map[string]any{"dnsZone": "a.example"}))
	row("pve", map[string]any{"provider": "proxmox", "nvidiaDriver": map[string]any{"geforce": true}})
	for _, tc := range []struct {
		id, path, turn string
		want           func(cfg map[string]any) bool
	}{
		{"k8s", "k8s/offer", `{"service":"kubernetes-gpu","offered":false}`, func(cfg map[string]any) bool { return fmt.Sprint(cfg["notOffered"]) == "[kubernetes-gpu]" }},
		{"k8s", "k8s/offer", `{"service":"kubernetes-gpu","offered":true}`, func(cfg map[string]any) bool { return fmt.Sprint(cfg["notOffered"]) == "[]" }},
		{"pve", "pve", `{"config":{"nvidiaDriver":{"geforce":false}}}`, func(cfg map[string]any) bool { return fmt.Sprint(cfg["nvidiaDriver"]) == "map[geforce:false]" }},
		{"pve", "pve", `{"config":{"nvidiaDriver":{"geforce":true}}}`, func(cfg map[string]any) bool { return fmt.Sprint(cfg["nvidiaDriver"]) == "map[geforce:true]" }},
	} {
		put(tc.id, `{"name":"old"}`)
		beside(tc.id, `{"name":"new"}`, tc.path, tc.turn)
		if name, cfg := stored(tc.id); name != "new" || !tc.want(cfg) {
			t.Errorf("%s, then another save: %s, %v", tc.turn, name, cfg)
		}
	}
	// The whole block of the driver stays, not only the keys that this version knows, also when the save sends it as it read it. One
	// that changes the block sets it.
	put("pve", `{"name":"old"}`)
	beside("pve", `{"name":"new"}`, "pve", `{"config":{"nvidiaDriver":{"geforce":false,"other":"kept"}}}`)
	if name, cfg := stored("pve"); name != "new" || fmt.Sprint(cfg["nvidiaDriver"]) != "map[geforce:false other:kept]" {
		t.Errorf("a save beside a new key of the driver's block: %s, %v", name, cfg)
	}
	beside("pve", `{"config":{"nvidiaDriver":{"geforce":false,"other":"kept"}}}`, "pve", `{"config":{"nvidiaDriver":{"geforce":false,"other":"newer"}}}`)
	if _, cfg := stored("pve"); fmt.Sprint(cfg["nvidiaDriver"]) != "map[geforce:false other:newer]" {
		t.Errorf("a save that sends the block as it read it: %v", cfg)
	}
	put("pve", `{"config":{"nvidiaDriver":{"geforce":true}}}`)
	if _, cfg := stored("pve"); fmt.Sprint(cfg["nvidiaDriver"]) != "map[geforce:true]" {
		t.Errorf("a save that changes the block: %v", cfg)
	}
	// A stale connection form cannot reopen either offer, even if the second changed after the save began.
	put("k8s/offer", `{"service":"kubernetes","offered":false}`)
	beside("k8s", `{"config":{"notOffered":[],"cluster":{"dnsZone":"b.example"}}}`, "k8s/offer", `{"service":"kubernetes-gpu","offered":false}`)
	if _, cfg := stored("k8s"); fmt.Sprint(cfg["notOffered"]) != "[kubernetes kubernetes-gpu]" || cfg["cluster"].(map[string]any)["dnsZone"] != "b.example" {
		t.Errorf("a cluster block saved beside the switch: %v", cfg)
	}

	// What the installer says of a site's nodes: written where nothing is, alone, whatever is saved at the same time.
	const said = "k8s/gpu-node-groups"
	nodes := func() any { _, cfg := stored("k8s"); return cfg["cluster"].(map[string]any)["gpuNodeGroups"] }
	beside("k8s", `{"name":"new"}`, said, `{}`)
	if nodes() != true {
		t.Errorf("a save that began before the installer: %v", nodes())
	}
	put("k8s", `{"config":{"cluster":{"dnsZone":"c.example","rootVolumeGiB":80}}}`) // a page opened before it
	if nodes() != true {
		t.Errorf("a cluster block without the key took it away: %v", nodes())
	}
	put("k8s", `{"config":{"cluster":{"dnsZone":"c.example","rootVolumeGiB":80,"gpuNodeGroups":false}}}`)
	code, answer := send(said, strings.NewReader(`{}`)) // the operator said no after the installer had read the row
	if _, cfg := stored("k8s"); code != http.StatusOK || !strings.Contains(answer, `"gpuNodeGroups":false`) || nodes() != false || cfg["cluster"].(map[string]any)["rootVolumeGiB"] != float64(80) {
		t.Errorf("the operator's no: %d %s, %v", code, answer, cfg)
	}
	if _, err := h.repo.SetFields(ctx, externalServiceCollection, "k8s", pgdoc.M{"config.cluster": pgdoc.M{"dnsZone": "c.example", "proxmoxServiceId": "pve"}}); err != nil {
		t.Fatal(err)
	}
	if code, answer := send(said, strings.NewReader(`{"proxmoxServiceId":"pve-2"}`)); code != http.StatusConflict || nodes() != nil {
		t.Errorf("a provider with its nodes on another Proxmox: %d %s, %v", code, answer, nodes())
	}
	// The operator's no, written while the call waits for the row.
	done := make(chan struct{})
	err = db.WithTx(ctx, func(tx context.Context) error {
		if _, err := h.repo.c(externalServiceCollection).SetByID(tx, "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": false}, nil); err != nil {
			return err
		}
		go func() { defer close(done); code, answer = send(said, strings.NewReader(`{}`)) }()
		time.Sleep(500 * time.Millisecond) // it waits for the row by now
		return nil
	})
	<-done
	if err != nil || code != http.StatusOK || nodes() != false {
		t.Errorf("a no beside the installer: %d %s, %v, %v", code, answer, nodes(), err)
	}
	if _, err := h.repo.SetFields(ctx, externalServiceCollection, "k8s", pgdoc.M{"config.cluster": pgdoc.M{"dnsZone": "c.example", "proxmoxServiceId": "pve"}}); err != nil {
		t.Fatal(err)
	}
	put(said, `{"proxmoxServiceId":"pve"}`)
	if _, cfg := stored("k8s"); nodes() != true || cfg["cluster"].(map[string]any)["dnsZone"] != "c.example" {
		t.Errorf("after it was said: %v", cfg)
	}

	managed := kamaji(map[string]any{})
	managed[platformlife.ProviderMarker] = "pi-1"
	row("run", managed)
	row("bare", map[string]any{"provider": "kamaji"})
	// It keeps the marker of the installation that registered it, and is on the operator's cluster since: no run writes the key.
	kept := kamaji(map[string]any{})
	kept[platformlife.ProviderMarker], kept[platformlife.ProviderReplaced] = "pi-1", true
	row("kept", kept)
	for path, want := range map[string]int{"run": 409, "kept": 200, "bare": 400, "pve": 400, "gone": 404} {
		if code, answer := send(path+"/gpu-node-groups", strings.NewReader(`{}`)); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, answer, want)
		}
	}
	if _, cfg := stored("run"); len(cfg["cluster"].(map[string]any)) != 0 {
		t.Errorf("the row of an installation: %v", cfg)
	}
	put("kept", `{"name":"new"}`) // a save keeps what he said, and that the row is his
	if name, cfg := stored("kept"); name != "new" || cfg["cluster"].(map[string]any)["gpuNodeGroups"] != true || cfg[platformlife.ProviderReplaced] != true {
		t.Errorf("the row an installation let go of: %s, %v", name, cfg)
	}
}

// The switch for customers' own gateways beside another save of the provider: a save that is not about it takes neither the
// operator's no nor the yes back, and a network block without the key is the no. A save of the network that read another
// block, or whose editor saw another setting, is refused and changes nothing.
func TestCustomerGatewaySwitchStaysBesideAnotherSave(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	if err := db.C(externalServiceCollection).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := &Handler{repo: NewRepo(db)}
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	send := func(path string, body io.Reader) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/service/"+path, body).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})))
		return w
	}
	put := func(path, body string) {
		t.Helper()
		if w := send(path, strings.NewReader(body)); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	const zone = `"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"}},`
	on, off := `{"config":{"network":{`+zone+`"isolation":"shared","customerGateway":true}}}`, `{"config":{"network":{`+zone+`"isolation":"shared"}}}`
	blocked := strings.Replace(on, `"isolation"`, `"blockedCidrs":["192.0.2.0/24"],"isolation"`, 1)
	perProject := strings.Replace(off, "shared", pve.IsolationEVPN, 1)
	simple := strings.Replace(off, `"kind":"evpn"`, `"kind":"simple"`, 1)
	saw := func(on bool, body string) string { return fmt.Sprintf(`{"expectedCustomerGateway":%t,`, on) + body[1:] }
	named := func(body string) string { return `{"name":"new",` + body[1:] } // the Connection tab sends the block with every save
	for i, tc := range []struct {
		name, before, path, body, meanwhile string
		early                               bool // meanwhile is saved before the save of body reads the row, not after
		code                                int
		want                                any
	}{
		{"a quota beside the no", on, "/quota", `{"servers":5}`, off, false, 200, nil},
		{"a quota beside the yes", off, "/quota", `{"servers":5}`, on, false, 200, true},
		{"a quota beside the yes and the shared zone", perProject, "/quota", `{"servers":5}`, on, false, 200, true},
		{"another network key beside the no", on, "", blocked, off, false, 409, nil},
		{"the no beside another save", on, "", off, `{"name":"newer"}`, false, 200, nil},
		{"the yes beside another save", off, "", on, `{"name":"newer"}`, false, 200, true},
		{"a zone per project beside the yes", off, "", perProject, on, false, 409, true},
		{"a simple zone beside the yes", off, "", simple, on, false, 409, true},
		{"a save without a network block", on, "", `{"name":"new"}`, `{"name":"newer"}`, false, 200, true},
		{"the network JSON after the no", on, "", saw(true, blocked), off, true, 409, nil},
		{"the network JSON after the yes", off, "", saw(false, simple), on, true, 409, true},
		{"a name from an old page after the no", on, "", saw(true, named(on)), off, true, 409, nil},
		{"a name from an old page beside the no", on, "", saw(true, named(on)), off, false, 200, nil},
		{"the no from a page that is up to date", on, "", saw(true, off), `{"name":"newer"}`, true, 200, nil},
	} {
		id := fmt.Sprintf("pve-%d", i)
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": id, "name": "old", "config": map[string]any{"provider": "proxmox"}}); err != nil {
			t.Fatal(err)
		}
		put(id, tc.before)
		var body io.Reader = strings.NewReader(tc.body)
		if tc.early {
			put(id, tc.meanwhile)
		} else {
			body = io.MultiReader(readerFunc(func([]byte) (int, error) {
				put(id, tc.meanwhile)
				return 0, io.EOF
			}), body)
		}
		if w := send(id+tc.path, body); w.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", tc.name, w.Code, w.Body, tc.code)
		}
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil {
			t.Fatal(err)
		}
		cfg := doc["config"].(map[string]any)
		network := cfg["network"].(map[string]any)
		if got := network["customerGateway"]; got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if zone := network["zones"].(map[string]any)["overlay"].(map[string]any); tc.want == true && (network["isolation"] != "shared" || zone["kind"] != "evpn") {
			t.Errorf("%s: on beside a network that cannot have it: %v", tc.name, network)
		}
		if tc.code == http.StatusConflict && doc["name"] == "new" {
			t.Errorf("%s: a refused save changed the name", tc.name)
		}
		if tc.path == "/quota" && cfg["provisioning"] == nil {
			t.Errorf("%s: the quota is lost: %v", tc.name, cfg)
		}
	}

	// A provider as the installer registers it. The console's save of the box alone keeps ISO installs, which the offer
	// needs; a new connection closes them until the next check.
	if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": "iso", "name": "old", "config": map[string]any{
		"provider": "proxmox", "apiUrl": "https://pve1.example:8006", "tokenId": "a@pve!b", "fingerprint": strings.Repeat("ab", 32),
		"media": map[string]any{"storage": "media", "offered": true},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body  string
		media bool
	}{{named(saw(false, on)), true}, {`{"config":{"caCert":"pem"}}`, false}} {
		put("iso", tc.body)
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "iso")
		if err != nil {
			t.Fatal(err)
		}
		es := externalservice.ExternalService{Config: doc["config"].(map[string]any)}
		if es.Offered(externalservice.OfferServerMedia) != tc.media || !es.PVENetworkConfig().CustomerGateway {
			t.Errorf("after %s: ISO installs %v, want %v; own gateways %v", tc.body, !tc.media, tc.media, es.PVENetworkConfig().CustomerGateway)
		}
	}
}

// The GeForce switch and a save of the provider, from two consoles or two API replicas: what each changed stays, whichever is
// written last. The first save reads the provider before the switch is turned and writes after it.
func TestGeForceSwitchAndProviderSaveCross(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	if err := db.C(externalServiceCollection).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h := &Handler{repo: NewRepo(db)}
	for _, doc := range []pgdoc.M{
		{"_id": "pve", "name": "p", "config": map[string]any{"provider": "proxmox", "gpus": map[string]any{}}, "secret": map[string]any{"tokenSecret": "x"}},
		{"_id": "k8s", "name": "k", "config": map[string]any{"provider": "kamaji"}},
	} {
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, doc); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	rc := httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})
	send := func(path string, body io.Reader) (int, string) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/service/"+path, body).WithContext(rc))
		return w.Code, w.Body.String()
	}
	turn := func(on bool) {
		t.Helper()
		code, answer := send("pve/nvidia-driver", strings.NewReader(fmt.Sprintf(`{"geforce":%v}`, on)))
		// The console puts the answer into its cache, by its id.
		if code != http.StatusOK || !strings.Contains(answer, `"id":"pve"`) || !strings.Contains(answer, fmt.Sprintf(`"geforce":%v`, on)) || strings.Contains(answer, "tokenSecret") {
			t.Errorf("turn it to %v: %d %s", on, code, answer)
		}
	}
	mapping := func(alias string) string {
		return `{"config":{"gpus":{"k8s-1":{"alias":"` + alias + `","kubernetes":true}}}}`
	}
	stored := func(alias string, on bool, when string) {
		t.Helper()
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "pve")
		if err != nil {
			t.Fatal(err)
		}
		cfg := doc["config"].(map[string]any)
		m, _ := cfg["gpus"].(map[string]any)["k8s-1"].(map[string]any)
		if m["alias"] != alias || geforceOn(cfg) != on {
			t.Errorf("%s: %v, want the mapping %s and the switch %v", when, cfg, alias, on)
		}
	}
	for i, on := range []bool{true, false} {
		alias := fmt.Sprintf("nvidia-%d", i)
		// The body is read only after the save has read the provider.
		turned := io.MultiReader(readerFunc(func([]byte) (int, error) { turn(on); return 0, io.EOF }), strings.NewReader(mapping(alias)))
		if code, answer := send("pve", turned); code != http.StatusOK {
			t.Fatalf("save: %d %s", code, answer)
		}
		stored(alias, on, "a mapping saved beside the switch")
	}
	// The other way round: the switch waits for a write that holds the row, and keeps what it changed, in the switch's own block too.
	done := make(chan struct{})
	if err := db.WithTx(ctx, func(tx context.Context) error {
		if _, err := h.repo.SetFields(tx, externalServiceCollection, "pve", pgdoc.M{
			"config.gpus": map[string]any{"k8s-1": map[string]any{"alias": "nvidia-late"}}, "config.nvidiaDriver": map[string]any{"geforce": false, "other": "kept"},
		}); err != nil {
			return err
		}
		go func() { defer close(done); turn(true) }()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var waits bool
			if err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil || waits {
				return err
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the switch does not wait for the row")
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	stored("nvidia-late", true, "the switch turned beside a save")
	if doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "pve"); err != nil || doc["config"].(map[string]any)["nvidiaDriver"].(map[string]any)["other"] != "kept" {
		t.Errorf("the switch took another key of its block away: %v, %v", doc, err)
	}
	// A save that names the switch sets it.
	if code, answer := send("pve", strings.NewReader(`{"config":{"nvidiaDriver":{"geforce":false}}}`)); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, answer)
	}
	stored("nvidia-late", false, "a save that turns it off")

	for path, want := range map[string]int{`pve/nvidia-driver {}`: 400, `pve/nvidia-driver {"geforce":"yes"}`: 400, `pve/nvidia-driver {"geforce":true,"gpus":{}}`: 400,
		`k8s/nvidia-driver {"geforce":true}`: 400, `gone/nvidia-driver {"geforce":true}`: 404} {
		id, body, _ := strings.Cut(path, " ")
		if code, answer := send(id, strings.NewReader(body)); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, answer, want)
		}
	}
	stored("nvidia-late", false, "after what was refused")
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
