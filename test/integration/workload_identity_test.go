//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// podCluster is a customer's cluster: it signs the tokens of its pods and reviews tokens as a real API server does.
type podCluster struct {
	key        *rsa.PrivateKey
	kubeconfig string

	mu      sync.Mutex
	reviews int
	down    bool
	hook    func() // runs inside a review
	status  map[string]any
}

func newPodCluster(t *testing.T) *podCluster {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := &podCluster{key: key}
	srv := httptest.NewTLSServer(http.HandlerFunc(c.review))
	t.Cleanup(srv.Close)
	c.kubeconfig, err = kamajik8s.BuildKubeconfig("tenant", srv.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), "admin")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *podCluster) review(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.reviews++
	down, hook, status := c.down, c.hook, c.status
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	if down || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var in struct {
		Spec struct {
			Token     string
			Audiences []string
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if status == nil {
		status = map[string]any{"authenticated": false, "error": "invalid bearer token " + in.Spec.Token}
		var claims jwt.Claims
		if tok, err := jwt.ParseSigned(in.Spec.Token, []jose.SignatureAlgorithm{jose.RS256}); err == nil && tok.Claims(c.key.Public(), &claims) == nil && claims.Expiry.Time().After(time.Now()) {
			shared := slices.DeleteFunc(slices.Clone(in.Spec.Audiences), func(a string) bool { return !claims.Audience.Contains(a) })
			if len(shared) > 0 {
				status = map[string]any{"authenticated": true, "audiences": shared, "user": map[string]any{"username": claims.Subject, "uid": "u"}}
			}
		}
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status})
}

func (c *podCluster) set(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

func (c *podCluster) count() int { c.mu.Lock(); defer c.mu.Unlock(); return c.reviews }

// podClusterKube is the management cluster: it holds the kubeconfig of each cluster in the namespace of its project.
type podClusterKube struct {
	kamaji.K8sAPI
	kubeconfigs map[string]string // namespace/control plane
}

func (k podClusterKube) GetTenantControlPlane(_ context.Context, ns, name string) (map[string]any, error) {
	if k.kubeconfigs[ns+"/"+name] == "" {
		return nil, errors.New("another control plane")
	}
	return map[string]any{"metadata": map[string]any{"name": name},
		"status": map[string]any{"kubeconfig": map[string]any{"admin": map[string]any{"secretName": name + "-admin-kubeconfig"}}}}, nil
}

func (k podClusterKube) GetSecretData(_ context.Context, ns, name string) (map[string][]byte, error) {
	return map[string][]byte{"admin.conf": []byte(k.kubeconfigs[ns+"/"+strings.TrimSuffix(name, "-admin-kubeconfig")])}, nil
}

type workloadFixture struct {
	*authzFixture
	api             http.Handler // behind the authenticator, as the API serves it
	log             *bytes.Buffer
	src, dst        string
	p, other        *project.Project
	one, two, third *podCluster // two clusters of p, one of other
	requests        int
}

type podRule struct{ ID, Audience, TokenURL, ClusterName, LastRefusal, LastUsedAt string }

func newWorkloadFixture(t *testing.T) *workloadFixture {
	t.Helper()
	f := &workloadFixture{authzFixture: newAuthzFixture(t), log: &bytes.Buffer{}, one: newPodCluster(t), two: newPodCluster(t), third: newPodCluster(t)}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f.log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	f.projH.SetProjectTokens(f.db.C("access_tokens"), 365)
	f.projH.SetDownloads(nil, "https://api.example.invalid/")
	f.switchOn(true)
	f.src = f.org("source", map[string]string{"owner": rbac.RoleOwner, "limited": "LIMITED", "member": rbac.RoleMember})
	f.dst = f.org("target", map[string]string{"owner": rbac.RoleOwner})
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: f.src, Name: "LIMITED", Permissions: []string{"iam:manage", rbac.ProjectCloudResourceRead}}); err != nil {
		t.Fatal(err)
	}
	var err error
	if f.p, err = f.projSvc.CreateProject(t.Context(), "owner", "build", f.src, nil); err != nil {
		t.Fatal(err)
	}
	if f.other, err = f.projSvc.CreateProject(t.Context(), "owner", "other", f.src, nil); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "externalService", &externalservice.ExternalService{ID: "k8s", Type: externalservice.TypeCloud,
		Status: externalservice.StatusPublic, Config: pgdoc.M{"provider": "kamaji"}})
	kube := podClusterKube{kubeconfigs: map[string]string{}}
	for _, c := range []struct {
		id, project string
		cluster     *podCluster
	}{{"row-1", f.p.ID, f.one}, {"row-2", f.p.ID, f.two}, {"row-3", f.other.ID, f.third}} {
		mustInsert(t, f.db, "cloudResource", &cloud.CloudResource{ID: c.id, ProjectID: c.project, ServiceID: "k8s", ExternalID: "pc-" + c.id,
			Type: cloud.TypeKubernetesCluster, Data: map[string]any{"cluster": map[string]any{"name": "shop " + c.id}}})
		kube.kubeconfigs[kamaji.NamespaceFor(c.project)+"/"+kamaji.ControlPlaneName("pc-"+c.id)] = c.cluster.kubeconfig
	}
	mustInsert(t, f.db, "cloudResource", &cloud.CloudResource{ID: "vm", ProjectID: f.p.ID, ServiceID: "k8s", ExternalID: "vm", Type: cloud.TypeServer})
	f.projH.SetKamaji(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		return kamaji.NewWithAPI(kube, es.KamajiConfig(), es.ID), nil
	})
	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(f.projH.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	r.Mount("/api/v1", f.router)
	f.api = r
	return f
}

func (f *workloadFixture) switchOn(on bool) {
	f.t.Helper()
	if err := f.db.C("platformConfiguration").Upsert(f.t.Context(), "cfg", pgdoc.M{"defaultConfiguration": true, "access": pgdoc.M{"workloadIdentity": on}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *workloadFixture) path(account string) string {
	return "/project/" + f.p.ID + "/service-accounts/" + account
}

func (f *workloadFixture) account(level string) string {
	f.t.Helper()
	code, body := f.do("owner", "POST", "/project/"+f.p.ID+"/service-accounts", `{"name":"deploy","level":"`+level+`"}`)
	var out struct{ Data struct{ ID string } }
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Data.ID == "" {
		f.t.Fatalf("account: %d %s", code, body)
	}
	return out.Data.ID
}

func podRuleBody(cluster, namespace, account string) string {
	return fmt.Sprintf(`{"kind":"kubernetes","clusterId":%q,"namespace":%q,"account":%q}`, cluster, namespace, account)
}

func (f *workloadFixture) rule(account string) podRule {
	f.t.Helper()
	code, body := f.do("owner", "POST", f.path(account)+"/workloads", podRuleBody("row-1", "shop", "web"))
	var out struct{ Data podRule }
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Data.Audience != "proxcloud-"+out.Data.ID ||
		out.Data.TokenURL != "https://api.example.invalid/api/v1/iam/token" || out.Data.ClusterName != "shop row-1" {
		f.t.Fatalf("rule: %d %s", code, body)
	}
	return out.Data
}

func (f *workloadFixture) rules(account string) []podRule {
	f.t.Helper()
	code, body := f.do("owner", "GET", f.path(account)+"/workloads", "")
	var out struct{ Data []podRule }
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
		f.t.Fatalf("rules: %d %s", code, body)
	}
	return out.Data
}

// podToken is what the kubelet mounts in the pod web-1, except for what change alters.
func podToken(t *testing.T, key *rsa.PrivateKey, audience string, change pgdoc.M) string {
	t.Helper()
	now := time.Now()
	claims := pgdoc.M{"iss": "https://kubernetes.default.svc.cluster.local", "sub": "system:serviceaccount:shop:web", "aud": []string{audience},
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
		"kubernetes.io": pgdoc.M{"namespace": "shop", "serviceaccount": pgdoc.M{"name": "web", "uid": "u"}, "pod": pgdoc.M{"name": "web-1", "uid": "pod"}}}
	maps.Copy(claims, change)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func exchangeForm(audience, token string) url.Values {
	return url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {token},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"}, "audience": {audience}}
}

// post sends a form from an address of its own, so that the limit of one address never counts.
func (f *workloadFixture) post(form url.Values) (int, string) {
	f.t.Helper()
	f.requests++
	return f.postFrom(fmt.Sprintf("198.51.100.%d:1", f.requests), form)
}

func (f *workloadFixture) postFrom(address string, form url.Values) (int, string) {
	req := httptest.NewRequest("POST", "/api/v1/iam/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = address
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, req)
	if w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		f.t.Errorf("headers of the exchange: %v", w.Header())
	}
	return w.Code, w.Body.String()
}

func (f *workloadFixture) exchange(rule podRule, change pgdoc.M) string {
	f.t.Helper()
	code, body := f.post(exchangeForm(rule.Audience, podToken(f.t, f.one.key, rule.Audience, change)))
	var out struct {
		AccessToken string `json:"access_token"`
		IssuedType  string `json:"issued_token_type"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil || !strings.HasPrefix(out.AccessToken, "pct_") || out.TokenType != "Bearer" ||
		out.ExpiresIn != 3600 || out.IssuedType != "urn:ietf:params:oauth:token-type:access_token" {
		f.t.Fatalf("exchange: %d %s", code, body)
	}
	return out.AccessToken
}

const workloadRefused = `{"error":"invalid_request","error_description":"The token was not accepted for this audience. A project manager sees the reason beside the workload."}` + "\n"

func (f *workloadFixture) refused(what string, form url.Values) {
	f.t.Helper()
	if code, body := f.post(form); code != 400 || body != workloadRefused {
		f.t.Errorf("%s: %d %s", what, code, body)
	}
}

func (f *workloadFixture) call(token, method, path string, want int) {
	f.t.Helper()
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, req)
	if w.Code != want {
		f.t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
	}
}

func (f *workloadFixture) count(table string, filter pgdoc.M) int64 {
	f.t.Helper()
	n, err := f.db.C(table).Count(f.t.Context(), filter)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// lastRefusal waits for the sentence, which is written after the answer, and lets the next one be written at once.
func (f *workloadFixture) lastRefusal(account, want string) {
	f.t.Helper()
	got := ""
	for range 100 {
		for _, r := range f.rules(account) {
			got = r.LastRefusal
		}
		if strings.Contains(got, want) {
			if _, err := f.db.C("workload_rules").SetFields(f.t.Context(), pgdoc.M{"serviceAccountId": account}, nil, []string{"lastRefusedAt", "lastRefusal"}); err != nil {
				f.t.Fatal(err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Errorf("last refusal %q, want %q", got, want)
}

func TestWorkloadExchangeGivesAProjectToken(t *testing.T) {
	f := newWorkloadFixture(t)
	counts := "/project/" + f.p.ID + "/resources/counts"
	account := f.account("read")
	rule := f.rule(account)
	proofText := podToken(t, f.one.key, rule.Audience, nil)
	token := f.exchange(rule, nil)
	f.call(token, "GET", counts, 200)
	f.call(token, "GET", "/project/"+f.other.ID+"/resources/counts", 404)
	f.call(token, "POST", "/project/"+f.p.ID+"/cloud", 403) // the account reads
	f.call(token, "GET", "/project/"+f.p.ID+"/service-accounts", 404)
	if r := f.rules(account); len(r) != 1 || r[0].LastUsedAt == "" {
		t.Errorf("rules after an exchange: %+v", r)
	}
	if code, body := f.do("owner", "GET", f.path(account)+"/access-tokens", ""); code != 200 || !strings.Contains(body, `"data":[]`) {
		t.Errorf("the account's own tokens: %d %s", code, body)
	}

	// The secret and the proof are nowhere but in the answer.
	refusedProof := podToken(t, f.two.key, rule.Audience, nil)
	f.refused("another cluster's token", exchangeForm(rule.Audience, refusedProof))
	f.lastRefusal(account, "does not accept")
	f.one.set(func() { f.one.down = true })
	if code, body := f.post(exchangeForm(rule.Audience, proofText)); code != 503 || !strings.Contains(body, `"temporarily_unavailable"`) {
		t.Errorf("cluster that does not answer: %d %s", code, body)
	}
	f.one.set(func() { f.one.down = false })
	if !strings.Contains(f.log.String(), rule.ID) {
		t.Error("nothing in the log about a cluster that does not answer")
	}
	stored := f.log.String()
	for _, table := range []string{"access_tokens", "workload_rules", "service_accounts", "auditEvent"} {
		var rows []pgdoc.M
		if err := f.db.C(table).Find(t.Context(), nil, &rows); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(rows)
		stored += string(raw)
	}
	for _, secret := range []string{token, proofText, refusedProof, strings.Split(proofText, ".")[1]} {
		if strings.Contains(stored, secret) {
			t.Error("a log line or a row holds the token or the proof")
		}
	}
	var events []audit.AuditEvent
	if err := f.db.C("auditEvent").Find(t.Context(), pgdoc.M{"resourceType": "ACCESS_TOKEN"}, &events); err != nil || len(events) != 1 {
		t.Fatalf("%d events of tokens: %v", len(events), err)
	}
	ev := events[0]
	if ev.Actor.Type != audit.ActorServiceAccount || ev.Actor.ID != account || ev.ResourceID != auth.HashClientKeySecret(token) || ev.Action != audit.ActionCreate ||
		ev.ResourceMetadata["workloadRuleId"] != rule.ID || ev.ResourceMetadata["name"] != "web-1" || ev.OrganizationID != f.src || ev.ProjectID != f.p.ID {
		t.Errorf("event: %+v %+v", ev, ev.Actor)
	}

	// Each of these ends the token.
	patch := func(body string) { t.Helper(); f.want("owner", "PATCH", f.path(account), body, 200) }
	patch(`{"disabled":true}`)
	f.call(token, "GET", counts, 401)
	f.refused("account switched off", exchangeForm(rule.Audience, proofText))
	f.lastRefusal(account, "switched off")
	patch(`{"disabled":false}`) // without a move the rule stays
	token = f.exchange(rule, nil)
	f.call(token, "GET", counts, 200)
	if _, err := f.db.C("access_tokens").SetByID(t.Context(), auth.HashClientKeySecret(token), pgdoc.M{"expiresAt": time.Now().Add(-time.Second)}, nil); err != nil {
		t.Fatal(err)
	}
	f.call(token, "GET", counts, 401)
	token = f.exchange(rule, nil)
	if n := f.count("access_tokens", pgdoc.M{"source": "workload"}); n != 1 {
		t.Errorf("%d workload tokens, the ended one was not deleted", n)
	}
	f.want("owner", "DELETE", "/project/"+f.other.ID+"/service-accounts/"+account+"/workloads/"+rule.ID, "", 404)
	f.want("owner", "DELETE", f.path(f.account("read"))+"/workloads/"+rule.ID, "", 404)
	f.call(token, "GET", counts, 200)
	f.want("owner", "DELETE", f.path(account)+"/workloads/"+rule.ID, "", 200)
	f.call(token, "GET", counts, 401)
	f.refused("deleted rule", exchangeForm(rule.Audience, proofText))

	rule = f.rule(account)
	token = f.exchange(rule, nil)
	f.want("owner", "DELETE", f.path(account), "", 200)
	f.call(token, "GET", counts, 401)
	if n := f.count("workload_rules", nil); n != 0 {
		t.Errorf("%d rules left of a deleted account", n)
	}
	account = f.account("manage")
	rule = f.rule(account)
	token = f.exchange(rule, nil)
	f.call(token, "GET", counts, 200)
	if err := f.projects.Delete(t.Context(), f.p.ID); err != nil {
		t.Fatal(err)
	}
	f.call(token, "GET", counts, 401)
	if n := f.count("workload_rules", nil) + f.count("access_tokens", nil); n != 0 {
		t.Errorf("a deleted project left %d rows", n)
	}
}

func TestWorkloadExchangeRefusals(t *testing.T) {
	f := newWorkloadFixture(t)
	account := f.account("manage")
	rule := f.rule(account)
	good := podToken(t, f.one.key, rule.Audience, nil)
	unknown := "proxcloud-wi_" + strings.Repeat("0", 24)
	sub := func(s string) pgdoc.M { return pgdoc.M{"sub": "system:serviceaccount:" + s} }
	form := func(change pgdoc.M) url.Values {
		return exchangeForm(rule.Audience, podToken(t, f.one.key, rule.Audience, change))
	}
	for _, tc := range []struct {
		name, reason string
		form         url.Values
		reviews      int
	}{
		{"wrong audience", "another audience", form(pgdoc.M{"aud": []string{"vault"}}), 0},
		{"the bare rule id", "another audience", form(pgdoc.M{"aud": rule.ID}), 0},
		{"no audience", "another audience", form(pgdoc.M{"aud": []string{}}), 0},
		{"two audiences", "more than one", form(pgdoc.M{"aud": []string{rule.Audience, "https://kubernetes.default.svc.cluster.local"}}), 0},
		{"other namespace", "another namespace", form(sub("web:web")), 0},
		{"other account", "another service account", form(sub("shop:api")), 0},
		{"ended", "expired", form(pgdoc.M{"exp": time.Now().Add(-time.Minute).Unix()}), 0},
		{"without an end", "expired", form(pgdoc.M{"exp": nil}), 0},
		{"garbage", "not one of a Kubernetes", exchangeForm(rule.Audience, "garbage"), 0},
		{"same names in a second cluster", "does not accept", exchangeForm(rule.Audience, podToken(t, f.two.key, rule.Audience, nil)), 1},
		{"unknown rule", "", exchangeForm(unknown, podToken(t, f.one.key, unknown, nil)), 0},
		{"audience that is no rule", "", exchangeForm("proxcloud-", good), 0},
		{"rule id as audience", "", exchangeForm(rule.ID, good), 0},
	} {
		before := f.one.count()
		f.refused(tc.name, tc.form)
		if tc.reason != "" {
			f.lastRefusal(account, tc.reason)
		}
		if n := f.one.count() - before; n != tc.reviews || f.two.count() != 0 {
			t.Errorf("%s: %d reviews, want %d", tc.name, n, tc.reviews)
		}
	}
	// What the cluster says is compared word for word.
	for name, status := range map[string]map[string]any{
		"another user":       {"authenticated": true, "audiences": []string{rule.Audience}, "user": map[string]any{"username": "system:serviceaccount:shop:api"}},
		"another audience":   {"authenticated": true, "audiences": []string{"vault"}, "user": map[string]any{"username": "system:serviceaccount:shop:web"}},
		"no audience":        {"authenticated": true, "user": map[string]any{"username": "system:serviceaccount:shop:web"}},
		"not authenticated":  {"audiences": []string{rule.Audience}, "user": map[string]any{"username": "system:serviceaccount:shop:web"}},
		"one audience extra": {"authenticated": true, "audiences": []string{rule.Audience, "vault"}, "user": map[string]any{"username": "system:serviceaccount:shop:web"}},
	} {
		f.one.set(func() { f.one.status = status })
		f.refused(name, exchangeForm(rule.Audience, good))
	}
	f.one.set(func() { f.one.status = nil })
	f.lastRefusal(account, "does not accept")

	// A form that is not one says what is wrong, and reaches neither the rule nor the cluster.
	before := f.one.count()
	without := func(field string, values ...string) url.Values {
		v := exchangeForm(rule.Audience, good)
		v[field] = values
		return v
	}
	for name, bad := range map[string]url.Values{
		"33 KiB":                 exchangeForm(rule.Audience, good+strings.Repeat("a", 33<<10)),
		"without grant_type":     without("grant_type"),
		"without audience":       without("audience"),
		"without a token":        without("subject_token"),
		"empty token":            without("subject_token", ""),
		"two tokens":             without("subject_token", good, good),
		"wrong grant type":       without("grant_type", "client_credentials"),
		"wrong type of token":    without("subject_token_type", "urn:ietf:params:oauth:token-type:saml2"),
		"without a type of that": without("subject_token_type"),
	} {
		if code, body := f.post(bad); code != 400 || body == workloadRefused || !strings.Contains(body, `"error":"invalid_request"`) || strings.Contains(body, good) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	// The URL is no place for a proof: it ends up in logs.
	req := httptest.NewRequest("POST", "/api/v1/iam/token?"+exchangeForm(rule.Audience, good).Encode(), nil)
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, req)
	if w.Code != 400 || f.one.count() != before {
		t.Errorf("proof in the URL: %d, %d reviews", w.Code, f.one.count()-before)
	}

	// The site, the project and the cluster. The rule is a new one: the limit per rule counted the old one.
	f.want("owner", "DELETE", f.path(account)+"/workloads/"+rule.ID, "", 200)
	rule = f.rule(account)
	good = podToken(t, f.one.key, rule.Audience, nil)
	before = f.one.count()
	f.switchOn(false)
	f.refused("switch off", exchangeForm(rule.Audience, good))
	f.lastRefusal(account, "operator has switched off")
	f.want("owner", "POST", f.path(account)+"/workloads", podRuleBody("row-1", "shop", "api"), 403)
	f.switchOn(true)
	f.projH.SetProjectTokens(f.db.C("access_tokens"), 0)
	f.refused("no new tokens", exchangeForm(rule.Audience, good))
	f.lastRefusal(account, "disabled new project tokens")
	f.projH.SetProjectTokens(f.db.C("access_tokens"), 365)
	for status, reason := range map[string]string{project.StatusDisabled: "suspended", project.StatusScheduledForDeletion: "being deleted", project.StatusDeleteInProgress: "being deleted"} {
		if _, err := f.db.C("project").SetByID(t.Context(), f.p.ID, pgdoc.M{"status": status}, nil); err != nil {
			t.Fatal(err)
		}
		f.refused("project "+status, exchangeForm(rule.Audience, good))
		if _, err := f.db.C("project").SetByID(t.Context(), f.p.ID, pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
			t.Fatal(err)
		}
		f.lastRefusal(account, reason)
	}
	if _, err := f.db.C("service_accounts").SetByID(t.Context(), account, pgdoc.M{"level": "full"}, nil); err != nil {
		t.Fatal(err)
	}
	f.refused("account of level full", exchangeForm(rule.Audience, good))
	if _, err := f.db.C("service_accounts").SetByID(t.Context(), account, pgdoc.M{"level": "manage"}, nil); err != nil {
		t.Fatal(err)
	}
	f.lastRefusal(account, "level")
	if _, err := f.db.C("cloudResource").SetByID(t.Context(), "row-1", pgdoc.M{"projectId": f.other.ID}, nil); err != nil {
		t.Fatal(err)
	}
	f.refused("cluster of another project", exchangeForm(rule.Audience, good))
	f.lastRefusal(account, "no longer in this project")
	if f.one.count() != before {
		t.Errorf("the cluster was asked %d times about proofs that cannot count", f.one.count()-before)
	}
	for _, table := range []string{"workload_rules", "service_accounts", "project", "cloudResource", "platformConfiguration"} {
		restore := unreadable(t, f.db, table)
		if code, _ := f.post(exchangeForm(rule.Audience, good)); code != 503 {
			t.Errorf("%s cannot be read: %d, want 503", table, code)
		}
		restore()
	}
	if n := f.count("access_tokens", nil); n != 0 {
		t.Errorf("%d tokens from refused exchanges", n)
	}
}

func TestWorkloadRules(t *testing.T) {
	f := newWorkloadFixture(t)
	reader, manager, full := f.account("read"), f.account("manage"), f.account("full")
	good := podRuleBody("row-1", "shop", "web")
	for _, tc := range []struct {
		name, sub, account, body string
		want                     int
	}{
		{"unknown kind", "owner", reader, `{"kind":"unknown"}`, 400},
		{"no kind", "owner", reader, `{"clusterId":"row-1","namespace":"shop","account":"web"}`, 400},
		{"namespace", "owner", reader, podRuleBody("row-1", "../shop", "web"), 400},
		{"any account", "owner", reader, podRuleBody("row-1", "shop", "*"), 400},
		{"no cluster", "owner", reader, podRuleBody("", "shop", "web"), 400},
		{"unknown field", "owner", reader, strings.Replace(good, "{", `{"madeBy":"x",`, 1), 400},
		{"cluster of another project", "owner", reader, podRuleBody("row-3", "shop", "web"), 404},
		{"a server", "owner", reader, podRuleBody("vm", "shop", "web"), 404},
		{"level full", "owner", full, good, 409},
		{"unknown account", "owner", "sa_none", good, 404},
		{"member", "member", reader, good, 403},
		{"more than the maker holds", "limited", manager, good, 403},
	} {
		if code, body := f.do(tc.sub, "POST", f.path(tc.account)+"/workloads", tc.body); code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
	if n := f.count("workload_rules", nil); n != 0 {
		t.Fatalf("%d rules stored by refused requests", n)
	}
	for _, rc := range []*httpx.RequestContext{{Sub: "owner", PAT: true}, {SigV4KeyID: "pk"}} {
		if code, _ := f.doRC(rc, "POST", f.path(reader)+"/workloads", good); code != 403 {
			t.Errorf("a rule made without a session: %d", code)
		}
	}
	f.want("member", "GET", f.path(reader)+"/workloads", "", 403)
	f.want("limited", "POST", f.path(reader)+"/workloads", good, 200)
	f.want("owner", "POST", f.path(reader)+"/workloads", good, 409)
	f.want("owner", "POST", f.path(manager)+"/workloads", good, 200)
	// The check before a member is removed names the accounts where they added a workload, and no other.
	madeBy := func(sub, want string) {
		t.Helper()
		code, body := f.do("owner", "GET", "/project/"+f.p.ID+"/service-accounts?tokenMadeBy="+sub, "")
		var out struct{ Data []struct{ ID string } }
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("accounts of %s: %d %s", sub, code, body)
		}
		if want == "" && len(out.Data) == 0 || len(out.Data) == 1 && out.Data[0].ID == want {
			return
		}
		t.Errorf("accounts where %s added a workload: %s, want %q", sub, body, want)
	}
	madeBy("limited", reader)
	madeBy("owner", manager)
	madeBy("member", "")
	if n := f.count("auditEvent", pgdoc.M{"resourceType": "WORKLOAD_RULE", "action": audit.ActionCreate}); n != 2 {
		t.Errorf("%d events of two rules", n)
	}
	for i := range 19 {
		f.want("owner", "POST", f.path(reader)+"/workloads", podRuleBody("row-1", "shop", fmt.Sprintf("web-%d", i)), 200)
	}
	f.want("owner", "POST", f.path(reader)+"/workloads", podRuleBody("row-1", "shop", "more"), 409)
	f.want("owner", "PATCH", f.path(manager), `{"disabled":true}`, 200)
	f.want("owner", "POST", f.path(manager)+"/workloads", podRuleBody("row-1", "shop", "more"), 409)
	// With the switch off, what is there can still be seen and removed.
	f.switchOn(false)
	rules := f.rules(manager)
	if len(rules) != 1 {
		t.Fatalf("rules with the switch off: %+v", rules)
	}
	f.want("owner", "DELETE", f.path(manager)+"/workloads/"+rules[0].ID, "", 200)
	madeBy("owner", reader) // the other 19 rules
	f.want("owner", "PATCH", f.path(reader), `{"disabled":true}`, 200)
	madeBy("limited", reader) // the rule works again when the account is switched on
	f.want("owner", "PATCH", f.path(reader), `{"disabled":false}`, 200)
	restore := unreadable(t, f.db, "platformConfiguration")
	f.want("owner", "POST", f.path(reader)+"/workloads", good, 503)
	restore()
}

// changingBody runs change once the handler reads the body, which is after its first look at the switch.
type changingBody struct {
	io.Reader
	change func()
}

func (b *changingBody) Read(p []byte) (int, error) {
	if b.change != nil {
		b.change()
		b.change = nil
	}
	return b.Reader.Read(p)
}

// The switch and the account have to be on at the same moment, not one after the other.
func TestWorkloadRuleNeedsTheSwitchWhenItIsWritten(t *testing.T) {
	f := newWorkloadFixture(t)
	account := f.account("read")
	create := func(change func()) int {
		t.Helper()
		req := httptest.NewRequest("POST", f.path(account)+"/workloads", &changingBody{strings.NewReader(podRuleBody("row-1", "shop", "web")), change})
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner"})))
		return w.Code
	}
	f.want("owner", "PATCH", f.path(account), `{"disabled":true}`, 200)
	if code := create(func() {
		f.switchOn(false)
		f.want("owner", "PATCH", f.path(account), `{"disabled":false}`, 200)
	}); code != 403 {
		t.Errorf("switched off meanwhile: %d, want 403", code)
	}
	f.switchOn(true)
	var restore func()
	if code := create(func() { restore = unreadable(t, f.db, "platformConfiguration") }); code != 503 {
		t.Errorf("switch unreadable meanwhile: %d, want 503", code)
	}
	restore()
	if n := f.count("workload_rules", nil) + f.count("auditEvent", pgdoc.M{"resourceType": "WORKLOAD_RULE"}); n != 0 {
		t.Errorf("%d rows of refused rules", n)
	}
	if code := create(nil); code != 200 {
		t.Errorf("switch on all the time: %d, want 200", code)
	}
}

// Without a configured API address the answers name the host they were asked at: a pod cannot use a bare path.
func TestWorkloadTokenURLWithoutAConfiguredAddress(t *testing.T) {
	f := newWorkloadFixture(t)
	f.projH.SetDownloads(nil, "")
	path := f.path(f.account("read")) + "/workloads"
	for _, method := range []string{"POST", "GET"} {
		req := httptest.NewRequest(method, "http://portal.example.invalid:8443"+path, strings.NewReader(podRuleBody("row-1", "shop", "web")))
		req.Header.Set("X-Forwarded-Proto", "https") // TLS ends at the ingress
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner"})))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"tokenUrl":"https://portal.example.invalid:8443/api/v1/iam/token"`) {
			t.Errorf("%s: %d %s", method, w.Code, w.Body)
		}
	}
}

func TestWorkloadRulesEndWithAMove(t *testing.T) {
	f := newWorkloadFixture(t)
	const issuer, clientID = "operators", "operator-console"
	console := chi.NewRouter()
	admin.NewHandler(admin.NewRepo(f.db), nil, user.NewRepo(f.db), nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(f.db), slog.Default()), nil, "", issuer, clientID).Routes(console)
	ctx := t.Context()
	place := func(orgID string) {
		t.Helper()
		if _, err := f.db.C("project").SetByID(ctx, f.p.ID, pgdoc.M{"organizationId": orgID}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// 0.19 moves a project and switches its accounts off, but leaves the rules.
	older := func(orgID string) {
		t.Helper()
		place(orgID)
		if _, err := f.db.C("service_accounts").SetFields(ctx, pgdoc.M{"projectId": f.p.ID}, pgdoc.M{"disabled": true, "disabledReason": "project_moved"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		move func()
		left int64 // rules until the account is switched on
	}{
		{"customer", func() {
			f.want("owner", "PUT", "/project/"+f.p.ID+"/organization", `{"organizationId":"`+f.dst+`"}`, 200)
		}, 0},
		{"operator", func() {
			req := httptest.NewRequest("PUT", "/admin/project/"+f.p.ID, strings.NewReader(`{"name":"build","organizationId":"`+f.dst+`"}`))
			w := httptest.NewRecorder()
			console.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "admin-sub", Issuer: issuer, Azp: clientID})))
			if w.Code != 200 {
				t.Fatalf("operator move: %d %s", w.Code, w.Body)
			}
		}, 0},
		{"older version", func() { older(f.dst) }, 1},
		{"older version, there and back", func() { older(f.dst); older(f.src) }, 1},
		{"a version that knows no accounts", func() { place(f.dst) }, 1},
	} {
		account := f.account("read")
		rule := f.rule(account)
		token := f.exchange(rule, nil)
		tc.move()
		before := f.one.count()
		form := exchangeForm(rule.Audience, podToken(t, f.one.key, rule.Audience, nil))
		f.refused(tc.name, form)
		if n := f.count("workload_rules", nil); n != tc.left {
			t.Errorf("%s: %d rules left, want %d", tc.name, n, tc.left)
		}
		if strings.Contains(tc.name, "back") == (len(f.rules(account)) == 0) {
			t.Errorf("%s: the list shows %+v", tc.name, f.rules(account))
		}
		f.want("owner", "PATCH", f.path(account), `{"disabled":false}`, 200)
		f.refused(tc.name+", account switched on", form)
		f.call(token, "GET", "/project/"+f.p.ID+"/resources/counts", 401)
		if n := f.count("workload_rules", nil); n != 0 || f.one.count() != before {
			t.Errorf("%s: %d rules after the account was switched on, %d reviews", tc.name, n, f.one.count()-before)
		}
		f.want("owner", "DELETE", f.path(account), "", 200)
		place(f.src)
	}

	// What happens while the cluster is asked counts.
	for name, change := range map[string]func(account string, rule podRule){
		"moved":        func(string, podRule) { place(f.dst) },
		"rule deleted": func(a string, r podRule) { f.want("owner", "DELETE", f.path(a)+"/workloads/"+r.ID, "", 200) },
		"account off":  func(a string, _ podRule) { f.want("owner", "PATCH", f.path(a), `{"disabled":true}`, 200) },
		"switch off":   func(string, podRule) { f.switchOn(false) },
		"project paused": func(string, podRule) {
			_, _ = f.db.C("project").SetByID(ctx, f.p.ID, pgdoc.M{"status": project.StatusDisabled}, nil)
		},
	} {
		account := f.account("read")
		rule := f.rule(account)
		f.one.set(func() { f.one.hook = func() { change(account, rule) } })
		before := f.one.count()
		f.refused(name, exchangeForm(rule.Audience, podToken(t, f.one.key, rule.Audience, nil)))
		if n := f.count("access_tokens", nil); n != 0 || f.one.count() != before+1 {
			t.Errorf("%s meanwhile: %d tokens, %d reviews", name, n, f.one.count()-before)
		}
		f.one.set(func() { f.one.hook = nil })
		f.switchOn(true)
		place(f.src)
		if _, err := f.db.C("project").SetByID(ctx, f.p.ID, pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkloadTokenLimits(t *testing.T) {
	f := newWorkloadFixture(t)
	account := f.account("read")
	rule := f.rule(account)
	fill := func(source string, n int) {
		t.Helper()
		for i := range n {
			now := time.Now().UTC()
			mustInsert(t, f.db, "access_tokens", pgdoc.M{"_id": fmt.Sprintf("%s-%d", source, i), "projectId": f.p.ID, "level": "read", "source": source, "madeBy": "owner",
				"principal": pgdoc.M{"type": "service_account", "id": account}, "createdAt": now, "expiresAt": now.Add(time.Hour)})
		}
	}
	fill("session", 50)
	fill("workload", 197)
	// Parallel exchanges with one proof: a token each.
	form := exchangeForm(rule.Audience, podToken(t, f.one.key, rule.Audience, nil))
	var wg sync.WaitGroup
	answers := make([]string, 2)
	for i := range answers {
		wg.Go(func() {
			code, body := f.postFrom("192.0.2.9:1", form)
			if code == 200 {
				answers[i] = body
			}
		})
	}
	wg.Wait()
	if answers[0] == "" || answers[1] == "" || answers[0] == answers[1] {
		t.Errorf("two exchanges at once: %q", answers)
	}
	const normal = `{"name":"check","level":"read"}`
	f.want("owner", "POST", f.path(account)+"/access-tokens", normal, 409)
	if _, err := f.db.C("access_tokens").DeleteByID(t.Context(), "session-0"); err != nil {
		t.Fatal(err)
	}
	f.want("owner", "POST", f.path(account)+"/access-tokens", normal, 200)
	f.exchange(rule, nil)
	f.refused("the 201st", form)
	f.lastRefusal(account, "200 valid tokens")

	// A person never holds a token of a workload, whatever the row says.
	now := time.Now().UTC()
	for source, want := range map[string]int{"session": 200, "workload": 401, "": 401, "other": 401} {
		secret := "pct_" + strings.Repeat("c", 40)
		if err := f.db.C("access_tokens").Upsert(t.Context(), auth.HashClientKeySecret(secret), pgdoc.M{"projectId": f.p.ID, "level": "read", "source": source, "madeBy": "owner",
			"principal": pgdoc.M{"type": "user", "id": "owner"}, "membershipId": f.membership(f.src, "owner"), "createdAt": now, "expiresAt": now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		f.call(secret, "GET", "/project/"+f.p.ID+"/resources/counts", want)
	}

	limited := func(what string, n int, send func(i int) (int, string)) {
		t.Helper()
		for i := range n + 1 {
			code, body := send(i)
			if (code == 429) != (i == n) || code == 429 && !strings.Contains(body, `"temporarily_unavailable"`) {
				t.Fatalf("%s, request %d: %d %s", what, i+1, code, body)
			}
		}
	}
	empty := url.Values{}
	limited("one address", 60, func(int) (int, string) { return f.postFrom("192.0.2.1:1", empty) })
	f.want("owner", "DELETE", f.path(account)+"/workloads/"+rule.ID, "", 200)
	rule = f.rule(account)
	limited("one rule from one address", 30, func(int) (int, string) {
		return f.postFrom("192.0.2.2:1", exchangeForm(rule.Audience, "garbage"))
	})
	// The audience is no secret: whoever knows it does not use up the limit of the workload itself.
	if _, err := f.db.C("access_tokens").DeleteByID(t.Context(), "workload-0"); err != nil {
		t.Fatal(err)
	}
	f.exchange(rule, nil)
}

// At most four reviews at once at one cluster: the others wait their turn and succeed.
func TestWorkloadReviewsAtOnce(t *testing.T) {
	f := newWorkloadFixture(t)
	rule := f.rule(f.account("read"))
	form := exchangeForm(rule.Audience, podToken(t, f.one.key, rule.Audience, nil))
	var mu sync.Mutex
	now, most := 0, 0
	f.one.set(func() {
		f.one.hook = func() {
			mu.Lock()
			now++
			most = max(most, now)
			mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			now--
			mu.Unlock()
		}
	})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if code, body := f.postFrom(fmt.Sprintf("192.0.2.%d:1", i), form); code != 200 {
				t.Errorf("exchange %d: %d %s", i, code, body)
			}
		})
	}
	wg.Wait()
	if most != 4 {
		t.Errorf("%d reviews at once, want 4", most)
	}
}

func (f *workloadFixture) membership(orgID, sub string) string {
	f.t.Helper()
	m, err := f.orgs.FindMember(f.t.Context(), orgID, sub)
	if err != nil || m == nil {
		f.t.Fatal(m, err)
	}
	return m.ID
}
