package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// TestApplyServiceConnectionBodyEncryptsSecret is the regression guard for finding [29]: cloud
// credentials submitted on the Connection-tab save must be ENCRYPTED at rest, never persisted as
// plaintext. It drives the real merge path with a keyed encryptor and asserts (a) the stored
// adminPassword is not the plaintext, and (b) it round-trips back via the same key.
func TestApplyServiceConnectionBodyEncryptsSecret(t *testing.T) {
	const key = "dev-359ac834f15e8e013db24c77b6b3e64c"
	enc := textcrypt.New(key)
	h := &Handler{esSvc: externalservice.NewService(nil, enc)}

	req := httptest.NewRequest(http.MethodPut, "/service/svc-1",
		strings.NewReader(`{"secret":{"adminPassword":"super-secret"}}`))
	doc := pgdoc.M{}
	if aerr := h.applyServiceConnectionBody(req, doc); aerr != nil {
		t.Fatalf("applyServiceConnectionBody returned error: %#v", aerr)
	}
	stored, _ := doc["secret"].(pgdoc.M)["adminPassword"].(string)
	if stored == "" || stored == "super-secret" {
		t.Fatalf("adminPassword must be stored ENCRYPTED, got %q", stored)
	}
	if got := enc.Decrypt(stored); got != "super-secret" {
		t.Fatalf("stored secret must decrypt to plaintext, got %q", got)
	}
}

// The provider form sends the gateway's token id back as it read it. Without the secret beside it the id is ignored: a
// page opened before a rotation would otherwise name the old token. An empty id takes both away.
func TestApplyServiceConnectionBodyGatewayToken(t *testing.T) {
	h := &Handler{}
	for _, tc := range []struct{ name, body, id, secret string }{
		{"a stale form", `{"config":{"csiGatewayTokenId":"csi@pve!gateway-old","poolPrefix":"x-"},"secret":{"tokenSecret":""}}`, "csi@pve!gateway-new", "sealed"},
		{"a blank secret beside it", `{"config":{"csiGatewayTokenId":"csi@pve!gateway-old"},"secret":{"csiGatewaySecret":""}}`, "csi@pve!gateway-new", "sealed"},
		{"both", `{"config":{"csiGatewayTokenId":"csi@pve!gateway"},"secret":{"csiGatewaySecret":"s"}}`, "csi@pve!gateway", "s"},
		{"taken away", `{"config":{"csiGatewayTokenId":""}}`, "", ""},
	} {
		doc := pgdoc.M{"config": pgdoc.M{"provider": "proxmox", "csiGatewayTokenId": "csi@pve!gateway-new"}, "secret": pgdoc.M{"csiGatewaySecret": "sealed"}}
		if err := h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/pve", strings.NewReader(tc.body)), doc); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := gatewayToken(doc); got != [2]string{tc.id, tc.secret} {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// TestServiceNotFoundErr pins the exact 404 from get(id) →
// ServiceNotFoundException("Service not found: %s") (interpolated, no trailing space) + status/code.
// Every field-set PUT (and PUT /{id}/update) resolves the doc via get(id) → this error when absent.
func TestServiceNotFoundErr(t *testing.T) {
	err := serviceNotFoundErr("svc-1")
	if err.Msg != "Service not found: svc-1" {
		t.Errorf("message=%q want %q", err.Msg, "Service not found: svc-1")
	}
	if err.Status != http.StatusNotFound || err.Code != http.StatusNotFound {
		t.Errorf("status/code=%d/%d want %d/%d", err.Status, err.Code, http.StatusNotFound, http.StatusNotFound)
	}
}

// TestEnsureMap covers the nil-safe sub-map accessor: missing key → fresh stored map; existing
// pgdoc.M → returned as-is; a map[string]any (a freshly-decoded body) → converted to pgdoc.M + stored.
func TestEnsureMap(t *testing.T) {
	// missing → created + stored back on the parent.
	doc := pgdoc.M{}
	m := ensureMap(doc, "config")
	m["x"] = 1
	if got, _ := doc["config"].(pgdoc.M); got == nil || got["x"] != 1 {
		t.Fatalf("missing key: config not created/stored, doc=%#v", doc)
	}
	// existing pgdoc.M → same instance.
	doc2 := pgdoc.M{"config": pgdoc.M{"a": "b"}}
	if got := ensureMap(doc2, "config"); got["a"] != "b" {
		t.Errorf("existing pgdoc.M not returned, got=%#v", got)
	}
	// map[string]any → converted + stored as pgdoc.M.
	doc3 := pgdoc.M{"config": map[string]any{"a": "b"}}
	got := ensureMap(doc3, "config")
	if got["a"] != "b" {
		t.Errorf("map[string]any not converted, got=%#v", got)
	}
	if _, ok := doc3["config"].(pgdoc.M); !ok {
		t.Errorf("converted map not stored back as pgdoc.M, doc=%#v", doc3)
	}
}

// TestEnsureConfig is the config-specific wrapper around ensureMap.
func TestEnsureConfig(t *testing.T) {
	doc := pgdoc.M{}
	cfg := ensureConfig(doc)
	cfg["apiUrl"] = "http://k"
	if got, _ := doc["config"].(pgdoc.M); got == nil || got["apiUrl"] != "http://k" {
		t.Fatalf("ensureConfig did not create/store config, doc=%#v", doc)
	}
}

// TestQuotaNestsUnderProvisioning verifies the quota PUT stores the body at config.provisioning.quota
// (config.getProvisioning().setQuota(body)), creating the intermediate maps when absent.
func TestQuotaNestsUnderProvisioning(t *testing.T) {
	doc := pgdoc.M{}
	cfg := ensureConfig(doc)
	prov := ensureMap(cfg, "provisioning")
	prov["quota"] = pgdoc.M{"cpu": 4}
	got, ok := doc["config"].(pgdoc.M)["provisioning"].(pgdoc.M)["quota"].(pgdoc.M)
	if !ok {
		t.Fatalf("quota not nested under config.provisioning.quota, doc=%#v", doc)
	}
	if got["cpu"] != 4 {
		t.Errorf("quota.cpu=%#v want 4", got["cpu"])
	}
}

// TestShapeExternalServiceStripsSecret re-asserts (against the existing handler.go helper) the
// invariant every mutation response relies on: `_id`→`id` and `secret` dropped (never to the client).
func TestShapeExternalServiceStripsSecret(t *testing.T) {
	doc := pgdoc.M{"_id": "svc-1", "name": "dev", "secret": pgdoc.M{"adminPassword": "p"}, "prometheusAuth": pgdoc.M{"bearerToken": "token"}}
	shapeExternalService(doc)
	if doc["id"] != "svc-1" {
		t.Errorf("_id not renamed to id, doc=%#v", doc)
	}
	if _, ok := doc["_id"]; ok {
		t.Errorf("_id must be removed, doc=%#v", doc)
	}
	for _, key := range []string{"secret", "prometheusAuth"} {
		if _, ok := doc[key]; ok {
			t.Errorf("%s must be stripped", key)
		}
	}
}

// TestExternalServiceMutRoutesNoPanic registers ONLY the new mutation routes on a fresh router and
// asserts no chi panic (conflicting sibling param names / duplicate routes). The full tree is
// exercised by TestRoutesNoPanic; this isolates the new group (and is safe to run before the
// integrator wires it into Routes()).
func TestExternalServiceMutRoutesNoPanic(t *testing.T) {
	defer func() {
		if rec := recover(); rec != nil {
			t.Fatalf("routeExternalServiceMut panicked at registration: %v", rec)
		}
	}()
	(&Handler{}).routeExternalServiceMut(chi.NewRouter())
}

func TestApplyServiceConnectionBodyRefusesAmbiguousRegionBeforeMerge(t *testing.T) {
	for _, region := range []string{"", "  "} {
		cfg := pgdoc.M{"region": "west", "regions": pgdoc.M{"east": nil, "west": nil}}
		doc := pgdoc.M{"name": "original", "config": cfg}
		body := fmt.Sprintf(`{"name":"edited","config":{"region":%q}}`, region)
		req := httptest.NewRequest(http.MethodPut, "/service/s", strings.NewReader(body))
		if herr := (&Handler{}).applyServiceConnectionBody(req, doc); herr == nil {
			t.Errorf("accepted blank region %q", region)
		}
		if doc["name"] != "original" || cfg["region"] != "west" {
			t.Errorf("refused update merged: %v", doc)
		}
	}
}

// The Connection save stores config.provisioning.quota too, with the check of PUT /{id}/quota.
func TestApplyServiceConnectionBodyRefusesAQuotaThatIsNotWhole(t *testing.T) {
	put := func(stored any, quota string) (pgdoc.M, *httpx.HTTPError) {
		doc := pgdoc.M{"name": "original", "config": pgdoc.M{"provisioning": pgdoc.M{"quota": stored}}}
		body := `{"name":"edited","config":{"provisioning":{"quota":` + quota + `}}}`
		return doc, (&Handler{}).applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/s", strings.NewReader(body)), doc)
	}
	for _, quota := range []string{`{"vcpus":1.5}`, `{"servers":"5"}`, `{"gpu":{"a100":0.5}}`} {
		doc, herr := put(pgdoc.M{"vcpus": 4.0}, quota)
		if herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, "must be a whole number") {
			t.Errorf("%s: %v, want 400", quota, herr)
		}
		if doc["name"] != "original" {
			t.Errorf("%s: the refused body was merged: %v", quota, doc)
		}
	}
	if _, herr := put(pgdoc.M{"vcpus": 4.0}, `{"vcpus":8,"servers":-1}`); herr != nil {
		t.Errorf("whole numbers refused: %v", herr)
	}
	if _, herr := put(pgdoc.M{"vcpus": 1.5}, `{"vcpus":1.5}`); herr != nil {
		t.Errorf("an older quota sent back as it was read is refused: %v", herr)
	}
}

// A range in snatSources would open every share of the provider to it, so the save refuses it.
func TestApplyServiceConnectionBodyRefusesSNATRange(t *testing.T) {
	h := &Handler{}
	nas := func() pgdoc.M { return pgdoc.M{"config": pgdoc.M{"provider": "truenas"}} }
	put := func(doc pgdoc.M, cfg string) *httpx.HTTPError {
		return h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/n", strings.NewReader(`{"config":{`+cfg+`}}`)), doc)
	}
	if put(nas(), `"snatSources":["192.0.2.0/24"]`) == nil {
		t.Fatal("range accepted")
	}
	if herr := put(nas(), `"snatSources":["192.0.2.1"]`); herr != nil {
		t.Fatalf("host refused: %#v", herr)
	}
	if herr := put(nas(), `"snatSources":[]`); herr != nil {
		t.Fatalf("clearing refused: %#v", herr)
	}
	if herr := put(nas(), `"parentDataset":"tank/shares"`); herr != nil {
		t.Fatalf("save without the key refused: %#v", herr)
	}
}

// A sandbox provider goes live only while its release gates hold; DISABLED it may be stored at any time. A nil repo
// means the refusal comes before any write.
func TestSandboxProviderGoLive(t *testing.T) {
	gates := []sandbox.Gate{{Name: "noderestriction", OK: true}, {Name: "isolation", OK: false, Detail: "no DROP"}, {Name: "fence", OK: true}}
	h := &Handler{sandboxGates: func(context.Context, *externalservice.ExternalService) []sandbox.Gate { return gates }}
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})
	body := `{"name":"sbx","config":{"provider":"sandbox","sandbox":{"templates":{"python":{"image":"python:3.12-slim"}}}},"secret":{"kubeconfig":"x"}}`
	rec := httptest.NewRecorder()
	h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service", strings.NewReader(body)).WithContext(ctx))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "isolation: no DROP") {
		t.Fatalf("create with a gate failing: %d %s", rec.Code, rec.Body.String())
	}
	doc := func(status string) pgdoc.M {
		return pgdoc.M{"_id": "s1", "status": status, "secret": map[string]any{"kubeconfig": "x"},
			"config": map[string]any{"provider": "sandbox", "sandbox": map[string]any{"templates": map[string]any{"python": map[string]any{"image": "python:3.12-slim"}}}}}
	}
	if herr := h.checkSandboxGoLive(ctx, doc("DISABLED")); herr != nil {
		t.Fatalf("DISABLED refused: %#v", herr)
	}
	if herr := h.checkSandboxGoLive(ctx, doc("PUBLIC")); herr == nil || herr.Status != http.StatusConflict {
		t.Fatalf("live with a gate failing: %#v", herr)
	}
	if herr := h.checkSandboxGoLive(ctx, pgdoc.M{"status": "PUBLIC", "config": map[string]any{"provider": "dbaas"}}); herr != nil {
		t.Fatalf("another provider: %#v", herr)
	}
	gates[1].OK = true
	if herr := h.checkSandboxGoLive(ctx, doc("PUBLIC")); herr != nil {
		t.Fatalf("all gates hold: %#v", herr)
	}
	broken := doc("PUBLIC")
	broken["config"].(map[string]any)["sandbox"] = map[string]any{}
	if herr := h.checkSandboxGoLive(ctx, broken); herr == nil {
		t.Fatal("a provider without templates went live")
	}
	if herr := (&Handler{}).checkSandboxGoLive(ctx, doc("PUBLIC")); herr == nil {
		t.Fatal("no gate checker wired: went live")
	}
	// Sandboxes switched off: the provider has no cluster, cannot go live with every gate holding, and the refusal
	// says so. DISABLED it is stored like any other.
	off := func(status string) pgdoc.M {
		d := doc(status)
		d["secret"] = map[string]any{}
		d["config"].(map[string]any)["sandbox"].(map[string]any)[externalservice.SandboxOffSinceKey] = "2026-11-28T01:12:00Z"
		return d
	}
	if herr := h.checkSandboxGoLive(ctx, off("PUBLIC")); herr == nil || herr.Status != http.StatusConflict || !strings.Contains(herr.Msg, "sandboxes are switched off") {
		t.Fatalf("a provider with no placement set live: %#v", herr)
	}
	if herr := h.checkSandboxGoLive(ctx, off("DISABLED")); herr != nil {
		t.Fatalf("a DISABLED provider with no placement refused: %#v", herr)
	}
}

// The functions block of a sandbox provider is switched on only through its gate: the job scheduler runs, the portal
// has a sealing key, a sandbox-proxy of this provider reports to this portal, and billing is not the external
// provider. Each row that does not hold refuses the save by name, live or DISABLED, with every release gate holding
// and before any write; the missing price rule warns and refuses nothing. A handler nothing was wired into refuses.
// The rest of the block is stored as written, and off is always accepted.
func TestSandboxProviderFunctionGate(t *testing.T) {
	gates := []sandbox.Gate{{Name: "fence", OK: true}}
	reports, readErr := 1, error(nil)
	open := func() *Handler {
		return &Handler{jobsScheduler: true, sandboxGates: func(context.Context, *externalservice.ExternalService) []sandbox.Gate { return gates },
			functionGate: FunctionGate{SealingKey: true, ProxyWindow: 90 * time.Second, Proxies: func(_ context.Context, id string) (int, error) {
				if id != "s1" {
					t.Errorf("the reports of provider %q were asked for, want s1", id)
				}
				return reports, readErr
			}}}
	}
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})
	doc := func(status string, functions any) pgdoc.M {
		return pgdoc.M{"_id": "s1", "status": status, "secret": map[string]any{"kubeconfig": "x"},
			"config": map[string]any{"provider": "sandbox", "sandbox": map[string]any{"domain": "sbx.example.org", "functions": functions,
				"templates": map[string]any{"python": map[string]any{"image": "python:3.12-slim"}}}}}
	}
	on := map[string]any{"enabled": true, "maxInstances": float64(3)}
	for _, status := range []string{"DISABLED", "PUBLIC", "PRIVATE"} {
		if herr := open().checkSandboxGoLive(ctx, doc(status, on)); herr != nil {
			t.Errorf("%s with every function row holding: %#v, want it stored", status, herr)
		}
		for name, broken := range map[string]func(h *Handler){
			gateFunctionScheduler: func(h *Handler) { h.jobsScheduler = false },
			gateFunctionKey:       func(h *Handler) { h.functionGate.SealingKey = false },
			gateFunctionBilling:   func(h *Handler) { h.functionGate.ExternalBilling = true },
			gateFunctionProxy: func(h *Handler) {
				h.functionGate.Proxies = func(context.Context, string) (int, error) { return 0, nil }
			},
			gateFunctionProxy + " (unread)": func(h *Handler) {
				h.functionGate.Proxies = func(context.Context, string) (int, error) { return 3, errors.New("db down") }
			},
			gateFunctionProxy + " (not wired)": func(h *Handler) { h.functionGate.Proxies = nil },
		} {
			h := open()
			broken(h)
			row, _, _ := strings.Cut(name, " ")
			herr := h.checkSandboxGoLive(ctx, doc(status, on))
			if herr == nil || herr.Status != http.StatusConflict || !strings.Contains(herr.Msg, row+": ") {
				t.Errorf("%s without %s: %#v, want 409 naming the row", status, name, herr)
				continue
			}
			// Only the row that does not hold is named.
			for _, other := range []string{gateFunctionScheduler, gateFunctionKey, gateFunctionBilling, gateFunctionProxy, gateFunctionPrice} {
				if other != row && strings.Contains(herr.Msg, other+": ") {
					t.Errorf("%s without %s: the refusal also names %s: %s", status, name, other, herr.Msg)
				}
			}
			// Off is never asked, whatever does not hold.
			for name, block := range map[string]any{"off": map[string]any{"enabled": false, "maxInstances": float64(3), "projectQuota": map[string]any{"vcpus": float64(4)}}, "absent": nil, "not a switch": map[string]any{"enabled": "true"}} {
				if herr := h.checkSandboxGoLive(ctx, doc(status, block)); herr != nil {
					t.Errorf("%s with the functions block %s: %#v, want it stored", status, name, herr)
				}
			}
		}
		// Nothing wired: no row holds.
		herr := (&Handler{sandboxGates: open().sandboxGates}).checkSandboxGoLive(ctx, doc(status, on))
		if herr == nil || herr.Status != http.StatusConflict {
			t.Errorf("%s on a handler without the gate's inputs: %#v, want 409", status, herr)
		}
	}
	// The rows as the release check lists them: five, the price one a warning that is no reason to refuse.
	rows := open().functionGates(ctx, &externalservice.ExternalService{ID: "s1"})
	var names []string
	for _, g := range rows {
		names = append(names, g.Name)
		if g.OK != (g.Name != gateFunctionPrice) || g.Detail == "" {
			t.Errorf("row %+v: every row but the price holds here, and says why", g)
		}
	}
	if want := []string{gateFunctionScheduler, gateFunctionKey, gateFunctionProxy, gateFunctionBilling, gateFunctionPrice}; !slices.Equal(names, want) {
		t.Errorf("rows %v, want %v", names, want)
	}
	// Through the route: nothing is written (the handler has no repository to write to).
	body := `{"name":"sbx","status":"DISABLED","config":{"provider":"sandbox","sandbox":{"domain":"sbx.example.org","functions":{"enabled":true},"templates":{"python":{"image":"python:3.12-slim"}}}},"secret":{"kubeconfig":"x"}}`
	rec := httptest.NewRecorder()
	h := open()
	h.jobsScheduler = false
	h.functionGate.Proxies = func(context.Context, string) (int, error) { return 1, nil } // a new provider has a new id
	h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service", strings.NewReader(body)).WithContext(ctx))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Functions cannot be on") {
		t.Fatalf("create with functions enabled and the scheduler off: %d %s", rec.Code, rec.Body.String())
	}
}

// A kamaji config still carrying the tenant-side proxmox-csi keys is refused on create and on an update whose cluster
// block has them; an update that leaves the cluster block alone passes, so a stored leftover does not lock the row.
func TestKamajiRemovedKeysRefused(t *testing.T) {
	h := &Handler{}
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})
	rec := httptest.NewRecorder()
	h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service",
		strings.NewReader(`{"name":"k","config":{"provider":"kamaji","cluster":{"csiSharedStores":false}}}`)).WithContext(ctx))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "config.cluster.csiSharedStores no longer exist") {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	stored := func() pgdoc.M {
		return pgdoc.M{"config": pgdoc.M{"provider": "kamaji", "cluster": map[string]any{"pveCsiUrl": "https://192.0.2.60:8006"}}}
	}
	put := func(doc pgdoc.M, body string) *httpx.HTTPError {
		return h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/k", strings.NewReader(body)), doc)
	}
	if herr := put(stored(), `{"config":{"cluster":{"pveApiUrl":"https://192.0.2.11:8006","pveCsiUrl":"https://192.0.2.60:8006"}}}`); herr == nil ||
		!strings.Contains(herr.Msg, "config.cluster.pveCsiUrl") {
		t.Fatalf("update with the key: %#v", herr)
	}
	if herr := put(stored(), `{"config":{"cluster":{"pveApiUrl":"https://192.0.2.11:8006"}}}`); herr != nil {
		t.Fatalf("update dropping the key: %#v", herr)
	}
	if herr := put(stored(), `{"config":{"argocd":{"chartVersion":"0.1.7"}}}`); herr != nil {
		t.Fatalf("update without a cluster block: %#v", herr)
	}
	if herr := put(pgdoc.M{"config": pgdoc.M{"provider": "proxmox"}}, `{"config":{"cluster":{"pveCsiUrl":"x"}}}`); herr != nil {
		t.Fatalf("another provider kind: %#v", herr)
	}
}

// The worker repair and worker firewall keys of a kamaji cluster block are checked on create (the install's register
// stage creates through the same function) and on an update that carries the block: the four values of the lab round
// (finding Q2) are a 400 that names the field. An update without the block passes whatever is stored, and the answer
// then says which stored value is ignored.
func TestKamajiClusterSettingsValidatedOnSave(t *testing.T) {
	h := &Handler{}
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})
	put := func(doc pgdoc.M, body string) *httpx.HTTPError {
		return h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/k", strings.NewReader(body)), doc)
	}
	stored := func(cluster map[string]any) pgdoc.M {
		return pgdoc.M{"config": pgdoc.M{"provider": "kamaji", "argocd": map[string]any{"chartVersion": "0.1.14"}, "cluster": cluster}}
	}
	for cluster, want := range map[string]string{
		`{"nodeStartupTimeoutSeconds":30}`: "config.cluster.nodeStartupTimeoutSeconds must be 0",
		`{"nodeStartupTimeoutSeconds":-5}`: "config.cluster.nodeStartupTimeoutSeconds must be 0",
		`{"repairMaxUnhealthy":"40%"}`:     "config.cluster.repairMaxUnhealthy must be a whole number",
		`{"workerFirewall":"yes"}`:         "config.cluster.workerFirewall must be true or false",
		`{"proxmoxServiceId":5}`:           "config.cluster.proxmoxServiceId must be the id of a Proxmox provider",
		`{"proxmoxServiceId":null}`:        "config.cluster.proxmoxServiceId must be the id of a Proxmox provider",
	} {
		rec := httptest.NewRecorder()
		h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service",
			strings.NewReader(`{"name":"k","config":{"provider":"kamaji","cluster":`+cluster+`}}`)).WithContext(ctx))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("create %s: %d %s", cluster, rec.Code, rec.Body.String())
		}
		if herr := put(stored(map[string]any{}), `{"config":{"cluster":`+cluster+`}}`); herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, want) {
			t.Errorf("update %s: %#v", cluster, herr)
		}
	}
	// Only registration takes the initial list. Reject unknown names, even alongside a valid one.
	for _, value := range []string{`"kubernetes-gpu"`, `["gpu"]`, `["kubernetes-gpu",1]`, `["compute"]`, `{"kubernetes-gpu":true}`} {
		rec := httptest.NewRecorder()
		h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service", strings.NewReader(`{"name":"k","config":{"provider":"kamaji","notOffered":`+value+`}}`)).WithContext(ctx))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "config.notOffered must list services of this provider") {
			t.Errorf("create with %s: %d %s", value, rec.Code, rec.Body.String())
		}
	}
	// The GeForce switch of a Proxmox provider: "true" in quotes would read as off, and nobody would be told.
	for value, bad := range map[string]bool{`{"geforce":"true"}`: true, `{"geforce":1}`: true, `true`: true, `[]`: true, `{"geforce":true}`: false, `{"geforce":false}`: false, `{}`: false, `null`: false} {
		herr := put(pgdoc.M{"config": pgdoc.M{"provider": "proxmox"}}, `{"config":{"nvidiaDriver":`+value+`}}`)
		if (herr != nil) != bad || bad && !strings.Contains(herr.Msg, `config.nvidiaDriver must be {"geforce": true}`) {
			t.Errorf("nvidiaDriver %s: %#v", value, herr)
		}
	}
	rec0 := httptest.NewRecorder()
	h.externalServiceCreate(rec0, httptest.NewRequest(http.MethodPost, "/service", strings.NewReader(`{"name":"p","config":{"provider":"proxmox","nvidiaDriver":{"geforce":"true"}}}`)).WithContext(ctx))
	if rec0.Code != http.StatusBadRequest || !strings.Contains(rec0.Body.String(), "config.nvidiaDriver must be") {
		t.Errorf("create: %d %s", rec0.Code, rec0.Body.String())
	}
	if herr := put(stored(map[string]any{}), `{"config":{"cluster":{"nodeStartupTimeoutSeconds":1800,"repairMaxUnhealthy":1,"workerFirewall":true}}}`); herr != nil {
		t.Fatalf("valid values: %#v", herr)
	}
	if herr := put(stored(map[string]any{}), `{"config":{"cluster":{"nodeStartupTimeoutSeconds":0}}}`); herr != nil {
		t.Fatalf("0 turns the repair off: %#v", herr)
	}
	if herr := put(pgdoc.M{"config": pgdoc.M{"provider": "proxmox"}}, `{"config":{"cluster":{"workerFirewall":"yes"}}}`); herr != nil {
		t.Fatalf("another provider kind: %#v", herr)
	}
	// allowedCidrs, the default allow-list of new clusters' API endpoints: Kubernetes 1.36 refuses a new entry with
	// host bits. A block that carries the entry it already had is saved (with or without one more entry), and the
	// answer names the stored entry.
	hostBits := "config.cluster.allowedCidrs: 192.168.0.5/24 has host bits set: use 192.168.0.0/24"
	rec := httptest.NewRecorder()
	h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service",
		strings.NewReader(`{"name":"k","config":{"provider":"kamaji","cluster":{"allowedCidrs":["192.168.0.5/24"]}}}`)).WithContext(ctx))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), hostBits) {
		t.Errorf("create with host bits: %d %s", rec.Code, rec.Body.String())
	}
	if herr := put(stored(map[string]any{"allowedCidrs": []any{"10.0.0.0/8"}}), `{"config":{"cluster":{"allowedCidrs":["10.0.0.0/8","192.168.0.5/24"]}}}`); herr == nil || herr.Status != http.StatusBadRequest || herr.Msg != hostBits {
		t.Errorf("update that adds host bits: %#v", herr)
	}
	old := stored(map[string]any{"allowedCidrs": []any{"192.168.0.5/24"}})
	if herr := put(old, `{"config":{"cluster":{"allowedCidrs":["192.168.0.5/24","10.0.0.0/8"],"workerFirewall":true}}}`); herr != nil {
		t.Fatalf("update that keeps the stored entry: %#v", herr)
	}
	shapeExternalService(old)
	if notes, _ := old["configNotes"].([]string); len(notes) != 1 || !strings.Contains(notes[0], "192.168.0.5/24 has host bits set") {
		t.Errorf("notes of a stored entry with host bits: %q", notes)
	}
	// Stored before the check: the row is not locked, and its answer names the value.
	doc := stored(map[string]any{"nodeStartupTimeoutSeconds": float64(30)})
	if herr := put(doc, `{"config":{"argocd":{"chartVersion":"0.1.13"}}}`); herr != nil {
		t.Fatalf("update without a cluster block: %#v", herr)
	}
	shapeExternalService(doc)
	notes, _ := doc["configNotes"].([]string)
	if len(notes) != 2 || !strings.Contains(notes[0], "Stored value ignored") || !strings.Contains(notes[1], "no effect on cluster chart 0.1.13") {
		t.Errorf("notes of a stored invalid value on an old chart: %q", notes)
	}
	// Never stored, and absent when there is nothing to say.
	doc = pgdoc.M{"configNotes": []string{"sent by a client"}, "config": pgdoc.M{"provider": "kamaji", "cluster": map[string]any{}}}
	if shapeExternalService(doc); doc["configNotes"] != nil {
		t.Errorf("notes of a clean config: %v", doc["configNotes"])
	}
	// A dbaas row whose egress fence sits beside an operator-configured backup store carries the Check as a note; a
	// platform-owned one (platformInstallationId and the backup block's platformManaged) carries none, and the notes
	// never repeat the stored secret.
	dbaas := func(marker bool) pgdoc.M {
		cfg := pgdoc.M{"provider": "dbaas", "database": pgdoc.M{"egressFence": true, "backup": pgdoc.M{"endpoint": "http://s3.example.com:9000", "bucket": "dbaas-backups", "platformManaged": true}}}
		if marker {
			cfg["platformInstallationId"] = "pi-0123abcd"
		}
		return pgdoc.M{"config": cfg, "secret": map[string]any{"backupSecretKey": "private-secret-value"}}
	}
	doc = dbaas(false)
	if shapeExternalService(doc); len(doc["configNotes"].([]string)) != 1 || !strings.Contains(doc["configNotes"].([]string)[0], "allows the platform's internal backup store only") ||
		strings.Contains(fmt.Sprint(doc), "private-secret-value") {
		t.Errorf("dbaas notes of an operator store behind the fence: %v", doc)
	}
	doc = dbaas(true)
	if shapeExternalService(doc); doc["configNotes"] != nil {
		t.Errorf("notes of the platform-owned dbaas config: %v", doc["configNotes"])
	}
}

// A Proxmox network block is checked on create and on an update that carries one. An update without a network block
// passes even when the stored one would now be refused, so a block saved before the check does not lock the row.
func TestPVENetworkValidatedOnSave(t *testing.T) {
	h := &Handler{}
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})
	for body, want := range map[string]string{
		`{"name":"p","config":{"provider":"proxmox","network":{"blockedCidrs":"192.0.2.0/24"}}}`:                   "blockedCidrs must be an array",
		`{"name":"p","config":{"provider":"proxmox","network":{"peerBlockedCidrs":false}}}`:                        "peerBlockedCidrs must be an array",
		`{"name":"p","config":{"provider":"proxmox","guestDns":["127.0.0.1"]}}`:                                    "config.guestDns[0] must be a plain unicast IPv4 resolver address",
		`{"name":"p","config":{"provider":"proxmox","network":{"cidrPool":"10.100.0.0/25"}}}`:                      "config.network.cidrPool must be an IPv4 range of /24 or larger",
		`{"name":"p","config":{"provider":"proxmox","network":{"zones":{"overlay12":{"kind":"evpn"}}}}}`:           "is the Proxmox SDN zone id, of 1 to 8 characters",
		`{"name":"p","config":{"provider":"proxmox","network":{"zones":{"v":{"kind":"vlan"}},"defaultZone":"v"}}}`: "config.network.zones.v is a vlan zone and needs a bridge",
	} {
		rec := httptest.NewRecorder()
		h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service", strings.NewReader(body)).WithContext(ctx))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("create %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}

	legacy := pgdoc.M{"config": pgdoc.M{"provider": "proxmox", "network": pgdoc.M{"blockedCidrs": "192.0.2.0/24"}}}
	shapeExternalService(legacy)
	if notes, _ := legacy["configNotes"].([]string); len(notes) != 1 || !strings.Contains(notes[0], "blockedCidrs must be an array") {
		t.Fatalf("missing warning on the stored provider: %v", notes)
	}
	stored := func() pgdoc.M { // a block from before the check: its pool is too small
		return pgdoc.M{"config": pgdoc.M{"provider": "proxmox", "network": map[string]any{"cidrPool": "10.100.0.0/26"}}}
	}
	put := func(doc pgdoc.M, body string) *httpx.HTTPError {
		return h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/p", strings.NewReader(body)), doc)
	}
	doc := stored()
	if herr := put(doc, `{"name":"p","config":{"fingerprint":"AA:BB"}}`); herr != nil {
		t.Fatalf("update without a network block: %#v", herr)
	}
	if got := doc["config"].(pgdoc.M)["network"]; !reflect.DeepEqual(got, stored()["config"].(pgdoc.M)["network"]) {
		t.Fatalf("update without a network block changed it to %v", got)
	}
	if herr := put(stored(), `{"config":{"network":{"defaultZone":"overlay","zones":{"simple":{"kind":"simple"}}}}}`); herr == nil ||
		herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, "config.network.defaultZone must name one of config.network.zones") {
		t.Fatalf("update with a bad network block: %#v", herr)
	}
	if herr := put(stored(), `{"config":{"network":{"defaultZone":"s","zones":{"s":{"kind":"simple"}},"cidrPool":"10.100.0.0/16"}}}`); herr != nil {
		t.Fatalf("update with a good network block: %#v", herr)
	}
	if herr := put(pgdoc.M{"config": pgdoc.M{"provider": "kamaji"}}, `{"config":{"network":{"cidrPool":"x"}}}`); herr != nil {
		t.Fatalf("another provider kind: %#v", herr)
	}
}

func TestPVEGuestDNSUpdate(t *testing.T) {
	h := &Handler{}
	for _, tc := range []struct {
		name, body string
		want       []string
		invalid    bool
	}{
		{"omission keeps current value", `{"config":{"network":{}}}`, []string{"192.0.2.53"}, false},
		{"update preserves order", `{"config":{"guestDns":["192.0.2.9","192.0.2.3"]}}`, []string{"192.0.2.9", "192.0.2.3"}, false},
		{"empty disables", `{"config":{"guestDns":[]}}`, nil, false},
		{"null disables", `{"config":{"guestDns":null}}`, nil, false},
		{"invalid leaves current value", `{"config":{"guestDns":["192.0.2.53/32"]}}`, []string{"192.0.2.53"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := pgdoc.M{"provider": "proxmox", "guestDns": []any{"192.0.2.53"}}
			doc := pgdoc.M{"config": cfg}
			herr := h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/p", strings.NewReader(tc.body)), doc)
			if tc.invalid && (herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, "config.guestDns")) || !tc.invalid && herr != nil {
				t.Fatalf("update returned %#v", herr)
			}
			if got := (&externalservice.ExternalService{Config: cfg}).PVEGuestDNS(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("stored DNS = %v, want %v", got, tc.want)
			}
		})
	}
}

// The console sends the stored network block back with every Connection tab save, with its own isolation keys merged
// in. A problem the stored block already has is not refused again, so a block from before the check (which may work:
// a zone that exists in Proxmox is used as it is) does not lock the provider; a problem the save adds still is.
func TestPVENetworkStoredProblemsKept(t *testing.T) {
	h := &Handler{}
	const legacy = `{"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"},"legacyzone1":{"kind":"evpn"},` +
		`"v":{"kind":"vlan","vlanMin":100,"vlanMax":199}},"blockedCidrs":[]}`
	stored := func() pgdoc.M {
		var network map[string]any
		if err := json.Unmarshal([]byte(legacy), &network); err != nil {
			t.Fatal(err)
		}
		return pgdoc.M{"config": pgdoc.M{"provider": "proxmox", "network": network}}
	}
	tests := []struct {
		name, network string
		wantErr       string // "" = accepted
	}{
		{"sent back unchanged", legacy, ""},
		{"sent back by the Connection tab", `{"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"},"legacyzone1":{"kind":"evpn"},` +
			`"v":{"kind":"vlan","vlanMin":100,"vlanMax":199}},"isolation":"shared"}`, ""},
		{"an old problem fixed, the other kept", `{"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"},"legacyzone1":{"kind":"evpn"}}}`, ""},
		{"a new zone id too long", `{"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"},"legacyzone1":{"kind":"evpn"},"legacyzone2":{"kind":"evpn"}}}`,
			`the zone id "legacyzone2"`},
		{"a new vlan zone without a bridge", `{"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"},"w":{"kind":"vlan"}}}`,
			"config.network.zones.w is a vlan zone and needs a bridge"},
		{"a pool too small", `{"defaultZone":"overlay","zones":{"overlay":{"kind":"evpn"}},"cidrPool":"10.100.0.0/25"}`,
			"config.network.cidrPool must be an IPv4 range of /24 or larger"},
		{"a zone per project from the vlan zone", `{"defaultZone":"v","zones":{"v":{"kind":"vlan","vlanMin":100,"vlanMax":199}},"isolation":"evpn-per-project"}`,
			"must then be an evpn zone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"config":{"network":` + tt.network + `}}`
			herr := h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/p", strings.NewReader(body)), stored())
			if tt.wantErr == "" && herr != nil {
				t.Fatalf("refused: %#v", herr)
			}
			if tt.wantErr != "" && (herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, tt.wantErr)) {
				t.Fatalf("got %#v, want a 400 containing %q", herr, tt.wantErr)
			}
		})
	}
}

// Only a platform run stores a function wake token (P7, finding 7 of the review of #518): the provider API refuses
// secret.functionWakeToken in a create and in an update, blank too, before anything is merged or written, so the
// stored token stays as the run wrote it and none can be written by hand onto a provider that has none.
func TestProviderAPIRefusesTheFunctionWakeToken(t *testing.T) {
	h := &Handler{}
	stored := func() pgdoc.M {
		return pgdoc.M{"_id": "s1", "name": "sbx", "secret": map[string]any{"kubeconfig": "sealed-k", "functionWakeToken": "sealed-run-token"},
			"config": map[string]any{"provider": "sandbox", "sandbox": map[string]any{"domain": "sbx.example.org"}}}
	}
	for _, value := range []string{`"hand-written-token"`, `""`, `"-"`} {
		body := `{"name":"renamed","config":{"sandbox":{"domain":"other.example.org"}},"secret":{"kubeconfig":"k2","functionWakeToken":` + value + `}}`
		doc := stored()
		herr := h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/s1", strings.NewReader(body)), doc)
		if herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, "rotateFunctionWakeToken") {
			t.Fatalf("update with functionWakeToken %s: %#v", value, herr)
		}
		if !reflect.DeepEqual(doc, stored()) {
			t.Fatalf("a refused update with functionWakeToken %s changed the stored doc: %v", value, doc)
		}
		// A nil repo: the refusal comes before any write.
		rec := httptest.NewRecorder()
		ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})
		create := `{"name":"sbx","status":"DISABLED","config":{"provider":"sandbox","sandbox":{"domain":"sbx.example.org"}},"secret":{"kubeconfig":"x","functionWakeToken":` + value + `}}`
		h.externalServiceCreate(rec, httptest.NewRequest(http.MethodPost, "/service", strings.NewReader(create)).WithContext(ctx))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "only by a platform run") {
			t.Fatalf("create with functionWakeToken %s: %d %s", value, rec.Code, rec.Body.String())
		}
	}
	// Other secret keys are still taken.
	doc := stored()
	if herr := h.applyServiceConnectionBody(httptest.NewRequest(http.MethodPut, "/service/s1", strings.NewReader(`{"secret":{"kubeconfig":"k2"}}`)), doc); herr != nil || doc["secret"].(map[string]any)["kubeconfig"] != "k2" {
		t.Fatalf("an update without the token: %#v %v", herr, doc["secret"])
	}
}

// A save that read its row before the API wrote the link to the Proxmox provider keeps the link, whatever block holds
// it, unless the save is about it. A link that is gone meanwhile does not come back.
func TestKeepFilled(t *testing.T) {
	at := func(block string, v any) map[string]any {
		m := map[string]any{"proxmoxServiceId": v}
		if v == nil {
			m = map[string]any{}
		}
		if block == "" {
			return m
		}
		return map[string]any{block: m}
	}
	for _, block := range []string{"", "cluster", "sandbox"} {
		for _, tc := range []struct{ read, saved, stored, want any }{
			{nil, nil, "a", "a"},
			{"a", "a", "b", "b"},
			{"a", "a", nil, nil},
			{"a", "c", "b", "c"},
			{"a", "", "a", ""},
			{nil, "c", "a", "c"},
		} {
			was, doc := readOf(pgdoc.M{"config": at(block, tc.read)}), at(block, tc.saved)
			keepFilled(at(block, tc.stored), doc, was.filled)
			if got := fmt.Sprint(doc); got != fmt.Sprint(at(block, tc.want)) {
				t.Errorf("%q, read %v, saved %v, stored %v: %s, want %v", block, tc.read, tc.saved, tc.stored, got, tc.want)
			}
		}
	}
}

// Whether nodes can have GPUs is what a run writes on the row of its installation: a page that was opened before the run does not
// take it away, nor does somebody else's false. On any other row it is what the save says.
func TestSaveKeepsGPUNodeGroupsOfAnInstallation(t *testing.T) {
	for _, tc := range []struct{ installation, stored, saved, want any }{
		{"pi-1", true, nil, true}, {"pi-1", true, false, true}, {"pi-1", nil, true, nil},
		{nil, true, nil, nil}, {nil, nil, true, true}, {"", true, false, false},
	} {
		row := func(v any) map[string]any {
			cluster := map[string]any{"dnsZone": "x"}
			if v != nil {
				cluster["gpuNodeGroups"] = v
			}
			return map[string]any{"platformInstallationId": tc.installation, "cluster": cluster}
		}
		saved := row(tc.saved)
		keepRunOwned(row(tc.stored), saved)
		if got := saved["cluster"].(map[string]any)["gpuNodeGroups"]; got != tc.want {
			t.Errorf("installation %v, stored %v, saved %v: %v, want %v", tc.installation, tc.stored, tc.saved, got, tc.want)
		}
	}
	// A row that the operator pointed at a cluster of his own keeps the marker, and no run writes it any more: it is what he says.
	for _, tc := range []struct{ stored, saved, want any }{{true, false, false}, {nil, true, true}, {true, nil, nil}} {
		row := func(v any) map[string]any {
			cluster := map[string]any{}
			if v != nil {
				cluster["gpuNodeGroups"] = v
			}
			return map[string]any{"platformInstallationId": "pi-1", "platformReplaced": true, "cluster": cluster}
		}
		saved := row(tc.saved)
		keepRunOwned(row(tc.stored), saved)
		if got := saved["cluster"].(map[string]any)["gpuNodeGroups"]; got != tc.want || saved["platformReplaced"] != true {
			t.Errorf("replaced, stored %v, saved %v: %v, want %v (%v)", tc.stored, tc.saved, got, tc.want, saved)
		}
	}
}

// A form neither switches network peering on or off nor moves its gateway, whether it carries the key or not.
func TestSaveKeepsNetworkPeering(t *testing.T) {
	on := map[string]any{"enabled": true, "gateway": map[string]any{"node": "pve1"}}
	for _, tc := range []struct{ stored, saved map[string]any }{
		{map[string]any{"peering": on}, map[string]any{"cidrPool": "10.11.0.0/16"}},
		{map[string]any{"peering": on}, map[string]any{"peering": map[string]any{"enabled": false}}},
		{map[string]any{"peering": on}, nil},
		{map[string]any{}, map[string]any{"peering": on}},
	} {
		row := func(network map[string]any) map[string]any {
			cfg := map[string]any{"provider": "proxmox"}
			if network != nil {
				cfg["network"] = network
			}
			return cfg
		}
		saved := row(tc.saved)
		keepRunOwned(row(tc.stored), saved)
		network, _ := saved["network"].(map[string]any)
		if got, want := network["peering"], tc.stored["peering"]; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("stored %v, saved %v: %v", tc.stored, tc.saved, got)
		}
	}
}

func TestSaveKeepsTemplateRegistryOnlyAfterBinding(t *testing.T) {
	row := func(sandbox map[string]any) map[string]any {
		return map[string]any{"provider": "sandbox", "platformInstallationId": "installation", "sandbox": sandbox}
	}
	stored := map[string]any{"templateRegistry": "old.example.org/t"}
	saved := map[string]any{"templateRegistry": "new.example.org/t"}
	keepRunOwned(row(stored), row(saved))
	if saved["templateRegistry"] != "new.example.org/t" {
		t.Fatal("legacy template registry is no longer editable")
	}
	stored["templateRegistryId"] = "registry"
	keepRunOwned(row(stored), row(saved))
	if saved["templateRegistry"] != "old.example.org/t" || saved["templateRegistryId"] != "registry" {
		t.Fatal("provider save overwrote the run-owned binding")
	}
}

// The connection test of a PowerDNS provider changes nothing, so the audit log has no CREATE event of it.
func TestDNSTestIsNotAudited(t *testing.T) {
	if !auditSkip("/api/v1/admin/service/s/test-dns") {
		t.Error("the PowerDNS connection test is audited as a change")
	}
}

// A POST that only checks or shows something is no change; the write beside it is one.
func TestChecksAreNotAudited(t *testing.T) {
	const id = "0123456789abcdef01234567"
	for check, write := range map[string]string{
		"/integrations/healthcheck/" + id:           "/integrations/" + id,
		"/integrations/healthcheck":                 "/integrations",
		"/pdf-templates/" + id + "/preview":         "/pdf-templates/" + id + "/revert-to-default",
		"/service/" + id + "/metrics-test":          "/service/" + id + "/metrics-config",
		"/service/" + id + "/sandbox/release-check": "/service/" + id,
	} {
		if !auditSkip("/api/v1/admin" + check) {
			t.Errorf("%s is audited as a change", check)
		}
		if auditSkip("/api/v1/admin" + write) {
			t.Errorf("%s is not audited", write)
		}
	}
}

func TestPathResourceTypeOfASubresource(t *testing.T) {
	for path, want := range map[string]string{
		"price-plan/p1":      "PRICE_PLAN",
		"price-plan/rule/r1": "PRICE_PLAN_RULE",
		"billing-profile/b1": "BILLING_PROFILE",
		"billing-profile/validations/v1/status/PENDING": "BILLING_PROFILE_VALIDATION",
		"images/categories/c1":                          "IMAGE_CATEGORY",
		"images/groups/g1":                              "IMAGE_GROUP",
	} {
		if got := pathResourceType("/api/v1/admin/" + path); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
}

// Whether a database engine is on sale is written by a platform run and by an operator. A save that does not change it, or
// leaves it out as the console does, keeps what the row has when it is written; one that changes it wins.
func TestKeepClosed(t *testing.T) {
	at := func(closed any) map[string]any {
		entry := map[string]any{"versions": []any{"11.8"}}
		if closed != nil {
			entry["closed"] = closed
		}
		return map[string]any{"database": map[string]any{"engines": map[string]any{"mariadb": entry, "odd": "no entry"}}}
	}
	for _, tc := range []struct{ read, saved, stored, want any }{
		{true, nil, true, true},           // the console, on an engine off sale
		{false, nil, true, true},          // the console, open since before the apply that took it off
		{true, nil, false, false},         // the same, put on sale
		{false, false, true, true},        // a save that changes something else, with an apply during it
		{true, true, nil, nil},            // the key is gone since
		{true, false, true, false},        // an operator opens it
		{nil, true, nil, true},            // an operator closes it
		{nil, map[string]any{}, nil, nil}, // only a JSON true closes
	} {
		was, doc := readOf(pgdoc.M{"config": at(tc.read)}), at(tc.saved)
		keepClosed(at(tc.stored), doc, was.closed, []string{"mariadb"})
		if got := fmt.Sprint(doc); got != fmt.Sprint(at(tc.want)) {
			t.Errorf("read %v, saved %v, stored %v: %s, want closed %v", tc.read, tc.saved, tc.stored, got, tc.want)
		}
	}
	// A save that leaves the whole entry out: that of an engine whose operator a run installed stays, perhaps written since the
	// page was opened. Any other goes, whether somebody closed or opened it before: FerretDB, which has no operator, and MariaDB
	// with an operator that was installed by hand, on a platform's provider as on another.
	for _, tc := range []struct {
		installed []string
		closed    any
		want      string
	}{
		{[]string{"mariadb"}, true, "map[closed:true versions:[11.8]]"}, {[]string{"mariadb"}, false, "map[closed:false versions:[11.8]]"}, {[]string{"mariadb"}, nil, "map[]"},
		{[]string{"other"}, false, "map[]"}, {nil, true, "map[]"}, {nil, false, "map[]"},
	} {
		doc := map[string]any{"database": map[string]any{"engines": map[string]any{"postgresql": map[string]any{"versions": []any{"18"}}}}}
		keepClosed(at(tc.closed), doc, nil, tc.installed)
		if got := fmt.Sprint(databaseEngines(doc)["mariadb"]); got != tc.want || databaseEngines(doc)["postgresql"] == nil {
			t.Errorf("installed %v, closed %v: %v", tc.installed, tc.closed, doc)
		}
	}
	for _, none := range []map[string]any{{}, {"database": map[string]any{}}, {"database": map[string]any{"engines": map[string]any{}}}} {
		doc := map[string]any{"cluster": map[string]any{}}
		if keepClosed(none, doc, nil, []string{"mariadb"}); len(doc) != 1 {
			t.Errorf("a provider without databases: %v", doc)
		}
		if keepClosed(none, none, nil, []string{"mariadb"}); databaseEngines(none)["mariadb"] != nil {
			t.Errorf("an engine out of nothing: %v", none)
		}
	}
}
