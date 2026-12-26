//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
)

func TestProviderOffer(t *testing.T) {
	r := newAttachRig(t)
	if err := r.db.C("cloudResource").Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{`"dns"`, `[false]`, `["compute"]`} {
		if code, _ := r.do(t, "POST", "/admin/service", `{"name":"Zones","config":{"provider":"powerdns","notOffered":`+setting+`}}`); code != 400 {
			t.Errorf("invalid offer %s accepted: %d", setting, code)
		}
	}
	if code, out := r.do(t, "POST", "/admin/service", `{"name":"Zones","config":{"provider":"powerdns","notOffered":["dns"]}}`); code != 200 {
		t.Fatalf("provider closed at creation: %d %v", code, out)
	}
	mustInsert(t, r.db, "externalService", pgdoc.M{"_id": "compute", "type": "CLOUD", "name": "West", "config": pgdoc.M{
		"provider": "proxmox", "services": pgdoc.M{"compute": pgdoc.M{"r1": true}},
	}})
	const path = "/admin/service/compute/offer"
	for _, body := range []string{`{}`, `{"service":"compute"}`, `{"service":"compute","offered":"false"}`, `{"service":"database","offered":false}`, `{"service":"other","offered":false}`, `{"service":"compute","offered":false,"services":{}}`} {
		if code, out := r.do(t, "PUT", path, body); code != 400 {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	if code, _ := r.do(t, "PUT", "/admin/service/missing/offer", `{"service":"compute","offered":false}`); code != 404 {
		t.Errorf("missing: %d", code)
	}
	// Operators change different switches on the same row. A connection form opened earlier cannot take either back.
	done := make(chan int, 2)
	for _, service := range []string{"compute", "load-balancer"} {
		go func() {
			code, _ := r.do(t, "PUT", path, fmt.Sprintf(`{"service":%q,"offered":false}`, service))
			done <- code
		}()
	}
	for range 2 {
		if code := <-done; code != 200 {
			t.Errorf("close: %d", code)
		}
	}
	if code, out := r.do(t, "PUT", "/admin/service/compute?provisioning=false", `{"config":{"notOffered":[]}}`); code != 200 {
		t.Fatalf("connection save: %d %v", code, out)
	}
	check := func(want ...any) {
		t.Helper()
		es, err := r.esSvc.Get(t.Context(), "compute")
		if err != nil || !es.ServiceEnabledInRegion("compute", "r1") {
			t.Fatalf("sync changed: %v", err)
		}
		got, _ := es.Config["notOffered"].([]any)
		if len(got) != len(want) {
			t.Fatalf("notOffered: %v, want %v", got, want)
		}
		for _, key := range want {
			if !slices.Contains(got, key) {
				t.Errorf("missing %s in %v", key, got)
			}
		}
	}
	check("compute", "load-balancer")
	for _, on := range []bool{false, true} {
		if code, out := r.do(t, "PUT", path, fmt.Sprintf(`{"service":"compute","offered":%t}`, on)); code != 200 {
			t.Fatalf("toggle: %d %v", code, out)
		}
	}
	check("load-balancer")
	waitAudit(t, r.db, func(events []pgdoc.M) bool {
		for _, ev := range events {
			if ev["resourceId"] == "compute" && strings.Contains(fmt.Sprint(ev["changes"]), "load-balancer") {
				return true
			}
		}
		return false
	})
}

func TestProviderOfferCloud(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	for _, c := range []struct{ provider, kind, service string }{
		{"proxmox", "SERVER", "compute"}, {"proxmox", "VOLUME", "volume"}, {"proxmox", "LOAD_BALANCER", "load-balancer"},
		{"kamaji", "KUBERNETES_CLUSTER", "kubernetes"}, {"dbaas", "DATABASE_CLUSTER", "database"},
		{"ceph-s3", "BUCKET", "object-store"}, {"rustfs", "BUCKET", "object-store"}, {"truenas", "SHARE", "shares"},
		{"powerdns", "DNS_ZONE", "dns"}, {"dns-hosted", "DNS_ZONE", "dns"},
	} {
		t.Run(c.provider+"/"+c.kind, func(t *testing.T) {
			id := c.provider + "-" + c.service
			mustInsert(t, f.db, "externalService", pgdoc.M{"_id": id, "name": "West", "type": "CLOUD", "config": pgdoc.M{"provider": c.provider, "notOffered": []string{c.service}}})
			if ok, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": id, "provider": c.provider}}}, nil); err != nil || !ok {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"type":%q,"data":{"restoreFrom":null}}`, c.kind)
			if code, out := f.do(sbxA, "POST", "/project/pa/cloud?serviceId="+id, body); code != 403 || !strings.Contains(out, "not offered in West") {
				t.Fatalf("create: %d %s", code, out)
			}
		})
	}
}

// A volume of a named server follows the server. It cannot use a different
// provider's offer, even when that provider is attached to the project too.
func TestProviderOfferVolumeFollowsServer(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	for _, id := range []string{"open", "closed"} {
		cfg := pgdoc.M{"provider": "proxmox"}
		if id == "closed" {
			cfg["notOffered"] = []string{"volume"}
		}
		mustInsert(t, f.db, "externalService", pgdoc.M{"_id": id, "type": "CLOUD", "name": id, "config": cfg})
		if _, err := f.db.C("project").PushToArray(t.Context(), pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": id, "provider": "proxmox"}); err != nil {
			t.Fatal(err)
		}
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "server", "type": "SERVER", "projectId": "pa", "serviceId": "closed"})
	if code, out := f.do(sbxA, "POST", "/project/pa/cloud?serviceId=open", `{"type":"VOLUME","data":{"serverId":"server","sizeGiB":5}}`); code != 403 || !strings.Contains(out, "not offered in closed") {
		t.Fatalf("selected the wrong offer: %d %s", code, out)
	}
}

func TestProviderOfferMCP(t *testing.T) {
	db, router := bucketMCPFixture(t)
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "s3", "name": "West", "type": "CLOUD", "config": pgdoc.M{"provider": "ceph-s3", "notOffered": []string{"object-store"}}})
	out := callBucketMCP(t, router, "fixture-owner", "create_bucket", map[string]any{"id": "p1", "serviceId": "s3", "bucketName": "example"}, true)
	if !strings.Contains(out, "403") || !strings.Contains(out, "not offered in West") {
		t.Fatal(out)
	}
}

func TestProviderOfferSandboxes(t *testing.T) {
	f, key, _ := newE2BFixture(t, gatesHold)
	if ok, err := f.db.C("externalService").SetByID(t.Context(), "sbx", pgdoc.M{"config.notOffered": []string{"functions"}, "config.sandbox.templates.python": pgdoc.M{"image": "python:3.12-slim", "cpu": 1, "memoryGiB": 2}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	sb := f.create()
	if ok, err := f.db.C("externalService").SetByID(t.Context(), "sbx", pgdoc.M{"config.notOffered": []string{"sandbox"}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	if code, out := f.do(sbxA, "POST", "/project/pa/cloud", `{"type":"SANDBOX","data":{"template":"python","timeoutSeconds":60}}`); code != 403 || !strings.Contains(out, "not offered") {
		t.Errorf("console: %d %s", code, out)
	}
	if code, out := f.e2b(key, "POST", "/sandboxes", `{"templateID":"python","timeout":60}`); code != 403 || !strings.Contains(out, "not offered") {
		t.Errorf("E2B: %d %s", code, out)
	}
	if code, _ := f.e2b(key, "POST", "/sandboxes/"+sb.ExternalID+"/connect", `{"timeout":900}`); code != 200 {
		t.Errorf("extend running sandbox: %d", code)
	}
	if code, out := f.do(sbxA, "POST", "/project/pa/cloud/"+sb.ID+"/action", `{"action":"GET_LOGS"}`); code != 200 {
		t.Errorf("logs: %d %s", code, out)
	}
	if code, out := f.do(sbxA, "DELETE", "/project/pa/cloud/"+sb.ID, ""); code != http.StatusAccepted || f.cluster.count() != 0 {
		t.Errorf("delete: %d %s", code, out)
	}
}

func TestProviderOfferRegistry(t *testing.T) {
	f := newClusterFixture(t)
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":[]}` })})
	id, token := f.mint(sbxA, "pa", `{"name":"before","push":true}`)
	// A token issued by the previous version has no registry ID.
	if ok, err := f.db.C("registry_tokens").SetByID(t.Context(), id, nil, []string{"registryId"}); err != nil || !ok {
		t.Fatal(err)
	}
	if ok, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"config.notOffered": []string{"registry"}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := f.h.IssueRegistryToken(t.Context(), "pb", "pb/functions/fn-1", "build", time.Now().Add(time.Hour), "att"); err != nil {
		t.Fatal(err)
	}
	if code, out := f.do(sbxB, "POST", "/project/pb/registry/tokens", `{"name":"first"}`); code != 403 || !strings.Contains(out, "not offered") {
		t.Errorf("first token: %d %s", code, out)
	}
	if code, out := f.use(sbxB, "pb", "c-b", "shop"); code != 403 || !strings.Contains(out, "not offered") {
		t.Errorf("first cluster token: %d %s", code, out)
	}
	if code, _, msg, _ := f.pass("before", token, regHost, scopeOf("pa/app", "pull,push")); code != http.StatusOK {
		t.Errorf("push and pull: %d %s", code, msg)
	}
	if code, out := f.do(sbxA, "DELETE", "/project/pa/registry/tokens/"+id, ""); code != 200 {
		t.Fatalf("revoke last token: %d %s", code, out)
	}
	if code, _, _, _ := f.pass("before", token, regHost); code != 401 {
		t.Errorf("revoked token: %d", code)
	}
	if code, out := f.do(sbxA, "GET", "/project/pa/registry/tokens", ""); code != 200 || !strings.Contains(out, `"data":[]`) {
		t.Errorf("revoked token listed: %d %s", code, out)
	}
	id, _ = f.mint(sbxA, "pa", `{"name":"replace"}`)
	if code, _ := f.do(sbxA, "DELETE", "/project/pa/registry/tokens/"+id, ""); code != 200 {
		t.Fatalf("revoke replacement: %d", code)
	}
	if rows := f.tokens("pa"); len(rows) != 1 || rows[0]["kind"] != "revoked" || rows[0]["registryId"] != "reg" || rows[0]["sub"] != nil {
		t.Fatal("expected one revoked row without member details")
	}
	f.mint(sbxA, "pa", `{"name":"rotate"}`)

	// Neither current nor revoked tokens count on another registry.
	var other pgdoc.M
	if ok, err := f.db.C("externalService").Get(t.Context(), "reg", &other); err != nil || !ok {
		t.Fatal(err)
	}
	other["_id"], other["name"] = "other", "East"
	other["config"].(pgdoc.M)["registry"].(pgdoc.M)["host"] = "other.example.org"
	mustInsert(t, f.db, "externalService", other)
	f.api.afterRead = func() {
		if ok, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": "other", "provider": "registry"}}}, nil); err != nil || !ok {
			t.Error("switch registry", err)
		}
	}
	if code, out := f.use(sbxA, "pa", "c-a", "shop"); code != 409 || f.api.writes != 0 {
		t.Errorf("registry changed during cluster access: %d %s", code, out)
	}
	if code, out := f.do(sbxA, "POST", "/project/pa/registry/tokens", `{"name":"first"}`); code != 403 || !strings.Contains(out, "not offered in East") {
		t.Errorf("first token on another registry: %d, want 403 naming East", code)
	}
}

func TestProviderOfferRegistryAfterClusterDelete(t *testing.T) {
	f := newClusterFixture(t)
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":[]}` })})
	if code, out := f.use(sbxA, "pa", "c-a", "shop"); code != http.StatusOK {
		t.Fatalf("issue pull token: %d %s", code, out)
	}
	if ok, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"config.notOffered": []string{"registry"}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	if code, out := f.do(sbxA, http.MethodDelete, "/project/pa/cloud/c-a", ""); code != http.StatusAccepted {
		t.Fatalf("delete cluster: %d %s", code, out)
	}
	if rows := f.tokens("pa"); len(rows) != 1 || rows[0]["_id"] != "revoked/pa/reg" || rows[0]["kind"] != "revoked" || rows[0]["registryId"] != "reg" {
		t.Error("expected only a revoked row for the project's registry")
	}
	f.mint(sbxA, "pa", `{"name":"replacement"}`)
}

func TestProviderOfferRegistryUpgrade(t *testing.T) {
	f := newRegFixture(t)
	ctx := t.Context()
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":[]}` })})
	// An old replica can issue a token after the new API has started. Its
	// serviceId names the cluster, not the registry.
	const id = "old-cluster-token"
	mustInsert(t, f.db, "registry_tokens", pgdoc.M{"_id": id, "projectId": "pa", "kind": "cluster", "serviceId": "k8s"})
	mustInsert(t, f.db, "registry_tokens", pgdoc.M{"_id": "old-user-token", "projectId": "pb", "kind": "user"})
	if ok, err := f.db.C("externalService").SetByID(ctx, "reg", pgdoc.M{"config.notOffered": []string{"registry"}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	if code, out := f.do(sbxA, "DELETE", "/project/pa/registry/tokens/"+id, ""); code != 200 {
		t.Fatalf("revoke legacy token: %d %s", code, out)
	}
	f.mint(sbxA, "pa", `{"name":"replace"}`)
	f.mint(sbxB, "pb", `{"name":"rotate"}`)
}

func TestProviderOfferRegistryImages(t *testing.T) {
	f := newRegFixture(t)
	if ok, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"config.notOffered": []string{"registry"}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":["pa/app"]}` })})
	if code, _ := f.do(sbxB, "POST", "/project/pb/registry/tokens", `{"name":"first"}`); code != 403 {
		t.Errorf("another project's image counted: %d", code)
	}
	f.mint(sbxA, "pa", `{"name":"image-owner"}`)
	// A failed catalog read is not proof of an empty registry.
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return "" })})
	f.mint(sbxB, "pb", `{"name":"unavailable-catalog"}`)
}

func TestProviderOfferRegistryReadFailure(t *testing.T) {
	f := newRegFixture(t)
	if ok, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"config.notOffered": []string{"registry"}}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":[]}` })})
	if !faultReads(t, f.db).during("registry_tokens", 1, func() {
		f.mint(sbxA, "pa", `{"name":"unavailable-tokens"}`)
	}) {
		t.Fatal("token read did not fail")
	}
}

func TestProviderOfferWorkers(t *testing.T) {
	r := newScaleRig(t, pgdoc.M{"servers": 10})
	if err := pveflavor.New(r.db).Save(t.Context(), &pveflavor.Flavor{Slug: "gpu", VCPUs: 2, RAMMb: 4096, DiskGb: 30, Active: true, GPUCount: 1, GPUModel: "gpu"}); err != nil {
		t.Fatal(err)
	}
	r.set("externalService", "pve", pgdoc.M{"config.notOffered": []string{"compute", "volume", "load-balancer"}})
	r.set("externalService", "k8s", pgdoc.M{"config.notOffered": []string{"kubernetes-gpu"}})
	if _, _, code, out := r.make("gpu", scaled("gpu", 1, 2)); code != 403 || !strings.Contains(out, "not offered") {
		t.Errorf("GPU group on create: %d %s", code, out)
	}
	row, id, code, out := r.make("plain", scaled("s2-medium", 1, 2))
	if code != 200 {
		t.Fatalf("plain workers: %d %s", code, out)
	}
	r.set("externalService", "k8s", pgdoc.M{"config.notOffered": []string{"kubernetes", "kubernetes-gpu"}})
	if code, out := r.edit(row, scaled("gpu", 1, 2)); code != 403 || !strings.Contains(out, "not offered") {
		t.Errorf("new GPU group: %d %s", code, out)
	}
	if code, out := r.edit(row, scaled("s2-medium", 1, 4)); code != 200 {
		t.Errorf("autoscale: %d %s", code, out)
	}
	// A live GPU group, not yet in the cache, must reach the ordinary worker
	// validation. This chart still refuses GPU flavors there, not by policy.
	app, err := r.kube.GetApplication(t.Context(), "", id)
	if err != nil {
		t.Fatal(err)
	}
	values := app["spec"].(pgdoc.M)["source"].(pgdoc.M)["helm"].(pgdoc.M)["valuesObject"].(pgdoc.M)
	values["nodeGroups"].([]any)[0].(pgdoc.M)["machineFlavor"] = "gpu"
	if err := r.kube.ApplyApplication(t.Context(), app); err != nil {
		t.Fatal(err)
	}
	if code, out := r.edit(row, scaled("gpu", 1, 4)); code != 400 || !strings.Contains(out, "GPU flavors") {
		t.Errorf("existing GPU group: %d %s", code, out)
	}
}

func TestProviderOfferBilling(t *testing.T) {
	vm := &meterVM{id: 101, node: "n1", status: "running"}
	s := newMeterSite(t, oct(10, 10, 0), vm)
	// Prove the project once before closing: a provider never sampled is not stale.
	s.sample(oct(10, 10, 0))
	s.set("externalService", "svc-x", pgdoc.M{"config.notOffered": []string{"compute", "volume"}, "config.services": pgdoc.M{"compute": pgdoc.M{"r": true}}})
	s.run(oct(10, 10, 10), oct(10, 12, 0))
	state, err := s.cloud.MeterState(t.Context(), "svc-x")
	if err != nil || state == nil || state.LastOKAt == nil || !state.LastOKAt.Equal(s.now) {
		t.Errorf("meter stopped: %v %v", state, err)
	}
	s.wantBilled("two hours after closing", vm.profile, s.now, "2")
}
