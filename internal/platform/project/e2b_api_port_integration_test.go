//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
	"github.com/mutex-solutions/proxcloud/internal/sandboximport"
)

type portImportAPI struct {
	sandbox.K8sAPI
	mu              sync.Mutex
	pods            map[string]map[string]any
	starts, deletes int
	result          *sandboximport.Result
	ambiguous       bool
	away            error
}

func (a *portImportAPI) GetSecretData(_ context.Context, ns, name string) (map[string][]byte, error) {
	if name == "sandbox-import-worker" {
		return map[string][]byte{"image": []byte("registry.example.org/library/proxcloud-sandbox-import@sha256:" + strings.Repeat("a", 64))}, nil
	}
	return nil, fmt.Errorf("secrets %q is forbidden in namespace %q", name, ns) // no shipped Role grants another read
}
func (a *portImportAPI) ApplyCore(_ context.Context, plural string, obj map[string]any) error {
	if plural != "pods" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.starts++
	md := obj["metadata"].(map[string]any)
	md["uid"] = "import-worker-uid"
	obj["status"] = map[string]any{"phase": "Running"}
	a.pods[md["name"].(string)] = obj
	if a.ambiguous {
		return fmt.Errorf("ambiguous apply")
	}
	return nil
}
func (a *portImportAPI) Apply(context.Context, string, string, map[string]any) error { return nil }
func (a *portImportAPI) GetCore(_ context.Context, _, _, name string) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	pod := a.pods[name]
	if pod == nil || a.away != nil {
		return nil, a.away
	}
	raw, _ := json.Marshal(pod)
	var cp map[string]any
	_ = json.Unmarshal(raw, &cp)
	if a.result != nil {
		cp["status"] = map[string]any{"phase": "Succeeded"}
	}
	return cp, nil
}
func (a *portImportAPI) ListPods(context.Context, string, string) ([]map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []map[string]any
	for _, p := range a.pods {
		out = append(out, p)
	}
	return out, nil
}
func (a *portImportAPI) PodLogs(context.Context, string, string, string, int) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, _ := json.Marshal(a.result)
	return string(b), nil
}
func (a *portImportAPI) DeleteCoreUID(ctx context.Context, plural, ns, name, uid string) error {
	a.mu.Lock()
	pod := a.pods[name]
	valid := pod == nil || pod["metadata"].(map[string]any)["uid"] == uid
	a.mu.Unlock()
	if !valid {
		return fmt.Errorf("UID precondition failed")
	}
	return a.DeleteCore(ctx, plural, ns, name)
}
func (a *portImportAPI) DeleteCore(_ context.Context, plural, _, name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if plural == "pods" {
		delete(a.pods, name)
		a.deletes++
	}
	return nil
}
func (a *portImportAPI) ListNamespaces(context.Context, string) ([]map[string]any, error) {
	return nil, nil
}
func (a *portImportAPI) ApplyNamespace(context.Context, map[string]any) error { return nil }
func (a *portImportAPI) EnsureNamespace(context.Context, string, map[string]string, map[string]string) error {
	return nil
}

func TestImportPortConcurrentAliasesTerminalBindingAndUnknownHold(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("api_port"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, err := pgc.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	if err := registrypins.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	h := &Handler{audit: audit.NewService(audit.NewRepo(db), nil), sbTemplates: db.C("sandbox_templates"), sbBuildPinsDB: db, sandboxGates: func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}}
	// Do not pre-create sandbox_templates: a direct import is the first template
	// action on this fresh install and must establish its table outside SQL TX.
	project := strings.Repeat("b", 24)
	if err := db.C("project").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.C("project").Upsert(ctx, project, pgdoc.M{"status": "ENABLED"}); err != nil {
		t.Fatal(err)
	}
	source := "registry.example.org/t/" + project + "/" + strings.Repeat("c", 20) + "@sha256:" + strings.Repeat("d", 64)
	api := &portImportAPI{pods: map[string]map[string]any{}}
	// An installation that never opted in still uses its separately configured registry.
	es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{
		"provider": "sandbox", "platformInstallationId": "installation",
		"sandbox": map[string]any{"mode": "separate", "templateRegistry": "registry.example.org/t"},
	}}
	caller := &e2bCaller{user: &user.User{Sub: "alice"}, proj: &Project{ID: project, Status: StatusEnabled}, es: es, ss: sandbox.NewWithAPI(api, es.SandboxConfig(), es.ID)}
	request := func(name, source string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/templates/import", strings.NewReader(fmt.Sprintf(`{"name":%q,"source":%q}`, name, source)))
		r = r.WithContext(context.WithValue(ctx, e2bCtxKey{}, caller))
		w := httptest.NewRecorder()
		h.e2bTemplateImport(w, r)
		return w
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := request(fmt.Sprintf("alias%d", i), source)
			if w.Code != 202 {
				t.Errorf("import: %d %s", w.Code, w.Body)
			}
		}(i)
	}
	wg.Wait()
	if api.starts != 1 {
		t.Fatalf("same import dispatched %d workers", api.starts)
	}
	imports := map[string]int{}
	for _, ev := range auditEvents(t, db, project, 6) {
		imports[fmt.Sprint(ev.Action, " ", ev.ResourceType, " ", ev.ResourceMetadata["verb"])]++
	}
	if imports["CLOUD_RESOURCE_CREATE SANDBOX_TEMPLATE IMPORT_TEMPLATE"] != 1 || imports["CLOUD_RESOURCE_ACTION SANDBOX_TEMPLATE IMPORT_TEMPLATE"] != 5 {
		t.Fatalf("audit events of one import under six names: %v", imports)
	}
	var docs []sandboxTemplateDoc
	if err := h.sbTemplates.Find(ctx, pgdoc.M{"projectId": project}, &docs); err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || len(docs[0].names()) != 6 {
		t.Fatalf("alias idempotence: %+v", docs)
	}
	doc := &docs[0]
	build := &doc.Builds[0]
	if buildPinSDKStatus(build) == sandbox.BuildReady {
		t.Fatal("worker dispatch is not usable success")
	}
	digest := "sha256:" + strings.Repeat("d", 64)
	api.result = &sandboximport.Result{Source: source, Image: source, SourceDigest: digest, DestinationDigest: digest, ConfigDigest: digest, Platform: "linux/amd64", User: "app", Workdir: "/srv"}
	// Crash after terminal owner persistence: binding fails once, leaving raw
	// READY but effective BUILDING. A fresh handler must finish without the pod.
	if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION fail_import_binding() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.state='bound' THEN RAISE EXCEPTION 'binding failpoint'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_import_binding BEFORE UPDATE ON registry_pin FOR EACH ROW EXECUTE FUNCTION fail_import_binding()`); err != nil {
		t.Fatal(err)
	}
	h.syncImport(ctx, caller, doc, build)
	if build.Import.Registry.State != buildTerminalObserved || build.Status != sandbox.BuildReady || !buildNeedsSync(build) || buildPinSDKStatus(build) != sandbox.BuildBuilding {
		t.Fatalf("terminal handoff did not retain recovery intent: %+v", build)
	}
	api.mu.Lock()
	heldPod := api.pods[sandbox.BuildResourceID(build.BuildID)]
	delete(api.pods, sandbox.BuildResourceID(build.BuildID))
	api.mu.Unlock()
	if _, err := db.Pool.Exec(ctx, `DROP TRIGGER fail_import_binding ON registry_pin`); err != nil {
		t.Fatal(err)
	}
	// Crash after BOUND but before final owner-finished publication.
	if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION fail_import_finish() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.doc->'builds'->0->'import'->'registryOperation'->>'state'='finished' THEN RAISE EXCEPTION 'owner finish failpoint'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_import_finish BEFORE UPDATE ON sandbox_templates FOR EACH ROW EXECUTE FUNCTION fail_import_finish()`); err != nil {
		t.Fatal(err)
	}
	restarted := &Handler{sbTemplates: db.C("sandbox_templates"), sbBuildPinsDB: db}
	fresh, err := restarted.loadTemplate(ctx, caller.templates(), doc.ID)
	if err != nil {
		t.Fatal(err)
	}
	doc = fresh
	build = &doc.Builds[0]
	restarted.syncImport(ctx, caller, doc, build)
	if build.Import.Registry.State != buildTerminalObserved || !buildNeedsSync(build) {
		t.Fatal("bound owner lost recovery intent")
	}
	if _, err := db.Pool.Exec(ctx, `DROP TRIGGER fail_import_finish ON sandbox_templates`); err != nil {
		t.Fatal(err)
	}
	fresh, err = restarted.loadTemplate(ctx, caller.templates(), doc.ID)
	if err != nil {
		t.Fatal(err)
	}
	doc = fresh
	build = &doc.Builds[0]
	restarted.syncImport(ctx, caller, doc, build)
	api.mu.Lock()
	api.pods[sandbox.BuildResourceID(build.BuildID)] = heldPod
	api.mu.Unlock()
	if buildPinSDKStatus(build) != sandbox.BuildReady || build.Import.Registry.State != buildPinFinished {
		t.Fatalf("terminal result did not bind: %+v", build)
	}
	store, _ := registrypins.New(db, "registry.example.org")
	pins, err := store.PinsForOperation(ctx, build.Import.Registry.Operation)
	if err != nil || len(pins) != 1 || pins[0].State != registrypins.Bound || pins[0].Ref != source {
		t.Fatalf("binding=%+v %v", pins, err)
	}
	stale := *doc
	stale.Aliases = nil
	if err := h.saveTemplate(ctx, &stale); err != nil {
		t.Fatal(err)
	}
	got, _ := h.loadTemplate(ctx, caller.templates(), "alias5")
	if got == nil {
		t.Fatal("stale build save removed aliases")
	}
	// Alias deletion cannot delete the shared artifact; it only removes the name.
	r := httptest.NewRequest("DELETE", "/templates/alias5", nil)
	rc := chi.NewRouteContext()
	rc.URLParams.Add("templateID", doc.Aliases[0])
	r = r.WithContext(context.WithValue(context.WithValue(ctx, e2bCtxKey{}, caller), chi.RouteCtxKey, rc))
	w := httptest.NewRecorder()
	h.e2bTemplateDeleteLocked(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if got, _ := h.loadTemplate(ctx, caller.templates(), doc.ID); got == nil {
		t.Fatal("alias cleanup removed artifact")
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		for size, want := range map[int]int{19: http.StatusOK, 20: http.StatusBadRequest} {
			body, err := json.Marshal(map[string][]string{"aliases": slices.Repeat([]string{"limit-test"}, size)})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(method, "/templates/aliases", strings.NewReader(string(body)))
			rc := chi.NewRouteContext()
			rc.URLParams.Add("templateID", doc.ID)
			req = req.WithContext(context.WithValue(context.WithValue(ctx, e2bCtxKey{}, caller), chi.RouteCtxKey, rc))
			w := httptest.NewRecorder()
			h.e2bTemplateAliases(w, req)
			if w.Code != want {
				t.Errorf("%s with %d aliases: got %d, want %d: %s", method, size, w.Code, want, w.Body)
			}
		}
	}
	// Barrier race on a previously absent name: alias attachment and snapshot
	// reservation must have one winner, with no external filesystem/worker effect.
	locked, release, lockDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		lockDone <- db.WithTx(ctx, func(tc context.Context) error {
			if err := db.LockXact(tc, projectTemplateLock(project)); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	snapshotDone := make(chan error, 1)
	aliasDone := make(chan int, 1)
	go func() {
		_, _, _, err := h.reserveSnapshot(ctx, caller, "sbx-source", "name-race", false, nil, sandbox.Template{}, source, map[string]bool{})
		snapshotDone <- err
	}()
	go func() {
		r := httptest.NewRequest("POST", "/templates/aliases", strings.NewReader(`{"aliases":["name-race"]}`))
		rc := chi.NewRouteContext()
		rc.URLParams.Add("templateID", doc.ID)
		r = r.WithContext(context.WithValue(context.WithValue(ctx, e2bCtxKey{}, caller), chi.RouteCtxKey, rc))
		w := httptest.NewRecorder()
		h.e2bTemplateAliases(w, r)
		aliasDone <- w.Code
	}()
	close(release)
	if err := <-lockDone; err != nil {
		t.Fatal(err)
	}
	snapshotErr, aliasCode := <-snapshotDone, <-aliasDone
	if (snapshotErr == nil) == (aliasCode == 200) {
		t.Fatalf("absent-name race needs one winner: snapshot=%v alias=%d", snapshotErr, aliasCode)
	}
	if snapshotErr == nil {
		if reserved, _ := h.loadTemplate(ctx, caller.templates(), "name-race"); reserved != nil {
			_, _ = h.sbTemplates.DeleteByID(ctx, reserved.ID)
		}
	}
	if api.starts != 1 {
		t.Fatal("name reservation performed external I/O")
	}
	api.mu.Lock()
	api.result = nil
	api.ambiguous = true
	api.mu.Unlock()
	other := strings.Replace(source, strings.Repeat("d", 64), strings.Repeat("e", 64), 1)
	w = request("uncertain", other)
	if w.Code != 503 {
		t.Fatalf("ambiguous import=%d %s", w.Code, w.Body)
	}
	unknown, _ := h.loadTemplate(ctx, caller.templates(), "uncertain")
	if unknown == nil || unknown.Builds[0].Import.Registry.State != buildPinUnknown {
		t.Fatal("ambiguous operation was not held")
	}
	starts := api.starts
	// All producer reservations use the same absent-name lock. The loser must
	// refuse before its caller could start filesystem capture/upload.
	if _, _, _, err := h.reserveSnapshot(ctx, caller, "sbx-source", doc.Name, false, nil, sandbox.Template{}, source, map[string]bool{}); err == nil {
		t.Fatal("snapshot overwrote imported canonical name")
	}
	if _, _, _, err := h.reserveSnapshot(ctx, caller, "sbx-source", doc.Aliases[len(doc.Aliases)-1], false, nil, sandbox.Template{}, source, map[string]bool{}); err == nil {
		t.Fatal("snapshot overwrote imported alias")
	}
	w = request("uncertain-alias", other)
	if w.Code != 202 || api.starts != starts {
		t.Fatal("uncertain retry redispatched")
	}
	old := time.Now().Add(-2 * sandbox.BuildTimeout)
	unknown.Builds[0].CreatedAt = &old
	h.syncImport(ctx, caller, unknown, &unknown.Builds[0])
	if unknown.Builds[0].Import.Registry.State != buildPinUnknown {
		t.Fatal("deadline cleared UNKNOWN")
	}
}

func (a *portImportAPI) GetNamespace(context.Context, string) (map[string]any, error) {
	return nil, nil
}
func (a *portImportAPI) ApplyCR(context.Context, string, string, string, map[string]any) error {
	return nil
}
func (a *portImportAPI) CreateCore(ctx context.Context, resource string, obj map[string]any) error {
	return a.ApplyCore(ctx, resource, obj)
}

func TestManagedImportSettlesDuringProjectDeletion(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	if err := registrypins.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	h.sbBuildPinsDB, h.regTokens = db, db.C("registry_tokens")
	api := &portImportAPI{pods: map[string]map[string]any{}}
	worker, _ := api.GetSecretData(ctx, sandbox.PrepullNamespace, "sandbox-import-worker")
	cfg := sandbox.Config{Shared: true, TemplateRegistry: "registry.example.org/t", Import: sandbox.ImportConfig{Managed: true, RegistryID: "registry", WorkerImage: string(worker["image"])}}
	ss := sandbox.NewWithAPI(api, cfg, "svc")
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
	p := &Project{ID: strings.Repeat("b", 24), Status: StatusEnabled, Services: []any{map[string]any{"serviceId": ss.ServiceID()}}}
	if err := db.C("project").Upsert(ctx, p.ID, p); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("d", 64)
	dest := cfg.TemplateRegistry + "/" + p.ID + "/" + strings.Repeat("c", 20)
	source := dest + "@" + digest
	op := registrypins.Operation{ID: uuid.NewString(), ProjectID: p.ID, Owner: "import:template:build", Generation: uuid.NewString()}
	imp := &templateImport{Source: source, Destination: dest, Registry: &importRegistryOperation{Operation: op, State: buildPreparing, RegistryID: cfg.Import.RegistryID}}
	doc := &sandboxTemplateDoc{ID: newTemplateID(), ServiceID: ss.ServiceID(), ProjectID: p.ID, ManagedImport: true, Builds: []templateBuild{{BuildID: uuid.NewString(), Import: imp}}}
	if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
		t.Fatal(err)
	}
	store, proof, err := h.acquireImportDispatch(ctx, &e2bCaller{ss: ss}, doc, &doc.Builds[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := ss.StartImport(ctx, sandbox.ImportRequest{ProjectID: p.ID, TemplateID: doc.ID, BuildID: doc.Builds[0].BuildID, Source: source, Destination: dest, ManagedPull: []byte(`{"auths":{}}`), Pins: proof}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").SetByID(ctx, p.ID, pgdoc.M{"status": StatusDeleteInProgress}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.templateService(ctx, doc); !errors.Is(err, ErrProjectDeleting) {
		t.Fatalf("new work was not refused: %v", err)
	}
	if _, err := store.AuthorizeImportDispatch(ctx, op, source, dest); !errors.Is(err, registrypins.ErrScope) {
		t.Fatalf("deleting project passed the dispatch gate: %v", err)
	}
	if err := h.TeardownProject(ctx, p.ID); err == nil || !strings.Contains(err.Error(), "unsettled") || !deletionWaits(err) || api.deletes != 0 {
		t.Fatalf("teardown did not wait for the running import: %v", err)
	}
	api.away = errors.New("sandbox cluster away")
	if err := h.TeardownProject(ctx, p.ID); err == nil || !strings.Contains(err.Error(), "unsettled") || deletionWaits(err) {
		t.Fatalf("an import that cannot be read is no wait: %v", err)
	}
	api.away = nil
	api.result = &sandboximport.Result{Source: source, Image: source, SourceDigest: digest, DestinationDigest: digest, ConfigDigest: digest, Platform: "linux/amd64"}
	state, err := ss.ImportPodState(ctx, p.ID, doc.Builds[0].BuildID)
	if err != nil || state == nil {
		t.Fatalf("missing terminal pod: %v", err)
	}
	if err := store.RecordImportPod(ctx, op, state.Pod); !errors.Is(err, registrypins.ErrScope) {
		t.Fatalf("legacy imports gained a deletion exception: %v", err)
	}
	if err := h.TeardownProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := h.svc.GetProjectByID(ctx, p.ID); err != nil || got.Status != StatusDeleted || api.starts != 1 || api.deletes != 1 {
		t.Fatalf("settled project: %+v, %v; starts=%d deletes=%d", got, err, api.starts, api.deletes)
	}
}

func TestManagedImportAdmissionDoesNotControlColdPulls(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("import_scope"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, err := pgc.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	save := func(table, id string, doc any) {
		t.Helper()
		if err := db.C(table).Upsert(ctx, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{regTokens: db.C("registry_tokens"), esSvc: externalservice.NewService(externalservice.NewRepo(db), nil)}
	const host = "registry.example.org"
	worker := "ghcr.io/example/proxcloud-sandbox-import@sha256:" + strings.Repeat("a", 64)
	registryCfg := map[string]any{"host": host, "templateSandboxId": "sandbox"}
	es := &externalservice.ExternalService{ID: "registry", Status: "PUBLIC", Config: map[string]any{"provider": "registry", "platformInstallationId": "installation", "registry": registryCfg}}
	save("externalService", es.ID, es)
	settings := map[string]any{"mode": "shared", "envd": true, "domain": "sandbox.example.org", "templateRegistry": host + "/t", "templateRegistryId": es.ID, "importWorkerImage": worker}
	sb := &externalservice.ExternalService{ID: "sandbox", Status: "PUBLIC", Config: map[string]any{"provider": "sandbox", "platformInstallationId": "installation", "sandbox": settings}}
	cfg := sb.SandboxConfig()
	p := &Project{ID: "project", Status: StatusEnabled, Services: []any{map[string]any{"serviceId": sb.ID, "region": "here"}, map[string]any{"serviceId": es.ID, "region": "here"}}}
	set := func(enabled, ready bool, ref string) {
		save("platformInstallation", "installation", pgdoc.M{
			"spec":   pgdoc.M{"sandbox": pgdoc.M{"templates": pgdoc.M{"imports": pgdoc.M{"enabled": enabled}}}},
			"status": pgdoc.M{"providers": pgdoc.M{"registry": es.ID, "sandbox": sb.ID}, "sandbox": pgdoc.M{"imports": pgdoc.M{"worker": ref, "ready": ready}}},
		})
	}
	assert := func(admit, want bool) {
		t.Helper()
		access := templatePull
		if admit {
			access = templateImportAccess
		}
		if _, err := h.managedTemplateRegistry(ctx, p, sb, cfg, access); (err == nil) != want {
			t.Fatalf("admit=%t, want allowed=%t: %v", admit, want, err)
		}
	}
	set(true, true, worker)
	assert(true, true)
	sb.Config["notOffered"] = []string{"sandbox"}
	assert(true, false)
	assert(false, true)
	delete(sb.Config, "notOffered")
	settings["envd"] = false
	assert(true, false)
	assert(false, true)
	settings["envd"] = true
	es.Status = "DISABLED"
	save("externalService", es.ID, es)
	assert(true, false)
	assert(false, true)
	es.Status = "PUBLIC"
	save("externalService", es.ID, es)
	set(true, true, worker+"-mismatch")
	assert(true, false)
	set(true, false, worker)
	assert(true, false)
	set(false, true, worker)
	assert(true, false)
	assert(false, true)
	registryCfg["templateSandboxId"] = "other-sandbox"
	save("externalService", es.ID, es)
	assert(false, false)
}
