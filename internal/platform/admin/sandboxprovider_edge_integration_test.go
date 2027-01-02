//go:build integration

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The public edge of a sandbox provider: only a run writes it, public access is switched on only through its gate, and
// while public access is on or a custom domain is left nothing takes the provider's cluster away.
func TestProviderPublicEdge(t *testing.T) {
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
	for _, c := range []string{externalServiceCollection, "project", "users", "cloudResource", "function_domains", pricePlanCollection, pricePlanRuleCollection} {
		if err := db.C(c).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reports := 0
	during := func() {} // runs once inside the next save that has functions on, between its read and its write
	h := &Handler{repo: NewRepo(db), jobsScheduler: true}
	h.SetFunctionGate(FunctionGate{SealingKey: true, ProxyWindow: 90 * time.Second,
		Proxies: func(context.Context, string) (int, error) { // private reports prove nothing of the edge
			other := during
			during = func() {}
			other()
			return 2, nil
		},
		PublicProxies: func(context.Context, string) (int, error) { return reports, nil },
		Domains: func(ctx context.Context, id string) (bool, error) {
			return db.C("function_domains").Exists(ctx, pgdoc.M{"serviceId": id})
		}})
	kubeconfig := func(server, token string) string {
		return "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster: {server: \"https://" + server + ":6443\"}\nusers:\n- name: u\n  user: {token: " + token + "}\ncontexts:\n- name: x\n  context: {cluster: c, user: u}\ncurrent-context: x\n"
	}
	edge := pgdoc.M{"domain": "fn.example.net", "address": "192.0.2.10"}
	for id, functions := range map[string]pgdoc.M{"sbx": {"enabled": true, "publicEdge": edge}, "plain": {"enabled": true}} {
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": id, "name": id, "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
			"config": pgdoc.M{"provider": "sandbox", platformlife.ProviderMarker: "pi-" + id, "sandbox": pgdoc.M{"mode": "shared", "domain": "sbx.example.org", "proxmoxServiceId": "pve", "functions": functions}},
			"secret": pgdoc.M{"kubeconfig": kubeconfig("192.0.2.1", "a"), "functionWakeToken": "private", "functionPublicWakeToken": "private"}}); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	r.Post("/service", h.externalServiceCreate)
	r.Put("/service/{id}", h.externalServiceUpdate)
	r.Delete("/service/{id}", h.externalServiceDelete)
	call := func(ctx context.Context, method, path, body string) (int, string) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/service"+path, strings.NewReader(body)).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"})))
		return w.Code, w.Body.String()
	}
	type m = map[string]any
	save := func(id string, secret m, sandbox m) (int, string) {
		b, _ := json.Marshal(m{"config": m{"sandbox": sandbox}, "secret": secret})
		return call(ctx, http.MethodPut, "/"+id, string(b))
	}
	block := func(functions m) m {
		return m{"mode": "shared", "domain": "sbx.example.org", "proxmoxServiceId": "pve", "functions": functions}
	}
	public := func(on bool, rps int, projects ...string) m {
		return block(m{"enabled": true, "public": m{"enabled": on, "allowedProjects": projects, "rateLimit": m{"rps": rps}}})
	}
	want := func(why string, status int, text string) func(int, string) {
		return func(code int, body string) {
			t.Helper()
			if code != status || !strings.Contains(body, text) {
				t.Fatalf("%s: %d %s, want %d with %q", why, code, body, status, text)
			}
			doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "sbx")
			if err != nil || doc != nil && !sameJSONValue(functionEdge(doc["config"].(m)), edge) {
				t.Fatalf("%s: the stored edge changed: %v %v", why, doc, err)
			}
		}
	}

	// Forged metadata, on a create, on a provider without an edge and over one that is there.
	forged := m{"domain": "fn.example.com", "address": "192.0.2.66"}
	want("create", 409, "managed-services run only")(call(ctx, http.MethodPost, "", `{"name":"n","config":{"provider":"sandbox","sandbox":{"functions":{"publicEdge":{"domain":"fn.example.com","address":"192.0.2.66"}}}}}`))
	want("forged", 409, "managed-services run only")(save("plain", nil, block(m{"enabled": true, "publicEdge": forged})))
	want("replaced", 409, "managed-services run only")(save("sbx", nil, block(m{"enabled": true, "publicEdge": forged})))
	want("taken away", 409, "managed-services run only")(save("sbx", nil, block(m{"enabled": true, "publicEdge": nil})))
	want("left out", 200, "")(save("sbx", nil, block(m{"enabled": true, "idleSeconds": 120})))
	want("functions left out", 200, "")(save("sbx", nil, m{"mode": "shared", "domain": "sbx.example.org", "proxmoxServiceId": "pve"}))

	// Each part of the gate, then the switch.
	want("no edge, nothing asked", 200, "")(save("plain", nil, public(true, 500, "p1")))
	want("rate", 400, "at most 20 requests")(save("sbx", nil, public(true, 21, "p1")))
	_, refusal := save("sbx", nil, public(true, 0, "p1"))
	for _, text := range []string{"token of its own", "rule for resource type function", "0 of 2 public"} {
		if !strings.Contains(refusal, text) {
			t.Fatalf("the refusal does not say %q: %s", text, refusal)
		}
	}
	if _, err := db.C(externalServiceCollection).SetByID(ctx, "sbx", pgdoc.M{"secret.functionPublicWakeToken": "public"}, nil); err != nil {
		t.Fatal(err)
	}
	for c, doc := range map[string]pgdoc.M{pricePlanCollection: {"_id": "plan", "enabled": true}, pricePlanRuleCollection: {"_id": "r", "pricePlanId": "plan", "resourceType": "function"}} {
		if err := h.repo.InsertDocKeepID(ctx, c, doc); err != nil {
			t.Fatal(err)
		}
	}
	reports = 1
	want("one replica", 409, "1 of 2 public")(save("sbx", nil, public(true, 0, "p1")))
	want("off is always taken", 200, "")(save("sbx", nil, public(false, 0, "p1")))
	reports = 2
	want("switched on", 200, "")(save("sbx", nil, public(true, 0, "p1", "p2")))
	reports = 0
	want("a later save with no replica", 200, "")(save("sbx", nil, public(true, 10, "p1", "p2")))
	want("another project with no replica", 409, "0 of 2 public")(save("sbx", nil, public(true, 0, "p1", "p3")))
	want("a project taken away", 200, "")(save("sbx", nil, public(true, 0, "p1")))

	// Another save takes access away between this one's read and its write: it is not put back.
	functionsOff := public(true, 0, "p1")
	functionsOff["functions"].(m)["enabled"] = false
	for why, other := range map[string]m{"public access": public(false, 0, "p1", "p2"), "a project": public(true, 0, "p1"), "functions": functionsOff} {
		reports = 2
		want("on before "+why+" is taken away", 200, "")(save("sbx", nil, public(true, 0, "p1", "p2")))
		reports = 0
		during = func() { want(why+" taken away meanwhile", 200, "")(save("sbx", nil, other)) }
		want("a save that read "+why, 409, "access of this provider changed")(save("sbx", nil, public(true, 10, "p1", "p2")))
		doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "sbx")
		if err != nil {
			t.Fatal(err)
		}
		if f, _ := functionsBlock(doc); f.Enabled && f.Public.Allows("p2") {
			t.Fatalf("%s is back: %+v", why, f)
		}
	}
	reports = 2
	want("on again", 200, "")(save("sbx", nil, public(true, 0, "p1")))
	reports = 0
	during = func() { want("a project taken away meanwhile", 200, "")(save("sbx", nil, public(true, 0))) }
	want("off over a newer save", 200, "")(save("sbx", nil, public(false, 0, "p1")))

	// Who owns the row is the run's to say: a body that says otherwise does not get past the gate, and neither does a
	// save that read the row while it was not the installation's.
	replaced := func(v any) {
		t.Helper()
		if _, err := db.C(externalServiceCollection).SetByID(ctx, "sbx", pgdoc.M{"config." + platformlife.ProviderReplaced: v}, nil); err != nil {
			t.Fatal(err)
		}
	}
	disowned := func(rps int) (int, string) {
		b, _ := json.Marshal(m{"config": m{platformlife.ProviderReplaced: true, "sandbox": public(true, rps, "p1")}})
		return call(ctx, http.MethodPut, "/sbx", string(b))
	}
	want("disowned by the body", 409, "0 of 2 public")(disowned(0))
	want("disowned by the body, rate", 400, "at most 20 requests")(disowned(500))
	replaced(true)
	during = func() { replaced(nil) }
	want("owned again meanwhile", 409, "access of this provider changed")(save("sbx", nil, public(true, 500, "p1")))
	reports = 2
	want("on for what follows", 200, "")(save("sbx", nil, public(true, 0, "p1")))

	// Public access on, then a domain left: the cluster stays. New credentials for the same cluster are no move.
	moved := m{"kubeconfig": kubeconfig("192.0.2.2", "a")}
	gone := func(why, text string, on bool) {
		t.Helper()
		want(why+", another cluster", 409, text)(save("sbx", moved, public(on, 0, "p1")))
		separate, workers := public(on, 0, "p1"), public(on, 0, "p1")
		separate["mode"], workers["proxmoxServiceId"] = "separate", "pve2"
		want(why+", another placement", 409, text)(save("sbx", nil, separate))
		want(why+", other workers", 409, text)(save("sbx", nil, workers))
		want(why+", another kind", 409, text)(call(ctx, http.MethodPut, "/sbx", `{"config":{"provider":"dbaas"}}`))
		want(why+", delete", 409, text)(call(ctx, http.MethodDelete, "/sbx", ""))
		want(why+", new credentials", 200, "")(save("sbx", m{"kubeconfig": kubeconfig("192.0.2.1", "b")}, public(on, 0, "p1")))
	}
	gone("public on", "Switch it off first", true)
	want("switched off", 200, "")(save("sbx", nil, public(false, 0, "p1")))
	if _, err := db.C("function_domains").InsertOne(ctx, pgdoc.M{"_id": "d", "serviceId": "sbx"}); err != nil {
		t.Fatal(err)
	}
	gone("a domain left", "still have custom domains", false)
	if _, err := db.C("function_domains").DeleteByID(ctx, "d"); err != nil {
		t.Fatal(err)
	}

	// An admission that holds the lock is waited for, and its domain is seen.
	done := make(chan string, 1)
	if err := db.WithTx(ctx, func(tx context.Context) error {
		if err := db.LockXact(tx, project.FunctionDomainProviderLock+"sbx"); err != nil {
			return err
		}
		if _, err := db.C("function_domains").InsertOne(tx, pgdoc.M{"_id": "late", "serviceId": "sbx"}); err != nil {
			return err
		}
		go func() { _, body := call(ctx, http.MethodDelete, "/sbx", ""); done <- body }()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			var waits bool
			if err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waits); err != nil || waits {
				return err
			}
		}
		t.Error("the delete did not wait for the admission")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if body := <-done; !strings.Contains(body, "still have custom domains") {
		t.Fatalf("the delete missed a domain admitted meanwhile: %s", body)
	}
	if _, err := db.C("function_domains").DeleteByID(ctx, "late"); err != nil {
		t.Fatal(err)
	}

	// A move leaves the edge behind: it stands on the old cluster, and so do the replicas that still report.
	want("moved with public access on", 409, "Switch it off first")(save("sbx", moved, public(true, 0, "p1")))
	old := edge
	edge = nil
	want("moved once free", 200, "")(save("sbx", moved, public(false, 0, "p1")))
	back := public(true, 0, "p1")
	back["functions"].(m)["publicEdge"] = old
	want("the old edge sent back", 409, "managed-services run only")(save("sbx", nil, back))
	want("public access without an edge", 200, "")(save("sbx", nil, public(true, 0, "p1")))
	if doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "sbx"); err != nil {
		t.Fatal(err)
	} else if f, _ := functionsBlock(doc); f.PublicEdge != nil {
		t.Fatalf("the moved provider has the edge of its old cluster: %+v", f.PublicEdge)
	}
	want("deleted once free", 200, "")(call(ctx, http.MethodDelete, "/sbx", ""))

	t.Run("managed installation", func(t *testing.T) {
		enc := textcrypt.New("test-key")
		h.esSvc = externalservice.NewService(externalservice.NewRepo(db), enc)
		forgot := 0
		h.SetPlatformFunctions(nil, func() { forgot++ })
		built := &sandbox.FunctionPublicEdge{Domain: "fn.example.net", Address: "192.0.2.10"}
		in := &platformlife.Installation{ID: "pi-run", ServiceID: "pve"}
		in.Spec.Sandbox = &platformlife.SandboxSpec{Placement: "shared", Functions: &platformlife.SandboxFunctions{Enabled: true, PublicEdge: built}}
		in.Status.Providers = &platformlife.ProviderIDs{Sandbox: "run"}
		in.Status.Sandbox = &platformlife.SandboxStatus{Placement: "shared", Functions: &platformlife.FunctionsStatus{PublicEdge: built}}
		kc := kubeconfig("192.0.2.1", "a")
		if err := h.repo.InsertDocKeepID(ctx, externalServiceCollection, pgdoc.M{"_id": "run", "type": "CLOUD", "status": "DISABLED",
			"config": m{"provider": "sandbox", platformlife.ProviderMarker: in.ID, "sandbox": public(false, 10, "p1")},
			"secret": m{"kubeconfig": enc.Encrypt(kc), "functionWakeToken": enc.Encrypt("private")}}); err != nil {
			t.Fatal(err)
		}
		if err := h.PlatformFunctionPublicWakeToken(ctx, in, "plain", "wrong"); err == nil {
			t.Fatal("wrote on another provider")
		}
		if err := h.PlatformFunctionPublicWakeToken(ctx, in, "run", "public-bearer"); err != nil || forgot != 1 {
			t.Fatalf("bearer: %v, forgets %d", err, forgot)
		}
		site := &platformlife.SandboxSite{FunctionProviderID: "run", PublicEdge: built, Kubeconfig: kc}

		// Another provider serves a custom domain below the new zone. The edge would reserve the name and end that domain.
		h.platform = platformlife.NewStore(db, enc)
		if err := h.platform.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		overlap := func(why, domain string) {
			t.Helper()
			pf := platformlife.Preflight{Installation: in}
			if err := h.publicEdgeSites(ctx, &pf); err != nil {
				t.Fatal(err)
			}
			if got := in.Spec.PublicEdgeOverlap(pf.ReservedDomains); (got != "") != (domain != "") || !strings.Contains(got, domain) {
				t.Fatalf("%s: the save and the Check say %q", why, got)
			}
		}
		overlap("no claim", "")
		if _, err := db.C("function_domains").InsertOne(ctx, m{"_id": "draft", "serviceId": "other", "hostname": "draft.fn.example.net"}); err != nil {
			t.Fatal(err)
		}
		overlap("a draft holds no name", "")
		// The claim is made after the Check, by an admission that is still open when the run records the edge.
		recorded := make(chan error, 1)
		if err := db.WithTx(ctx, func(tx context.Context) error {
			if err := db.LockXactShared(tx, project.FunctionDomainZonesLock); err != nil {
				return err
			}
			if _, err := db.C("function_domains").InsertOne(tx, m{"_id": "live", "serviceId": "other", "hostname": "api.fn.example.net", "claim": "api.fn.example.net"}); err != nil {
				return err
			}
			go func() { recorded <- h.PlatformSandboxSite(ctx, in, site) }()
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				var waits bool
				if err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted)`).Scan(&waits); err != nil || waits {
					return err
				}
			}
			t.Error("the run did not wait for the admission")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-recorded; !errors.Is(err, platformlife.ErrProviderConflict) || !strings.Contains(err.Error(), "api.fn.example.net") {
			t.Fatalf("the edge was recorded over a custom domain: %v", err)
		}
		if doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "run"); err != nil || functionEdge(doc["config"].(m)) != nil {
			t.Fatalf("the refused edge is stored: %v %v", doc, err)
		}
		overlap("a claim", "api.fn.example.net")
		if _, err := db.C("function_domains").SetByID(ctx, "live", m{"deletingAt": time.Now()}, nil); err != nil {
			t.Fatal(err)
		}
		overlap("a domain being removed is out of service", "")
		if err := h.PlatformSandboxSite(ctx, in, site); err != nil {
			t.Fatal(err)
		}
		doc, _ := h.repo.FindDoc(ctx, externalServiceCollection, "run")
		cfg := h.sandboxOf(doc).SandboxConfig()
		if cfg.Functions.Public.Enabled || cfg.Functions.Public.RateLimit.RPS != 10 || cfg.Functions.PublicEdge == nil || *cfg.Functions.PublicEdge != *built || cfg.FunctionWakeToken != "private" || cfg.FunctionPublicWakeToken != "public-bearer" || doc["secret"].(m)["functionPublicWakeToken"] == "public-bearer" {
			t.Fatal("wrong published settings or unsealed bearer")
		}
		site.PublicEdge = nil
		if _, err := db.C(externalServiceCollection).SetByID(ctx, "run", m{"config.sandbox.functions.public.enabled": true}, nil); err != nil {
			t.Fatal(err)
		}
		if h.PlatformSandboxSite(ctx, in, site) == nil {
			t.Fatal("withdrew with public access on")
		}
		if _, err := db.C(externalServiceCollection).SetByID(ctx, "run", m{"config.sandbox.functions.public.enabled": false}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("function_domains").InsertOne(ctx, m{"_id": "retiring", "serviceId": "run", "deletingAt": time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.PlatformDisable(ctx, in, &platformlife.Secrets{}); err == nil || h.PlatformSandboxSite(ctx, in, site) == nil || h.PlatformSandboxOffRun(ctx, in.ID, time.Now()) == nil {
			t.Fatal("disabled provider stranded a retiring binding")
		}
		if _, err := db.C("function_domains").DeleteByID(ctx, "retiring"); err != nil {
			t.Fatal(err)
		}
		if err := h.PlatformSandboxSite(ctx, in, site); err != nil {
			t.Fatal(err)
		}
		doc, _ = h.repo.FindDoc(ctx, externalServiceCollection, "run")
		if cfg := h.sandboxOf(doc).SandboxConfig(); cfg.Functions.PublicEdge != nil || cfg.FunctionPublicWakeToken == "" {
			t.Fatal("withdrawal must keep credentials until cluster cleanup")
		}

		// An earlier release could leave a built edge without the provider's id. It is free once no provider of the
		// installation holds an edge, and only then.
		in.Status.Providers.Sandbox = ""
		gone := &platformlife.SandboxSite{FunctionProviderGone: true}
		edgeOn := func(id string, edge any) {
			t.Helper()
			if _, err := db.C(externalServiceCollection).SetByID(ctx, id, m{"config.sandbox.functions.publicEdge": edge}, nil); err != nil {
				t.Fatal(err)
			}
		}
		edgeOn("run", built)
		if h.publicEdgeChange(ctx, in, true) == nil || h.PlatformSandboxSite(ctx, in, gone) == nil {
			t.Fatal("an edge that a provider of the installation holds was given up")
		}
		edgeOn("run", nil)
		edgeOn("plain", built) // not the installation's
		if err := errors.Join(h.publicEdgeChange(ctx, in, true), h.PlatformSandboxSite(ctx, in, gone)); err != nil {
			t.Fatalf("the edge went with its provider: %v", err)
		}
		if _, err := db.Pool.Exec(ctx, `ALTER TABLE "externalService" RENAME COLUMN doc TO away`); err != nil {
			t.Fatal(err)
		}
		if h.publicEdgeChange(ctx, in, true) == nil || h.PlatformSandboxSite(ctx, in, gone) == nil {
			t.Fatal("the providers could not be read, and the edge was given up")
		}
	})
}
