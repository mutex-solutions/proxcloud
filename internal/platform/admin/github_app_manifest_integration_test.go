//go:build integration

package admin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestGitHubBuildManifestRegistration(t *testing.T) {
	ctx := t.Context()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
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
	defer db.Close(ctx)
	sites := db.C(platformlife.InstallationCollection)
	for _, id := range []string{"pi-a", "pi-b"} {
		if err := sites.Upsert(ctx, id, &platformlife.Installation{ID: id, ServiceID: "svc-" + id, Rev: 5}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "manifest-fixture-secret"
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	enc := textcrypt.New("manifest-fixture-encryption")
	h := &Handler{repo: NewRepo(db), adminIssuer: "realm", platform: platformlife.NewStore(db, enc), esSvc: externalservice.NewService(nil, enc)}
	h.SetGitHubAppOrigins("https://admin.example.test/", "https://customer.example.test")
	var converted atomic.Int32
	h.githubAppConvert = func(_ context.Context, p githubapp.Purpose, code string) (githubapp.Config, error) {
		converted.Add(1)
		if p != githubapp.Builds || code != "github-code" {
			return githubapp.Config{}, githubapp.ErrConfig
		}
		return githubapp.Config{Purpose: p, AppID: 42, ClientID: "build-client", Slug: "build-app", ClientSecret: secret, PrivateKey: privateKey}, nil
	}
	h.githubAppCheck = func(context.Context, *githubapp.Client) error { return nil }
	r := chi.NewRouter()
	r.Route("/admin", h.routePlatform)
	a := &httpx.RequestContext{Sub: "first", Issuer: "realm"}
	b := &httpx.RequestContext{Sub: "second", Issuer: "realm"}
	path := func(id string) string { return "/admin/platform/installations/" + id + "/github-builds/manifest" }
	start := func() string {
		t.Helper()
		w := tuDo(r, "POST", path("pi-a"), "", a)
		var out struct {
			Data struct {
				State    string
				Manifest map[string]any
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Data.State == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("start failed: %d", w.Code)
		}
		m := out.Data.Manifest
		callback, _ := url.Parse(m["redirect_url"].(string))
		if callback.Host != "admin.example.test" || callback.Path != "/github/builds/callback" || callback.Query().Get("installation") != "pi-a" || callback.Query().Get("location") != "svc-pi-a" ||
			m["url"] != "https://customer.example.test" || m["public"] != true || m["request_oauth_on_install"] != true ||
			!reflect.DeepEqual(m["callback_urls"], []any{"https://customer.example.test/github/callback"}) ||
			!reflect.DeepEqual(m["default_permissions"], map[string]any{"contents": "read"}) ||
			!reflect.DeepEqual(m["default_events"], []any{}) {
			t.Fatal("unexpected manifest")
		}
		if _, ok := m["hook_attributes"]; ok {
			t.Fatal("GitHub refuses hook_attributes without a url; a builds App has no webhook")
		}
		return out.Data.State
	}
	finish := func(id, state string, operator *httpx.RequestContext) (int, string) {
		body, _ := json.Marshal(map[string]string{"code": "github-code", "state": state})
		w := tuDo(r, "POST", path(id)+"/return", string(body), operator)
		return w.Code, w.Body.String()
	}
	if w := tuDo(r, "POST", path("pi-a"), "", &httpx.RequestContext{Issuer: "tenant", Sub: "first"}); w.Code != 403 {
		t.Fatal("tenant could start a registration", w.Code)
	}
	state := start()
	for _, op := range []*httpx.RequestContext{b, {Issuer: "realm", Sub: "first", PAT: true}} {
		if status, _ := finish("pi-a", state, op); status != 400 && status != 403 {
			t.Fatal("unbound operator reached callback", status)
		}
	}
	if status, _ := finish("pi-b", state, a); status != 400 {
		t.Fatal("unbound installation reached callback", status)
	}
	req := (&http.Request{}).WithContext(httpx.WithRC(ctx, a))
	flows := db.C(githubManifestFlows)
	if ok, err := flows.SetByID(ctx, githubManifestFlowID(req, "pi-a"), pgdoc.M{"expires": time.Now().Add(-time.Second).Unix()}, nil); !ok || err != nil {
		t.Fatal("expire pending state", err)
	}
	if status, _ := finish("pi-a", state, a); status != 400 || converted.Load() != 0 {
		t.Fatal("expired state reached conversion", status)
	}
	state = start()
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		wg.Go(func() {
			status, body := finish("pi-a", state, a)
			statuses <- status
			if strings.Contains(body, secret) || strings.Contains(body, "PRIVATE KEY") || strings.Contains(body, `"secret"`) || strings.Contains(body, "github-code") || strings.Contains(body, state) {
				t.Error("callback response leaked a credential")
			}
			if status == 200 && !strings.Contains(body, `"slug":"build-app"`) {
				t.Error("missing App registration status")
			}
		})
	}
	wg.Wait()
	c1, c2 := <-statuses, <-statuses
	if c1+c2 != 600 || min(c1, c2) != 200 || converted.Load() != 1 {
		t.Fatalf("state not consumed exactly once: %d, %d (conversions %d)", c1, c2, converted.Load())
	}
	if w := tuDo(r, "POST", path("pi-a"), "", a); w.Code != 409 {
		t.Fatal("manifest could replace existing App", w.Code)
	}
	app, err := h.repo.FindDoc(ctx, integrationCollection, buildsAppID)
	if err != nil {
		t.Fatal(err)
	}
	sealed, _ := app["secret"].(map[string]any)
	for field, want := range map[string]string{"clientSecret": secret, "privateKey": privateKey} {
		cipher, _ := sealed[field].(string)
		if cipher == want || enc.Decrypt(cipher) != want {
			t.Fatal("App credentials were not sealed")
		}
	}
	for _, id := range []string{"pi-a", "pi-b"} {
		in, err := h.platform.Get(ctx, id)
		if err != nil || in.Rev != 5 || in.Spec.FunctionBuilds() || in.LastRunID != "" {
			t.Fatal("registration changed installation or started Apply", id, err)
		}
	}
}
