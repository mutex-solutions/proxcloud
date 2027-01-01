//go:build integration

package project

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestRegistryWritesRequireATarget(t *testing.T) {
	e := newFnEnv(t)
	e.h.regTokens = e.db.C("registry_tokens")
	if err := e.h.regTokens.Ensure(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.h.kamajiFor = func(*externalservice.ExternalService) (*kamaji.Service, error) {
		t.Fatal("target selection must happen before contacting the cluster")
		return nil, nil
	}
	installs := e.db.C("platformInstallation")
	if err := installs.Ensure(e.ctx); err != nil {
		t.Fatal(err)
	}
	var services []any
	for _, suffix := range []string{"a", "b"} {
		pveID, regID, inID := "pve-"+suffix, "reg-"+suffix, "ins-"+suffix
		if err := installs.Upsert(e.ctx, inID, pgdoc.M{"serviceId": pveID}); err != nil {
			t.Fatal(err)
		}
		status := externalservice.StatusPublic
		if suffix == "a" {
			status = externalservice.StatusDisabled
		}
		for _, es := range []*externalservice.ExternalService{
			{ID: pveID, Type: externalservice.TypeCloud, Config: pgdoc.M{"provider": "proxmox"}},
			{ID: regID, Type: externalservice.TypeCloud, Status: status, Config: pgdoc.M{"provider": "registry", "platformInstallationId": inID}},
		} {
			if err := e.db.C("externalService").Upsert(e.ctx, es.ID, es); err != nil {
				t.Fatal(err)
			}
			services = append(services, pgdoc.M{"serviceId": es.ID})
		}
	}
	e.project(pgdoc.M{"services": services})
	e.h.accessTokens = e.db.C("access_tokens")
	if err := e.db.C("service_accounts").Upsert(e.ctx, "runner", pgdoc.M{"projectId": "p", "organizationId": "org", "level": "manage"}); err != nil {
		t.Fatal(err)
	}
	const base = "/project/p/registry"
	const accountTokens = "/project/p/service-accounts/runner/registry/tokens"
	// A platform tag is never deleted, even if target validation regresses.
	const tag = base + "/tags?repository=functions/demo&tag=v1"
	for _, write := range []struct{ method, path, body string }{
		{http.MethodDelete, tag, ""},
		{http.MethodPost, base + "/tokens", `{"name":"demo","push":false}`},
		{http.MethodPost, base + "/cluster-access", `{"clusterId":"missing","namespace":"default"}`},
		{http.MethodDelete, base + "/tokens/missing", ""},
		{http.MethodPost, accountTokens, `{"name":"demo","push":false}`},
		{http.MethodDelete, accountTokens + "/missing", ""},
	} {
		if code, body := e.raw("owner-p", write.method, write.path, write.body); code != http.StatusBadRequest || !strings.Contains(body, "several registries") {
			t.Errorf("%s %s: %d %s", write.method, write.path, code, body)
		}
	}
	for _, query := range []string{"&serviceId=reg-b", "&location=pve-b"} {
		if code, body := e.raw("owner-p", http.MethodDelete, tag+query, ""); code != http.StatusForbidden {
			t.Errorf("selected registry: %d %s", code, body)
		}
	}
	if code, body := e.raw("owner-p", http.MethodGet, base+"/tokens", ""); code != http.StatusOK {
		t.Errorf("unscoped read: %d %s", code, body)
	}
	p := &Project{ID: "p", Services: services}
	for _, tc := range []struct{ method, query, target string }{
		{http.MethodGet, "", "reg-b"}, // reads still default to an enabled registry
		{http.MethodDelete, "?location=pve-a", "reg-a"},
		{http.MethodDelete, "?location=pve-b", "reg-b"},
	} {
		r := httptest.NewRequest(tc.method, base+tc.query, nil).WithContext(e.ctx)
		if got, err := e.h.registryTarget(r, p); err != nil || got == nil || got.ID != tc.target {
			t.Errorf("%s %s: want %s, got %v, %v", tc.method, tc.query, tc.target, got, err)
		}
	}
	id := strings.Repeat("a", 64)
	if err := e.h.regTokens.Upsert(e.ctx, id, &registryToken{ID: id, ProjectID: "p", Kind: registry.KindUser, RegistryID: "reg-a"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"?serviceId=reg-b", "?location=pve-b"} {
		if code, body := e.raw("owner-p", http.MethodDelete, base+"/tokens/"+id+q, ""); code != http.StatusNotFound {
			t.Errorf("revoke from another registry: %d %s", code, body)
		}
	}
	if code, body := e.raw("owner-p", http.MethodDelete, base+"/tokens/"+id+"?serviceId=reg-a", ""); code != http.StatusOK {
		t.Errorf("revoke from disabled registry: %d %s", code, body)
	}
	if err := e.h.regTokens.Upsert(e.ctx, id, &registryToken{ID: id, ProjectID: "p", Kind: registry.KindUser, RegistryID: "former"}); err != nil {
		t.Fatal(err)
	}
	if code, body := e.raw("owner-p", http.MethodDelete, base+"/tokens/"+id+"?location=pve-b", ""); code != http.StatusNotFound {
		t.Errorf("location must not select a detached registry: %d %s", code, body)
	}
	if code, body := e.raw("owner-p", http.MethodDelete, base+"/tokens/"+id+"?serviceId=former", ""); code != http.StatusOK {
		t.Errorf("a detached registry's token can still be revoked: %d %s", code, body)
	}

	reg, err := e.h.registryTarget(httptest.NewRequest(http.MethodPost, base+"/cluster-access?serviceId=reg-b", nil).WithContext(e.ctx), p)
	if err != nil || reg == nil {
		t.Fatal(reg, err)
	}
	providers := e.db.C("externalService")
	if _, err := providers.SetByID(e.ctx, reg.ID, pgdoc.M{"status": externalservice.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.giveClusterRegistryAccess(e.ctx, nil, p, nil, "default", reg); errStatus(err) != http.StatusConflict {
		t.Fatalf("registry disabled after selection: %v", err)
	}
	if _, err := providers.SetByID(e.ctx, reg.ID, pgdoc.M{"status": externalservice.StatusPublic}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := installs.SetByID(e.ctx, "ins-b", nil, []string{"serviceId"}); err != nil {
		t.Fatal(err)
	}
	if code, body := e.raw("owner-p", http.MethodDelete, tag+"&location=pve-b", ""); code != http.StatusNotFound {
		t.Errorf("an unlocated registry must be named: %d %s", code, body)
	}
	if code, body := e.raw("owner-p", http.MethodDelete, tag+"&location=pve-b&serviceId=reg-b", ""); code != http.StatusForbidden {
		t.Errorf("a named unlocated registry is still selectable: %d %s", code, body)
	}
	if _, err := installs.SetByID(e.ctx, "ins-b", pgdoc.M{"serviceId": "pve-b"}, nil); err != nil {
		t.Fatal(err)
	}
	// Two providers in the same location still require a registry ID, even when only one is enabled.
	if _, err := installs.SetByID(e.ctx, "ins-a", pgdoc.M{"serviceId": "pve-b"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := e.raw("owner-p", http.MethodDelete, tag+"&location=pve-b", ""); code != http.StatusBadRequest || !strings.Contains(body, "several registries") {
		t.Errorf("ambiguous location: %d %s", code, body)
	}
	e.project(pgdoc.M{"services": services[2:]})
	if code, body := e.raw("owner-p", http.MethodDelete, tag, ""); code != http.StatusForbidden {
		t.Errorf("single registry: %d %s", code, body)
	}
	p.Services = services[2:]
	r := httptest.NewRequest(http.MethodPost, base+"/tokens?location=unknown", nil).WithContext(e.ctx)
	if got, err := e.h.registryTarget(r, p); err != nil || got == nil || got.ID != "reg-b" {
		t.Errorf("single registry token creation ignored location before: %v, %v", got, err)
	}
	for _, q := range []string{"?serviceId=pve-b", "?serviceId=&location=unknown"} {
		if err := e.h.regTokens.Upsert(e.ctx, id, &registryToken{ID: id, ProjectID: "p", Kind: registry.KindUser, RegistryID: "reg-b"}); err != nil {
			t.Fatal(err)
		}
		if code, body := e.raw("owner-p", http.MethodDelete, base+"/tokens/"+id+q, ""); code != http.StatusOK {
			t.Errorf("single registry token deletion ignored selectors before: %d %s", code, body)
		}
	}
}

// With mirrors switched off, a project that still has one keeps the tab to remove it.
func TestRegistryShowsMirrorsLeftBehind(t *testing.T) {
	e := newFnEnv(t)
	es := &externalservice.ExternalService{ID: "reg", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
		Config: pgdoc.M{"provider": "registry", "registry": map[string]any{"host": "registry.invalid"}}}
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	es.Secret = e.h.esSvc.EncryptSecret(map[string]any{"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "pullKey": base64.StdEncoding.EncodeToString(make([]byte, 32))})
	if err := e.db.C("externalService").Upsert(e.ctx, es.ID, es); err != nil {
		t.Fatal(err)
	}
	e.project(pgdoc.M{"services": []any{pgdoc.M{"serviceId": es.ID}}})
	for _, want := range []bool{false, true} {
		if want {
			if err := e.db.C("registry_mirrors").Upsert(e.ctx, "reg/p/ghcr.io", &registryMirror{ProjectID: "p", ServiceID: es.ID, mirrorView: mirrorView{Host: "ghcr.io"}}); err != nil {
				t.Fatal(err)
			}
		}
		code, view := e.call("owner-p", http.MethodGet, "/project/p/registry", "")
		if code != http.StatusOK || (view["mirrors"] == true) != want {
			t.Errorf("mirror left %v: %d %v", want, code, view)
		}
	}
}

func TestRegistryTokenOwnerLimit(t *testing.T) {
	e := newFnEnv(t)
	e.h.regTokens = e.db.C("registry_tokens")
	if err := e.db.C("externalService").Upsert(e.ctx, "reg", &externalservice.ExternalService{
		ID: "reg", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: pgdoc.M{"provider": "registry"},
	}); err != nil {
		t.Fatal(err)
	}
	e.project(pgdoc.M{"services": []any{pgdoc.M{"serviceId": "reg"}}})
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for _, kind := range []string{registry.KindUser, registry.KindServiceAccount} {
		owner := registryToken{ProjectID: "p", RegistryID: "reg", Kind: kind, Name: "test"}
		if kind == registry.KindUser {
			owner.Sub = "owner-p"
		} else {
			owner.ServiceAccountID = "owner-p" // Owner kind is part of the quota key.
		}
		for i := range maxLiveTokens {
			row := owner
			row.ID, row.RegistryID = fmt.Sprintf("%s-%d", kind, i), "former"
			if i == 0 {
				row.ExpiresAt = &past
			} else if i%2 == 0 {
				row.ExpiresAt = &future
			}
			if err := e.h.regTokens.Upsert(e.ctx, row.ID, row); err != nil {
				t.Fatal(err)
			}
		}
		start, result := make(chan struct{}), make(chan error, 2)
		for range 2 {
			go func(row registryToken) {
				<-start
				_, err := e.h.newRegistryToken(e.ctx, &row)
				result <- err
			}(owner)
		}
		close(start)
		a, b := <-result, <-result
		if a != nil {
			a, b = b, a
		}
		if a != nil || errStatus(b) != http.StatusConflict {
			t.Errorf("%s: want one issuance and one conflict, got %v and %v", kind, a, b)
		}
		if kind == registry.KindUser {
			owner.Sub = "another-owner"
		} else {
			owner.ServiceAccountID = "another-owner"
		}
		if _, err := e.h.newRegistryToken(e.ctx, &owner); err != nil {
			t.Errorf("%s: separate owner could not issue a token: %v", kind, err)
		}
	}
}
