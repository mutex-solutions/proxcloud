//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func consoleSessionFixture(t *testing.T) (*Handler, context.Context, chi.Router) {
	t.Helper()
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("console"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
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
	for _, name := range []string{"sandbox_templates", "project", "users", "externalService", "organization_members", "cloudResource", "cloudResourceArchive", "organization"} {
		if err := db.C(name).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	users, projects, orgs := user.NewRepo(db), NewRepo(db), org.NewRepo(db)
	h := &Handler{sbTemplates: db.C("sandbox_templates"), users: users, svc: NewService(projects, orgs, nil, users, nil), policy: NewPolicy(org.NewPolicy(orgs)), cloud: cloud.NewRepo(db), esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))}
	api := &portImportAPI{pods: map[string]map[string]any{}}
	cfg := sandbox.Config{Envd: true, Domain: "sandbox.example.org", TemplateRegistry: "registry.example.org/t", Templates: map[string]sandbox.Template{"base": {Image: "alpine:3", CPU: 1, MemoryGiB: 1}}}
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(api, cfg, "svc"), nil
	}
	if err := db.C("externalService").Upsert(ctx, "svc", &externalservice.ExternalService{ID: "svc", Type: "CLOUD", Config: map[string]any{"provider": "sandbox"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p", "foreign"} {
		p := &Project{ID: id, Status: StatusEnabled, OrganizationID: "org", Memberships: []Membership{{Sub: "owner-" + id, Role: RoleOwner}, {Sub: "reader", Role: RoleMember}}, Services: []any{map[string]any{"serviceId": "svc"}}}
		if err := db.C("project").Upsert(ctx, id, p); err != nil {
			t.Fatal(err)
		}
	}
	// A project membership counts only for a member of the project's organization. The owners are plain members
	// there (project OWNER is what gives them the project); "reader" belongs to it under a role that is not
	// defined, so holds no permission at all: on the project and refused everything, as before.
	for sub, role := range map[string]string{"owner-p": "MEMBER", "owner-foreign": "MEMBER", "reader": "NO_PERMISSIONS"} {
		if _, err := db.C("organization_members").InsertOne(ctx, pgdoc.M{"organizationId": "org", "sub": sub, "roles": []string{role}}); err != nil {
			t.Fatal(err)
		}
	}
	router := chi.NewRouter()
	h.Routes(router)
	return h, ctx, router
}
func consoleSessionRequest(router http.Handler, ctx context.Context, sub, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r = r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: sub}))
	r.Header.Set("X-API-Key", "e2b_"+strings.Repeat("a", 40))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

type pausedDiscardAPI struct {
	sandbox.K8sAPI
	deleteBuild func() error
}

func (a *pausedDiscardAPI) DeleteCore(_ context.Context, kind, _, _ string) error {
	if kind == "pods" && a.deleteBuild != nil {
		return a.deleteBuild()
	}
	return nil
}

func (*pausedDiscardAPI) GetCR(context.Context, string, string, string, string, string) (map[string]any, error) {
	return nil, nil // retained pause has no live source
}

func TestPausedDiscardRetriesSnapshotBillingCleanup(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.cloud.DB()
	h.sbPaused = db.C("sandbox_paused")
	h.audit = audit.NewService(audit.NewRepo(db), nil)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(h.sbPaused.Ensure(ctx))
	api := &pausedDiscardAPI{}
	ss := sandbox.NewWithAPI(api, sandbox.Config{}, "svc")
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
	id := "sbx-01234567"
	tpl := &sandboxTemplateDoc{ID: newTemplateID(), ProjectID: "p", ServiceID: "svc", Kind: "snapshot", Internal: true,
		SourceSandbox: id, Builds: []templateBuild{{BuildID: "pause-build", Status: sandbox.BuildReady}}}
	must(h.sbTemplates.Upsert(ctx, tpl.ID, tpl))
	p := &pausedSandbox{ID: id, ProjectID: "p", ServiceID: "svc", TemplateID: tpl.ID}
	must(h.sbPaused.Upsert(ctx, id, p))
	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p", ServiceID: "svc", ExternalID: tpl.ID, Type: cloud.TypeSandboxSnapshot})
	must(err)
	api.deleteBuild = func() error {
		// A separate read must see the intent before any external cleanup begins.
		if got := h.loadPaused(ctx, "p", id); got == nil || got.State != pausedDiscarding {
			t.Fatalf("discard intent not committed before worker deletion: %+v", got)
		}
		return errors.New("test worker deletion failed")
	}
	path := "/project/p/sandbox-paused/" + id
	first := consoleSessionRequest(router, ctx, "owner-p", "DELETE", path, "")
	if first.Code != http.StatusServiceUnavailable || strings.Contains(first.Body.String(), "test worker deletion failed") {
		t.Fatal(first.Code, first.Body)
	}
	var refused httpx.Response[any]
	if json.Unmarshal(first.Body.Bytes(), &refused) != nil || refused.Errors == nil || refused.Errors.Code != 503 || refused.Errors.Message == "" {
		t.Errorf("the refusal is not in the error envelope: %s", first.Body)
	}
	// Without a body the timeout is the default, so the answer is the one of this location, which is off, and not a 400.
	for body, want := range map[string]int{"": http.StatusServiceUnavailable, "{}": http.StatusServiceUnavailable, "{": http.StatusBadRequest} {
		if w := consoleSessionRequest(router, ctx, "owner-p", "POST", path+"/resume", body); w.Code != want {
			t.Errorf("resume with body %q: %d %s, want %d", body, w.Code, w.Body, want)
		}
	}
	if _, err := h.claimResume(ctx, "p", p); !errors.Is(err, errSandboxBusy) {
		t.Fatalf("pending discard did not fence resume: %v", err)
	}
	api.deleteBuild = nil
	second := consoleSessionRequest(router, ctx, "owner-p", "DELETE", path, "")
	if second.Code != http.StatusNoContent || h.loadPaused(ctx, "p", id) != nil {
		t.Fatal(second.Code, second.Body)
	}
	// A finisher that recorded the build earlier may only now try to publish billing.
	must(h.snapshotStorageRow(ctx, &e2bCaller{proj: &Project{ID: "p"}, es: &externalservice.ExternalService{ID: "svc"}}, tpl))
	active, err := h.cloud.FindByServiceIDAndExternalID(ctx, "svc", tpl.ID)
	must(err)
	archived, err := db.C("cloudResourceHistory").Exists(ctx, pgdoc.M{"cloudResourceId": row.ID, "type": cloud.TypeSandboxSnapshot})
	must(err)
	if active != nil || !archived {
		t.Fatalf("snapshot charge: active %t, archived %t", active != nil, archived)
	}
}

func TestConsolePortSessionManageIsolationAndAliases(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	now := time.Now().UTC()
	image := "registry.example.org/t/p/0123456789abcdef0123@sha256:" + strings.Repeat("a", 64)
	for _, doc := range []*sandboxTemplateDoc{
		{ID: "ready", ProjectID: "p", Name: "ready", Aliases: []string{"existing-alias"}, CPU: 2, MemoryGiB: 2, Tags: map[string]string{"default": "done"}, Builds: []templateBuild{{BuildID: "done", Status: sandbox.BuildReady, Image: image, Diagnostics: &buildDiagnostics{ArchivedAt: &now, CleanedAt: &now}, Logs: []string{"one", "two"}}}},
		{ID: "active", ProjectID: "p", Name: "active", CPU: 1, MemoryGiB: 1, Builds: []templateBuild{{BuildID: "running", Status: sandbox.BuildBuilding}}},
		{ID: "internal", ProjectID: "p", Name: "private-pause", Internal: true, Kind: "snapshot"},
		{ID: "foreign-template", ProjectID: "foreign", Name: "foreign-template"},
		{ID: "waiting", ProjectID: "p", Name: "waiting", CPU: 1, MemoryGiB: 1, Builds: []templateBuild{{BuildID: "reserved", Status: sandbox.BuildWaiting}}},
	} {
		if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
			t.Fatal(err)
		}
	}
	base := "/project/p/sandbox-templates"
	for _, tc := range []struct {
		sub, method, path, body string
		status                  int
	}{
		{"", "GET", base + "/capabilities", "", 401}, {"outsider", "GET", base, "", 404}, {"reader", "GET", base, "", 403},
		{"owner-foreign", "POST", base + "/ready/aliases", `{"aliases":["hijack"]}`, 404},
		{"owner-p", "POST", base + "/foreign-template/aliases", `{"aliases":["hijack"]}`, 404},
		{"owner-p", "DELETE", base + "/foreign-template", "", 404}, {"owner-p", "DELETE", base + "/internal", "", 404},
		{"owner-p", "POST", base + "/internal/prepare", "", 404}, {"owner-p", "POST", base + "/internal/aliases", `{"aliases":["hijack"]}`, 404},
		{"owner-p", "DELETE", base + "/active", "", 409}, {"owner-p", "POST", base + "/ready/aliases", `{"aliases":["active"]}`, 409},
		{"owner-p", "POST", base + "/waiting/prepare", "", 409}, {"owner-p", "GET", base + "/ready/builds/done/logs?logsOffset=-1", "", 400},
	} {
		w := consoleSessionRequest(router, ctx, tc.sub, tc.method, tc.path, tc.body)
		if w.Code != tc.status {
			t.Errorf("%s %s (%s):%d %s want%d", tc.method, tc.path, tc.sub, w.Code, w.Body, tc.status)
		}
	}
	w := consoleSessionRequest(router, ctx, "owner-p", "GET", base+"/capabilities", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"importEnabled":false`) {
		t.Fatal(w.Code, w.Body)
	}
	w = consoleSessionRequest(router, ctx, "owner-p", "GET", base, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "private-pause") || strings.Contains(w.Body.String(), "foreign-template") {
		t.Fatal(w.Code, w.Body)
	}
	w = consoleSessionRequest(router, ctx, "owner-p", "POST", base+"/ready/aliases", `{"aliases":["new-alias"]}`)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	w = consoleSessionRequest(router, ctx, "owner-p", "GET", base+"/ready/builds/done/logs?logsOffset=1", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"logs":["two"]`) {
		t.Fatal(w.Code, w.Body)
	}
	native, err := os.ReadFile("../../server/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	w = consoleSessionRequest(router, ctx, "owner-p", "DELETE", base+"/new-alias", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "existing-alias") {
		t.Fatal(w.Code, w.Body)
	}
	wantDocumented(t, native, "delete", "/api/v1/project/{id}/sandbox-templates/{templateId}", "200", w.Body.String())
	ss, _ := h.sandboxFor(nil)
	caller := &e2bCaller{proj: &Project{ID: "p"}, es: &externalservice.ExternalService{ID: "svc"}, ss: ss}
	e2b := func(handler http.HandlerFunc, name string) *httptest.ResponseRecorder {
		params := chi.NewRouteContext()
		params.URLParams.Add("templateID", name)
		r := httptest.NewRequest("GET", "/", nil)
		w := httptest.NewRecorder()
		handler(w, r.WithContext(context.WithValue(context.WithValue(ctx, e2bCtxKey{}, caller), chi.RouteCtxKey, params)))
		return w
	}
	w = e2b(h.e2bTemplates, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"templateID":"ready"`) {
		t.Fatal(w.Code, w.Body)
	}
	wantDocumented(t, e2bOpenAPI, "get", "/templates", "200", w.Body.String())
	wantDocumented(t, e2bOpenAPI, "get", "/templates/{templateID}", "200", e2b(h.e2bTemplateGet, "ready").Body.String())
	if w = consoleSessionRequest(router, ctx, "owner-p", "POST", base+"/ready/aliases", `{"aliases":["e2b-alias"]}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	wantDocumented(t, e2bOpenAPI, "delete", "/templates/{templateID}", "200", e2b(h.e2bTemplateDeleteLocked, "e2b-alias").Body.String())
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	w = consoleSessionRequest(router, cancelled, "owner-p", "POST", base+"/ready/aliases", `{"aliases":["rolled-back"]}`)
	if w.Code < 400 {
		t.Fatal("canceled mutation acknowledged")
	}
	if h.sbKeys != nil {
		t.Fatal("fixture unexpectedly required API keys")
	}
	var data any
	_ = json.Unmarshal(w.Body.Bytes(), &data)
}

func TestConsoleTemplatesAfterSwitchOff(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	sb := pgdoc.M{"envd": true, "domain": "sandbox.example.org", externalservice.SandboxOffSinceKey: time.Now().UTC().Format(time.RFC3339),
		"templates": pgdoc.M{"base": pgdoc.M{"image": "alpine:3"}}, "limits": pgdoc.M{"maxCpu": 3}}
	es := &externalservice.ExternalService{ID: "svc", Type: "CLOUD", Status: externalservice.StatusDisabled, Config: pgdoc.M{"provider": "sandbox", "sandbox": sb}}
	if err := h.sbTemplates.DB().C("externalService").Upsert(ctx, es.ID, es); err != nil {
		t.Fatal(err)
	}
	doc := &sandboxTemplateDoc{ID: "history", Name: "history", ProjectID: "p", ServiceID: es.ID,
		Builds: []templateBuild{{BuildID: "done", Status: sandbox.BuildReady, Logs: []string{"saved"}}}}
	if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
		t.Fatal(err)
	}
	h.sandboxFor = func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		t.Error("tried to open a cluster after switch-off")
		return sandbox.New(es.SandboxConfig(), es.ID)
	}
	const base = "/project/p/sandbox-templates"
	w := consoleSessionRequest(router, ctx, "owner-p", "GET", base, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"buildID":"done"`) {
		t.Errorf("history: %d %s", w.Code, w.Body)
	}
	const logs = base + "/history/builds/done/logs"
	w = consoleSessionRequest(router, ctx, "owner-p", "GET", logs, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"logs":["saved"]`) {
		t.Errorf("stored logs: %d %s", w.Code, w.Body)
	}
	w = consoleSessionRequest(router, ctx, "owner-p", "GET", base+"/capabilities?serviceId=svc", "")
	var caps struct{ Data consoleTemplateCapabilities }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &caps) != nil || caps.Data.Runtime.MaxCPU != 3 || caps.Data.BuildEnabled || caps.Data.ImportEnabled || caps.Data.SnapshotCaptureEnabled || caps.Data.WarmingEnabled || caps.Data.TrustedWorkerAvailable {
		t.Errorf("capabilities: %d %s", w.Code, w.Body)
	}
	for _, reason := range []*templateReason{caps.Data.BuildReason, caps.Data.ImportReason, caps.Data.SnapshotCaptureReason} {
		if reason == nil || reason.Code != "provider_disabled" || reason.Message != errLocationOff.Msg {
			t.Errorf("disabled reason: %+v", reason)
		}
	}
	for _, path := range []string{base, base + "/capabilities", logs} {
		if w := consoleSessionRequest(router, ctx, "reader", "GET", path, ""); w.Code != 403 {
			t.Errorf("reader: %d %s", w.Code, w.Body)
		}
		if w := consoleSessionRequest(router, ctx, "owner-p", "GET", path+"?serviceId=unattached", ""); w.Code != 400 {
			t.Errorf("unattached: %d %s", w.Code, w.Body)
		}
	}
	if w := consoleSessionRequest(router, ctx, "owner-p", "POST", base+"/import", `{}`); w.Code != 503 || !strings.Contains(w.Body.String(), errLocationOff.Msg) {
		t.Errorf("import: %d %s", w.Code, w.Body)
	}
}

type workerLookupFailure struct {
	portImportAPI
	err error
}

func (a *workerLookupFailure) GetSecretData(context.Context, string, string) (map[string][]byte, error) {
	return nil, a.err
}

// Compare the session capabilities with the refusals an SDK actually gets. The fixture worker is on registry.example.org.
func TestTemplateActionReasons(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}
	phrases := map[string]string{
		"provider_disabled": "no new work", "templates_off": "Built-in templates work",
		"build_registry": "registry", "worker_permission": "check permissions", "worker_credential": "operator to check the provider credential",
		"build_storage": "Build storage", "worker_unavailable": "Try again in a minute", "worker_config": "operator",
		"import_policy": "import settings", "import_pins": "protect imported images", "snapshot_store": "Snapshot storage",
	}
	const registry = "registry.example.org/t"
	storage := sandbox.BuildStorage{Endpoint: "storage", Bucket: "b", AccessKey: "a", SecretKey: "s"}
	for _, tc := range []struct {
		name, registry       string
		storage              sandbox.BuildStorage
		build, imp, snapshot string
	}{
		{"no registry", "", storage, "templates_off", "templates_off", "templates_off"},
		{"disabled", registry, storage, "provider_disabled", "provider_disabled", "provider_disabled"},
		{"no storage", registry, sandbox.BuildStorage{}, "build_storage", "", "build_storage"},
		{"no endpoint", registry, sandbox.BuildStorage{Bucket: "b", AccessKey: "a"}, "build_storage", "", "build_storage"},
		{"no bucket", registry, sandbox.BuildStorage{Endpoint: "storage", AccessKey: "a"}, "build_storage", "", "build_storage"},
		{"no access", registry, sandbox.BuildStorage{Bucket: "b", Endpoint: "storage"}, "build_storage", "", "build_storage"},
		{"no secret", registry, sandbox.BuildStorage{Bucket: "b", Endpoint: "storage", AccessKey: "a"}, "", "", "build_storage"},
		{"wrong prefix", "registry.example.org/other", storage, "build_registry", "import_policy", "build_registry"},
		{"worker pin", "other.example.org/t", storage, "", "worker_config", ""},
		{"worker credential", registry, storage, "", "worker_credential", ""},
		{"worker permission", registry, storage, "", "worker_permission", ""},
		{"worker lookup", registry, storage, "", "worker_unavailable", ""},
		{"policy", registry, storage, "", "import_policy", ""},
		{"pins", registry, storage, "", "import_pins", ""},
		{"snapshots", registry, storage, "", "", "snapshot_store"},
		{"ready", registry, storage, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es := &externalservice.ExternalService{ID: "svc", Type: "CLOUD", Config: map[string]any{"provider": "sandbox"}}
			cfg := sandbox.Config{Envd: true, Domain: "sandbox.example.org", TemplateRegistry: tc.registry, BuildStorage: tc.storage}
			h.sbBuildPinsDB, h.sbPaused = db, db.C("sandbox_paused")
			var api sandbox.K8sAPI = &portImportAPI{}
			switch tc.name {
			case "worker lookup":
				api = &workerLookupFailure{err: context.DeadlineExceeded}
			case "worker credential":
				api = &workerLookupFailure{err: &kamajik8s.APIError{Status: http.StatusUnauthorized, Message: "private details"}}
			case "worker permission":
				api = &workerLookupFailure{err: &kamajik8s.APIError{Status: http.StatusForbidden, Message: "private details"}}
			case "disabled":
				es.Config["sandbox"] = pgdoc.M{"proxmoxServiceId": "compute", "envd": true, "domain": cfg.Domain}
				es.Status = externalservice.StatusDisabled
			case "pins":
				h.sbBuildPinsDB = nil
			case "snapshots":
				h.sbPaused = nil
			case "policy":
				cfg.Import.SourceRepositories = map[string][]string{"invalid": {"source"}}
			}
			if err := db.C("externalService").Upsert(ctx, es.ID, es); err != nil {
				t.Fatal(err)
			}
			if tc.name == "disabled" {
				w := consoleSessionRequest(router, ctx, "owner-p", "GET", "/project/p/service", "")
				var services struct {
					Data []struct {
						ID, Location, Status string
						SandboxE2B           bool
					}
				}
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &services) != nil || len(services.Data) != 1 || services.Data[0].Location != "compute" || !services.Data[0].SandboxE2B || services.Data[0].Status != es.Status {
					t.Errorf("disabled attachment: %d %s", w.Code, w.Body)
				}
			}
			ss := sandbox.NewWithAPI(api, cfg, es.ID)
			h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
			w := consoleSessionRequest(router, ctx, "owner-p", "GET", "/project/p/sandbox-templates/capabilities", "")
			var caps struct{ Data map[string]json.RawMessage }
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &caps) != nil || strings.Contains(w.Body.String(), "private details") {
				t.Fatal(w.Code, w.Body)
			}
			project := strings.Repeat("b", 24)
			caller := &e2bCaller{proj: &Project{ID: project, Status: StatusEnabled}, es: es, ss: ss}
			check := func(action, code, body string, handler http.HandlerFunc) {
				t.Helper()
				var reason struct{ Code, Message string }
				raw := caps.Data[action+"Reason"]
				if raw != nil && json.Unmarshal(raw, &reason) != nil {
					t.Fatal(string(raw))
				}
				if reason.Code != code || !strings.Contains(reason.Message, phrases[code]) || (raw == nil) != (code == "") || string(caps.Data[action+"Enabled"]) != strconv.FormatBool(code == "") {
					t.Errorf("%s: want reason %q, got %s with enabled=%s", action, code, raw, caps.Data[action+"Enabled"])
					return
				}
				if code == "" {
					return
				}
				req := httptest.NewRequest("POST", "/", strings.NewReader(body))
				response := httptest.NewRecorder()
				handler(response, req.WithContext(context.WithValue(ctx, e2bCtxKey{}, caller)))
				var refusal struct{ Message string }
				want := 503
				if action == "snapshotCapture" && code != "provider_disabled" {
					want = 403 // a lasting refusal: a client retries a 503
				}
				if response.Code != want || json.Unmarshal(response.Body.Bytes(), &refusal) != nil || refusal.Message != reason.Message {
					t.Errorf("%s: want %d %q, got %d %s", action, want, reason.Message, response.Code, response.Body)
				}
			}
			check("build", tc.build, `{"name":"app"}`, h.e2bTemplateRequestLocked)
			if tc.name == "wrong prefix" {
				doc := &sandboxTemplateDoc{ID: "app", Name: "app", ProjectID: project, ServiceID: es.ID, Builds: []templateBuild{{BuildID: "pending", Status: sandbox.BuildWaiting}}}
				if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
					t.Fatal(err)
				}
				check("build", tc.build, `{}`, func(w http.ResponseWriter, r *http.Request) {
					h.e2bTemplateBuildLocked(w, consoleE2BRequest(r, caller, doc.ID, "pending", nil))
				})
			}
			check("import", tc.imp, `{"name":"app","source":"`+tc.registry+`/`+project+`/0123456789abcdef0123@sha256:`+strings.Repeat("a", 64)+`"}`, h.e2bTemplateImport)
			check("snapshotCapture", tc.snapshot, `{}`, h.e2bSnapshotCreate)
		})
	}
}

func TestTemplateCopyNeedsBothKeysButRunDoesNot(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}
	cfg := sandbox.Config{TemplateRegistry: "registry.example.org/t", BuildStorage: sandbox.BuildStorage{Endpoint: "storage", Bucket: "b", AccessKey: "a"}}
	api := &portImportAPI{pods: map[string]map[string]any{}}
	ss := sandbox.NewWithAPI(api, cfg, "svc")
	h.sandboxFor = func(*externalservice.ExternalService) (*sandbox.Service, error) { return ss, nil }
	caller := &e2bCaller{proj: &Project{ID: "p", Status: StatusEnabled}, es: &externalservice.ExternalService{ID: "svc"}, ss: ss}
	if err := h.sbTemplates.DB().C("project").Upsert(ctx, "p", caller.proj); err != nil { // a build start reads it again
		t.Fatal(err)
	}
	doc := &sandboxTemplateDoc{ID: "app", Name: "app", ProjectID: "p", ServiceID: "svc", UploadKey: "test", Builds: []templateBuild{{BuildID: "build", Status: sandbox.BuildWaiting}}}
	if err := h.sbTemplates.Upsert(ctx, doc.ID, doc); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		body    string
		status  int
	}{
		{"file URL", h.e2bTemplateFile, "", 503},
		{"upload", h.e2bTemplateUpload, "", 503},
		{"COPY", h.e2bTemplateBuild, `{"steps":[{"type":"COPY","args":["file","/file"],"filesHash":"file1234"}]}`, 503},
		{"RUN", h.e2bTemplateBuild, `{"steps":[{"type":"RUN","args":["echo hi"]}]}`, 202},
	} {
		expires := time.Now().Add(time.Minute).Unix()
		signed := fmt.Sprintf("/?expires=%d&token=%s", expires, uploadSignature(doc, "file1234", expires))
		req := consoleE2BRequest(httptest.NewRequest("POST", signed, nil), caller, doc.ID, "build", []byte(tc.body))
		chi.RouteContext(req.Context()).URLParams.Add("hash", "file1234")
		w := httptest.NewRecorder()
		tc.handler(w, req)
		if w.Code != tc.status || (tc.status == 503 && !strings.Contains(w.Body.String(), buildStorageMissing.Message)) {
			t.Errorf("%s: %d %s", tc.name, w.Code, w.Body)
		}
	}
}

// An upload URL is good for one context of one template and for a time; the secret it is signed with is not a token.
func TestTemplateUploadURLIsSigned(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	doc := &sandboxTemplateDoc{ID: "app", Name: "app", ProjectID: "p", ServiceID: "svc", UploadKey: "stored-secret"}
	off := &sandboxTemplateDoc{ID: "off", Name: "off", ProjectID: "p", ServiceID: "svc"}
	for _, d := range []*sandboxTemplateDoc{doc, off} {
		if err := h.sbTemplates.Upsert(ctx, d.ID, d); err != nil {
			t.Fatal(err)
		}
	}
	soon, past := time.Now().Add(time.Minute).Unix(), time.Now().Add(-time.Minute).Unix()
	link := func(expires int64, token string) string { return fmt.Sprintf("/?expires=%d&token=%s", expires, token) }
	for _, tc := range []struct {
		name, template, url string
		refused             bool
	}{
		{"signed", "app", link(soon, uploadSignature(doc, "file1234", soon)), false},
		{"the stored secret alone", "app", "/?token=stored-secret", true},
		{"the stored secret with a time", "app", link(soon, "stored-secret"), true},
		{"expired", "app", link(past, uploadSignature(doc, "file1234", past)), true},
		{"a later time than the signed one", "app", link(soon+60, uploadSignature(doc, "file1234", soon)), true},
		{"signed for another context", "app", link(soon, uploadSignature(doc, "file5678", soon)), true},
		{"a template without a secret", "off", link(soon, uploadSignature(off, "file1234", soon)), true},
		{"no time", "app", "/?token=" + uploadSignature(doc, "file1234", 0), true},
	} {
		req := consoleE2BRequest(httptest.NewRequest("PUT", tc.url, nil), nil, tc.template, "", nil)
		chi.RouteContext(req.Context()).URLParams.Add("hash", "file1234")
		w := httptest.NewRecorder()
		h.e2bTemplateUpload(w, req)
		if refused := w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "invalid upload URL"); refused != tc.refused {
			t.Errorf("%s: %d %s, want refused = %t", tc.name, w.Code, w.Body, tc.refused)
		}
	}
}

// A template of an earlier version holds an uploadToken that its upload URLs carried. It signs nothing: the first new
// URL gets a key of its own, which the next one and a later save of the template keep.
func TestTemplateUploadKeyIsNotTheOldToken(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	h.sandboxGates = func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
		return []sandbox.Gate{{Name: "fixture", OK: true}}
	}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer store.Close()
	ss := sandbox.NewWithAPI(&portImportAPI{pods: map[string]map[string]any{}}, sandbox.Config{TemplateRegistry: "registry.example.org/t",
		BuildStorage: sandbox.BuildStorage{Endpoint: store.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}}, "svc")
	caller := &e2bCaller{proj: &Project{ID: "p", Status: StatusEnabled}, es: &externalservice.ExternalService{ID: "svc"}, ss: ss}
	if err := h.sbTemplates.Upsert(ctx, "app", pgdoc.M{"id": "app", "name": "app", "projectId": "p", "serviceId": "svc", "uploadToken": "old-token"}); err != nil {
		t.Fatal(err)
	}
	loaded := func() *sandboxTemplateDoc {
		var d sandboxTemplateDoc
		if found, err := h.sbTemplates.Get(ctx, "app", &d); err != nil || !found {
			t.Fatal(found, err)
		}
		return &d
	}
	call := func(handler http.HandlerFunc, target string) *httptest.ResponseRecorder {
		req := consoleE2BRequest(httptest.NewRequest("PUT", target, nil), caller, "app", "", nil)
		chi.RouteContext(req.Context()).URLParams.Add("hash", "file1234")
		w := httptest.NewRecorder()
		handler(w, req)
		return w
	}
	refused := func(target string) bool {
		w := call(h.e2bTemplateUpload, target)
		return w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "invalid upload URL")
	}
	expires := time.Now().Add(time.Minute).Unix()
	forged := fmt.Sprintf("/?expires=%d&token=%s", expires, uploadSignature(&sandboxTemplateDoc{ID: "app", UploadKey: "old-token"}, "file1234", expires))
	before := loaded()
	if !refused(forged) {
		t.Error("a URL signed with the old token was accepted before the first new URL")
	}
	var urls []string
	for range 2 {
		w := call(h.e2bTemplateFile, "/")
		var v struct{ URL string }
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusCreated || v.URL == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("file URL: %d %s", w.Code, w.Body)
		}
		urls = append(urls, v.URL)
		if err := h.saveTemplate(ctx, before); err != nil { // read before the key was made
			t.Fatal(err)
		}
	}
	if key := loaded().UploadKey; key == "" || key == "old-token" {
		t.Errorf("upload key = %q", key)
	}
	for _, u := range urls {
		if refused(u) {
			t.Errorf("a URL that was just handed out is refused: %s", u)
		}
	}
	if !refused(forged) {
		t.Error("a URL signed with the old token was accepted")
	}
}

// A parent that got another build after the request read it is the caller's conflict, and no worker starts.
func TestBuildOnAChangedParentIsAConflict(t *testing.T) {
	h, ctx, _ := consoleSessionFixture(t)
	db := h.sbTemplates.DB()
	if err := registrypins.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	h.sbBuildPinsDB = db
	ss, err := h.sandboxFor(nil)
	if err != nil {
		t.Fatal(err)
	}
	const parentID, childID = "aaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbb"
	image := "registry.example.org/t/p/" + parentID + "@sha256:"
	parent := &sandboxTemplateDoc{ID: parentID, ProjectID: "p", ServiceID: "svc", Name: "parent", Tags: map[string]string{"default": "one"},
		Builds: []templateBuild{{BuildID: "one", Status: sandbox.BuildReady, Image: image + strings.Repeat("a", 64)}}}
	child := &sandboxTemplateDoc{ID: childID, ProjectID: "p", ServiceID: "svc", Name: "child", Tags: map[string]string{},
		Builds: []templateBuild{{BuildID: "child-one", Status: sandbox.BuildWaiting}}}
	for _, d := range []*sandboxTemplateDoc{parent, child} {
		if _, err := h.sbTemplates.InsertOne(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	c := &e2bCaller{proj: &Project{ID: "p"}, es: &externalservice.ExternalService{ID: "svc"}, ss: ss}
	base, err := h.resolveBase(ctx, c, "", "parent", nil)
	if err != nil {
		t.Fatal(err)
	}
	parent.Builds[0].Image = image + strings.Repeat("b", 64)
	if err := h.saveTemplate(ctx, parent); err != nil {
		t.Fatal(err)
	}
	_, err = h.acquireBuildPins(ctx, c, child, &child.Builds[0], base, "", "parent", nil)
	if status, msg := e2bError(err); status != http.StatusConflict || !strings.Contains(msg, "start a new build") {
		t.Fatalf("got %d %q: %v", status, msg, err)
	}
}
