package admin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type appStoreFake map[string]pgdoc.M

func (s appStoreFake) FindDoc(_ context.Context, collection, id string) (pgdoc.M, error) {
	if collection != integrationCollection {
		return nil, errors.New("wrong integration collection")
	}
	return maps.Clone(s[id]), nil
}

func (s appStoreFake) InsertDocKeepID(_ context.Context, collection string, doc pgdoc.M) error {
	if collection != integrationCollection {
		return errors.New("wrong integration collection")
	}
	id := doc["_id"].(string)
	if s[id] != nil {
		return &pgconn.PgError{Code: "23505"}
	}
	s[id] = maps.Clone(doc)
	return nil
}

func (s appStoreFake) replaceGitHubApp(_ context.Context, id, generation string, doc pgdoc.M) (bool, error) {
	if s[id]["generation"] != generation {
		return false, nil
	}
	s[id] = maps.Clone(doc)
	return true, nil
}

func TestGitHubAppRegistration(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	public := map[string]any{"appId": 5, "clientId": "build-client", "slug": "build-app", "purpose": "builds"}
	secret := map[string]any{"clientSecret": "test-only-value", "privateKey": privateKey}
	body := func() string {
		data, err := json.Marshal(thirdPartyIntegrationReq{ThirdParty: githubAppType, Config: public, Secret: secret})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	store := appStoreFake{}
	checks, changes := 0, 0
	var checkErr error
	h := &Handler{adminIssuer: "operator-realm", githubAppStore: store,
		githubAppCheck:      func(context.Context, *githubapp.Client) error { checks++; return checkErr },
		integrationsChanged: func() { changes++ }}
	router := tuRouter(h)
	operator := &httpx.RequestContext{SigV4KeyID: "pk-test"}
	const path = "/admin/integrations"
	const id = "github-app-builds"
	do := func(method, url string, want int) {
		t.Helper()
		w := tuDo(router, method, url, body(), operator)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, url, w.Code, want)
		}
		for _, hidden := range []string{"test-only-value", "PRIVATE KEY", `"secret"`, `"privateKey"`, `"clientSecret"`} {
			if strings.Contains(w.Body.String(), hidden) {
				t.Fatal("response leaked App credentials")
			}
		}
		if want == 200 && !strings.Contains(w.Body.String(), `"thirdParty":"GitHubApp"`) {
			t.Fatal("missing integration DTO")
		}
	}
	if w := tuDo(router, "POST", path, body(), &httpx.RequestContext{Issuer: "tenant-realm", Sub: "tenant"}); w.Code != 403 {
		t.Fatal(w.Code)
	}
	do("POST", path, 503)
	h.esSvc = externalservice.NewService(nil, textcrypt.New(""))
	do("POST", path, 503)
	enc := textcrypt.New("unit-test-only")
	h.esSvc = externalservice.NewService(nil, enc)
	public["purpose"] = "unknown"
	do("POST", path, 400)
	public["purpose"] = "builds"
	public["enabled"] = true
	do("POST", path, 400)
	delete(public, "enabled")
	public["privateKey"] = privateKey
	do("POST", path, 400)
	delete(public, "privateKey")
	secret["privateKey"] = "not PEM"
	do("POST", path, 400)
	secret["privateKey"] = privateKey
	do("PUT", path+"/some-other-integration", 400)
	do("PUT", path+"/"+id, 404)
	if checks != 0 || changes != 0 || len(store) != 0 {
		t.Fatal("invalid request reached GitHub or mutated integrations")
	}
	checkErr = githubapp.ErrConfig
	do("POST", path, 400)
	checkErr = errors.New("provider error with test-only-value")
	do("POST", path, 502)
	if len(store) != 0 || changes != 0 {
		t.Fatal("failed verification saved an App")
	}
	checkErr = nil
	do("POST", path, 200)
	first := store[id]
	sealed := first["secret"].(map[string]any)
	if first["generation"] == "" || changes != 1 || len(sealed) != 2 || first["config"].(pgdoc.M)["purpose"] != "builds" {
		t.Fatal("unexpected integration state")
	}
	for k, v := range secret {
		if sealed[k] == v || enc.Decrypt(sealed[k].(string)) != v {
			t.Fatal("secret not sealed")
		}
	}
	if _, ok := shapeIntegration(maps.Clone(first))["secret"]; ok {
		t.Fatal("secret on integration read")
	}
	do("POST", path, 409)
	if checks != 3 {
		t.Fatal("duplicate triggered remote check")
	}
	public["purpose"], public["appId"], public["clientId"], public["slug"] = "agents", 6, "agents-client", "agents-app"
	do("PUT", path+"/"+id, 400)
	do("POST", path, 200)
	agents := store["github-app-agents"]["generation"]
	public["purpose"], public["appId"], public["clientId"], public["slug"] = "builds", 7, "new-client", "new-app"
	do("PUT", path+"/"+id, 200)
	if changes != 3 || len(store) != 2 || store[id]["generation"] == first["generation"] || store["github-app-agents"]["generation"] != agents {
		t.Fatal("rotation not purpose-scoped")
	}
	h.githubAppCheck = func(context.Context, *githubapp.Client) error { store[id]["generation"] = "newer"; return nil }
	do("PUT", path+"/"+id, 409)
	if changes != 3 || store[id]["generation"] != "newer" {
		t.Fatal("overwrote concurrent rotation")
	}
	h.githubAppCheck = func(context.Context, *githubapp.Client) error { store[id] = first; return nil }
	delete(store, id)
	do("POST", path, 409)
	if changes != 3 {
		t.Fatal("concurrent duplicate signalled a change")
	}
	h.githubAppCheck = func(context.Context, *githubapp.Client) error { return nil }
	public["purpose"], public["appId"], public["clientId"], public["slug"] = "runners", 8, "runner-client", "runner-app"
	do("PUT", path+"/"+id, 400)
	do("POST", path, 200)
	if len(store) != 3 || store["github-app-runners"]["generation"] == nil || store[id]["generation"] != first["generation"] {
		t.Fatal("runner registration replaced builds")
	}
}
