package sso

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// known says that the account of sub exists and is no guest's, so the guard does not read it.
func known(sub string) *ttlCache[bool] {
	c := newTTLCache[bool](time.Hour)
	c.put(sub, true)
	return c
}

// A cached snapshot is sufficient for these boundary decisions: no repository or user lookup is
// needed for a retired alias, for a realm-level provider the operator turned off, or for the
// no-org-providers fast path. Only an organization's alias that rules without any provider do not
// know is read again, and there is no database here (TestSSOGuestFirstProviderWarmReplica has one).
func TestGuardRetiredAliasBeforeEmptyProviderShortcut(t *testing.T) {
	const issuer = "https://id.test/realms/customers"
	const retired = "org-0123456789ab"
	request := func(alias string) *httpx.RequestContext {
		return &httpx.RequestContext{Sub: "person", Issuer: issuer, Azp: "proxcloud-ui", IdP: alias, SSOScope: true}
	}
	cases := []struct {
		name  string
		other bool
		rc    *httpx.RequestContext
		want  string
	}{
		{"retired last provider", false, request(retired), RefusedIdPDisabled},
		{"retired with another provider", true, request(retired), RefusedIdPDisabled},
		{"native local with no providers", false, request(""), ""},
		{"native local with another provider", true, request(""), ""},
		{"operator-added social with no providers", false, request("github"), ""},
		{"operator-added social turned off, no providers", false, request("gitlab"), RefusedIdPDisabled},
		{"operator-added social turned off, another provider", true, request("gitlab"), RefusedIdPDisabled},
		{"unknown org-shaped alias with no providers", false, request("org-fedcba987654"), RefusedUnavailable},
		{"not an alias prefix denylist", false, request(retired + "-social"), RefusedUnavailable},
		{"unauthenticated", false, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{opt: Options{MainIssuer: issuer}, seen: newTTLCache[bool](time.Hour), realm: newTTLCache[int](time.Hour), unmarked: known("person")}
			s.realm.put("github", realmOn)
			s.realm.put("gitlab", realmOff)
			s.snap.cur = &snapshot{byAlias: map[string]*Provider{}, retired: map[string]struct{}{retired: {}}}
			s.snap.load = time.Now()
			if tc.other {
				s.snap.cur.byAlias["org-111111111111"] = &Provider{Alias: "org-111111111111", Protocol: protoOIDC, Enabled: true}
			}
			// Suppress the already-covered audit side effect; the refusal decision must precede any DB work.
			s.seen.put("person||"+actionLoginRefused+"|"+RefusedIdPDisabled, true)
			if got := s.Guard(context.Background(), tc.rc); got != tc.want {
				t.Fatalf("Guard = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGuardRetirementKeepsExistingExemptions(t *testing.T) {
	const issuer = "https://id.test/realms/customers"
	const retired = "org-0123456789ab"
	for _, tc := range []struct {
		name   string
		mutate func(*httpx.RequestContext)
		want   string
	}{
		{"operator own realm", func(rc *httpx.RequestContext) { rc.Issuer = "https://id.test/realms/operators" }, ""},
		{"HMAC key", func(rc *httpx.RequestContext) { rc.SigV4KeyID = "key" }, ""},
		{"no principal", func(rc *httpx.RequestContext) { rc.Sub = "" }, ""},
		{"operator local customer realm", func(rc *httpx.RequestContext) { rc.Azp, rc.IdP = "proxcloud-admin", "" }, ""},
		{"operator broker customer realm", func(rc *httpx.RequestContext) { rc.Azp = "proxcloud-admin" }, RefusedOperator},
		{"retired claim without SSO scope", func(rc *httpx.RequestContext) { rc.SSOScope = false }, RefusedIdPDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{opt: Options{MainIssuer: issuer, OperatorClients: []string{"proxcloud-admin"}}, seen: newTTLCache[bool](time.Hour), unmarked: known("person")}
			s.snap.cur = &snapshot{byAlias: map[string]*Provider{}, retired: map[string]struct{}{retired: {}}}
			s.snap.load = time.Now()
			rc := &httpx.RequestContext{Sub: "person", Issuer: issuer, Azp: "proxcloud-ui", IdP: retired, SSOScope: true}
			tc.mutate(rc)
			for _, code := range []string{RefusedOperator, RefusedIdPDisabled} {
				s.seen.put("person||"+actionLoginRefused+"|"+code, true)
			}
			if got := s.Guard(context.Background(), rc); got != tc.want {
				t.Fatalf("Guard = %q, want %q", got, tc.want)
			}
		})
	}
}

// The realm is the list of the providers for everybody: on, turned off, or not there. One answer
// is kept for a minute, and an Admin API that does not answer refuses the session instead of
// letting it through, with and without organization providers. Not there is refused like turned
// off, also with no organization provider: deleting a turned-off provider must not lift the refusal.
func TestGuardAsksTheRealmAboutAnAliasThatIsNoOrganizations(t *testing.T) {
	const issuer = "https://id.test/realms/r"
	asked := map[string]int{}
	microsoftDeleted := false
	mux := http.NewServeMux()
	mux.HandleFunc("POST /realms/r/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
	})
	mux.HandleFunc("GET /admin/realms/r/identity-provider/instances/{alias}", func(w http.ResponseWriter, r *http.Request) {
		alias := r.PathValue("alias")
		asked[alias]++
		switch alias {
		case "google":
			fmt.Fprint(w, `{"alias":"google","enabled":true}`)
		case "microsoft":
			if microsoftDeleted {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(w, `{"alias":"microsoft","enabled":false}`)
		case "broken":
			w.WriteHeader(http.StatusInternalServerError)
		case "noflag": // an answer that does not say the provider is on
			fmt.Fprint(w, `{"alias":"noflag"}`)
		case "ghost": // an answer about another provider than the one asked about
			fmt.Fprint(w, `{"alias":"google","enabled":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	kc, err := NewKCAdmin(issuer, srv.URL+"/realms/r", "c", "s")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{kc: kc, opt: Options{MainIssuer: issuer}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		seen: newTTLCache[bool](time.Hour), realm: newTTLCache[int](time.Minute), unmarked: known("person")}
	s.snap.cur = &snapshot{byAlias: map[string]*Provider{}}
	s.snap.load = time.Now()
	s.seen.put("person||"+actionLoginRefused+"|"+RefusedIdPDisabled, true)
	guard := func(alias string) string {
		return s.Guard(context.Background(), &httpx.RequestContext{Sub: "person", Issuer: issuer, Azp: "proxcloud-ui", IdP: alias, SSOScope: true})
	}
	for alias, want := range map[string]string{"google": "", "microsoft": RefusedIdPDisabled, "deleted": RefusedIdPDisabled, "org-222222222222": RefusedUnavailable, "broken": RefusedUnavailable,
		"noflag": RefusedIdPDisabled, "ghost": RefusedIdPDisabled} {
		for range 2 {
			if got := guard(alias); got != want {
				t.Errorf("%s: Guard = %q, want %q", alias, got, want)
			}
		}
	}
	if asked["google"] != 1 || asked["microsoft"] != 1 || asked["deleted"] != 1 {
		t.Errorf("a kept answer is not asked for again: %v", asked)
	}
	if asked["org-222222222222"] != 0 {
		t.Errorf("the realm was asked about a name in the product's namespace: %v", asked)
	}
	if asked["broken"] != 2 {
		t.Errorf("a failed read must not be kept as an answer: %v", asked)
	}
	// The operator deletes the provider that was turned off, and the kept answer runs out: its
	// sessions stay refused, still with no organization provider.
	microsoftDeleted = true
	s.realm = newTTLCache[int](time.Minute)
	if got := guard("microsoft"); got != RefusedIdPDisabled || asked["microsoft"] != 2 {
		t.Errorf("turned off, then deleted, no organization provider: Guard = %q after %d reads, want %q after 2", got, asked["microsoft"], RefusedIdPDisabled)
	}
	// Next to an organization provider the Admin API's silence and a turned-off provider are refused
	// alike, before any account is read (there is no database here).
	s.snap.cur.byAlias["org-111111111111"] = &Provider{Alias: "org-111111111111", Protocol: protoOIDC, Enabled: true}
	if got := guard("broken"); got != RefusedUnavailable {
		t.Errorf("broken next to an organization provider: %q", got)
	}
	if got := guard("microsoft"); got != RefusedIdPDisabled {
		t.Errorf("turned off next to an organization provider: %q", got)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The Service the API builds keeps the realm's answer one minute, by the clock: a provider the
// operator turns off is accepted on the kept answer until the minute is over, and refused after it.
func TestGuardKeepsTheRealmsAnswerOneMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const issuer = "https://id.test/realms/r"
		enabled, reads := true, 0
		kc, err := NewKCAdmin(issuer, "", "c", "s")
		if err != nil {
			t.Fatal(err)
		}
		// No listener: a goroutine waiting on the network would stop the test's clock.
		kc.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			body := `{"access_token":"tok","expires_in":300}`
			if r.Method == http.MethodGet {
				reads++
				body = fmt.Sprintf(`{"alias":"google","enabled":%t}`, enabled)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		s := NewService(nil, kc, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{MainIssuer: issuer})
		s.snap.cur = &snapshot{byAlias: map[string]*Provider{}}
		s.seen.put("person||"+actionLoginRefused+"|"+RefusedIdPDisabled, true)
		s.unmarked = known("person")
		guard := func() string {
			s.snap.load = time.Now() // the rules stay fresh: there is no database here
			return s.Guard(context.Background(), &httpx.RequestContext{Sub: "person", Issuer: issuer, Azp: "proxcloud-ui", IdP: "google", SSOScope: true})
		}
		if got := guard(); got != "" || reads != 1 {
			t.Fatalf("enabled: Guard = %q after %d reads", got, reads)
		}
		enabled = false
		time.Sleep(59 * time.Second)
		if got := guard(); got != "" || reads != 1 {
			t.Errorf("59 s after the turn-off: Guard = %q after %d reads, want the kept answer", got, reads)
		}
		time.Sleep(2 * time.Second)
		if got := guard(); got != RefusedIdPDisabled || reads != 2 {
			t.Errorf("61 s after the turn-off: Guard = %q after %d reads, want %q after 2", got, reads, RefusedIdPDisabled)
		}
	})
}

// TD3: an organization that requires SSO counts every address outside its verified domains, look-alikes included.
func TestOutsideRequiredSSO(t *testing.T) {
	s := &Service{}
	s.snap.cur = &snapshot{
		byOrg: map[string]*Provider{
			"enforcing": {Protocol: protoOIDC, Enabled: true, EnforceSSO: true},
			"open":      {Protocol: protoOIDC, Enabled: true},
			"off":       {Protocol: protoOIDC, EnforceSSO: true},
		},
		domainOrg: map[string]string{"corp.example": "enforcing", "open.example": "open"},
	}
	s.snap.load = time.Now()
	for _, tc := range []struct {
		org, email string
		want       bool
	}{
		{"enforcing", "a@corp.example", false},
		{"enforcing", "A@CORP.Example", false},
		{"enforcing", "a@gmail.example", true},
		{"enforcing", "a@open.example", true},
		{"enforcing", "a@\u212aorp.example", true}, // Kelvin sign: not the verified domain
		{"enforcing", "corp.example", true},
		{"open", "a@gmail.example", false},
		{"off", "a@gmail.example", false},
		{"none", "a@gmail.example", false},
	} {
		if got, err := s.OutsideRequiredSSO(context.Background(), tc.org, tc.email); err != nil || got != tc.want {
			t.Errorf("OutsideRequiredSSO(%s, %q) = %v, %v; want %v", tc.org, tc.email, got, err, tc.want)
		}
	}
}
