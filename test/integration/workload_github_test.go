//go:build integration

package integration

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestGitHubWorkloadExchange(t *testing.T) {
	f := newWorkloadFixture(t)
	account := f.account("read")
	path := f.path(account) + "/workloads"
	const body = `{"kind":"github","repository":"example/shop"}`
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var up atomic.Bool
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/.well-known/jwks" || !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{KeyID: "key", Key: key.Public()}}})
	}))
	defer server.Close()
	now := time.Now()
	f.projH.SetGitHubWorkloadForTest(server.URL, server.URL+"/.well-known/jwks", func() time.Time { return now })

	for _, input := range []string{
		`{"kind":"github","repository":"shop"}`,
		`{"kind":"github","repository":"example/*"}`,
		`{"kind":"github","repository":"-example/shop"}`,
		`{"kind":"github","repository":"example/shop","clusterId":"row-1"}`,
		`{"kind":"github","repository":"example/shop","repositoryId":"100"}`,
		`{"kind":"github","repository":"example/shop","branch":"release/*"}`,
		`{"kind":"github","repository":"example/shop","branch":"release branch"}`,
		`{"kind":"github","repository":"example/shop","branch":""}`,
		`{"kind":"github","repository":"example/shop","branch":null}`,
		fmt.Sprintf(`{"kind":"github","repository":"example/shop","branch":%q}`, strings.Repeat("x", 256)),
	} {
		f.want("owner", "POST", path, input, 400)
	}
	f.want("member", "POST", path, body, 403)
	f.want("limited", "POST", f.path(f.account("manage"))+"/workloads", body, 403)
	f.switchOn(false)
	f.want("owner", "POST", path, body, 403)
	f.switchOn(true)

	type ruleView struct{ ID, Kind, Repository, Branch, Audience, TokenURL string }
	create := func(body string) ruleView {
		t.Helper()
		code, response := f.do("owner", "POST", path, body)
		var out struct{ Data ruleView }
		if code != 200 || json.Unmarshal([]byte(response), &out) != nil || out.Data.Kind != "github" || out.Data.ID == "" ||
			out.Data.Audience != "proxcloud-"+out.Data.ID || out.Data.TokenURL != "https://api.example.invalid/api/v1/iam/token" {
			t.Fatalf("create: %d %s", code, response)
		}
		return out.Data
	}
	rule := create(body)
	if rule.Branch != "main" || rule.Repository != "example/shop" {
		t.Fatalf("rule: %+v", rule)
	}
	f.want("owner", "POST", path, `{"kind":"github","repository":"EXAMPLE/SHOP","branch":"main"}`, 409)
	restore := unreadable(t, f.db, "cloudResource")
	f.want("owner", "GET", path, "", 200)
	restore()

	makeProof := func(rule ruleView, kid, id string) string {
		t.Helper()
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", kid))
		if err != nil {
			t.Fatal(err)
		}
		token, err := jwt.Signed(signer).Claims(pgdoc.M{"iss": server.URL, "aud": rule.Audience, "exp": now.Add(5 * time.Minute).Unix(),
			"nbf": now.Unix(), "iat": now.Unix(), "repository": "Example/Shop", "repository_id": id, "ref_type": "branch",
			"ref": "refs/heads/" + rule.Branch, "event_name": "push", "run_id": "42"}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	form := exchangeForm(rule.Audience, makeProof(rule, "key", "123"))
	f.switchOn(false)
	f.refused("switch off", form)
	f.lastRefusal(account, "operator has switched off")
	if n := requests.Load(); n != 0 {
		t.Fatalf("rule management or disabled exchange fetched keys (%d calls)", n)
	}
	f.switchOn(true)
	if code, response := f.post(form); code != 503 || !strings.Contains(response, `"temporarily_unavailable"`) {
		t.Fatalf("issuer unavailable: %d %s", code, response)
	}
	if n := f.count("workload_rules", pgdoc.M{"repositoryId": "123"}); n != 0 {
		t.Fatal("unverified repository ID was stored")
	}
	now = now.Add(time.Minute)
	up.Store(true)

	// Two accepted signatures, but only one repository can be pinned to this rule.
	forms := []string{"123", "456"}
	codes, responses := make([]int, len(forms)), make([]string, len(forms))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, id := range forms {
		form := exchangeForm(rule.Audience, makeProof(rule, "key", id))
		wg.Go(func() {
			<-start
			codes[i], responses[i] = f.postFrom(fmt.Sprintf("192.0.2.%d:1", i+1), form)
		})
	}
	close(start)
	wg.Wait()
	winner := 0
	if codes[1] == 200 {
		winner = 1
	}
	if codes[winner] != 200 || codes[1-winner] != 400 || responses[1-winner] != workloadRefused {
		t.Fatalf("concurrent exchanges: statuses %v, want one success and one refusal", codes)
	}
	if n := f.count("workload_rules", pgdoc.M{"repositoryId": forms[winner]}); n != 1 {
		t.Fatal("winning repository ID was not stored")
	}
	if n := f.count("access_tokens", pgdoc.M{"source": "workload", "name": "run 42"}); n != 1 {
		t.Fatalf("minted %d run tokens, want one", n)
	}
	f.lastRefusal(account, "repository ID does not match")
	var token struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if json.Unmarshal([]byte(responses[winner]), &token) != nil || !strings.HasPrefix(token.AccessToken, "pct_") || token.ExpiresIn != 3600 {
		t.Fatal("successful exchange did not return a one-hour project token")
	}
	f.call(token.AccessToken, "GET", "/project/"+f.p.ID+"/resources/counts", 200)
	if code, _ := f.post(exchangeForm(rule.Audience, makeProof(rule, "key", forms[winner]))); code != 200 {
		t.Fatalf("same repository ID was refused: %d", code)
	}
	f.refused("repository recreated", exchangeForm(rule.Audience, makeProof(rule, "key", forms[1-winner])))

	// Unknown keys across addresses and rules share the retry window.
	more := []ruleView{create(`{"kind":"github","repository":"example/shop","branch":"release/v2"}`),
		create(`{"kind":"github","repository":"example/shop","branch":"release/v3"}`)}
	now = now.Add(time.Minute)
	before := requests.Load()
	for i := range 50 {
		r := more[i%len(more)]
		f.refused("unknown key", exchangeForm(r.Audience, makeProof(r, fmt.Sprintf("unknown-%d", i), "123")))
	}
	if n := requests.Load() - before; n != 1 {
		t.Errorf("50 unknown keys triggered %d requests, want one", n)
	}
}
