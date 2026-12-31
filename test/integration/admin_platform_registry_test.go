//go:build integration

package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// spec.registry over the routes: refused on a release without a registry; the token of its own beside the gateway's;
// only a publicly trusted certificate; a PUT without the block keeps it and none switches it off once a run began; the
// Remove refused without the approval, with the functions' names; and the provider's keys sealed, rewritten and read back.
func TestPlatformRegistry(t *testing.T) {
	ctx, db, enc := t.Context(), freshPG(t), textcrypt.New("test-key-0123456789abcdef0123456789")
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-pve", "name": "lab", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
		"provider": "proxmox", "region": "lab", "apiUrl": "https://127.0.0.1:1", "tokenId": "proxcloud@pve!platform", "importStorage": "nas-templates",
		"network": pgdoc.M{"cidrPool": "10.100.0.0/16"}}, "secret": pgdoc.M{"tokenSecret": enc.Encrypt(portalToken)}})
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "admin-sub", "role": "ADMIN"})
	store, jobs := platformlife.NewStore(db, enc), durablejobs.New(db)
	keys, err := textcrypt.NewBlobKeys("k1", map[string]string{"k1": "0123456789abcdef0123456789abcdef-platform-test"})
	if err != nil {
		t.Fatal(err)
	}
	store.Keys = keys
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	services := externalservice.NewService(externalservice.NewRepo(db), enc)
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()), services, "", "", "")
	h.SetPlatform(store)
	h.SetPlatformRuns(jobs)
	h.SetAPIBaseURL("https://portal.example.org")
	asked := ""
	h.SetRegistryFunctions(func(_ context.Context, host string) ([]string, error) {
		asked = host
		return []string{"resize (project p1)"}, nil
	})
	router := chi.NewRouter()
	h.Routes(router)
	call := func(method, path, body string, want int, says ...string) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub"})))
		for _, s := range says {
			if !strings.Contains(w.Body.String(), s) {
				t.Fatalf("%s %s: %d without %q: %s", method, path, w.Code, s, w.Body)
			}
		}
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	var created struct {
		Data platformlife.Installation `json:"data"`
	}
	if err := json.Unmarshal([]byte(call(http.MethodPost, "/admin/platform/installations", platformBody("10.200.200.1", 2, 0), http.StatusOK)), &created); err != nil {
		t.Fatal(err)
	}
	path := "/admin/platform/installations/" + created.Data.ID
	save := func(block string) string {
		t.Helper()
		in, err := store.Get(ctx, created.Data.ID)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Replace(platformBody("10.200.200.1", 2, in.Rev), `"spec":{`, `"spec":{`+block, 1)
	}
	const block = `"registry":{"enabled":true,"host":"registry.example.org","address":"10.200.200.206","sizeGiB":100,"tls":{"mode":"acme-dns-cloudflare","acmeEmail":"ops@example.org"}},`

	// A release whose BOM has no registry refuses the block for that too. This one has it, and asks for the token alone.
	saved := platformlife.Current
	defer func() { platformlife.Current = saved }()
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	bom := *cur.BOM
	bom.Components = slices.DeleteFunc(slices.Clone(bom.Components), func(c platformlife.Component) bool { return c.Name == platformlife.FeatureRegistry })
	platformlife.Current = func() (platformlife.Embedded, error) {
		return platformlife.Embedded{SHA256: cur.SHA256, BOM: &bom}, nil
	}
	call(http.MethodPut, path, save(block), http.StatusBadRequest, "has no container registry", "no Cloudflare API token is stored for the zone of registry.example.org")
	platformlife.Current = saved
	if raw := call(http.MethodPut, path, save(block), http.StatusBadRequest, "no Cloudflare API token is stored for the zone of registry.example.org"); strings.Contains(raw, "has no container registry") {
		t.Errorf("this release: %s", raw)
	}

	// The same settings route accepts references for both services, but only with charts that can render them.
	const issuer = `"tls":{"mode":"issuer","issuerRef":{"kind":"ClusterIssuer","name":"site"}}`
	both := strings.Replace(block, `"tls":{"mode":"acme-dns-cloudflare","acmeEmail":"ops@example.org"}`, issuer, 1) +
		`"objectStore":{"enabled":true,"tenantSizeGiB":100,"internalCapacityGiB":50,"storageProfile":"std","gatewayIP":"10.200.200.205","host":"s3.example.invalid","pathStyle":true,` + issuer + `},`
	bom.Components = slices.Clone(cur.Components)
	platformlife.Current = func() (platformlife.Embedded, error) {
		return platformlife.Embedded{SHA256: cur.SHA256, BOM: &bom}, nil
	}
	charts := func(gateway, registry string) {
		for i, c := range bom.Components {
			switch c.Name {
			case "services-gateway":
				bom.Components[i].Chart.Version = gateway
			case platformlife.FeatureRegistry:
				bom.Components[i].Chart.Version = registry
			}
		}
	}
	charts("0.4.2", "0.1.0")
	call(http.MethodPut, path, save(both), http.StatusBadRequest, "spec.objectStore.tls.mode issuer", "spec.registry.tls.mode issuer")
	charts("0.5.0", "0.2.0")
	call(http.MethodPut, path, save(both), http.StatusOK)
	if got, err := store.Get(ctx, created.Data.ID); err != nil || got.Spec.Registry.TLS.IssuerRef.Name != "site" || got.Spec.ObjectStore.TLS.IssuerRef.Kind != "ClusterIssuer" {
		t.Fatalf("issuer references did not round trip: %v", err)
	}
	call(http.MethodPut, path, save(""), http.StatusOK)
	platformlife.Current = saved

	// Without any Cloudflare token: the block is saved switched off, the certificate checked against its host, and then the
	// registry turned on with it. Nothing asks for the other first.
	upload := func(names ...string) string {
		now := time.Now()
		_, _, ca, caKey := testCert(t, nil, nil, []string{"test issuer"}, now.Add(-48*time.Hour), now.AddDate(5, 0, 0), true)
		chain, key, _, _ := testCert(t, ca, caKey, names, now.Add(-time.Hour), now.AddDate(1, 0, 0), false)
		b, _ := json.Marshal(map[string]string{"certificate": chain, "privateKey": key})
		return string(b)
	}
	own := strings.Replace(block, `"tls":{"mode":"acme-dns-cloudflare","acmeEmail":"ops@example.org"}`, `"tls":{"mode":"upload"}`, 1)
	draft := strings.Replace(own, `"enabled":true`, `"enabled":false`, 1)
	call(http.MethodPut, path+"/certificates/registry", upload("registry.example.org"), http.StatusConflict, "no_registry_host", "With enabled false")
	call(http.MethodPut, path, save(own), http.StatusBadRequest, "no certificate of yours is stored for the registry", "save it with enabled false")
	call(http.MethodPut, path, save(draft), http.StatusOK)
	call(http.MethodPut, path+"/certificates/registry", upload("other.example.org"), http.StatusBadRequest, "does not name registry.example.org")
	call(http.MethodPut, path+"/certificates/registry", upload("registry.example.org"), http.StatusBadRequest, "is not publicly trusted")
	// No public authority signs for a test: its certificate is stored as an upload stores it.
	storeCert := func(name string) {
		t.Helper()
		if err := db.C(platformlife.SecretCollection).Upsert(ctx, created.Data.ID, pgdoc.M{"_id": created.Data.ID, "certificates": pgdoc.M{"registry": pgdoc.M{"fingerprint": "0123456789abcdef", "dnsNames": []string{name},
			"notBefore": time.Now().Add(-time.Hour), "notAfter": time.Now().AddDate(0, 6, 0), "sealed": "x"}}}); err != nil {
			t.Fatal(err)
		}
	}
	storeCert("images.example.org")
	call(http.MethodPut, path, save(own), http.StatusBadRequest, "does not name registry.example.org") // the host changed after the upload
	for _, name := range []string{"registry.example.org", "*.example.org"} {
		storeCert(name)
		call(http.MethodPut, path, save(own), http.StatusOK, `"enabled":true`)
	}
	call(http.MethodPut, path, save(`"registry":{"enabled":false},`), http.StatusOK)

	// Its own token goes beside the gateway's and never into an answer.
	const token, ownToken = "cf-gateway-0123456789abcdef", "cf-registry-0123456789abcdef"
	call(http.MethodPut, path+"/store-acme-token", `{"provider":"cloudflare","token":"`+token+`","use":"sandbox"}`, http.StatusNotFound, "must be s3-gateway, registry or vault")
	if raw := call(http.MethodPut, path+"/store-acme-token", `{"provider":"cloudflare","token":"`+token+`"}`, http.StatusOK, `"storeAcme":{"provider":"cloudflare","stored":true}`); strings.Contains(raw, "registryAcme") {
		t.Errorf("the gateway's token is shown as the registry's: %s", raw)
	}
	if raw := call(http.MethodPut, path+"/store-acme-token", `{"provider":"cloudflare","token":"`+ownToken+`","use":"registry"}`, http.StatusOK, `"registryAcme":{"provider":"cloudflare","stored":true}`); strings.Contains(raw, ownToken) {
		t.Error("the answer holds the token")
	}
	sec, err := store.Secrets(ctx, created.Data.ID)
	if err != nil || sec.StoreACME.CloudflareToken != token || sec.Registry.CloudflareToken != ownToken {
		t.Fatalf("the two tokens: %v", err)
	}
	var doc map[string]any
	if _, err := db.C(platformlife.SecretCollection).Get(ctx, created.Data.ID, &doc); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(doc); strings.Contains(string(raw), ownToken) || strings.Contains(string(raw), token) {
		t.Error("a token is stored in clear")
	}

	// Another installation's registry has the host, also one a Remove left disabled.
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-theirs", "name": "Their Registry", "type": "CLOUD", "status": "DISABLED", "config": pgdoc.M{"provider": "registry",
		platformlife.ProviderMarker: "pi-theirs", "registry": pgdoc.M{"host": "registry.example.org"}}})
	call(http.MethodPut, path, save(block), http.StatusBadRequest, "spec.registry.host: the provider", "Their Registry", "has the registry host registry.example.org already")
	if _, err := db.C("externalService").DeleteByID(ctx, "svc-theirs"); err != nil {
		t.Fatal(err)
	}
	// The save takes the block and fills in the portal's own address.
	call(http.MethodPut, path, save(block), http.StatusOK, `"portalURL":"https://portal.example.org"`)

	// Remove left the operator a registry at the saved host. A rename does not claim it again.
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-kept", "name": "Kept Registry", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
		"provider": "registry", platformlife.ProviderMarker: created.Data.ID, platformlife.ProviderReplaced: true, "registry": pgdoc.M{"host": "registry.example.org"}}})
	call(http.MethodPut, path, strings.Replace(save(block), `"name":"lab"`, `"name":"renamed"`, 1), http.StatusOK, `"name":"renamed"`)
	call(http.MethodPut, path, save(strings.Replace(block, "registry.example.org", "images.example.org", 1)), http.StatusOK)
	call(http.MethodPut, path, save(block), http.StatusBadRequest, "spec.registry.host: the provider", "Kept Registry")
	call(http.MethodPut, path, save(draft), http.StatusOK)
	call(http.MethodPut, path, save(block), http.StatusBadRequest, "spec.registry.host: the provider", "Kept Registry")
	if _, err := db.C("externalService").DeleteByID(ctx, "svc-kept"); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, path, save(block), http.StatusOK)

	// Its price goes with the save, in one transaction: what is refused writes neither, and a plan never gets a second one.
	mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "pp-1", "name": "Standard", "enabled": true, "accessMode": "PUBLIC"})
	priced := func(body, plan, typ string) string {
		return strings.Replace(body, `"spec":{`, `"registryPrice":{"name":"Container registry (per GB)","timeUnit":"hour","resourceType":"`+typ+`","pricePlanId":"`+plan+
			`","prices":[{"attributeName":"size_gb","tiers":[{"value":"0.000136986"}]}]},"spec":{`, 1)
	}
	state := func(what string, wantRules int, wantRev int64) {
		t.Helper()
		var rules []map[string]any
		if err := db.C("pricePlanRule").Find(ctx, pgdoc.M{"resourceType": "registry"}, &rules); err != nil {
			t.Fatal(err)
		}
		in, err := store.Get(ctx, created.Data.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) != wantRules || in.Rev != wantRev {
			t.Errorf("%s: %d price rules at rev %d, want %d at %d", what, len(rules), in.Rev, wantRules, wantRev)
		}
	}
	was, err := store.Get(ctx, created.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, path, priced(save(strings.Replace(block, "10.200.200.206", "10.9.9.9", 1)), "pp-1", "registry"), http.StatusBadRequest, "spec.registry.address")
	call(http.MethodPut, path, priced(save(block), "pp-1", "bucket"), http.StatusBadRequest, "for resourceType registry")
	call(http.MethodPut, path, priced(save(draft), "pp-1", "registry"), http.StatusBadRequest, "that have the container registry on")
	call(http.MethodPut, path, priced(save(block), "pp-gone", "registry"), http.StatusNotFound, "Could not find price plan with id pp-gone")
	call(http.MethodPost, "/admin/platform/installations", priced(save(block), "pp-1", "registry"), http.StatusBadRequest, "save the installation first")
	// The engine stops a customer's whole charge at a price it cannot rate.
	for what, change := range map[string][2]string{
		"no value":         {`{"value":"0.000136986"}`, `{"value":null}`},
		"no tier":          {`{"value":"0.000136986"}`, ``},
		"words":            {`"0.000136986"`, `"cheap"`},
		"below 0":          {`"0.000136986"`, `"-0.1"`},
		"a tier from 10":   {`{"value"`, `{"from":10,"value"`},
		"another unit":     {`"timeUnit":"hour"`, `"timeUnit":"month"`},
		"another measure":  {`"size_gb"`, `"existence"`},
		"a filter":         {`"prices"`, `"filters":[{"attributeName":"display_name","operator":"eq","value":"x"}],"prices"`},
		"no prices at all": {`"prices"`, `"filters"`},
	} {
		body := priced(save(block), "pp-1", "registry")
		bad := strings.Replace(body, change[0], change[1], 1)
		if bad == body {
			t.Fatalf("%s changes nothing", what)
		}
		call(http.MethodPut, path, bad, http.StatusBadRequest, "one price by the hour for each GB stored")
	}
	// The plan that the page chose has to bill the registry still, and no other plan that does may have a price.
	plan := func(id string, fields pgdoc.M) {
		t.Helper()
		doc := pgdoc.M{"_id": id, "name": id, "enabled": true, "accessMode": "PUBLIC"}
		maps.Copy(doc, fields)
		if err := db.C("pricePlan").Upsert(ctx, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	for _, fields := range []pgdoc.M{{"enabled": false}, {"accessMode": "SCOPED"}, {"serviceProviders": []pgdoc.M{{"serviceId": "svc-pve"}}}} {
		plan("pp-1", fields)
		call(http.MethodPut, path, priced(save(block), "pp-1", "registry"), http.StatusConflict, "does not bill the container registry")
	}
	plan("pp-1", nil)
	rate := func(id, name, more string) string {
		return `{"name":"` + name + `","timeUnit":"hour","resourceType":"registry","pricePlanId":"` + id + `","prices":[{"attributeName":"size_gb","tiers":[{"value":"0.0002"}]}]` + more + `}`
	}
	ruleOf := func(raw string) string {
		t.Helper()
		var out struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Data.ID == "" {
			t.Fatalf("%s: %v", raw, err)
		}
		return out.Data.ID
	}
	plan("pp-2", nil)
	second := ruleOf(call(http.MethodPost, "/admin/price-plan/rule", rate("pp-2", "Images", ""), http.StatusOK))
	call(http.MethodPut, path, priced(save(block), "pp-1", "registry"), http.StatusConflict, "“Images”", "a second one would be charged on top of it")
	state("after refused prices", 1, was.Rev)
	call(http.MethodPut, "/admin/price-plan/pp-2", `{"name":"pp-2","enabled":false}`, http.StatusOK)

	// What the save answers is read before it commits: a read that fails afterwards cannot say that nothing was saved.
	// The trigger runs at the commit and leaves a secrets record that nobody can read.
	trigger := `CREATE FUNCTION spoil() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE "` + platformlife.SecretCollection + `" SET doc = '"spoiled"'; RETURN NULL; END $$;
		CREATE CONSTRAINT TRIGGER spoil AFTER UPDATE ON "` + platformlife.InstallationCollection + `" DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION spoil()`
	var kept map[string]any
	if _, err := db.C(platformlife.SecretCollection).Get(ctx, created.Data.ID, &kept); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, trigger); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, path, priced(save(block), "pp-1", "registry"), http.StatusOK, `"registryAcme"`)
	if _, err := db.Pool.Exec(ctx, `DROP FUNCTION spoil CASCADE`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Secrets(ctx, created.Data.ID); err == nil {
		t.Error("the trigger spoiled nothing")
	}
	if err := db.C(platformlife.SecretCollection).Upsert(ctx, created.Data.ID, kept); err != nil {
		t.Fatal(err)
	}
	state("after the save", 2, was.Rev+1)
	call(http.MethodPut, path, priced(save(block), "pp-1", "registry"), http.StatusConflict, "a second one would be charged on top of it")
	state("after a second price", 2, was.Rev+1)

	// The price plans' own routes put no second rate on it either: not by a rule, its copy or its change, and not by a plan
	// that begins to count. A price with a condition is the operator's to make.
	twice := "Every customer would pay 2 times"
	call(http.MethodPost, "/admin/price-plan/rule", rate("pp-1", "Again", ""), http.StatusConflict, twice, "“Again”")
	call(http.MethodPost, "/admin/price-plan/rule/clone", `{"targetPricePlanId":"pp-1","rules":[{"ruleId":"`+second+`"}]}`, http.StatusConflict, twice)
	call(http.MethodPut, "/admin/price-plan/pp-2", `{"name":"pp-2","enabled":true}`, http.StatusConflict, twice)
	bucketRule := ruleOf(call(http.MethodPost, "/admin/price-plan/rule", strings.Replace(rate("pp-1", "Buckets", ""), `"registry"`, `"bucket"`, 1), http.StatusOK))
	call(http.MethodPut, "/admin/price-plan/rule/"+bucketRule, rate("pp-1", "Buckets", ""), http.StatusConflict, twice)
	state("after refused rules", 2, was.Rev+1)
	some := ruleOf(call(http.MethodPost, "/admin/price-plan/rule", rate("pp-1", "Some", `,"filters":[{"attributeName":"region","operator":"eq","value":"lab"}]`), http.StatusOK))
	call(http.MethodDelete, "/admin/price-plan/rule/"+some, "", http.StatusOK)
	// A site that has two already can change one and take one away.
	mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "old", "name": "Old", "timeUnit": "hour", "resourceType": "registry", "pricePlanId": "pp-1", "prices": []pgdoc.M{{"attributeName": "size_gb", "tiers": []pgdoc.M{{"value": "0.1"}}}}})
	call(http.MethodPut, "/admin/price-plan/rule/old", rate("pp-1", "Old", ""), http.StatusOK)
	call(http.MethodDelete, "/admin/price-plan/rule/old", "", http.StatusOK)

	// Both writers at once, in both orders: the first is stored, the second is refused, and one rate is charged.
	for _, settingsFirst := range []bool{true, false} {
		if _, err := db.C("pricePlanRule").DeleteMany(ctx, pgdoc.M{"resourceType": "registry"}); err != nil {
			t.Fatal(err)
		}
		type request struct{ method, path, body string }
		both := []request{{http.MethodPut, path, priced(save(block), "pp-1", "registry")}, {http.MethodPost, "/admin/price-plan/rule", rate("pp-1", "Images", "")}}
		if !settingsFirst {
			slices.Reverse(both)
		}
		codes := make([]chan int, 2)
		if err := db.WithTx(ctx, func(held context.Context) error {
			if err := db.LockXact(held, "registry-price"); err != nil {
				return err
			}
			for i, q := range both {
				codes[i] = make(chan int, 1)
				go func() {
					w := httptest.NewRecorder()
					router.ServeHTTP(w, httptest.NewRequest(q.method, q.path, strings.NewReader(q.body)).WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub"})))
					codes[i] <- w.Code
				}()
				for try, waiting := 0, 0; waiting <= i; try++ {
					if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted`).Scan(&waiting); err != nil {
						return err
					}
					if try > 1000 {
						return fmt.Errorf("%s %s does not wait for the lock", q.method, q.path)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if one, two := <-codes[0], <-codes[1]; one != http.StatusOK || two != http.StatusConflict {
			t.Errorf("settings first %v: %d and %d, want 200 and 409", settingsFirst, one, two)
		}
		if _, rules, err := pricing.NewRepo(db).ChargeRules(ctx, nil, true, "", "hour"); err != nil || len(slices.DeleteFunc(rules, func(r pricing.PricePlanRule) bool { return r.ResourceType != "registry" })) != 1 {
			t.Errorf("settings first %v: charged by %+v: %v", settingsFirst, rules, err)
		}
	}

	call(http.MethodPut, path+"/certificates/images", upload("registry.example.org"), http.StatusNotFound, "must be sandbox, s3-gateway, registry or vault")

	// A run began to build it on an installed platform.
	if _, err := db.C(platformlife.InstallationCollection).SetByID(ctx, created.Data.ID, pgdoc.M{"status": pgdoc.M{"phase": "ready", "bom": pgdoc.M{"release": cur.Release, "sha256": cur.SHA256},
		"providers": pgdoc.M{"registry": "svc-r"}, "registry": pgdoc.M{"host": "registry.example.org", "address": "10.200.200.206", "sizeGiB": 100, "defaultQuotaGiB": 10}}}, nil); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, path, save(""), http.StatusOK, `"host":"registry.example.org"`)
	call(http.MethodPut, path, save(`"registry":{"enabled":false},`), http.StatusConflict, "fixed_fields", "does not switch one off")
	call(http.MethodPut, path, save(strings.Replace(block, "registry.example.org", "images.example.org", 1)), http.StatusConflict, "fixed_fields", "spec.registry.host")
	call(http.MethodPost, path+"/runs", `{"kind":"remove"}`, http.StatusConflict, `"registry_preserved"`, "These functions run its images: resize (project p1)")
	if asked != "registry.example.org" {
		t.Errorf("functions of %q", asked)
	}
	call(http.MethodPost, path+"/runs", `{"kind":"remove","deleteData":"delete the data"}`, http.StatusAccepted)

	// The provider: made once, its keys sealed; the next run writes them again, as after a Remove.
	newKeys := func() *platformlife.RegistrySecrets {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, _ := x509.MarshalPKCS8PrivateKey(key)
		return &platformlife.RegistrySecrets{SigningKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), PullKey: base64.StdEncoding.EncodeToString(der[:32])}
	}
	in := platformlife.RenderInput{ID: created.Data.ID, Name: "lab", Region: "lab", Registry: &platformlife.RenderRegistry{RegistryStatus: platformlife.RegistryStatus{Host: "registry.example.org", QuotaGiB: 20}}}
	first := ""
	var registeredKeys *platformlife.RegistrySecrets
	for i, functions := range []bool{false, true} {
		k := newKeys()
		registeredKeys = k
		id, err := h.PlatformRegister(ctx, platformlife.RegistryProviderBody(in, k, functions))
		if err != nil || i > 0 && id != first {
			t.Fatalf("registration %d: %q %v", i, id, err)
		}
		first = id
		es, err := services.RegistryByHost(ctx, "registry.example.org")
		if err != nil || es == nil || es.ID != id {
			t.Fatalf("the token service finds %v: %v", es, err)
		}
		cfg, err := es.RegistryConfig()
		if err != nil || cfg.Functions != functions || cfg.QuotaBytes != 20<<30 || base64.StdEncoding.EncodeToString(cfg.PullKey) != k.PullKey {
			t.Fatalf("registration %d reads back as %+v: %v", i, cfg, err)
		}
		if der, _ := x509.MarshalPKCS8PrivateKey(cfg.SigningKey); !strings.Contains(k.SigningKey, base64.StdEncoding.EncodeToString(der)[:40]) {
			t.Fatalf("registration %d kept another signing key", i)
		}
		if _, err := db.C("externalService").Get(ctx, id, &doc); err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(doc); strings.Contains(string(raw), k.PullKey) || strings.Contains(string(raw), "PRIVATE KEY") {
			t.Error("a key is stored in clear")
		}
	}

	// One registry a host: of two installations that register it at once one is refused, by its name on the first try and
	// again on each later one, and logins go on to the other.
	body := func(id, host string) map[string]any {
		return platformlife.RegistryProviderBody(platformlife.RenderInput{ID: id, Name: "site " + id, Region: "lab", Registry: &platformlife.RenderRegistry{RegistryStatus: platformlife.RegistryStatus{Host: host, QuotaGiB: 20}}}, newKeys(), false)
	}
	for i := range 20 {
		host, start, errs := fmt.Sprintf("r%d.example.org", i), make(chan struct{}), make(chan error, 2)
		for _, id := range []string{"pi-a", "pi-b"} {
			b := body(fmt.Sprint(id, i), host)
			go func() {
				<-start
				_, err := h.PlatformRegister(ctx, b)
				errs <- err
			}()
		}
		close(start)
		one, two := <-errs, <-errs
		if one == nil {
			one, two = two, one
		}
		if two != nil || !errors.Is(one, platformlife.ErrProviderConflict) || !strings.Contains(one.Error(), "has the registry host "+host+" already") {
			t.Fatalf("two at once: %v, %v", one, two)
		}
		if es, err := services.RegistryByHost(ctx, host); err != nil || es == nil {
			t.Fatalf("logins at %s: %v", host, err)
		}
	}
	// The row a Remove leaves still has the host, for the token service too: its own next install takes it again, another
	// installation only once the row is gone, and hears so when it is saved.
	removed := &platformlife.Installation{ID: created.Data.ID, Spec: platformlife.Spec{Registry: &platformlife.RegistrySpec{Host: "registry.example.org"}}}
	if _, err := h.PlatformDisable(ctx, removed, &platformlife.Secrets{SeedKubeconfig: &platformlife.SeedKubeconfig{}, Registry: registeredKeys}); err != nil {
		t.Fatal(err)
	}
	other := body("pi-other", "registry.example.org")
	if _, err := h.PlatformRegister(ctx, other); !errors.Is(err, platformlife.ErrProviderConflict) || !strings.Contains(err.Error(), "(DISABLED)") {
		t.Errorf("a host a removed registry still has: %v", err)
	}
	if id, err := h.PlatformRegister(ctx, body(created.Data.ID, "registry.example.org")); err != nil || id != first {
		t.Errorf("its own next install: %q %v", id, err)
	}
	if _, err := db.C("externalService").DeleteByID(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := h.PlatformRegister(ctx, other); err != nil {
		t.Errorf("the row is gone: %v", err)
	}
}

// A run's write takes the secrets record away once it holds none. A Cloudflare token stored for the registry before
// anything else is one.
func TestRegistryTokenAloneSurvivesARun(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	store := platformlife.NewStore(db, textcrypt.New("test-key-0123456789abcdef0123456789"))
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, db, platformlife.InstallationCollection, pgdoc.M{"_id": "pi-1", "name": "lab", "serviceId": "svc-pve"})
	if err := store.SaveRun(ctx, &platformlife.Run{ID: "pr-1", InstallationID: "pi-1", Kind: platformlife.RunApply, State: platformlife.RunRunning}); err != nil {
		t.Fatal(err)
	}
	const token = "cf-registry-0123456789abcdef"
	if _, err := store.SaveStoreACMEToken(ctx, "pi-1", platformlife.CertRegistry, token); err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(ctx, "pr-1", func(*platformlife.Run, *platformlife.Installation, *platformlife.Secrets) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if sec, err := store.Secrets(ctx, "pi-1"); err != nil || sec == nil || sec.Registry == nil || sec.Registry.CloudflareToken != token {
		t.Errorf("after the first write of a run: %+v %v", sec, err)
	}
}
