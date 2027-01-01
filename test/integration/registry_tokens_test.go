//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/sandboxproxy"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const regHost = "registry.example.org"

type regFixture struct {
	*sbxFixture
	pub     ed25519.PublicKey
	key     ed25519.PrivateKey
	pullKey []byte
}

// newRegFixture is newSbxFixture (tenant A with project pa, tenant B with project pb) with a container registry, to
// which the operator has attached both projects.
func newRegFixture(t *testing.T) *regFixture {
	t.Helper()
	f := &regFixture{sbxFixture: newSbxFixture(t, nil), pullKey: bytes.Repeat([]byte{7}, 32)}
	var err error
	if f.pub, f.key, err = ed25519.GenerateKey(nil); err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(f.key)
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetRegistryTokens(f.db.C("registry_tokens"))
	f.h.SetFunctions(nil, f.db.C("functions"), f.db.C("function_deployments"), f.db.C("function_hosts"), nil)
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "reg", "name": "reg", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "registry", "region": "az1", "services": pgdoc.M{"registry": pgdoc.M{"az1": true}},
			"registry": pgdoc.M{"host": regHost, "defaultQuotaGiB": 3}},
		"secret": textcrypt.New("test-key").EncryptObject(map[string]any{
			"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
			"pullKey":    base64.StdEncoding.EncodeToString(f.pullKey)})})
	es, err := f.es.Get(t.Context(), "reg")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.CanAttach(es); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pa", "pb"} {
		if out, err := f.h.AttachByOperator(t.Context(), id, es); err != nil || out != project.AttachAttached {
			t.Fatalf("attach %s: %s %v", id, out, err)
		}
	}
	return f
}

// mint makes a token through the project's route and answers its id and the token.
func (f *regFixture) mint(sub, proj, body string) (id, token string) {
	f.t.Helper()
	code, answer := f.do(sub, http.MethodPost, "/project/"+proj+"/registry/tokens", body)
	var env struct{ Data struct{ ID, Token string } }
	if code != http.StatusOK || json.Unmarshal([]byte(answer), &env) != nil || !strings.HasPrefix(env.Data.Token, "pcr_") {
		f.t.Fatalf("make a token: %d %s", code, answer)
	}
	return env.Data.ID, env.Data.Token
}

// buildLogin stores a build of the function whose attempt runs, as the build worker does, and answers the attempt's login.
func (f *regFixture) buildLogin(proj, fn, attempt string) (token string) {
	f.t.Helper()
	mustInsert(f.t, f.db, "function_builds", pgdoc.M{"_id": "build-" + attempt, "projectId": proj, "functionId": fn, "state": "BUILDING",
		"openAttempt": attempt, "attempts": []pgdoc.M{{"id": attempt, "dispatchedAt": time.Now().UTC()}}})
	token, err := f.h.IssueRegistryToken(f.t.Context(), proj, proj+"/functions/"+fn, "proxcloud-b-"+attempt, time.Now().Add(time.Hour), attempt)
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

// pass asks the token service, without any session. On a refusal claims is nil and msg the sentence.
func (f *regFixture) pass(user, password, service string, scopes ...string) (code int, pass, msg string, claims *registry.Claims) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/internal/registry/token?"+url.Values{"service": {service}, "scope": scopes}.Encode(), nil)
	req.SetBasicAuth(user, password)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		var body struct {
			Errors []struct{ Code, Message string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Errors) != 1 || body.Errors[0].Code == "" {
			f.t.Fatalf("refusal without a reason: %d %s", w.Code, w.Body)
		}
		return w.Code, "", body.Errors[0].Message, nil
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Token == "" || body.AccessToken != body.Token || w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatalf("answer: %s", w.Body)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.Split(body.Token, ".")[1])
	claims = &registry.Claims{}
	if err := json.Unmarshal(raw, claims); err != nil {
		f.t.Fatal(err)
	}
	if left := time.Until(time.Unix(claims.Expires, 0)); body.ExpiresIn > 300 || left > 5*time.Minute || body.ExpiresIn < 1 {
		f.t.Fatalf("the pass holds for %s, expires_in %d", left, body.ExpiresIn)
	}
	return w.Code, body.Token, "", claims
}

func scopeOf(repo, actions string) string { return "repository:" + repo + ":" + actions }

func (f *regFixture) want(what string, code, wantCode int, msg, wantMsg string) {
	f.t.Helper()
	if code != wantCode || !strings.Contains(msg, wantMsg) {
		f.t.Errorf("%s: %d %q, want %d %q", what, code, msg, wantCode, wantMsg)
	}
}

func (f *regFixture) addSecondRegistry(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	var second pgdoc.M
	if ok, err := f.db.C("externalService").Get(ctx, "reg", &second); err != nil || !ok {
		t.Fatal(err)
	}
	second["_id"] = "reg2"
	cfg := second["config"].(map[string]any)
	cfg["registry"].(map[string]any)["host"] = "second.example.org"
	cfg["platformInstallationId"] = "two"
	mustInsert(t, f.db, "externalService", second)
	mustInsert(t, f.db, "platformInstallation", pgdoc.M{"_id": "one", "serviceId": "west"})
	mustInsert(t, f.db, "platformInstallation", pgdoc.M{"_id": "two", "serviceId": "east"})
	if _, err := f.db.C("externalService").SetByID(ctx, "reg", pgdoc.M{"config.platformInstallationId": "one"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("project").PushToArray(ctx, pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": "reg2", "region": "az1"}); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryLocations(t *testing.T) {
	f := newRegFixture(t)
	// Tokens issued before the upgrade had no registry ID.
	id, _ := f.mint(sbxA, "pa", `{"name":"legacy"}`)
	if ok, err := f.db.C("registry_tokens").SetByID(t.Context(), id, nil, []string{"registryId"}); err != nil || !ok {
		t.Fatal("remove registry scope:", err)
	}
	f.addSecondRegistry(t)
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":["pa/app"]}` })})
	check := func(path string, status int, part string) string {
		t.Helper()
		code, body := f.do(sbxA, "GET", "/project/pa/"+path, "")
		if code != status || !strings.Contains(body, part) {
			t.Errorf("%s: %d %s", path, code, body)
		}
		return body
	}
	check("resource-types", 200, `"REGISTRY"`)
	check("registry?location=east", 200, "second.example.org")
	check("registry?location=west", 200, regHost)
	check("registry/repositories?location=east&serviceId=reg", 404, "")
	check("registry/repositories?location=east&serviceId=reg2", 200, `"app"`)
	check("registry/tags?location=unknown", 400, "location")
	code, body := f.do(sbxA, "POST", "/project/pa/registry/tokens?serviceId=reg2", `{"name":"east-only"}`)
	if code != 200 {
		t.Fatal(code, body)
	}
	if body := check("registry/tokens?location=west", 200, "legacy"); strings.Contains(body, "east-only") {
		t.Error("the other registry's token appears in the list")
	}
	var minted struct{ Data struct{ Token string } }
	if err := json.Unmarshal([]byte(body), &minted); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]int{regHost: http.StatusForbidden, "second.example.org": http.StatusOK} {
		if got, _, _, _ := f.pass("user", minted.Data.Token, host); got != want {
			t.Errorf("login for %s: %d, want %d", host, got, want)
		}
	}
	if body := check("registry/tokens?location=east", 200, "east-only"); !strings.Contains(body, "legacy") {
		t.Error("the project-wide token is missing from the second registry")
	}
	if body := check("registry/tokens?serviceId=reg", 200, "legacy"); strings.Contains(body, "east-only") {
		t.Error("the list ignored the registry picker")
	}
	check("registry/tokens?location=unknown", 400, "location")
	if _, err := f.db.C("externalService").SetByID(t.Context(), "reg2", pgdoc.M{"config.services": pgdoc.M{"registry": pgdoc.M{"r1": false}}}, nil); err != nil {
		t.Fatal(err)
	}
	check("registry/tokens?location=west", 200, "east-only") // Its own location has no page for it any more.
}

func TestRetainedRegistryTokenMenu(t *testing.T) {
	f := newRegFixture(t)
	id, _ := f.mint(sbxA, "pa", `{"name":"runner"}`)
	check := func(sub, projectID string, want bool) {
		t.Helper()
		code, body := f.do(sub, "GET", "/init/"+projectID, "")
		var init struct {
			Data struct {
				Menu struct{ RetainedRegistryTokens bool }
			}
		}
		if code != 200 || json.Unmarshal([]byte(body), &init) != nil || init.Data.Menu.RetainedRegistryTokens != want {
			t.Fatalf("%s: want retained tokens %v, got %d %s", projectID, want, code, body)
		}
	}
	check(sbxA, "pa", false)                 // The token is already visible at its registry.
	for _, on := range []bool{false, true} { // The Services tab leaves the provider PUBLIC.
		if _, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"config.services": pgdoc.M{"registry": pgdoc.M{"r1": on}}}, nil); err != nil {
			t.Fatal(err)
		}
		check(sbxA, "pa", !on)
	}
	if _, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"status": "DISABLED"}, nil); err != nil {
		t.Fatal(err)
	}
	check(sbxA, "pa", true)
	check(sbxB, "pb", false)
	if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []any{}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"status": externalservice.StatusPublic}, nil); err != nil {
		t.Fatal(err)
	}
	check(sbxA, "pa", true) // The site offers a registry, but the project is no longer attached.
	if code, body := f.do(sbxA, "DELETE", "/project/pa/registry/tokens/"+id, ""); code != 200 {
		t.Fatal(code, body)
	}
	check(sbxA, "pa", false) // The revocation marker is not a token.
}

// A token is shown once, stored as its hash, listed without it, bound to its project, and dead for the next pass once
// it is deleted.
func TestRegistryTokenRoutes(t *testing.T) {
	f := newRegFixture(t)
	const path = "/project/pa/registry/tokens"
	id, token := f.mint(sbxA, "pa", `{"name":"ci","push":true}`)
	if sum := sha256.Sum256([]byte(token)); id != hex.EncodeToString(sum[:]) {
		t.Fatalf("id %s is not the token's hash", id)
	}
	var row pgdoc.M
	if found, err := f.db.C("registry_tokens").Get(t.Context(), id, &row); err != nil || !found || strings.Contains(fmt.Sprint(row), token) {
		t.Fatalf("stored: %v %v %v", found, err, row)
	}
	f.mint(sbxB, "pb", `{"name":"other","push":false}`)
	build := f.buildLogin("pa", "fn-1", "att-1")
	code, body := f.do(sbxA, http.MethodGet, path, "")
	var list struct{ Data []pgdoc.M }
	if json.Unmarshal([]byte(body), &list) != nil || code != http.StatusOK || len(list.Data) != 1 || list.Data[0]["id"] != id || list.Data[0]["push"] != true ||
		strings.Contains(body, token) {
		t.Fatalf("the list holds the project's own tokens without builds and secrets: %d %s", code, body)
	}
	for _, c := range []struct {
		what, sub, method, path, body string
		want                          int
	}{
		{"another tenant lists", sbxB, http.MethodGet, path, "", http.StatusNotFound},
		{"another tenant makes one", sbxB, http.MethodPost, path, `{"name":"x"}`, http.StatusNotFound},
		{"another tenant's id", sbxB, http.MethodDelete, "/project/pb/registry/tokens/" + id, "", http.StatusNotFound},
		{"no name", sbxA, http.MethodPost, path, `{"push":true}`, http.StatusBadRequest},
		{"no body", sbxA, http.MethodPost, path, ``, http.StatusBadRequest},
		{"an end that is over", sbxA, http.MethodPost, path, `{"name":"x","expiresAt":"2020-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"a misspelt end", sbxA, http.MethodPost, path, `{"name":"x","expires_at":"2020-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"a name of 100 characters, 200 bytes", sbxB, http.MethodPost, "/project/pb/registry/tokens", `{"name":"` + strings.Repeat("é", 100) + `"}`, http.StatusOK},
		{"a name of 101 characters", sbxB, http.MethodPost, "/project/pb/registry/tokens", `{"name":"` + strings.Repeat("é", 101) + `"}`, http.StatusBadRequest},
		{"a build's login", sbxA, http.MethodDelete, path + "/" + hashOf(build), "", http.StatusNotFound},
		{"unknown id", sbxA, http.MethodDelete, path + "/" + strings.Repeat("0", 64), "", http.StatusNotFound},
	} {
		if code, body := f.do(c.sub, c.method, c.path, c.body); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.want)
		}
	}
	if code, _, msg, _ := f.pass("ci", token, regHost, scopeOf("pa/app", "pull,push")); code != http.StatusOK {
		t.Fatalf("a new token: %d %s", code, msg)
	}
	if code, _, msg, _ := f.pass("x", build, regHost); code != http.StatusOK {
		t.Fatalf("the build's login after a member tried to revoke it: %d %s", code, msg)
	}
	if code, body := f.do(sbxA, http.MethodDelete, path+"/"+id, ""); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, body)
	}
	code, _, msg, _ := f.pass("ci", token, regHost)
	f.want("a deleted token", code, http.StatusUnauthorized, msg, "revoked")

	// Without a registry there is nothing to make a token for. The site that has none is this case.
	if _, err := f.db.C("project").PullFromArray(t.Context(), pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": "reg"}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(sbxA, http.MethodPost, path, `{"name":"x"}`); code != http.StatusNotFound || !strings.Contains(body, "no container registry") {
		t.Fatalf("a token without a registry: %d %s", code, body)
	}
	if n, err := f.db.C("auditEvent").Count(t.Context(), pgdoc.M{"resourceMetadata.field": "registryToken", "projectId": "pa"}); err != nil || n != 2 {
		// The events are written in the background.
		time.Sleep(2 * time.Second)
		if n, err = f.db.C("auditEvent").Count(t.Context(), pgdoc.M{"resourceMetadata.field": "registryToken", "projectId": "pa"}); err != nil || n != 2 {
			t.Fatalf("%d audit events, want the token made and the token deleted (%v)", n, err)
		}
	}
}

// The token service: the login alone decides, for its own project, and a right that is gone is gone for the next pass.
func TestRegistryTokenService(t *testing.T) {
	f := newRegFixture(t)
	ctx := t.Context()
	set := func(table, id string, v pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(ctx, id, v, nil); err != nil || !ok {
			t.Fatalf("%s %s: %v %v", table, id, ok, err)
		}
	}
	pushID, push := f.mint(sbxA, "pa", `{"name":"ci","push":true}`)
	_, pull := f.mint(sbxA, "pa", `{"name":"ro","push":false}`)
	app := scopeOf("pa/app", "pull,push")

	code, _, msg, c := f.pass("any-name", push, regHost, app+" "+scopeOf("pb/app", "pull"))
	if code != http.StatusOK || len(c.Access) != 1 || c.Access[0].Name != "pa/app" || len(c.Access[0].Actions) != 2 || c.Audience != regHost ||
		!reflect.DeepEqual(c.Portal, registry.PortalClaim{Project: "pa", Kind: registry.KindUser, QuotaBytes: 3 << 30}) {
		t.Fatalf("two scopes in one: %d %s %+v", code, msg, c)
	}
	if code, _, msg, c = f.pass("x", push, regHost); code != http.StatusOK || len(c.Access) != 0 {
		t.Fatalf("docker login: %d %s %+v", code, msg, c)
	}
	refuse := func(what, user, password, service, scope string, want int, sentence string) {
		t.Helper()
		var scopes []string
		if scope != "" {
			scopes = []string{scope}
		}
		code, _, msg, _ := f.pass(user, password, service, scopes...)
		f.want(what, code, want, msg, sentence)
	}
	refuse("a pull token pushes", "x", pull, regHost, app, http.StatusForbidden, "may only pull")
	refuse("another project", "x", push, regHost, scopeOf("pb/app", "pull"), http.StatusForbidden, "no access to the repository")
	refuse("another registry", "x", push, "other.example.org", app, http.StatusBadRequest, "no registry")
	refuse("no registry named", "x", push, "", app, http.StatusBadRequest, "no registry")
	refuse("an unknown token", "x", "pcr_"+strings.Repeat("0", 40), regHost, app, http.StatusUnauthorized, "unknown")
	refuse("a token of another shape", "x", push+"0", regHost, app, http.StatusUnauthorized, "unknown")
	refuse("no login", "", "", regHost, app, http.StatusUnauthorized, "unknown")

	// An end that has come; and a pass never outlives its login.
	soonID, soon := f.mint(sbxA, "pa", `{"name":"soon","expiresAt":"`+time.Now().Add(2*time.Minute).UTC().Format(time.RFC3339)+`"}`)
	if code, _, msg, c = f.pass("x", soon, regHost); code != http.StatusOK || time.Until(time.Unix(c.Expires, 0)) > 2*time.Minute {
		t.Fatalf("a token near its end: %d %s %+v", code, msg, c)
	}
	set("registry_tokens", soonID, pgdoc.M{"expiresAt": time.Now().Add(-time.Second)})
	refuse("an expired token", "x", soon, regHost, "", http.StatusUnauthorized, "expired")

	// A build: one repository, one tag, gone with its attempt.
	for _, bad := range [][3]string{{"", "t", "a"}, {"pb/functions/x", "t", "a"}, {"pa/functions/x", "", "a"}, {"pa/functions/x", "t", ""}} {
		if _, err := f.h.IssueRegistryToken(ctx, "pa", bad[0], bad[1], time.Now().Add(time.Hour), bad[2]); err == nil {
			t.Errorf("a build login for repository %q, tag %q, attempt %q", bad[0], bad[1], bad[2])
		}
	}
	const fn = "fn-0123456789abcdef"
	repo := "pa/functions/" + fn
	refuse("a customer pushes below functions/", "x", push, regHost, scopeOf(repo, "pull,push"), http.StatusForbidden, "platform's builds")
	build := f.buildLogin("pa", fn, "att-1")
	code, _, msg, c = f.pass("x", build, regHost, scopeOf(repo, "pull,push"))
	if code != http.StatusOK || c.Portal.Kind != registry.KindBuild || c.Portal.Tag != "proxcloud-b-att-1" {
		t.Fatalf("a build: %d %s %+v", code, msg, c)
	}
	refuse("a build elsewhere", "x", build, regHost, app, http.StatusForbidden, "no access")

	// A function's instances: the password is derived, the record decides.
	mustInsert(t, f.db, "functions", pgdoc.M{"_id": fn, "projectId": "pa"})
	user := "fn." + fn
	secret := sandboxproxy.RegistryPassword(f.pullKey, user)
	if code, _, msg, c = f.pass(user, secret, regHost, scopeOf("pa/app", "pull")); code != http.StatusOK || c.Subject != user || c.Portal.Kind != registry.KindFunction {
		t.Fatalf("a function: %d %s %+v", code, msg, c)
	}
	refuse("a function pushes", user, secret, regHost, app, http.StatusForbidden, "may only pull")
	refuse("a function of another project", user, secret, regHost, scopeOf("pb/app", "pull"), http.StatusForbidden, "no access")
	refuse("a wrong password", user, sandboxproxy.RegistryPassword([]byte("another key"), user), regHost, "", http.StatusUnauthorized, "unknown")
	if _, err := f.db.C("functions").DeleteByID(ctx, fn); err != nil {
		t.Fatal(err)
	}
	refuse("a deleted function", user, secret, regHost, "", http.StatusUnauthorized, "unknown")

	// Provider and project states: pushes stop, pulls go on until the deletion begins.
	pullScope := scopeOf("pa/app", "pull")
	pulls := func(what string) {
		t.Helper()
		if code, _, msg, _ := f.pass("x", push, regHost, pullScope); code != http.StatusOK {
			t.Errorf("%s: a pull is refused: %d %s", what, code, msg)
		}
	}
	set("externalService", "reg", pgdoc.M{"status": externalservice.StatusDisabled})
	refuse("a disabled registry", "x", push, regHost, app, http.StatusForbidden, "disabled")
	pulls("a disabled registry")
	if code, body := f.do(sbxA, http.MethodPost, "/project/pa/registry/tokens", `{"name":"x"}`); code != http.StatusConflict || !strings.Contains(body, "disabled by the platform operator") {
		t.Errorf("a new token on a disabled registry: %d %s", code, body)
	}
	set("externalService", "reg", pgdoc.M{"status": externalservice.StatusPublic})
	for _, status := range []string{project.StatusDisabled, project.StatusScheduledForDeletion} {
		set("project", "pa", pgdoc.M{"status": status})
		refuse(status, "x", push, regHost, app, http.StatusForbidden, "suspended or being deleted")
		pulls(status)
		if code, body := f.do(sbxA, http.MethodPost, "/project/pa/registry/tokens", `{"name":"x"}`); code != http.StatusConflict {
			t.Errorf("%s: a new token: %d %s", status, code, body)
		}
	}
	set("project", "pa", pgdoc.M{"status": project.StatusDeleteInProgress})
	refuse("a project being torn down", "x", push, regHost, pullScope, http.StatusForbidden, "being deleted")
	refuse("a build in it", "x", build, regHost, "", http.StatusForbidden, "being deleted")
	set("project", "pa", pgdoc.M{"status": project.StatusEnabled})
	pulls("enabled again")

	// Two providers with one host: no guess which key the registry knows.
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "reg2", "name": "reg2", "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
		"config": pgdoc.M{"provider": "registry", "registry": pgdoc.M{"host": regHost}}})
	refuse("two providers with one host", "x", push, regHost, pullScope, http.StatusServiceUnavailable, "not available")
	if _, err := f.db.C("externalService").DeleteByID(ctx, "reg2"); err != nil {
		t.Fatal(err)
	}

	// The member who made it leaves the organization: the token stops, the build's does not hang on a member.
	if _, err := f.db.C("organization_members").DeleteMany(ctx, pgdoc.M{"organizationId": "oa", "sub": sbxA}); err != nil {
		t.Fatal(err)
	}
	refuse("the member left", "x", push, regHost, pullScope, http.StatusForbidden, "member who made this token")
	if code, _, msg, _ := f.pass("x", build, regHost, scopeOf(repo, "pull")); code != http.StatusOK {
		t.Errorf("a build after a member left: %d %s", code, msg)
	}
	if err := f.h.RevokeRegistryTokens(ctx, "pa", "att-1"); err != nil {
		t.Fatal(err)
	}
	refuse("a closed attempt", "x", build, regHost, "", http.StatusUnauthorized, "revoked")

	var row struct{ LastUsedAt *time.Time }
	for range 50 {
		if _, err := f.db.C("registry_tokens").Get(ctx, pushID, &row); err != nil {
			t.Fatal(err)
		}
		if row.LastUsedAt != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if row.LastUsedAt == nil {
		t.Error("the use of a token is not recorded")
	}

	// A project the registry was never attached to.
	mustInsert(t, f.db, "project", pgdoc.M{"_id": "pc", "name": "pc", "status": project.StatusEnabled, "memberships": []pgdoc.M{{"sub": sbxB, "role": project.RoleOwner}}})
	mustInsert(t, f.db, "registry_tokens", pgdoc.M{"_id": hashOf("pcr_" + strings.Repeat("c", 40)), "projectId": "pc", "kind": registry.KindCluster, "serviceId": "k8s", "refId": "pc-c-pc"})
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "c-pc", "serviceId": "k8s", "projectId": "pc", "type": cloud.TypeKubernetesCluster, "externalId": "pc-c-pc"})
	refuse("a project without the registry", "x", "pcr_"+strings.Repeat("c", 40), regHost, "", http.StatusForbidden, "no container registry")
}

// Only this fixture marks the registry as ready for templates.
func TestRegistryTemplateLogins(t *testing.T) {
	f := newRegFixture(t)
	ctx := t.Context()
	const user, repo, other = "sbx-pa", "t/pa/abcdef0123456789abcd", "t/pb/abcdef0123456789abcd"
	const parent, tag = "t/pa/00000000000000000000", "build-1"
	secret := sandboxproxy.RegistryPassword(f.pullKey, user)
	end := time.Now().Add(2 * time.Minute)
	set := func(table, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(ctx, id, fields, nil); !ok || err != nil {
			t.Fatalf("update %s %s: %v", table, id, err)
		}
	}
	check := func(name, password, repository, actions string, want int) *registry.Claims {
		t.Helper()
		code, _, msg, c := f.pass(name, password, regHost, scopeOf(repository, actions))
		if code != want {
			t.Fatalf("%s %s %s: %d %q, want %d", name, repository, actions, code, msg, want)
		}
		if c != nil && (c.Portal.Project != "pa" || len(c.Access) != 1 || c.Access[0].Name != repository || strings.Join(c.Access[0].Actions, ",") != actions) {
			t.Fatalf("wrong grant: %+v", c)
		}
		return c
	}
	_, member := f.mint(sbxA, "pa", `{"name":"ci","push":true}`)
	mustInsert(t, f.db, "platformInstallation", pgdoc.M{"_id": "site", "status": pgdoc.M{"providers": pgdoc.M{"registry": "reg", "sandbox": "sbx"}}})
	for _, id := range []string{"reg", "sbx"} {
		set("externalService", id, pgdoc.M{"config.platformInstallationId": "site"})
	}
	check(user, secret, repo, "pull", http.StatusForbidden)
	if _, err := f.h.IssueTemplateRegistryToken(ctx, "pa", "reg", repo, tag, end, "attempt"); err == nil {
		t.Fatal("issued a template login before the registry was ready")
	}
	set("externalService", "reg", pgdoc.M{"config.registry.templateSandboxId": "sbx"})
	if c := check(user, secret, repo, "pull", http.StatusOK); c.Subject != user || c.Portal.Kind != registry.KindSandbox {
		t.Fatalf("sandbox pass: %+v", c)
	}
	check(user, secret, repo, "pull,push", http.StatusForbidden)
	check(user, secret, other, "pull", http.StatusForbidden)
	check(user, secret, "pa/app", "pull", http.StatusForbidden)
	check("sbx-pb", secret, other, "pull", http.StatusUnauthorized)
	check(user, member, repo, "pull", http.StatusForbidden)
	// A sandbox login can only be derived, never loaded from a token row.
	stored := "pcr_" + strings.Repeat("a", 40)
	mustInsert(t, f.db, "registry_tokens", pgdoc.M{"_id": hashOf(stored), "projectId": "pa", "kind": registry.KindSandbox})
	check(user, stored, repo, "pull", http.StatusUnauthorized)
	if c := check(user, member, "pa/app", "pull,push", http.StatusOK); c.Portal.Kind != registry.KindUser {
		t.Fatal("the user name changed the kind of a stored token")
	}
	if _, err := f.h.IssueRegistryToken(ctx, "pa", repo, tag, end, "attempt"); err == nil {
		t.Fatal("an ordinary build got a template login")
	}
	for _, bad := range [][4]string{
		{"reg", other, tag, "attempt"}, {"reg", other, "", "attempt"}, {"reg", "pb/app", "", "attempt"},
		{"reg", repo + "/x", tag, "attempt"}, {"reg", "pa/app", tag, "attempt"}, {"reg", repo, "*", "attempt"},
		{"reg", repo, tag, ""}, {"", repo, tag, "attempt"}, {"reg", "", "", "attempt"},
	} {
		if _, err := f.h.IssueTemplateRegistryToken(ctx, "pa", bad[0], bad[1], bad[2], end, bad[3]); err == nil {
			t.Errorf("issued invalid attempt login: %v", bad)
		}
	}
	if _, err := f.h.IssueTemplateRegistryToken(ctx, "pa", "reg", repo, tag, time.Now().Add(-time.Minute), "attempt"); err == nil {
		t.Fatal("issued an expired login")
	}
	issue := func(repository, tag string) string {
		t.Helper()
		token, err := f.h.IssueTemplateRegistryToken(ctx, "pa", "reg", repository, tag, end, "attempt")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	dest, src, base := issue(repo, tag), issue("pa/app", ""), issue(parent, "")
	// An old installation can still name both rows. It must still own both.
	for _, id := range []string{"reg", "sbx"} {
		set("externalService", id, pgdoc.M{"config.platformReplaced": true})
		if _, err := f.h.IssueTemplateRegistryToken(ctx, "pa", "reg", repo, tag, end, "other"); err == nil {
			t.Errorf("issued a template login after handover of %s", id)
		}
		check(user, dest, repo, "pull", http.StatusForbidden)
		check(user, member, "pa/app", "pull", http.StatusOK)
		set("externalService", id, pgdoc.M{"config.platformReplaced": nil})
	}
	for token, name := range map[string]string{dest: repo, src: "pa/app", base: parent} {
		c := check(user, token, name, "pull", http.StatusOK)
		if c.Portal.Kind != registry.KindBuild || c.Expires != end.Unix() || (token == dest && c.Portal.Tag != tag) || (token != dest && c.Portal.Tag != "") {
			t.Errorf("attempt pass: %+v", c)
		}
		if token == dest {
			if c := check(user, token, name, "pull,push", http.StatusOK); c.Portal.Tag != tag {
				t.Errorf("destination pass: %+v", c)
			}
		} else {
			check(user, token, name, "pull,push", http.StatusForbidden)
		}
		check(user, token, other, "pull", http.StatusForbidden)
		check(user, token, "t/pa/11111111111111111111", "pull", http.StatusForbidden)
	}
	set("registry_tokens", hashOf(dest), pgdoc.M{"tag": ""})
	check(user, dest, repo, "pull", http.StatusUnauthorized)
	set("registry_tokens", hashOf(dest), pgdoc.M{"tag": tag})
	set("project", "pa", pgdoc.M{"status": project.StatusDisabled})
	check(user, secret, repo, "pull", http.StatusOK)
	check(user, dest, repo, "pull", http.StatusOK)
	check(user, dest, repo, "push", http.StatusForbidden)
	set("platformInstallation", "site", pgdoc.M{"status.providers.sandbox": "elsewhere"})
	check(user, secret, repo, "pull", http.StatusForbidden)
	check(user, src, "pa/app", "pull", http.StatusForbidden)
	set("platformInstallation", "site", pgdoc.M{"status.providers.sandbox": "sbx", "status.providers.registry": "elsewhere"})
	check(user, dest, repo, "pull", http.StatusForbidden)
	set("platformInstallation", "site", pgdoc.M{"status.providers.registry": "reg"})
	set("externalService", "sbx", pgdoc.M{"config.platformInstallationId": "elsewhere"})
	check(user, secret, repo, "pull", http.StatusForbidden)
	set("externalService", "sbx", pgdoc.M{"config.platformInstallationId": "site"})
	set("registry_tokens", hashOf(dest), pgdoc.M{"expiresAt": time.Now().Add(-time.Second)})
	check(user, dest, repo, "pull", http.StatusUnauthorized)
	if err := f.h.RevokeRegistryTokens(ctx, "pa", "attempt"); err != nil {
		t.Fatal(err)
	}
	check(user, src, "pa/app", "pull", http.StatusUnauthorized)
	check(user, base, parent, "pull", http.StatusUnauthorized)
	if _, err := f.db.C("project").PullFromArray(ctx, pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": "sbx"}); err != nil {
		t.Fatal(err)
	}
	check(user, secret, repo, "pull", http.StatusForbidden)
	check(user, member, "pa/app", "pull", http.StatusOK)
}

// Tokens need the right to API credentials, to make one and for every pass: a role without it and a member taken out of
// the project are each refused, and only the project's members get that far.
func TestRegistryTokenRights(t *testing.T) {
	f := newRegFixture(t)
	const d, path = "sub-d", "/project/pa/registry/tokens"
	mustInsert(t, f.db, "users", pgdoc.M{"sub": d, "email": "d@example.org"})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"_id": "md", "organizationId": "oa", "sub": d, "roles": []string{"MEMBER"}})
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "oa", "name": "VIEWER", "permissions": []string{"project:cloud_resource:read"}})
	set := func(table, id string, v pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(t.Context(), id, v, nil); err != nil || !ok {
			t.Fatalf("%s %s: %v %v", table, id, ok, err)
		}
	}
	owner := pgdoc.M{"sub": sbxA, "role": project.RoleOwner}
	set("project", "pa", pgdoc.M{"memberships": []pgdoc.M{owner, {"sub": d, "role": "MEMBER"}}})
	id, token := f.mint(d, "pa", `{"name":"d"}`)
	check := func(what string, routes, service int) {
		t.Helper()
		for _, c := range [][3]string{{http.MethodGet, path}, {http.MethodPost, path, `{"name":"x"}`}, {http.MethodDelete, path + "/" + id}} {
			if c[0] == http.MethodDelete && routes == http.StatusOK {
				continue // the token is still needed
			}
			if code, body := f.do(d, c[0], c[1], c[2]); code != routes {
				t.Errorf("%s: %s %d %s, want %d", what, c[0], code, body, routes)
			}
		}
		if code, _, msg, _ := f.pass("x", token, regHost, scopeOf("pa/app", "pull")); code != service {
			t.Errorf("%s: the pass is %d %q, want %d", what, code, msg, service)
		}
	}
	check("a member", http.StatusOK, http.StatusOK)
	set("organization_members", "md", pgdoc.M{"roles": []string{"VIEWER"}})
	check("a role that only reads", http.StatusForbidden, http.StatusForbidden)
	set("externalService", "reg", pgdoc.M{"status": "DISABLED"})
	if code, body := f.do(d, "GET", "/init/pa", ""); code != 200 || strings.Contains(body, "retainedRegistryTokens") {
		t.Fatalf("the read-only role must not see token ownership: %d %s", code, body)
	}
	set("organization_members", "md", pgdoc.M{"roles": []string{"MEMBER"}})
	if code, body := f.do(d, "GET", "/init/pa", ""); code != 200 || !strings.Contains(body, "retainedRegistryTokens") {
		t.Fatalf("a member must see that tokens are left: %d %s", code, body)
	}
	// Whichever look at the membership fails, the last one for this entry too, no answer comes out of it.
	for fault, n := faultReads(t, f.db), 1; ; n++ {
		var code int
		var body string
		if !fault.during("organization_members", n, func() { code, body = f.do(d, "GET", "/init/pa", "") }) {
			if n < 7 {
				t.Errorf("only %d reads of the membership: the check for the retained tokens is not among them", n-1)
			}
			break
		}
		if code != http.StatusServiceUnavailable {
			t.Errorf("read %d of the membership failed: %d %s, want 503", n, code, body)
		}
	}
	set("externalService", "reg", pgdoc.M{"status": externalservice.StatusPublic})
	check("the role is back", http.StatusOK, http.StatusOK)
	set("project", "pa", pgdoc.M{"memberships": []pgdoc.M{owner}})
	check("out of the project, still in the organization", http.StatusNotFound, http.StatusForbidden)
}

// An organization that requires SSO ends the registry tokens of its people as it ends their API tokens. Nobody else's end with them, and what
// belongs to a cluster or a function goes on: else its enforcement would stop running workloads.
func TestRegistryTokensUnderRequiredSSO(t *testing.T) {
	f := newRegFixture(t)
	e := newSSOEnvOn(t, f.db)
	f.h.SetTokenGuard(e.svc.GuardToken)
	ctx := t.Context()
	const staff, guest, fn = "sub-staff", "sub-guest", "fn-0123456789abcdef"
	members := []pgdoc.M{{"sub": sbxA, "role": project.RoleOwner}}
	for sub, email := range map[string]string{staff: "s@acme.test", guest: "g@plain.test"} {
		mustInsert(t, f.db, "users", pgdoc.M{"sub": sub, "email": email})
		mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": sub, "roles": []string{"MEMBER"}})
		members = append(members, pgdoc.M{"sub": sub, "role": "MEMBER"})
	}
	if _, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"memberships": members}, nil); err != nil {
		t.Fatal(err)
	}
	for sub, email := range map[string]string{sbxA: "boss@acme.test", sbxB: "b@plain.test"} {
		if _, err := f.db.C("users").SetFields(ctx, pgdoc.M{"sub": sub}, pgdoc.M{"email": email}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// The logins of nobody: a cluster of pa, a build of it, and a function.
	cluster := "pcr_" + strings.Repeat("c", 40)
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "k", "projectId": "pa", "type": cloud.TypeKubernetesCluster, "serviceId": "k8s", "externalId": "pa-c"})
	mustInsert(t, f.db, "registry_tokens", pgdoc.M{"_id": hashOf(cluster), "projectId": "pa", "kind": registry.KindCluster, "serviceId": "k8s", "refId": "pa-c"})
	mustInsert(t, f.db, "functions", pgdoc.M{"_id": fn, "projectId": "pa"})
	build := f.buildLogin("pa", fn, "att-1")
	_, boss := f.mint(sbxA, "pa", `{"name":"boss"}`)
	_, guests := f.mint(guest, "pa", `{"name":"guest"}`)
	_, other := f.mint(sbxB, "pb", `{"name":"other"}`)
	_, token := f.mint(staff, "pa", `{"name":"staff"}`)

	check := func(what, password string, code int, sentence string) {
		t.Helper()
		got, _, msg, _ := f.pass("x", password, regHost, "")
		f.want(what+", the member's token", got, code, msg, sentence)
		for who, login := range map[string][2]string{"a break-glass owner": {"x", boss}, "a member with an outside address": {"x", guests}, "another organization": {"x", other},
			"a cluster": {"x", cluster}, "a build": {"x", build}, "a function": {"fn." + fn, sandboxproxy.RegistryPassword(f.pullKey, "fn."+fn)}} {
			if code, _, msg, _ := f.pass(login[0], login[1], regHost, ""); code != http.StatusOK {
				t.Errorf("%s, %s: %d %s", what, who, code, msg)
			}
		}
	}
	e.verified(t, "oa", "acme.test")
	e.configure(t, "oa", nil)
	check("SSO is on and not required", token, http.StatusOK, "")

	require := func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{sbxA} }
	e.configure(t, "oa", require)
	check("SSO is required", token, http.StatusUnauthorized, "unknown, revoked or expired")
	// Signed in through the provider he can make another one, as with API tokens. It opens nothing.
	_, again := f.mint(staff, "pa", `{"name":"again"}`)
	check("a token made after it", again, http.StatusForbidden, "sso_required")

	if err := e.svc.OperatorSetDisabled(ctx, "op", "oa", true); err != nil {
		t.Fatal(err)
	}
	check("the operator lifted it", again, http.StatusOK, "")
	if err := e.svc.OperatorSetDisabled(ctx, "op", "oa", false); err != nil {
		t.Fatal(err)
	}
	e.svc.OnMemberRemoved(ctx, "oa", staff)
	check("he is taken out of the organization", again, http.StatusUnauthorized, "unknown, revoked or expired")

	// Rules that cannot be read say nothing about the token.
	f.h.SetTokenGuard(func(context.Context, string) string { return sso.RefusedUnavailable })
	if code, _, msg, _ := f.pass("x", guests, regHost, ""); code != http.StatusServiceUnavailable {
		t.Errorf("the rules cannot be read: %d %s", code, msg)
	}
}

// A project suspended or deleted after the request has read it gets no token: the insert reads it again under its lock.
func TestRegistryTokenOfAProjectThatChanges(t *testing.T) {
	f := newRegFixture(t)
	ctx := t.Context()
	for _, how := range []string{"route", "build"} {
		for _, c := range []struct {
			sql, sentence string
			want          int
		}{
			{`UPDATE project SET doc = doc || '{"status":"DISABLED"}' WHERE id='pa'`, "suspended", http.StatusConflict},
			{`UPDATE project SET doc = doc || '{"status":"DELETE_IN_PROGRESS"}' WHERE id='pa'`, "being deleted", http.StatusConflict},
			{`DELETE FROM project WHERE id='pa'`, "The project with id pa was not found", http.StatusNotFound},
		} {
			var saved pgdoc.M
			if found, err := f.db.C("project").Get(ctx, "pa", &saved); err != nil || !found {
				t.Fatal(found, err)
			}
			type answer struct {
				code int
				msg  string
			}
			got := make(chan answer, 1)
			if err := f.db.WithTx(ctx, func(tc context.Context) error {
				var p pgdoc.M
				if _, err := f.db.C("project").GetForUpdate(tc, "pa", &p); err != nil {
					return err
				}
				go func() {
					if how == "route" {
						code, body := f.do(sbxA, http.MethodPost, "/project/pa/registry/tokens", `{"name":"late"}`)
						got <- answer{code, body}
						return
					}
					_, err := f.h.IssueRegistryToken(ctx, "pa", "pa/functions/fn-1", "t", time.Now().Add(time.Hour), "att")
					var he *httpx.HTTPError
					if errors.As(err, &he) {
						got <- answer{he.Status, he.Msg}
						return
					}
					got <- answer{0, fmt.Sprint(err)}
				}()
				waitBlocked(t, f.db, "transactionid") // past its first read of the project, which was ENABLED
				tx, err := f.db.Tx(tc)
				if err != nil {
					return err
				}
				_, err = tx.Exec(tc, c.sql)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			a := <-got
			f.want(how+", "+c.sql, a.code, c.want, a.msg, c.sentence)
			if n, err := f.db.C("registry_tokens").Count(ctx, pgdoc.M{"projectId": "pa"}); err != nil || n != 0 {
				t.Fatalf("%s, %s: %d tokens (%v)", how, c.sql, n, err)
			}
			if err := f.db.C("project").Upsert(ctx, "pa", saved); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.mint(sbxA, "pa", `{"name":"the control"}`)
}

// The five minutes of a pass count from the read of the login, and a login that ends while the rest is read gets none.
func TestRegistryPassWhenReadsAreSlow(t *testing.T) {
	f := newRegFixture(t)
	slow := func(token string, hold time.Duration) (code int, msg string, c *registry.Claims, loginRead time.Time) {
		t.Helper()
		done := make(chan struct{})
		if err := f.db.WithTx(t.Context(), func(tc context.Context) error {
			tx, err := f.db.Tx(tc)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(tc, `LOCK TABLE project IN ACCESS EXCLUSIVE MODE`); err != nil {
				return err
			}
			go func() {
				defer close(done)
				code, _, msg, c = f.pass("x", token, regHost)
			}()
			waitBlocked(t, f.db, "relation") // the login is read, its project is not
			loginRead = time.Now()
			time.Sleep(hold)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		<-done
		return code, msg, c, loginRead
	}
	_, token := f.mint(sbxA, "pa", `{"name":"no end"}`)
	code, msg, c, read := slow(token, 2*time.Second)
	if code != http.StatusOK || c.Expires > read.Add(registry.PassLifetime).Unix() {
		t.Fatalf("the pass ends more than %s after the login was read at %s: %d %s %+v", registry.PassLifetime, read, code, msg, c)
	}
	_, token = f.mint(sbxA, "pa", `{"name":"ends","expiresAt":"`+time.Now().Add(3*time.Second).UTC().Format(time.RFC3339Nano)+`"}`)
	code, msg, _, _ = slow(token, 4*time.Second)
	f.want("a login that ended meanwhile", code, http.StatusUnauthorized, msg, "expired")
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// A project opened for the first time is attached to the registry with the other providers.
func TestNewProjectGetsTheRegistry(t *testing.T) {
	f := newRegFixture(t)
	mustInsert(t, f.db, "project", pgdoc.M{"_id": "pn", "name": "pn", "organizationId": "oa", "status": project.StatusEnabled,
		"memberships": []pgdoc.M{{"sub": sbxA, "role": project.RoleOwner}}})
	p, err := f.projs.FindByID(t.Context(), "pn")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.EnableAndBootstrap(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if p, err = f.projs.FindByID(t.Context(), "pn"); err != nil || p.ServiceProvider("reg") != "registry" || p.ServiceIDs()[0] != "sbx" {
		t.Fatalf("services %v (%v)", p.Services, err)
	}
	// The console shows the registry's entry by the menu of /init.
	if code, body := f.do(sbxA, http.MethodGet, "/init/pn", ""); code != http.StatusOK || !strings.Contains(body, `"registry":{`) {
		t.Fatalf("the menu has no registry: %d %s", code, body)
	}

	// The same on a site whose only provider is the registry.
	if _, err := f.db.C("externalService").DeleteByID(t.Context(), "sbx"); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "project", pgdoc.M{"_id": "po", "name": "po", "organizationId": "oa", "status": project.StatusEnabled,
		"memberships": []pgdoc.M{{"sub": sbxA, "role": project.RoleOwner}}})
	if p, err = f.projs.FindByID(t.Context(), "po"); err != nil {
		t.Fatal(err)
	}
	if err := f.h.EnableAndBootstrap(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if p, err = f.projs.FindByID(t.Context(), "po"); err != nil || p.ServiceProvider("reg") != "registry" {
		t.Fatalf("the registry alone: services %v (%v)", p.Services, err)
	}
}

// zotImage is the registry the passes are made for.
const zotImage = "ghcr.io/project-zot/zot-minimal-linux-amd64:v2.1.24@sha256:d471b023e81a1654d0c8bc85034d6424a50186af06aeb4f3ea75b69cb75d6568"

// pullTime is how long one try of pullImage may take.
var pullTime = 3 * time.Minute

// pullImage pulls an image that is not there by itself, with more than one try: testcontainers waits two minutes for it and
// then finds no image.
func pullImage(t *testing.T, image string) {
	t.Helper()
	if exec.CommandContext(t.Context(), "docker", "image", "inspect", image).Run() == nil {
		return
	}
	for try := 1; ; try++ {
		ctx, cancel := context.WithTimeout(t.Context(), pullTime)
		out, err := exec.CommandContext(ctx, "docker", "pull", "-q", image).CombinedOutput()
		cancel()
		if err == nil {
			return
		}
		if try == 3 {
			t.Fatalf("docker pull %s: %v\n%s", image, err, out)
		}
	}
}

// budgetAfterPull has the image there and only then starts the time that the test has: a slow pull takes none of it.
func budgetAfterPull(t *testing.T, image string, budget time.Duration) context.Context {
	t.Helper()
	pullImage(t, image)
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	t.Cleanup(cancel)
	return ctx
}

// With a stand-in for docker: two pulls that hang are ended and tried again, and the test still has its whole time after
// them. An image that is there is not asked for at the registry.
func TestPullTakesNoneOfTheTestsTime(t *testing.T) {
	old := pullTime
	pullTime = 2 * time.Second
	t.Cleanup(func() { pullTime = old })
	for _, c := range []struct {
		name  string
		there string // what `docker image inspect` ends with
		calls string
		least time.Duration // that the pulls take
	}{
		{"two pulls that hang", "1", "image pull pull pull", 2 * pullTime},
		{"an image that is there", "0", "image", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\nprintf '%s ' \"$1\" >> " + dir + "/calls\n[ \"$1\" = pull ] || exit " + c.there +
				"\n[ \"$(grep -o pull " + dir + "/calls | wc -l)\" -ge 3 ] || exec sleep 60\n"
			if err := os.WriteFile(dir+"/docker", []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			start := time.Now()
			ctx := budgetAfterPull(t, "registry.example/image:1", time.Minute)
			calls, _ := os.ReadFile(dir + "/calls")
			if got := strings.TrimSpace(string(calls)); got != c.calls || time.Since(start) < c.least {
				t.Fatalf("docker was called with %q in %s, want %q", got, time.Since(start), c.calls)
			}
			if end, _ := ctx.Deadline(); ctx.Err() != nil || end.Sub(start) < time.Minute+c.least {
				t.Fatalf("%s of the test's minute are left after the pulls (%v)", time.Until(end), ctx.Err())
			}
		})
	}
}

// startZot runs the real registry, which takes the passes of the fixture's registry provider, and answers its address.
func (f *regFixture) startZot(ctx context.Context, storage string) (base string) {
	t := f.t
	t.Helper()
	pullImage(t, zotImage)
	der, err := x509.MarshalPKIXPublicKey(f.pub)
	if err != nil {
		t.Fatal(err)
	}
	var cleanup string
	var bind func(*container.HostConfig)
	var user string
	if storage != "" {
		// The chart's cleanup policy, with seconds in place of hours and days.
		cleanup = `,"commit":true,"gc":true,"gcDelay":"3s","gcInterval":"2s","gcMaxSchedulerDelay":"1s",
			"retention":{"delay":"6s","policies":[{"repositories":["**"],"deleteUntagged":true}]}`
		bind = func(hc *container.HostConfig) { hc.Binds = []string{storage + ":/tmp/registry"} }
		user = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	}
	config := `{"distSpecVersion":"1.1.1","storage":{"rootDirectory":"/tmp/registry","dedupe":false` + cleanup + `},"log":{"level":"info"},
		"http":{"address":"0.0.0.0","port":"5000","compat":["docker2s2"],"auth":{"bearer":{"realm":"https://` + regHost + `/token","service":"` + regHost + `",
		"cert":"/etc/zot/pass.pub","issuer":"` + registry.Issuer + `"}}}}`
	zot, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: zotImage, ExposedPorts: []string{"5000/tcp"}, User: user, HostConfigModifier: bind,
		Files: []testcontainers.ContainerFile{
			{Reader: strings.NewReader(config), ContainerFilePath: "/etc/zot/config.json", FileMode: 0o644},
			{Reader: bytes.NewReader(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), ContainerFilePath: "/etc/zot/pass.pub", FileMode: 0o644},
		},
		WaitingFor: wait.ForHTTP("/livez").WithPort("5000/tcp").WithStartupTimeout(90 * time.Second),
	}})
	if zot != nil {
		t.Cleanup(func() { _ = zot.Terminate(context.Background()) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if base, err = zot.PortEndpoint(ctx, "5000/tcp", "http"); err != nil {
		t.Fatal(err)
	}
	return base
}

// The real registry, with nothing in front of it, takes the portal's passes for what they grant and refuses the rest.
func TestRegistryPassesOnZot(t *testing.T) {
	f := newRegFixture(t)
	base := f.startZot(t.Context(), "")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	send := func(pass, method, path, contentType string, body []byte) (int, http.Header, string) {
		t.Helper()
		target := path
		if !strings.HasPrefix(path, "http") {
			target = base + path
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if pass != "" {
			req.Header.Set("Authorization", "Bearer "+pass)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header, string(out)
	}
	pass := func(token string, scopes ...string) string {
		t.Helper()
		code, pass, msg, _ := f.pass("x", token, regHost, scopes...)
		if code != http.StatusOK {
			t.Fatalf("pass for %v: %d %s", scopes, code, msg)
		}
		return pass
	}
	want := func(what string, got, want int, body string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: %d %s, want %d", what, got, body, want)
		}
	}

	_, tokenA := f.mint(sbxA, "pa", `{"name":"a","push":true}`)
	_, readA := f.mint(sbxA, "pa", `{"name":"a-ro"}`)
	_, tokenB := f.mint(sbxB, "pb", `{"name":"b","push":true}`)

	code, header, body := send("", http.MethodGet, "/v2/", "", nil)
	want("no pass", code, http.StatusUnauthorized, body)
	if ch := header.Get("WWW-Authenticate"); !strings.Contains(ch, `service="`+regHost+`"`) {
		t.Errorf("challenge %q", ch)
	}
	code, _, body = send(pass(tokenA), http.MethodGet, "/v2/", "", nil)
	want("docker login", code, http.StatusOK, body)

	blob := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	digest := "sha256:" + hashOf(string(blob))
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, digest, len(blob)))
	const manifestType = "application/vnd.oci.image.manifest.v1+json"
	upload := func(pass, repo string) (int, string) {
		t.Helper()
		code, header, body := send(pass, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", "", nil)
		if code != http.StatusAccepted {
			return code, body
		}
		code, _, body = send(pass, http.MethodPut, header.Get("Location")+"?digest="+url.QueryEscape(digest), "application/octet-stream", blob)
		return code, body
	}
	writeA := pass(tokenA, scopeOf("pa/app", "pull,push"))
	code, body = upload(writeA, "pa/app")
	want("push a layer", code, http.StatusCreated, body)
	code, _, body = send(writeA, http.MethodPut, "/v2/pa/app/manifests/v1", manifestType, manifest)
	want("push the manifest", code, http.StatusCreated, body)

	pullA := pass(readA, scopeOf("pa/app", "pull"))
	code, _, body = send(pullA, http.MethodGet, "/v2/pa/app/manifests/v1", "", nil)
	want("pull", code, http.StatusOK, body)
	code, body = upload(pullA, "pa/app")
	want("push with a pull pass", code, http.StatusUnauthorized, body)
	code, _, body = send(writeA, http.MethodDelete, "/v2/pa/app/manifests/v1", "", nil)
	want("delete", code, http.StatusUnauthorized, body)
	writeB := pass(tokenB, scopeOf("pb/app", "pull,push"))
	code, _, body = send(writeB, http.MethodGet, "/v2/pa/app/manifests/v1", "", nil)
	want("B reads A", code, http.StatusUnauthorized, body)
	code, body = upload(writeB, "pb/app")
	want("the control: B in its own project", code, http.StatusCreated, body)

	// The same key and rights: only the times and the registry's name differ.
	signed := func(host string, now time.Time) string {
		t.Helper()
		pass, _, err := registry.Sign(f.key, registry.Claims{Audience: host, Access: []registry.Access{{Type: "repository", Name: "pa/app", Actions: []string{"pull"}}}}, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return pass
	}
	for _, c := range []struct {
		what, host string
		now        time.Time
		want       int
	}{
		{"now", regHost, time.Now(), http.StatusOK},
		{"the portal's clock is 30 s ahead", regHost, time.Now().Add(30 * time.Second), http.StatusOK},
		{"a pass that is over", regHost, time.Now().Add(-registry.PassLifetime - time.Second), http.StatusUnauthorized},
		{"a pass for another registry", "other.example.org", time.Now(), http.StatusUnauthorized},
	} {
		code, _, body := send(signed(c.host, c.now), http.MethodGet, "/v2/pa/app/manifests/v1", "", nil)
		want(c.what, code, c.want, body)
	}
}
