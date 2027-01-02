//go:build integration

package integration

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const ssoIssuer = "https://id.test/realms/customers"

// fakeKeycloak answers the small part of the Admin API the service uses and remembers instances,
// the realm's settings and flows, and the accounts with their links and credentials.
type fakeKeycloak struct {
	*httptest.Server
	mu          sync.Mutex
	instances   map[string]map[string]any
	mappers     map[string]map[string]fakeIdPMapper // the mappers written, by alias and name
	realm       map[string]any                      // nil: Keycloak answers 404
	flows       []string
	flowsDeny   bool // the flows answer 403 (no view-realm)
	realmDeny   bool // a write of the realm's settings answers 403 (no manage-realm)
	realmPuts   int  // writes of the realm's settings
	users       map[string]*fakeKCUser
	userPutDeny bool            // user writes answer 403
	onUserPut   func()          // runs at each user write
	onRefused   func()          // runs at each user write that is refused
	onUserDel   func()          // runs before a user is deleted
	userDelDeny int             // the status that user deletes answer, 0: they work
	noOrigin    bool            // the realm's user profile has no sso_origin: the realm job has not run
	userReads   map[string]int  // the status of reads without an answer (the body is null), by kind: users (of a provider), federated-identity, credentials
	onPage      func(first int) // runs before a page of a provider's users is read
	onInstance  func()          // runs before an instance is read
	puts        int             // instance writes
	putCode     int             // the status of a refused instance write; 0: it is written
	issuer      string          // the issuer or entity ID the parsed metadata names; "" is https://customer.test
	noCert      bool            // the parsed SAML metadata names no signing certificate
	artifact    string          // the address for artifacts in imported SAML metadata
	onImport    func()          // runs while a metadata document is read
	onMapper    func() bool     // runs once a save wrote the instance, before it writes the mapper; false refuses the mapper
	mapperCode  int             // the status of that refusal; 0: 500

	onUser    atomic.Pointer[func()] // runs before a user is read, without the lock
	afterUser atomic.Pointer[func()] // runs once a user is read, before the answer, without the lock
}

type fakeKCUser struct {
	email     string
	links     []string // provider aliases
	creds     int
	verified  bool
	origin    string // the attribute sso_origin
	createdAt int64
	attrs     map[string][]string
	refused   bool // a write answers 400: the realm's user profile does not allow the name
}

type fakeIdPMapper struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Kind   string            `json:"identityProviderMapper"`
	Config map[string]string `json:"config"`
}

func newFakeKeycloak(t *testing.T) *fakeKeycloak {
	f := &fakeKeycloak{instances: map[string]map[string]any{}, mappers: map[string]map[string]fakeIdPMapper{}, users: map[string]*fakeKCUser{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold := f.onUser.Load(); hold != nil && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/users/") {
			(*hold)()
		}
		if hold := f.afterUser.Load(); hold != nil && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/users/") {
			answer, read := w, httptest.NewRecorder()
			defer func() { // after the unlock below
				(*hold)()
				_, _ = answer.Write(read.Body.Bytes())
			}()
			w = read
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		const realm = "/admin/realms/customers"
		const prefix = realm + "/identity-provider/instances"
		switch {
		case r.URL.Path == realm && r.Method == http.MethodGet:
			if f.realm == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			out := maps.Clone(f.realm)
			if smtp, ok := out["smtpServer"].(map[string]any); ok && smtp["password"] != nil { // masked, as Keycloak does
				out["smtpServer"] = maps.Clone(smtp)
				out["smtpServer"].(map[string]any)["password"] = "**********"
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.URL.Path == realm && r.Method == http.MethodPut:
			if f.realmDeny {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var set map[string]any
			_ = json.NewDecoder(r.Body).Decode(&set)
			f.realmPuts++
			// The settings not named stay, but for these, which Keycloak puts back to its defaults.
			if attrs, ok := f.realm["attributes"].(map[string]any); ok && set["attributes"] == nil {
				maps.Copy(attrs, map[string]any{"parRequestUriLifespan": "60",
					"cibaBackchannelTokenDeliveryMode": "poll", "cibaExpiresIn": "120", "cibaInterval": "5"})
			}
			for k, v := range map[string]any{"oauth2DeviceCodeLifespan": 600.0, "oauth2DevicePollingInterval": 5.0} {
				if set[k] == nil {
					set[k] = v
				}
			}
			maps.Copy(f.realm, set)
		case r.URL.Path == realm+"/authentication/flows":
			if f.flowsDeny {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			out := []map[string]any{}
			for _, alias := range f.flows {
				out = append(out, map[string]any{"alias": alias})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.URL.Path == prefix && r.Method == http.MethodGet:
			out := []map[string]any{}
			for _, rep := range f.instances {
				out = append(out, rep)
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.URL.Path == realm+"/users" && r.Method == http.MethodGet && r.URL.Query().Get("idpAlias") != "":
			first, _ := strconv.Atoi(r.URL.Query().Get("first"))
			if f.onPage != nil {
				f.mu.Unlock() // the hook may talk to this server
				f.onPage(first)
				f.mu.Lock()
			}
			if code := f.userReads["users"]; code != 0 {
				http.Error(w, "null", code)
				return
			}
			// Sorted (Keycloak sorts by username), the page first, max.
			out := []map[string]any{}
			for id, u := range f.users {
				if slices.Contains(u.links, r.URL.Query().Get("idpAlias")) {
					out = append(out, map[string]any{"id": id, "email": u.email, "createdTimestamp": u.createdAt})
				}
			}
			slices.SortFunc(out, func(a, b map[string]any) int { return strings.Compare(a["email"].(string), b["email"].(string)) })
			out = out[min(first, len(out)):]
			if n, err := strconv.Atoi(r.URL.Query().Get("max")); err == nil && n < len(out) {
				out = out[:n]
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.URL.Path == realm+"/users/profile":
			attributes := []map[string]any{{"name": "email"}}
			if !f.noOrigin {
				attributes = append(attributes, map[string]any{"name": "sso_origin"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"attributes": attributes})
		case strings.HasPrefix(r.URL.Path, realm+"/users/") && f.users[strings.Split(strings.TrimPrefix(r.URL.Path, realm+"/users/"), "/")[0]] != nil:
			id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, realm+"/users/"), "/")
			u := f.users[id]
			switch {
			case r.Method == http.MethodDelete && rest == "":
				if f.onUserDel != nil {
					f.onUserDel()
				}
				if f.userDelDeny != 0 {
					w.WriteHeader(f.userDelDeny)
					return
				}
				delete(f.users, id)
			case r.Method == http.MethodGet && rest == "":
				attributes := map[string][]string{"entra_tid": {"kept"}}
				maps.Copy(attributes, u.attrs)
				if u.origin != "" {
					attributes["sso_origin"] = []string{u.origin}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "email": u.email, "emailVerified": u.verified, "attributes": attributes})
			case r.Method == http.MethodPut && rest == "":
				if f.userPutDeny {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if u.refused {
					if f.onRefused != nil {
						f.onRefused()
					}
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var rep struct {
					ID, Email     string
					EmailVerified bool
					Attributes    map[string][]string
				}
				if err := json.NewDecoder(r.Body).Decode(&rep); err != nil || rep.ID != id || rep.Email != u.email || len(rep.Attributes["entra_tid"]) != 1 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				u.verified, u.origin = rep.EmailVerified, strings.Join(rep.Attributes["sso_origin"], ",")
				if f.onUserPut != nil {
					f.mu.Unlock() // the hook may talk to this server
					f.onUserPut()
					f.mu.Lock()
				}
			case f.userReads[rest] != 0:
				http.Error(w, "null", f.userReads[rest])
			case rest == "federated-identity":
				out := []map[string]any{}
				for _, l := range u.links {
					out = append(out, map[string]any{"identityProvider": l})
				}
				_ = json.NewEncoder(w).Encode(out)
			case rest == "credentials":
				out := []map[string]any{}
				for range u.creds {
					out = append(out, map[string]any{"type": "password"})
				}
				_ = json.NewEncoder(w).Encode(out)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token"):
			_, _ = w.Write([]byte(`{"access_token":"t","expires_in":300}`))
		case strings.HasSuffix(r.URL.Path, "/.well-known/openid-configuration"):
			_, _ = w.Write([]byte(`{"issuer":"https://customer.test","authorization_endpoint":"https://customer.test/a","token_endpoint":"https://customer.test/t"}`))
		case strings.HasSuffix(r.URL.Path, "/identity-provider/import-config"):
			key, endpoint, issuer := "issuer", "tokenUrl", cmp.Or(f.issuer, "https://customer.test")
			if r.FormValue("providerId") == "saml" {
				key, endpoint = "idpEntityId", "singleSignOnServiceUrl"
			}
			if f.onImport != nil {
				f.onImport()
			}
			out := map[string]string{key: issuer, endpoint: "https://customer.test/t"}
			if key == "idpEntityId" { // as Keycloak 26.8.4: the check of signatures is on only with a certificate
				if out["validateSignature"] = strconv.FormatBool(!f.noCert); !f.noCert {
					out["signingCertificate"] = "MIIa,MIIb"
				}
				out["artifactResolutionServiceUrl"] = f.artifact
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(r.URL.Path, prefix+"/") && strings.Contains(r.URL.Path, "/mappers"):
			alias, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, prefix+"/"), "/mappers")
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(slices.AppendSeq([]fakeIdPMapper{}, maps.Values(f.mappers[alias])))
				return
			}
			var mapper fakeIdPMapper
			_ = json.NewDecoder(r.Body).Decode(&mapper)
			// Once for a save's groups, for the mark of its accounts, and for each of Entra's claims.
			if (mapper.Name == "idp_groups" || mapper.Name == "sso_origin" || strings.HasPrefix(mapper.Name, "entra_")) && f.onMapper != nil {
				f.mu.Unlock() // the hook may talk to this server
				ok := f.onMapper()
				f.mu.Lock()
				if !ok {
					w.WriteHeader(cmp.Or(f.mapperCode, http.StatusInternalServerError))
					return
				}
			}
			mapper.ID = mapper.Name
			if f.mappers[alias] == nil {
				f.mappers[alias] = map[string]fakeIdPMapper{}
			}
			f.mappers[alias][mapper.Name] = mapper
		case r.URL.Path == prefix && r.Method == http.MethodPost:
			var rep map[string]any
			_ = json.NewDecoder(r.Body).Decode(&rep)
			if !f.hasFlow(rep) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			f.instances[rep["alias"].(string)] = rep
		case strings.HasPrefix(r.URL.Path, prefix+"/"):
			alias := strings.TrimPrefix(r.URL.Path, prefix+"/")
			switch r.Method {
			case http.MethodGet:
				if hook := f.onInstance; hook != nil {
					f.onInstance = nil // once: the hook may talk to this server
					f.mu.Unlock()
					hook()
					f.mu.Lock()
				}
				if rep, ok := f.instances[alias]; ok {
					_ = json.NewEncoder(w).Encode(rep)
				} else {
					w.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				if f.putCode != 0 {
					w.WriteHeader(f.putCode)
					return
				}
				var rep map[string]any
				_ = json.NewDecoder(r.Body).Decode(&rep)
				if !f.hasFlow(rep) {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				f.instances[alias] = rep
				f.puts++
			case http.MethodDelete:
				delete(f.instances, alias)
				delete(f.mappers, alias)
			}
		case r.URL.Path == realm+"/users":
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// hasFlow: Keycloak refuses (500) an instance that names a first-login flow the realm does not have. The
// stock flow is always there.
func (f *fakeKeycloak) hasFlow(rep map[string]any) bool {
	flow, _ := rep["firstBrokerLoginFlowAlias"].(string)
	return flow == "" || flow == "first broker login" || slices.Contains(f.flows, flow)
}

type ssoEnv struct {
	db    *pgdoc.DB
	svc   *sso.Service
	orgs  *org.Repo
	users *user.Repo
	repo  *sso.Repo
	kc    *fakeKeycloak
	txt   map[string][]string
	added map[string][]string // the project ids Provision asked for, by sub
	mu    sync.Mutex
}

// AddMemberToOrgProjects stands in for the project service: it records what Provision asks for.
func (e *ssoEnv) AddMemberToOrgProjects(_ context.Context, _, sub string, ids []string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.added[sub] = ids
	return nil
}

func newSSOEnv(t *testing.T) *ssoEnv {
	t.Helper()
	return newSSOEnvOn(t, freshPG(t))
}

func newSSOEnvOn(t *testing.T, db *pgdoc.DB) *ssoEnv {
	t.Helper()
	return newSSOEnvWithProjects(t, db, nil)
}

func newSSOEnvWithProjects(t *testing.T, db *pgdoc.DB, projects org.ProjectMemberAdder) *ssoEnv {
	t.Helper()
	ctx := context.Background()
	e := &ssoEnv{db: db, orgs: org.NewRepo(db), users: user.NewRepo(db), repo: sso.NewRepo(db), kc: newFakeKeycloak(t), txt: map[string][]string{}, added: map[string][]string{}}
	for _, ensure := range []func(context.Context) error{e.orgs.EnsureIndexes, e.users.EnsureIndexes, e.repo.EnsureIndexes} {
		if err := ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.C("client_api_keys").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	kc, err := sso.NewKCAdmin(ssoIssuer, e.kc.URL+"/realms/customers", "proxcloud-idp-admin", "s")
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if projects == nil {
		projects = e
	}
	e.svc = sso.NewService(e.repo, kc, textcrypt.New("test-key"), e.orgs, org.NewPolicy(e.orgs), e.users,
		audit.NewService(audit.NewRepo(db), log), db.C("client_api_keys"), projects, log, sso.Options{
			MainIssuer:      ssoIssuer,
			OperatorClients: []string{"proxcloud-admin", ""}, // the Admin API client is not set up
			ReservedDomains: []string{"ops.test"},
			AllowInternal:   true,
			LookupTXT: func(_ context.Context, name string) ([]string, error) {
				e.mu.Lock()
				defer e.mu.Unlock()
				return e.txt[name], nil
			},
		})
	return e
}

func (e *ssoEnv) setTXT(domain, value string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.txt["_proxcloud-challenge."+domain] = append(e.txt["_proxcloud-challenge."+domain], value)
}

func (e *ssoEnv) org(t *testing.T, name, ownerSub string) string {
	t.Helper()
	o, err := e.orgs.Insert(context.Background(), &org.Organization{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.AddMember(context.Background(), o.ID, ownerSub, rbac.RoleOwner); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

// verified claims and verifies a domain for an org.
func (e *ssoEnv) verified(t *testing.T, orgID, domain string) {
	t.Helper()
	ctx := context.Background()
	d, err := e.svc.ClaimDomain(ctx, &user.User{Sub: "actor"}, orgID, domain)
	if err != nil {
		t.Fatal(err)
	}
	e.setTXT(domain, d.Token)
	if _, err := e.svc.VerifyDomain(ctx, &user.User{Sub: "actor"}, orgID, domain); err != nil {
		t.Fatal(err)
	}
}

func (e *ssoEnv) configure(t *testing.T, orgID string, mutate func(*sso.PutRequest)) *sso.Provider {
	t.Helper()
	req := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration", ClientID: "c", ClientSecret: "s3cret",
		ProviderName: "IdP", AutoProvision: true, TrustEmail: true, Enabled: true, DefaultRole: rbac.RoleMember}
	if mutate != nil {
		mutate(&req)
	}
	p, err := e.svc.Put(context.Background(), &user.User{Sub: "actor"}, orgID, req)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func brokered(sub, alias, email string, groups ...string) *httpx.RequestContext {
	return &httpx.RequestContext{Sub: sub, Email: email, EmailVerified: true, Issuer: ssoIssuer, Azp: "proxcloud-ui", IdP: alias, IdPGroups: groups, SSOScope: true}
}

func local(sub, email string) *httpx.RequestContext {
	return &httpx.RequestContext{Sub: sub, Email: email, EmailVerified: true, Issuer: ssoIssuer, Azp: "proxcloud-ui", SSOScope: true}
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	he, ok := err.(*httpx.HTTPError)
	if !ok || he.Status != status {
		t.Fatalf("want status %d, got %v", status, err)
	}
}

func TestSSODomainClaims(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	actor := &user.User{Sub: "actor"}
	a, b := e.org(t, "A", "owner-a"), e.org(t, "B", "owner-b")

	if _, err := e.svc.ClaimDomain(ctx, actor, a, "ops.test"); err == nil {
		t.Fatal("reserved domain accepted")
	}
	if _, err := e.svc.ClaimDomain(ctx, actor, a, "x.ops.test"); err == nil {
		t.Fatal("subdomain of a reserved domain accepted")
	}
	da, err := e.svc.ClaimDomain(ctx, actor, a, "shared.test")
	if err != nil {
		t.Fatal(err)
	}
	db, err := e.svc.ClaimDomain(ctx, actor, b, "shared.test")
	if err != nil {
		t.Fatal("a pending claim must not block another org:", err)
	}
	if da.Token == db.Token {
		t.Fatal("tokens must differ per claim")
	}
	if _, err := e.svc.VerifyDomain(ctx, actor, a, "shared.test"); err == nil {
		t.Fatal("verified without a record")
	}
	e.setTXT("shared.test", db.Token)
	if _, err := e.svc.VerifyDomain(ctx, actor, a, "shared.test"); err == nil {
		t.Fatal("verified with another org's token")
	}
	e.setTXT("shared.test", da.Token)

	// Both orgs have a valid record: the unique index lets exactly one win, even concurrently.
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, id := range []string{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = e.svc.VerifyDomain(ctx, actor, id, "shared.test")
		}()
	}
	wg.Wait()
	if (results[0] == nil) == (results[1] == nil) {
		t.Fatalf("exactly one org must win: %v / %v", results[0], results[1])
	}
	loser := a
	if results[0] == nil {
		loser = b
	}
	if _, err := e.svc.ClaimDomain(ctx, actor, loser, "shared.test"); err == nil {
		// the loser already holds a pending row; the verified owner still refuses it
		t.Fatal("verified domain must refuse another org")
	} else {
		wantStatus(t, err, http.StatusConflict)
		if strings.Contains(err.Error(), "A") && strings.Contains(err.Error(), a) {
			t.Fatal("error names the other org")
		}
	}
}

func TestSSOConfigGuardsRoles(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "A", "actor")
	if _, err := e.orgs.InsertRole(ctx, &org.Role{OrganizationID: id, Name: "IAM", Permissions: []string{"iam:*"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.InsertRole(ctx, &org.Role{OrganizationID: id, Name: "WILD", Permissions: []string{"organization:*"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.InsertRole(ctx, &org.Role{OrganizationID: id, Name: "OK", Permissions: []string{"organization:read"}}); err != nil {
		t.Fatal(err)
	}
	base := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/x/.well-known/openid-configuration", ClientID: "c", ClientSecret: "s", Enabled: true}
	for name, mutate := range map[string]func(*sso.PutRequest){
		"owner default":  func(r *sso.PutRequest) { r.DefaultRole = rbac.RoleOwner },
		"admin default":  func(r *sso.PutRequest) { r.DefaultRole = rbac.RoleAdmin },
		"iam group":      func(r *sso.PutRequest) { r.GroupRoleMap = map[string]string{"g": "IAM"} },
		"wildcard group": func(r *sso.PutRequest) { r.GroupRoleMap = map[string]string{"g": "WILD"} },
		"admin group":    func(r *sso.PutRequest) { r.GroupRoleMap = map[string]string{"g": rbac.RoleAdmin} },
		"unknown role":   func(r *sso.PutRequest) { r.DefaultRole = "NOPE" },
		"too many glass": func(r *sso.PutRequest) { r.BreakGlassSubs = []string{"a", "b", "c"} },
		"glass non owner": func(r *sso.PutRequest) {
			r.BreakGlassSubs = []string{"stranger"}
		},
		"enforce no domain": func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"actor"} },
	} {
		req := base
		mutate(&req)
		if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	e.verified(t, id, "a.test")
	if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, sso.PutRequest{Protocol: "oidc", DiscoveryURL: base.DiscoveryURL, ClientID: "c", ClientSecret: "s", Enabled: true, EnforceSSO: true}); err == nil {
		t.Error("enforce without break-glass accepted")
	}
	p := e.configure(t, id, func(r *sso.PutRequest) { r.GroupRoleMap = map[string]string{"g": "OK"} })
	if strings.Contains(p.ClientSecretEnc, "s3cret") || p.ClientSecretEnc == "" {
		t.Fatalf("secret not encrypted: %q", p.ClientSecretEnc)
	}
	var stored struct {
		ClientSecretEnc string `json:"clientSecretEnc"`
	}
	if _, err := e.db.C("org_identity_provider").FindOne(ctx, pgdoc.M{"alias": p.Alias}, &stored); err != nil || strings.Contains(stored.ClientSecretEnc, "s3cret") {
		t.Fatalf("stored secret: %q %v", stored.ClientSecretEnc, err)
	}
	if e.kc.instances[p.Alias]["hideOnLogin"] != true {
		t.Fatal("broker must be hidden on the login page")
	}
}

func TestSSORoleGrantsWithinOwn(t *testing.T) {
	f := newAuthzFixture(t)
	e := newSSOEnvOn(t, f.db)
	sso.NewHandler(e.svc, f.orgPolicy, e.users, ssoIssuer, nil).Routes(f.router)
	id := f.org("Acme", map[string]string{"owner": rbac.RoleOwner})
	path := "/organizations/" + id
	for _, role := range []string{
		`{"name":"ROLES","permissions":["organization:manage_roles","organization:read"]}`,
		`{"name":"READER","permissions":["organization:read"]}`,
		`{"name":"AUDITOR","permissions":["organization:audit"]}`,
	} {
		f.want("owner", http.MethodPost, path+"/roles", role, 200)
	}
	f.person("editor")
	if _, err := f.orgs.AddMember(t.Context(), id, "editor", "ROLES"); err != nil {
		t.Fatal(err)
	}
	path += "/sso"
	base := `{"protocol":"oidc","discoveryUrl":"` + e.kc.URL + `/x/.well-known/openid-configuration","clientId":"c","clientSecret":"s","enabled":true,"autoProvision":true,`
	byDefault := `"defaultRole":"AUDITOR"}`
	byGroup := `"groupRoleMap":{"staff":"MEMBER","audit":"AUDITOR"}}`
	e.verified(t, id, "a.test")
	for _, mapping := range []string{byDefault, byGroup} {
		code, body := f.do("editor", http.MethodPut, path, base+mapping)
		if code != 403 || !strings.Contains(body, `"permission":"organization:audit"`) || !strings.Contains(body, "View audit logs") {
			t.Errorf("%s: expected 403 naming the missing audit permission, got status %d", mapping, code)
		}
	}
	if len(e.kc.instances) != 0 {
		t.Fatal("a refused save configured the provider")
	}
	f.want("editor", http.MethodPut, path, base+`"defaultRole":"READER","groupRoleMap":{"staff":"MEMBER"}}`, 200)

	// The form submits the whole mapping even when only the display name changed.
	f.want("owner", http.MethodPut, path, base+byGroup, 200)
	f.want("editor", http.MethodPut, path, base+`"providerName":"Work",`+byGroup, 200)
	f.want("editor", http.MethodPut, path, base+`"groupRoleMap":{"others":"AUDITOR"}}`, 403)
	f.want("editor", http.MethodPut, path, base+`"groupsClaim":"other",`+byGroup, 403)
	f.want("editor", http.MethodPut, path, base+byDefault, 403)

	// Turning on provisioning, or a provider that provisions, puts the unchanged mapping into effect.
	noProvision := strings.Replace(base, `"autoProvision":true`, `"autoProvision":false`, 1)
	disabled := strings.Replace(base, `"enabled":true`, `"enabled":false`, 1)
	bothOff := strings.Replace(noProvision, `"enabled":true`, `"enabled":false`, 1)
	for _, off := range []string{noProvision, disabled, bothOff} {
		f.want("owner", http.MethodPut, path, base+byGroup, 200)
		f.want("editor", http.MethodPut, path, off+byGroup, 200)
		f.want("editor", http.MethodPut, path, off+`"providerName":"Work",`+byGroup, 200)
		f.want("editor", http.MethodPut, path, base+byGroup, 403)
		if p, err := e.repo.ProviderForOrg(t.Context(), id); err != nil || p.Enabled && p.AutoProvision {
			t.Fatalf("a refused save put the mapping into effect: %+v %v", p, err)
		}
	}
	f.want("editor", http.MethodPut, path, disabled+byGroup, 403) // provisioning on, for whoever enables it next
	f.want("editor", http.MethodPut, path, noProvision+byGroup, 200)
	f.want("owner", http.MethodPut, path, base+byGroup, 200)
	f.want("editor", http.MethodPut, path, base+`"providerName":"Work",`+byGroup, 200)

	// A new domain would extend the owner's mapping to new people.
	d, err := e.svc.ClaimDomain(t.Context(), &user.User{Sub: "editor"}, id, "b.test")
	if err != nil {
		t.Fatal(err)
	}
	e.setTXT(d.Domain, d.Token)
	verify := path + "/domains/b.test/verify"
	f.want("editor", http.MethodPost, verify, "", 403)
	f.want("owner", http.MethodPost, verify, "", 200)
	f.want("editor", http.MethodPost, verify, "", 200)

	// Dropping a group would give its members the stronger default.
	f.want("owner", http.MethodPut, path, base+`"groupRoleMap":{"staff":"MEMBER"},`+byDefault, 200)
	f.want("editor", http.MethodPut, path, base+byDefault, 403)
	f.want("owner", http.MethodPut, path, base+byDefault, 200)
	f.want("editor", http.MethodPut, path, base+`"providerName":"Work",`+byDefault, 200)
	f.want("editor", http.MethodDelete, path, "", 200)
	f.want("editor", http.MethodPut, path, base+byDefault, 403)
}

func TestSSOGuardDomainGateAndBinding(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	acme, evil := e.org(t, "Acme", "acme-owner"), e.org(t, "Evil", "evil-owner")
	e.verified(t, acme, "acme.test")
	e.verified(t, evil, "evil.test")
	pa, pe := e.configure(t, acme, nil), e.configure(t, evil, nil)

	if c := e.svc.Guard(ctx, brokered("u1", pa.Alias, "alice@acme.test")); c != "" {
		t.Fatalf("own domain refused: %s", c)
	}
	if c := e.svc.Guard(ctx, brokered("u2", pe.Alias, "ceo@acme.test")); c != sso.RefusedDomain {
		t.Fatalf("foreign domain: %q", c)
	}
	unverified := brokered("u1", pa.Alias, "alice@acme.test")
	unverified.EmailVerified = false
	if c := e.svc.Guard(ctx, unverified); c != sso.RefusedDomain {
		t.Fatalf("unverified email: %q", c)
	}
	if c := e.svc.Guard(ctx, brokered("u3", "org-unknown", "a@acme.test")); c != sso.RefusedIdPDisabled {
		t.Fatalf("unknown alias: %q", c)
	}

	// Bound to acme: the evil IdP may not reach this account, even asserting a clean evil address.
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "bound", Email: "bob@acme.test", EmailVerified: true, IdP: pa.Alias}); err != nil {
		t.Fatal(err)
	}
	if c := e.svc.Guard(ctx, brokered("bound", pe.Alias, "bob@evil.test")); c != sso.RefusedIdPMismatch {
		t.Fatalf("bound account, other IdP: %q", c)
	}
	// Unbound local account outside the IdP's domains: the rewritten claim must not unlock it, and
	// this has to hold in the very first minute of the account's life (no cached negative).
	if c := e.svc.Guard(ctx, local("fresh", "fresh@plain.test")); c != "" {
		t.Fatalf("local user: %q", c)
	}
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "fresh", Email: "fresh@plain.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	if c := e.svc.Guard(ctx, brokered("fresh", pe.Alias, "fresh@evil.test")); c != sso.RefusedIdPMismatch {
		t.Fatalf("unbound local account, foreign IdP: %q", c)
	}
	// A local account inside the org's own domain may be claimed by that org's IdP.
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "linked", Email: "carol@acme.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	if c := e.svc.Guard(ctx, brokered("linked", pa.Alias, "carol@acme.test")); c != "" {
		t.Fatalf("own domain, local account: %q", c)
	}

	// Operator client: a brokered session is refused, a local one passes. Other realms are untouched.
	op := brokered("u1", pa.Alias, "alice@acme.test")
	op.Azp = "proxcloud-admin"
	if c := e.svc.Guard(ctx, op); c != sso.RefusedOperator {
		t.Fatalf("operator client: %q", c)
	}
	other := brokered("u1", pe.Alias, "x@acme.test")
	other.Issuer = "https://id.test/realms/operators"
	if c := e.svc.Guard(ctx, other); c != "" {
		t.Fatalf("other realm: %q", c)
	}
	// A token that cannot say whether it was brokered is refused.
	noScope := local("u9", "z@plain.test")
	noScope.SSOScope = false
	if c := e.svc.Guard(ctx, noScope); c != sso.RefusedScopeMissing {
		t.Fatalf("missing scope: %q", c)
	}
}

func TestSSOBasicRoleSwitch(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "actor")
	e.verified(t, id, "acme.test")
	on := false
	e.orgs.SetAccessSwitches(func(context.Context) (platformconfig.Access, error) {
		return platformconfig.Access{Grants: on}, nil
	})
	actor := &user.User{Sub: "actor"}
	req := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration", ClientID: "c", ClientSecret: "test-secret",
		ProviderName: "IdP", AutoProvision: true, TrustEmail: true, Enabled: true, DefaultRole: rbac.RoleBasic}
	_, err := e.svc.Put(ctx, actor, id, req)
	wantStatus(t, err, http.StatusForbidden)
	on = true
	p, err := e.svc.Put(ctx, actor, id, req)
	if err != nil || p.DefaultRole != rbac.RoleBasic {
		t.Fatalf("save Basic with grants on: %v", err)
	}
	on = false
	req.ProviderName = "New provider label"
	req.ClientSecret = ""
	if _, err := e.svc.Put(ctx, actor, id, req); err != nil {
		t.Fatalf("edit an unchanged mapping with grants off: %v", err)
	}
	req.GroupRoleMap = map[string]string{"technicians": rbac.RoleBasic}
	_, err = e.svc.Put(ctx, actor, id, req)
	wantStatus(t, err, http.StatusForbidden)
	alice := &user.User{Sub: "alice", Email: "alice@acme.test"}
	if err := e.svc.Provision(ctx, brokered(alice.Sub, p.Alias, alice.Email), alice); err != nil {
		t.Fatal(err)
	}
	m, err := e.orgs.FindMember(ctx, id, alice.Sub)
	if err != nil || m == nil || m.Role() != rbac.RoleBasic {
		t.Fatalf("saved SSO mapping did not provision Basic: %+v, %v", m, err)
	}
}

func TestSSOProvisionNeverOverwritesAndRechecksRole(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "actor")
	e.verified(t, id, "acme.test")
	role, err := e.orgs.InsertRole(ctx, &org.Role{OrganizationID: id, Name: "DEV", Permissions: []string{"organization:read"}})
	if err != nil {
		t.Fatal(err)
	}
	p := e.configure(t, id, func(r *sso.PutRequest) { r.GroupRoleMap = map[string]string{"devs": "DEV"} })

	alice := &user.User{Sub: "alice", Email: "alice@acme.test"}
	if err := e.svc.Provision(ctx, brokered("alice", p.Alias, alice.Email, "devs"), alice); err != nil {
		t.Fatal(err)
	}
	m, _ := e.orgs.FindMember(ctx, id, "alice")
	if m == nil || m.Role() != "DEV" {
		t.Fatalf("member: %+v", m)
	}
	if err := e.orgs.UpdateMemberRole(ctx, id, "alice", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Provision(ctx, brokered("alice", p.Alias, alice.Email, "devs"), alice); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.orgs.FindMember(ctx, id, "alice"); m.Role() != rbac.RoleMember {
		t.Fatalf("existing membership overwritten: %s", m.Role())
	}

	// The mapped role turns into an admin role after configuration: nobody new gets it.
	role.Permissions = []string{"organization:read", "organization:manage_members"}
	if err := e.orgs.SaveRole(ctx, role); err != nil {
		t.Fatal(err)
	}
	bob := &user.User{Sub: "bob", Email: "bob@acme.test"}
	if err := e.svc.Provision(ctx, brokered("bob", p.Alias, bob.Email, "devs"), bob); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.orgs.FindMember(ctx, id, "bob"); m != nil {
		t.Fatalf("role that became admin was granted: %+v", m)
	}
	// A local login provisions nothing.
	carol := &user.User{Sub: "carol", Email: "carol@acme.test"}
	if err := e.svc.Provision(ctx, local("carol", carol.Email), carol); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.orgs.FindMember(ctx, id, "carol"); m != nil {
		t.Fatal("local login was provisioned")
	}
}

func TestSSOEnforceAndBreakGlass(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "owner")
	if _, err := e.orgs.AddMember(ctx, id, "outsider", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.AddMember(ctx, id, "second-owner", rbac.RoleOwner); err != nil {
		t.Fatal(err)
	}
	e.verified(t, id, "acme.test")
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "patuser", Email: "pat@acme.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.AddMember(ctx, id, "patuser", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.C("client_api_keys").InsertOne(ctx, pgdoc.M{"_id": "pkabc", "sub": "patuser", "secretKey": "x"}); err != nil {
		t.Fatal(err)
	}
	p := e.configure(t, id, func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"owner"} })

	pat := &httpx.RequestContext{Sub: "patuser", Issuer: ssoIssuer, PAT: true}
	cases := []struct {
		name string
		rc   *httpx.RequestContext
		want string
	}{
		{"through the IdP", brokered("sso-user", p.Alias, "alice@acme.test"), ""},
		{"local in the domain", local("loc", "loc@acme.test"), sso.RefusedRequired},
		// Added by email, never through the IdP: the organization's rule is not theirs (see
		// TestSSOEnforcementDoesNotReachPeopleAnOrganizationMerelyAdded).
		{"local member with an outside address", local("outsider", "x@plain.test"), ""},
		{"unrelated local user", local("other", "x@plain.test"), ""},
		{"break-glass owner", local("owner", "boss@acme.test"), ""},
		{"second owner, not break-glass", local("second-owner", "two@acme.test"), sso.RefusedRequired},
		{"API token of a member", pat, sso.RefusedRequired},
	}
	for _, c := range cases {
		if got := e.svc.Guard(ctx, c.rc); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	if n, _ := e.db.C("client_api_keys").Count(ctx, pgdoc.M{"sub": "patuser"}); n != 0 {
		t.Error("turning enforcement on must revoke member API tokens")
	}

	// A demoted break-glass owner loses the bypass immediately.
	if err := e.orgs.UpdateMemberRole(ctx, id, "owner", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	if got := e.svc.Guard(ctx, local("owner", "boss@acme.test")); got != sso.RefusedRequired {
		t.Errorf("demoted owner: %q", got)
	}

	// Operator emergency stop: logins refused, enforcement lifted, and the org cannot undo it.
	if err := e.svc.OperatorSetDisabled(ctx, "op", id, true); err != nil {
		t.Fatal(err)
	}
	if got := e.svc.Guard(ctx, brokered("sso-user", p.Alias, "alice@acme.test")); got != sso.RefusedIdPDisabled {
		t.Errorf("disabled IdP: %q", got)
	}
	if got := e.svc.Guard(ctx, local("loc", "loc@acme.test")); got != "" {
		t.Errorf("enforcement must not outlive the IdP: %q", got)
	}
	if d := e.svc.Discover(ctx, "alice@acme.test"); d.Found {
		t.Error("disabled IdP discovered")
	}
	if e.kc.instances[p.Alias]["enabled"] != false {
		t.Error("Keycloak instance still on")
	}
	_, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/x/.well-known/openid-configuration", ClientID: "c", Enabled: true})
	wantStatus(t, err, http.StatusForbidden)
}

// An organization adds a member by email, with no consent from that person. Enforcement by membership let any
// organization lock such a person out of every organization they belong to, and delete their API tokens, by adding
// them and switching enforcement on. Enforcement reaches only whom the organization has a claim on: accounts its
// IdP provisioned and addresses in its verified domains.
func TestSSOEnforcementDoesNotReachPeopleAnOrganizationMerelyAdded(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	keys := e.db.C("client_api_keys")
	tokens := func(sub string) int64 {
		n, err := keys.Count(ctx, pgdoc.M{"sub": sub})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	mint := func(sub string) {
		if _, err := keys.InsertOne(ctx, pgdoc.M{"sub": sub, "secretKey": "x"}); err != nil {
			t.Fatal(err)
		}
	}
	evil := e.org(t, "Evil", "evil-owner")
	e.verified(t, evil, "evil.test")
	p := e.configure(t, evil, nil) // on, not enforcing yet

	// The victim: their own address, their own account, a member of their own organization, an API token.
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "victim", Email: "v@victim.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	home := e.org(t, "Home", "victim")
	mint("victim")
	// Evil's own people: one in its domain, one its IdP provisioned who has since taken an outside address.
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "staff", Email: "s@evil.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "bound", Email: "b@evil.test", EmailVerified: true, IdP: p.Alias}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "bound", Email: "b@plain.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"victim", "staff", "bound"} {
		if _, err := e.orgs.AddMember(ctx, evil, sub, rbac.RoleMember); err != nil { // what POST /organizations/{id}/member does
			t.Fatal(err)
		}
	}
	mint("staff")
	mint("bound")

	e.configure(t, evil, func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"evil-owner"} })

	if got := e.svc.Guard(ctx, local("victim", "v@victim.test")); got != "" {
		t.Fatalf("a person the organization merely added is locked out: %q", got)
	}
	if got := e.svc.Guard(ctx, &httpx.RequestContext{Sub: "victim", Issuer: ssoIssuer, PAT: true}); got != "" {
		t.Fatalf("their API token is refused: %q", got)
	}
	if tokens("victim") != 1 {
		t.Fatal("turning enforcement on deleted the API tokens of a person the organization merely added")
	}
	// Enforcement still holds for the organization's own people, with a password and with a token.
	if got := e.svc.Guard(ctx, local("staff", "s@evil.test")); got != sso.RefusedRequired {
		t.Fatalf("a member in the verified domain: %q", got)
	}
	if got := e.svc.Guard(ctx, local("bound", "b@plain.test")); got != sso.RefusedRequired {
		t.Fatalf("an account the IdP provisioned, with an outside address: %q", got)
	}
	if got := e.svc.Guard(ctx, &httpx.RequestContext{Sub: "bound", Issuer: ssoIssuer, PAT: true}); got != sso.RefusedRequired {
		t.Fatalf("the API token of an account the IdP provisioned: %q", got)
	}
	if got := e.svc.Guard(ctx, brokered("bound", p.Alias, "b@evil.test")); got != "" {
		t.Fatalf("through the IdP: %q", got)
	}
	if tokens("staff") != 0 || tokens("bound") != 0 {
		t.Fatalf("enforcement left the tokens of the organization's own people: staff=%d bound=%d", tokens("staff"), tokens("bound"))
	}

	// Removal: the organization's own people lose their tokens, the person it merely added keeps theirs.
	mint("staff")
	for _, sub := range []string{"victim", "staff"} {
		if err := e.orgs.RemoveMember(ctx, evil, sub); err != nil {
			t.Fatal(err)
		}
		e.svc.OnMemberRemoved(ctx, evil, sub)
	}
	if tokens("victim") != 1 {
		t.Fatal("removing a merely added person deleted their API tokens")
	}
	if tokens("staff") != 0 {
		t.Fatal("removing a covered member kept their API tokens")
	}
	if m, _ := e.orgs.FindMember(ctx, home, "victim"); m == nil {
		t.Fatal("the victim's own organization membership changed")
	}
}

// When a table of tokens cannot be emptied, enforcement is not on with tokens left that would live again once it is lifted: the owner is told,
// and saves it again.
func TestSSOEnforcementBeginsWithTheTokensGone(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	e.verified(t, id, "acme.test")
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "staff", Email: "s@acme.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.AddMember(ctx, id, "staff", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	e.configure(t, id, nil)
	left := func() (n int64) {
		for _, table := range []string{"client_api_keys", "registry_tokens", "access_tokens"} {
			c, err := e.db.C(table).Count(ctx, pgdoc.M{})
			if err != nil {
				t.Fatal(err)
			}
			n += c
		}
		return n
	}
	req := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration", ClientID: "c", ProviderName: "IdP", Enabled: true,
		DefaultRole: rbac.RoleMember, EnforceSSO: true, BreakGlassSubs: []string{"owner"}}
	pat := &httpx.RequestContext{Sub: "staff", Issuer: ssoIssuer, PAT: true}
	for _, table := range []string{"registry_tokens", "client_api_keys", "access_tokens"} {
		for _, into := range []string{"client_api_keys", "registry_tokens", "access_tokens"} {
			row := pgdoc.M{"sub": "staff"}
			if into == "access_tokens" {
				row = pgdoc.M{"principal": pgdoc.M{"type": "user", "id": "staff"}}
			}
			if _, err := e.db.C(into).InsertOne(ctx, row); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.db.Pool.Exec(ctx, `CREATE OR REPLACE FUNCTION no_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'out of order'; END $$;
			CREATE TRIGGER no_delete BEFORE DELETE ON "`+table+`" FOR EACH ROW EXECUTE FUNCTION no_delete()`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req); err == nil {
			t.Errorf("%s keeps its tokens, and the owner is not told", table)
		}
		if p, err := e.repo.ProviderForOrg(ctx, id); err != nil || p.EnforceSSO || left() != 3 || e.svc.Guard(ctx, pat) != "" {
			t.Errorf("%s: half of it was done: required %t, %d tokens, %v", table, p != nil && p.EnforceSSO, left(), err)
		}
		if _, err := e.db.Pool.Exec(ctx, `DROP TRIGGER no_delete ON "`+table+`"`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req); err != nil {
			t.Fatal(err)
		}
		if left() != 0 || e.svc.Guard(ctx, pat) != sso.RefusedRequired {
			t.Errorf("%s: saved again, %d tokens are left", table, left())
		}
		e.configure(t, id, nil)
	}
	mustInsert(t, e.db, "access_tokens", pgdoc.M{"madeBy": "staff", "principal": pgdoc.M{"type": "service_account", "id": "machine"}})
	if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req); err != nil {
		t.Fatal(err)
	}
	machine := &httpx.RequestContext{Sub: "machine", Issuer: ssoIssuer, PAT: true, ProjectToken: &httpx.ProjectToken{ServiceAccount: &httpx.ServiceAccount{ID: "machine"}}}
	if left() != 1 || e.svc.Guard(ctx, machine) != "" || e.svc.Guard(ctx, pat) != sso.RefusedRequired {
		t.Fatal("organization sign-in rules apply only to people, not their service accounts")
	}
}

func TestSSODiscoverReconcileDelete(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "owner")
	if d := e.svc.Discover(ctx, "a@acme.test"); d.Found {
		t.Fatal("found before anything exists")
	}
	if _, err := e.svc.ClaimDomain(ctx, &user.User{Sub: "actor"}, id, "acme.test"); err != nil {
		t.Fatal(err)
	}
	p := e.configure(t, id, nil)
	if d := e.svc.Discover(ctx, "a@acme.test"); d.Found {
		t.Fatal("unverified domain discovered")
	}
	e.verified(t, id, "acme.test")
	d := e.svc.Discover(ctx, "a@ACME.test")
	if !d.Found || d.Alias != p.Alias || strings.Contains(d.Alias, id) {
		t.Fatalf("discover: %+v", d)
	}

	// A provider from an older installation gets both provenance mappers without a save.
	scoped := "idp_groups." + p.Alias
	e.kc.mu.Lock()
	delete(e.kc.mappers[p.Alias], "idp_groups_alias")
	delete(e.kc.mappers[p.Alias], scoped)
	e.kc.mu.Unlock()
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	mappers := e.kc.mappers[p.Alias]
	if mappers["idp_groups_alias"].Config["attribute.value"] != p.Alias || mappers[scoped].Config["user.attribute"] != scoped {
		t.Fatal("reconcile did not restore both provenance mappers")
	}

	// A broker lost from Keycloak comes back from the stored secret.
	e.kc.mu.Lock()
	delete(e.kc.instances, p.Alias)
	delete(e.kc.mappers, p.Alias)
	e.kc.mu.Unlock()
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, ok := e.kc.instances[p.Alias]["config"].(map[string]any)
	if !ok || cfg["clientSecret"] != "s3cret" {
		t.Fatalf("recreated with config %v", e.kc.instances[p.Alias])
	}

	// Delete removes the broker and releases the bindings.
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "bound", Email: "b@acme.test", EmailVerified: true, IdP: p.Alias}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Delete(ctx, &user.User{Sub: "actor"}, id); err != nil {
		t.Fatal(err)
	}
	if _, found := e.kc.instances[p.Alias]; found {
		t.Fatal("broker left in Keycloak")
	}
	if u, _ := e.users.FindBySub(ctx, "bound"); u.SSOAlias != "" {
		t.Fatalf("binding kept: %s", u.SSOAlias)
	}
}

// Every provider gets the mappers for groups and for the mark of the accounts it makes. Only one with guest access whose issuer is one Entra tenant gets those for Entra's claims, also when its
// instance is made again. The setting stays when a save does not name it.
func TestSSOEntraMappers(t *testing.T) {
	const tenant = "aaaaaaaa-0000-4000-8000-00000000000a"
	groups := []string{"idp_groups", "sso_origin"}
	all := []string{"idp_groups", "sso_origin", "entra_tid", "entra_oid", "entra_idp", "entra_email", "entra_edov"}
	for _, c := range []struct {
		name, issuer string
		want         []string // with guest access
	}{
		{"entra", "https://login.microsoftonline.com/" + tenant + "/v2.0", all},
		{"another provider", "https://customer.test", groups},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSSOEnv(t)
			ctx := context.Background()
			id := e.org(t, "Acme", "owner")
			e.kc.issuer = c.issuer
			lose := func() {
				e.kc.mu.Lock()
				defer e.kc.mu.Unlock()
				clear(e.kc.instances)
				clear(e.kc.mappers)
			}
			written := func(alias string) []string {
				e.kc.mu.Lock()
				defer e.kc.mu.Unlock()
				return slices.Sorted(maps.Keys(e.kc.mappers[alias]))
			}
			// Every provider also has the two mappers that say which provider wrote the groups.
			complete := func(alias string, names []string) []string {
				return slices.Sorted(slices.Values(append([]string{"idp_groups_alias", "idp_groups." + alias}, names...)))
			}
			save := func() *sso.Provider {
				return e.configure(t, id, func(r *sso.PutRequest) {
					r.DiscoveryURL = e.kc.URL + "/" + tenant + "/v2.0/.well-known/openid-configuration"
				})
			}
			p := save()
			if got := written(p.Alias); !slices.Equal(got, complete(p.Alias, groups)) {
				t.Fatalf("without guest access: %v", got)
			}

			lose()
			_, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, sso.PutRequest{Protocol: p.Protocol,
				DiscoveryURL: p.DiscoveryURL, ClientID: p.ClientID, Enabled: true, GuestAccess: new(sso.GuestsInvited)})
			if c.name == "another provider" {
				wantStatus(t, err, http.StatusBadRequest)
			} else if err != nil {
				t.Fatal(err)
			} else if got := written(p.Alias); !slices.Equal(got, complete(p.Alias, c.want)) {
				t.Fatalf("saved with guest access: %v, want %v", got, complete(p.Alias, c.want))
			}
			lose()
			if err := e.svc.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			if got := written(p.Alias); !slices.Equal(got, complete(p.Alias, c.want)) {
				t.Fatalf("made again: %v, want %v", got, complete(p.Alias, c.want))
			}

			// A new instance that does not get all its mappers goes again.
			for _, code := range []int{http.StatusInternalServerError, http.StatusNotFound} {
				lose()
				n := 0
				e.kc.mapperCode = code
				e.kc.onMapper = func() bool { n++; return n < len(c.want) }
				if err := e.svc.Reconcile(ctx); err == nil {
					t.Fatalf("a mapper refused with %d is no error", code)
				}
				e.kc.mu.Lock()
				left := len(e.kc.instances)
				e.kc.mu.Unlock()
				if left != 0 {
					t.Fatalf("an instance without its mappers stays after %d", code)
				}
			}
		})
	}
}

// Nobody can sign in through an instance before it has its mappers: an account made in between would have no mark.
func TestSSOInstanceIsOffUntilItHasItsMappers(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	paused := 0
	e.kc.onMapper = func() bool {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		for alias, rep := range e.kc.instances {
			if paused++; rep["enabled"] != false {
				t.Errorf("%s is on with only the mappers %v", alias, e.kc.mappers[alias])
			}
		}
		return true
	}
	var alias string
	check := func(what string, on bool) {
		t.Helper()
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		want := []string{"idp_groups", "idp_groups." + alias, "idp_groups_alias", "sso_origin"}
		if got := slices.Sorted(maps.Keys(e.kc.mappers[alias])); paused != 2 || e.kc.instances[alias]["enabled"] != on || !slices.Equal(got, want) {
			t.Errorf("%s: %d mappers written while it was off, now %v, on %v", what, paused, got, e.kc.instances[alias]["enabled"])
		}
		paused = 0
		clear(e.kc.mappers)
	}
	alias = e.configure(t, id, nil).Alias
	check("new", true)

	for _, c := range []struct {
		what string
		lose func()
	}{
		{"made again", func() { clear(e.kc.instances) }},
		{"left off without mappers by a save that broke off", func() { e.kc.instances[alias]["enabled"] = false }},
	} {
		e.kc.mu.Lock()
		c.lose()
		e.kc.mu.Unlock()
		if err := e.svc.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		check(c.what, true)
	}

	alias = e.configure(t, e.org(t, "Off", "owner"), func(r *sso.PutRequest) {
		r.Enabled = false
		e.kc.mu.Lock()
		clear(e.kc.instances)
		e.kc.mu.Unlock()
	}).Alias
	check("turned off by the organization", false)
}

// The API stopped while it made an instance again, which is off without its mappers. A save that breaks off too leaves it
// off, so that the reconcile finishes it.
func TestSSOSaveResumesInterruptedReplacement(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	const tenant = "aaaaaaaa-0000-4000-8000-00000000000a"
	e.kc.issuer = "https://login.microsoftonline.com/" + tenant + "/v2.0"
	req := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/" + tenant + "/v2.0/.well-known/openid-configuration",
		ClientID: "c", ClientSecret: "s3cret", TrustEmail: true, Enabled: true, GuestAccess: new(sso.GuestsInvited)}
	guests := e.org(t, "Guests", "owner")
	p, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, guests, req)
	if err != nil {
		t.Fatal(err)
	}
	all := []string{"entra_edov", "entra_email", "entra_idp", "entra_oid", "entra_tid", "idp_groups", "idp_groups." + p.Alias, "idp_groups_alias", "sso_origin"}
	state := func() (any, []string) {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		return e.kc.instances[p.Alias]["enabled"], slices.Sorted(maps.Keys(e.kc.mappers[p.Alias]))
	}
	breakOff := func() {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		e.kc.instances[p.Alias]["enabled"] = false
		clear(e.kc.mappers)
	}
	n, refuse := 0, 2
	e.kc.onMapper = func() bool {
		n++
		if on, got := state(); on != false {
			t.Errorf("on with only the mappers %v", got)
		}
		return n != refuse
	}
	breakOff()
	if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, guests, req); err == nil {
		t.Fatal("a save without all its mappers is no error")
	}
	if on, got := state(); on != false || n != 2 {
		t.Errorf("a save that broke off at mapper %d: on %v with only %v", n, on, got)
	}
	refuse = 0
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if on, got := state(); on != true || !slices.Equal(got, all) {
		t.Errorf("reconciled: on %v with %v, want %v", on, got, all)
	}
	breakOff()
	if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, guests, req); err != nil {
		t.Fatal(err)
	}
	if on, got := state(); on != true || !slices.Equal(got, all) {
		t.Errorf("saved again: on %v with %v, want %v", on, got, all)
	}
}

// A save that Keycloak took and the database refused leaves Trust Email on in Keycloak only. While it is on, the provider
// never marks its accounts as ones it did not vouch for: their addresses would count as proven without it. Once it is off,
// new accounts are marked so again, or somebody who confirms the address by mail would be refused.
func TestSSOTrustEmailOfARefusedSaveIsTakenBack(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(ctx context.Context, e *ssoEnv, p *sso.Provider) error
	}{
		{"reconcile", func(context.Context, *ssoEnv, *sso.Provider) error { return nil }},
		{"upgrade", func(ctx context.Context, e *ssoEnv, p *sso.Provider) error {
			_, err := e.db.C("org_identity_provider").SetFields(ctx, pgdoc.M{"_id": p.ID}, pgdoc.M{}, []string{"marksAccounts"})
			return err
		}},
		{"stopped and allowed by the operator", func(ctx context.Context, e *ssoEnv, p *sso.Provider) error {
			return errors.Join(e.svc.OperatorSetDisabled(ctx, "op", p.OrganizationID, true), e.svc.OperatorSetDisabled(ctx, "op", p.OrganizationID, false))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSSOEnv(t)
			ctx := t.Context()
			actor := &user.User{Sub: "actor"}
			id := e.org(t, "Acme", "owner")
			e.verified(t, id, "acme.test")
			p := e.configure(t, id, func(r *sso.PutRequest) { r.TrustEmail = false })
			state := func() (on, trust any, mark string) {
				e.kc.mu.Lock()
				defer e.kc.mu.Unlock()
				return e.kc.instances[p.Alias]["enabled"], e.kc.instances[p.Alias]["trustEmail"], e.kc.mappers[p.Alias]["sso_origin"].Config["attribute.value"]
			}
			if _, trust, mark := state(); trust != false || mark != "unproven" {
				t.Fatalf("Trust Email off: %v, mark %q", trust, mark)
			}

			goes := sync.OnceFunc(func() {
				if err := e.svc.RemoveDomain(ctx, actor, id, "acme.test"); err != nil {
					t.Error(err)
				}
			})
			e.kc.mu.Lock()
			e.kc.onMapper = func() bool { goes(); return true }
			e.kc.mu.Unlock()
			_, err := e.svc.Put(ctx, actor, id, sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration",
				ClientID: "c", ClientSecret: "s", TrustEmail: true, Enabled: true, EnforceSSO: true, BreakGlassSubs: []string{"owner"}})
			wantStatus(t, err, http.StatusBadRequest)
			if _, trust, mark := state(); trust != true || mark != p.Alias {
				t.Fatalf("after the refused save: Trust Email %v, mark %q", trust, mark)
			}

			if err := c.then(ctx, e, p); err != nil {
				t.Fatal(err)
			}
			if _, trust, mark := state(); trust == true && mark == "unproven" {
				t.Error("the provider vouches for addresses and its accounts are marked unproven")
			}
			_, _, before := state()
			writes, refuse := 0, true
			e.kc.mu.Lock()
			e.kc.onMapper = func() bool {
				writes++
				if _, trust, _ := state(); trust != false {
					t.Errorf("the mark is written with Trust Email %v", trust)
				}
				return !refuse
			}
			e.kc.mu.Unlock()
			if before == p.Alias { // Keycloak refuses the mapper once: the next pass writes it
				if err := e.svc.Reconcile(ctx); err == nil {
					t.Error("a refused mapper is no error")
				}
				if _, trust, mark := state(); trust != false || mark != p.Alias || writes != 1 {
					t.Errorf("mapper refused: Trust Email %v, mark %q, %d writes", trust, mark, writes)
				}
			}
			refuse, writes = false, 0
			for range 2 {
				if err := e.svc.Reconcile(ctx); err != nil {
					t.Fatal(err)
				}
			}
			on, trust, mark := state()
			if on != true || trust != false || mark != "unproven" {
				t.Errorf("reconciled: on %v, Trust Email %v, mark %q; the database has it off", on, trust, mark)
			}
			if want := map[bool]int{true: 1}[before == p.Alias]; writes != want {
				t.Errorf("%d mappers written in two passes, want %d", writes, want)
			}
			// An account that the provider makes now, whose holder then confirmed the address by mail.
			e.kc.mu.Lock()
			e.kc.users["mail"] = &fakeKCUser{email: "mail@partner.test", links: []string{p.Alias}, creds: 1, verified: true, origin: mark}
			e.kc.mu.Unlock()
			if u, got := e.firstSight(ctx, e.svc, local("mail", "mail@partner.test")); got != "" || !u.EmailVerified() {
				t.Errorf("an address confirmed by mail: %q", got)
			}
			if stored, err := e.repo.ProviderForOrg(ctx, id); err != nil || stored.TrustEmail || !stored.MarksAccounts {
				t.Errorf("stored: %+v, %v", stored, err)
			}
		})
	}
}

// The accounts of an older provider are marked only once the provider cannot change their addresses any more: one marked
// before could get another address after it, which nobody would take for the provider's.
func TestSSOMarksAfterSyncMode(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	p := e.configure(t, e.org(t, "Acme", "owner"), nil)
	if _, err := e.db.C("org_identity_provider").SetFields(ctx, pgdoc.M{"_id": p.ID}, pgdoc.M{}, []string{"marksAccounts"}); err != nil {
		t.Fatal(err)
	}
	for _, refused := range []bool{true, false} {
		e.kc.mu.Lock()
		rep := e.kc.instances[p.Alias]
		rep["config"].(map[string]any)["syncMode"], rep["firstBrokerLoginFlowAlias"] = "FORCE", "first broker login"
		if refused {
			rep["firstBrokerLoginFlowAlias"] = "gone" // Keycloak refuses the write
		}
		e.kc.mu.Unlock()
		err := e.svc.Reconcile(ctx)
		stored, e2 := e.repo.ProviderForOrg(ctx, p.OrganizationID)
		if e2 != nil || (err != nil) != refused || stored.MarksAccounts == refused {
			t.Errorf("write refused %v: reconcile %v, marked %v, %v", refused, err, stored.MarksAccounts, e2)
		}
	}
}

// An organization's provider goes through the realm job's first-login flow when the realm has it. Before the
// realm job ran it gets Keycloak's stock flow (naming a missing flow would fail every save), and the reconcile
// moves it once the flow exists, never back. Trust Email stays what the organization's form says.
func TestSSOOrganizationProviderFirstLoginFlow(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "owner")
	p := e.configure(t, id, nil) // the realm job has not run
	instance := func() map[string]any {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		return e.kc.instances[p.Alias]
	}
	setFlows := func(flows ...string) {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		e.kc.flows = flows
	}

	if got := instance(); got["firstBrokerLoginFlowAlias"] != "first broker login" || got["trustEmail"] != true {
		t.Fatalf("flow missing: %v %v", got["firstBrokerLoginFlowAlias"], got["trustEmail"])
	}
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instance()["firstBrokerLoginFlowAlias"]; got != "first broker login" {
		t.Fatalf("named a missing flow: %v", got)
	}

	setFlows("first broker login", "proxcloud first login", "proxcloud post login")
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instance(); got["firstBrokerLoginFlowAlias"] != "proxcloud first login" || got["trustEmail"] != true || got["postBrokerLoginFlowAlias"] != nil {
		t.Fatalf("not moved: %v", got)
	}

	// An instance from before the platform hid it from the account console's list of providers to link, one whose provider
	// could still change the address of an account, and nothing else.
	if got := instance()["config"].(map[string]any); got["showInAccountConsole"] != "WHEN_LINKED" || got["syncMode"] != "IMPORT" {
		t.Fatalf("a new instance: %v", got)
	}
	for field, before := range map[string]any{"showInAccountConsole": nil, "syncMode": "FORCE"} {
		e.kc.mu.Lock()
		e.kc.instances[p.Alias]["config"].(map[string]any)[field] = before
		e.kc.mu.Unlock()
		if err := e.svc.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if got := instance()["config"].(map[string]any); got["showInAccountConsole"] != "WHEN_LINKED" || got["syncMode"] != "IMPORT" || got["clientId"] == nil {
			t.Fatalf("an instance with an older %s after the reconcile: %v", field, got)
		}
	}

	setFlows() // gone: never back to the stock flow
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instance()["firstBrokerLoginFlowAlias"]; got != "proxcloud first login" {
		t.Fatalf("moved back: %v", got)
	}

	setFlows("first broker login", "proxcloud first login")
	e.kc.mu.Lock()
	e.kc.flowsDeny = true // unreadable, then a save: never back to the stock flow
	e.kc.mu.Unlock()
	e.configure(t, id, nil)
	if err := e.svc.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := instance()["firstBrokerLoginFlowAlias"]; got != "proxcloud first login" {
		t.Fatalf("moved back by a save with the flows unreadable: %v", got)
	}
	e.kc.mu.Lock()
	e.kc.flowsDeny = false
	e.kc.mu.Unlock()

	setFlows("first broker login", "proxcloud first login")
	e.configure(t, id, func(r *sso.PutRequest) { r.TrustEmail = false })
	if got := instance(); got["firstBrokerLoginFlowAlias"] != "proxcloud first login" || got["trustEmail"] != false {
		t.Fatalf("a save: %v %v", got["firstBrokerLoginFlowAlias"], got["trustEmail"])
	}
}

// The projects new SSO members join: a PUT that leaves defaultProjectIds out keeps the stored list
// (a client that does not know the field must not wipe it), [] clears it, and only projects of the
// organization are taken.
func TestSSODefaultProjectsKeptClearedAndChecked(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	a, b := e.org(t, "A", "owner-a"), e.org(t, "B", "owner-b")
	for id, orgID := range map[string]string{"pa1": a, "pa2": a, "pb1": b} {
		if _, err := e.db.C("project").InsertOne(ctx, pgdoc.M{"_id": id, "organizationId": orgID, "name": id}); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	sso.NewHandler(e.svc, org.NewPolicy(e.orgs), e.users, ssoIssuer, nil).Routes(r)
	putAs := func(sub, extra string) (int, []string) {
		t.Helper()
		body := `{"protocol":"oidc","discoveryUrl":"` + e.kc.URL + `/x/.well-known/openid-configuration","clientId":"c","clientSecret":"s","enabled":true` + extra + `}`
		req := httptest.NewRequest(http.MethodPut, "/organizations/"+a+"/sso", strings.NewReader(body))
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub, Email: sub + "@a.test", EmailVerified: true}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out struct {
			Data struct {
				DefaultProjectIDs []string `json:"defaultProjectIds"`
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Data.DefaultProjectIDs
	}
	put := func(extra string) (int, []string) { t.Helper(); return putAs("owner-a", extra) }
	stored := func() []string {
		t.Helper()
		p, err := e.repo.ProviderForOrg(ctx, a)
		if err != nil || p == nil {
			t.Fatalf("provider: %v", err)
		}
		return p.DefaultProjectIDs
	}

	if code, got := put(`,"defaultProjectIds":["pa1","pa2"]`); code != http.StatusOK || len(got) != 2 {
		t.Fatalf("set: %d %v", code, got)
	}
	if code, got := put(``); code != http.StatusOK || len(got) != 2 || len(stored()) != 2 {
		t.Fatalf("a PUT without the field must keep the list: %d %v stored %v", code, got, stored())
	}
	if code, _ := put(`,"defaultProjectIds":["pa1","pb1"]`); code != http.StatusBadRequest {
		t.Fatalf("another organization's project: want 400, got %d", code)
	}
	if code, _ := put(`,"defaultProjectIds":["nope"]`); code != http.StatusBadRequest {
		t.Fatalf("unknown project: want 400, got %d", code)
	}
	if got := stored(); len(got) != 2 {
		t.Fatalf("a refused PUT changed the list: %v", got)
	}
	if code, got := put(`,"defaultProjectIds":[]`); code != http.StatusOK || len(got) != 0 || len(stored()) != 0 {
		t.Fatalf("[] must clear the list: %d %v stored %v", code, got, stored())
	}

	// Somebody who manages the roles and is in one project adds that one only. One that an owner chose stays in their save.
	if _, err := e.orgs.InsertRole(ctx, &org.Role{OrganizationID: a, Name: "ROLES", Permissions: []string{rbac.OrganizationManageRoles}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.AddMember(ctx, a, "rolf", "ROLES"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.C("project").SetFieldsOne(ctx, pgdoc.M{"_id": "pa1"}, pgdoc.M{"memberships": []pgdoc.M{{"sub": "rolf", "role": "MEMBER"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := putAs("rolf", `,"defaultProjectIds":["pa1","pa2"]`); code != http.StatusBadRequest || len(stored()) != 0 {
		t.Fatalf("a project the caller cannot see: want 400, got %d, stored %v", code, stored())
	}
	if code, got := putAs("rolf", `,"defaultProjectIds":["pa1"]`); code != http.StatusOK || len(got) != 1 {
		t.Fatalf("the caller's own project: %d %v", code, got)
	}
	if code, _ := put(`,"defaultProjectIds":["pa2"]`); code != http.StatusOK {
		t.Fatalf("an owner sets a project they are not in: %d", code)
	}
	if code, got := putAs("rolf", `,"defaultProjectIds":["pa2","pa1"]`); code != http.StatusOK || len(got) != 2 || len(stored()) != 2 {
		t.Fatalf("a save that keeps the owner's project: %d %v stored %v", code, got, stored())
	}
}

// First sign-in joins the default projects that are still the organization's: one moved or deleted
// since is left out, and with none left the person joins no project (nil would mean every project).
// Someone already in the organization is not added again.
func TestSSOProvisionDefaultProjectsStillInOrg(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	a, b := e.org(t, "Acme", "owner"), e.org(t, "Other", "owner-b")
	for _, id := range []string{"p1", "p2", "p3"} {
		if _, err := e.db.C("project").InsertOne(ctx, pgdoc.M{"_id": id, "organizationId": a, "name": id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.orgs.AddMember(ctx, a, "actor", rbac.RoleAdmin); err != nil { // who configure saves as
		t.Fatal(err)
	}
	ids := []string{"p1", "p2"}
	p := e.configure(t, a, func(r *sso.PutRequest) { r.DefaultProjectIDs = &ids })
	if _, err := e.db.C("project").SetFieldsOne(ctx, pgdoc.M{"_id": "p2"}, pgdoc.M{"organizationId": b}, nil); err != nil {
		t.Fatal(err)
	}
	provision := func(sub string) ([]string, bool) {
		t.Helper()
		if err := e.svc.Provision(ctx, brokered(sub, p.Alias, sub+"@acme.test"), &user.User{Sub: sub, Email: sub + "@acme.test"}); err != nil {
			t.Fatal(err)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		got, ok := e.added[sub]
		delete(e.added, sub)
		return got, ok
	}

	if got, _ := provision("alice"); !slices.Equal(got, []string{"p1"}) {
		t.Fatalf("moved project not left out: %v", got)
	}
	if got, ok := provision("alice"); ok {
		t.Fatalf("an existing member joined projects again: %v", got)
	}
	if _, err := e.db.C("project").DeleteOne(ctx, pgdoc.M{"_id": "p1"}); err != nil {
		t.Fatal(err)
	}
	if got, ok := provision("bob"); ok && (got == nil || len(got) > 0) {
		t.Fatalf("no default project left, yet asked for %v (nil is every project)", got)
	}
}

// Accounts stay linked to a provider's alias, so what stands behind the alias is fixed: another protocol, metadata URL,
// client ID, issuer or entity ID needs a new provider with a new alias. Everything else can be saved.
func TestSSOProviderSourceIsFixed(t *testing.T) {
	ctx := context.Background()
	actor := &user.User{Sub: "actor"}
	for _, protocol := range []string{"oidc", "saml"} {
		t.Run(protocol, func(t *testing.T) {
			e := newSSOEnv(t)
			id := e.org(t, "Acme", "owner")
			e.verified(t, id, "acme.test")
			p := e.configure(t, id, func(r *sso.PutRequest) { r.Protocol = protocol })
			good := sso.PutRequest{Protocol: protocol, DiscoveryURL: p.DiscoveryURL, ClientID: p.ClientID, Enabled: true, TrustEmail: true}
			issuerKey := map[string]string{"oidc": "issuer", "saml": "idpEntityId"}[protocol]

			refused := func(name string, req sso.PutRequest) {
				t.Helper()
				before, _ := json.Marshal(e.kc.instances[p.Alias])
				_, err := e.svc.Put(ctx, actor, id, req)
				if he, ok := err.(*httpx.HTTPError); !ok || he.Status != http.StatusConflict || !strings.Contains(err.Error(), "add it again") {
					t.Errorf("%s: want 409 with what to do, got %v", name, err)
				}
				if after, _ := json.Marshal(e.kc.instances[p.Alias]); string(after) != string(before) {
					t.Errorf("%s: the instance changed: %s", name, after)
				}
				if stored, err := e.repo.ProviderForOrg(ctx, id); err != nil || stored.Protocol != protocol || stored.DiscoveryURL != p.DiscoveryURL || stored.ClientID != p.ClientID {
					t.Errorf("%s: the stored provider changed: %+v %v", name, stored, err)
				}
			}
			other := good
			other.Protocol, other.ClientSecret = map[string]string{"oidc": "saml", "saml": "oidc"}[protocol], "s"
			refused("protocol", other)
			other = good
			other.DiscoveryURL = e.kc.URL + "/realms/y/.well-known/openid-configuration"
			refused("metadata URL", other)
			if protocol == "oidc" {
				other = good
				other.ClientID = "another"
				refused("client ID", other)
			}
			e.kc.issuer = "https://other.test"
			refused("issuer behind the same URL", good)
			e.kc.issuer = ""

			// The same source: a new secret, roles and the rest are saved.
			good.ClientSecret, good.ProviderName, good.DiscoveryURL = "renewed", "New name", " "+good.DiscoveryURL+" "
			if _, err := e.svc.Put(ctx, actor, id, good); err != nil {
				t.Fatalf("a change that keeps the source: %v", err)
			}
			rep := e.kc.instances[p.Alias]
			cfg := rep["config"].(map[string]any)
			if rep["displayName"] != "New name" || cfg[issuerKey] != "https://customer.test" || (protocol == "oidc" && cfg["clientSecret"] != "renewed") {
				t.Fatalf("not saved: %v", rep)
			}

			// Removed and added again: any source, under a new alias, with nothing of the old one left.
			if err := e.svc.Delete(ctx, actor, id); err != nil {
				t.Fatal(err)
			}
			if _, there := e.kc.instances[p.Alias]; there {
				t.Fatal("the old instance is still in Keycloak")
			}
			e.kc.issuer = "https://other.test"
			good.DiscoveryURL = e.kc.URL + "/realms/y/.well-known/openid-configuration"
			again, err := e.svc.Put(ctx, actor, id, good)
			if err != nil || again.Alias == p.Alias {
				t.Fatalf("added again: %+v %v", again, err)
			}
		})
	}
}

// Keycloak checks who signed the answers of every SAML provider: metadata without a signing certificate is refused, and
// the reconcile turns the check on for an instance without it, also when that instance has no certificate and so
// refuses every sign-in from then on.
func TestSSOSAMLSignaturesAreChecked(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "owner")
	actor := &user.User{Sub: "actor"}
	req := sso.PutRequest{Protocol: "saml", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration", Enabled: true}

	e.kc.noCert = true
	_, err := e.svc.Put(ctx, actor, id, req)
	wantStatus(t, err, http.StatusBadRequest)
	if !strings.Contains(err.Error(), "signing certificate") || len(e.kc.instances) != 0 {
		t.Fatalf("%v, instances %v", err, e.kc.instances)
	}
	if res := e.svc.Test(ctx, actor, id, "saml", req.DiscoveryURL); res.OK || !strings.Contains(res.Error, "signing certificate") {
		t.Fatalf("the test of the same metadata: %+v", res)
	}
	e.kc.noCert, e.kc.artifact = false, "ftp://customer.test/artifact" // Keycloak calls it at a sign-in, as it does the others
	_, err = e.svc.Put(ctx, actor, id, req)
	wantStatus(t, err, http.StatusBadRequest)
	e.kc.artifact = ""
	if res := e.svc.Test(ctx, actor, id, "saml", req.DiscoveryURL); !res.OK {
		t.Fatalf("the test of metadata with a certificate: %+v", res)
	}
	p, err := e.svc.Put(ctx, actor, id, req)
	if err != nil {
		t.Fatal(err)
	}
	cfg := func() map[string]any { return e.kc.instances[p.Alias]["config"].(map[string]any) }
	if cfg()["validateSignature"] != "true" || cfg()["signingCertificate"] != "MIIa,MIIb" {
		t.Fatalf("saved: %v", cfg())
	}

	for _, certificate := range []string{"MIIa,MIIb", ""} {
		cfg()["validateSignature"], cfg()["signingCertificate"] = "false", certificate
		if err := e.svc.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if cfg()["validateSignature"] != "true" || cfg()["signingCertificate"] != certificate || cfg()["idpEntityId"] == nil {
			t.Fatalf("certificate %q after the reconcile: %v", certificate, cfg())
		}
		puts := e.kc.puts
		if err := e.svc.Reconcile(ctx); err != nil || e.kc.puts != puts {
			t.Fatalf("certificate %q: written again (%v)", certificate, err)
		}
	}

	// A save of that provider: refused while the metadata names no certificate, and the check stays on.
	e.kc.noCert = true
	_, err = e.svc.Put(ctx, actor, id, req)
	wantStatus(t, err, http.StatusBadRequest)
	if cfg()["validateSignature"] != "true" {
		t.Fatalf("after the refusal: %v", cfg())
	}
	e.kc.noCert = false
	if _, err := e.svc.Put(ctx, actor, id, req); err != nil || cfg()["signingCertificate"] != "MIIa,MIIb" {
		t.Fatalf("saved with a certificate: %v %v", err, cfg())
	}
}

// The first save of a draft reads the tenant's metadata server, which can take its time. A provider saved in the
// meantime is not replaced when that answer comes.
func TestSSOSlowFirstSaveDoesNotReplaceProvider(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "owner")
	draft, err := e.svc.Draft(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e.kc.onImport = func() {
		p := *draft
		p.Protocol, p.DiscoveryURL, p.ClientID, p.Enabled = "oidc", "https://first.test/d", "first", true
		if err := e.repo.SaveProvider(ctx, &p); err != nil {
			t.Error(err)
		}
		e.kc.instances[p.Alias] = map[string]any{"alias": p.Alias, "providerId": "oidc", "config": map[string]any{"issuer": "https://customer.test", "clientId": "first"}}
	}
	_, err = e.svc.Put(ctx, &user.User{Sub: "actor"}, id, sso.PutRequest{Protocol: "oidc",
		DiscoveryURL: e.kc.URL + "/x/.well-known/openid-configuration", ClientID: "second", ClientSecret: "s", Enabled: true})
	wantStatus(t, err, http.StatusConflict)
	if stored, err := e.repo.ProviderForOrg(ctx, id); err != nil || stored.ClientID != "first" {
		t.Fatalf("stored: %+v %v", stored, err)
	}
	if cfg := e.kc.instances[draft.Alias]["config"].(map[string]any); cfg["clientId"] != "first" {
		t.Fatalf("instance: %v", cfg)
	}
}

// An instance a failed first save left under a draft's alias belongs to nobody: the next save starts afresh.
func TestSSODraftReplacesLeftoverInstance(t *testing.T) {
	e := newSSOEnv(t)
	id := e.org(t, "Acme", "owner")
	draft, err := e.svc.Draft(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	e.kc.instances[draft.Alias] = map[string]any{"alias": draft.Alias, "internalId": "left", "providerId": "oidc", "config": map[string]any{"issuer": "https://other.test"}}
	p := e.configure(t, id, nil)
	if rep := e.kc.instances[p.Alias]; p.Alias != draft.Alias || rep["internalId"] != nil || rep["config"].(map[string]any)["issuer"] != "https://customer.test" {
		t.Fatalf("alias %s, instance %v", p.Alias, rep)
	}
}

// A provider whose instance is lost from Keycloak comes back only with the issuer it was saved with. A provider saved
// before the issuer was stored gets it from its instance; without either it is not made again.
func TestSSOLostInstanceKeepsIssuer(t *testing.T) {
	for _, protocol := range []string{"oidc", "saml"} {
		t.Run(protocol, func(t *testing.T) {
			e := newSSOEnv(t)
			ctx := context.Background()
			id := e.org(t, "Acme", "owner")
			p := e.configure(t, id, func(r *sso.PutRequest) { r.Protocol = protocol })
			req := sso.PutRequest{Protocol: protocol, DiscoveryURL: p.DiscoveryURL, ClientID: p.ClientID, Enabled: true}
			lose := func(issuer string) {
				e.kc.mu.Lock()
				defer e.kc.mu.Unlock()
				delete(e.kc.instances, p.Alias)
				e.kc.issuer = issuer
			}
			there := func() bool {
				e.kc.mu.Lock()
				defer e.kc.mu.Unlock()
				return e.kc.instances[p.Alias] != nil
			}
			forget := func() { // as a release that did not store the issuer left it
				t.Helper()
				if n, err := e.db.C("org_identity_provider").SetFields(ctx, pgdoc.M{"organizationId": id}, pgdoc.M{}, []string{"issuer"}); err != nil || n != 1 {
					t.Fatal(n, err)
				}
			}
			refused := func(name string) {
				t.Helper()
				_, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req)
				if he, ok := err.(*httpx.HTTPError); !ok || he.Status != http.StatusConflict {
					t.Errorf("%s: save: want 409, got %v", name, err)
				}
				if there() {
					t.Fatalf("%s: a save made the instance again", name)
				}
				if err := e.svc.Reconcile(ctx); err == nil || there() {
					t.Fatalf("%s: the reconcile made the instance again (%v)", name, err)
				}
			}

			lose("https://other.test")
			refused("another issuer")
			lose("")
			if err := e.svc.Reconcile(ctx); err != nil || !there() {
				t.Fatalf("the same issuer: instance %t, %v", there(), err)
			}

			forget()
			if err := e.svc.Reconcile(ctx); err != nil { // takes the issuer from the instance
				t.Fatal(err)
			}
			lose("https://other.test")
			refused("another issuer, the first one taken from the instance")
			lose("")
			if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req); err != nil || !there() {
				t.Fatalf("a save with the same issuer: instance %t, %v", there(), err)
			}

			forget()
			lose("")
			refused("no issuer known")
		})
	}
}

// Changes of one provider run one after the other on every replica. A save that comes while another one is between
// Keycloak and the database is refused and touches nothing; the operator's stop waits and is not lost.
func TestSSOChangesOfAProviderAreSerialized(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	id := e.org(t, "Acme", "owner")
	req := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration", ClientID: "c", ClientSecret: "s", Enabled: true}
	calls, inSecond, second := 0, false, error(nil)
	e.kc.onMapper = func() bool {
		if inSecond {
			return false // a second save that gets this far fails and takes its instance away
		}
		if calls++; calls == 1 { // a save writes more than one mapper
			inSecond = true
			_, second = e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req)
			inSecond = false
		}
		return true
	}
	p, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req)
	if err != nil {
		t.Fatal(err)
	}
	if e.kc.instances[p.Alias] == nil {
		t.Fatal("the save succeeded and its instance is gone")
	}
	wantStatus(t, second, http.StatusConflict)

	stopped := make(chan error, 1)
	req.GroupsClaim = "teams" // force a mapper write while testing the concurrent stop
	stop := sync.OnceFunc(func() {
		go func() { stopped <- e.svc.OperatorSetDisabled(ctx, "operator", id, true) }()
		time.Sleep(300 * time.Millisecond) // long enough for a stop that does not wait
	})
	e.kc.onMapper = func() bool { stop(); return true }
	if _, err := e.svc.Put(ctx, &user.User{Sub: "actor"}, id, req); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	stored, err := e.repo.ProviderForOrg(ctx, id)
	if err != nil || !stored.OperatorDisabled || e.kc.instances[p.Alias]["enabled"] != false {
		t.Fatalf("the operator's stop is lost: %+v, instance %v, %v", stored, e.kc.instances[p.Alias], err)
	}
}

// atTheSameTime starts both changes while the organization's lock is held, so that neither ends before the other began.
func (e *ssoEnv) atTheSameTime(t *testing.T, orgID string, changes ...func() error) (failed []error) {
	t.Helper()
	results := make(chan error, len(changes))
	if err := e.orgs.InOrganization(t.Context(), orgID, func(context.Context) error {
		for _, change := range changes {
			go func() { results <- change() }()
		}
		time.Sleep(500 * time.Millisecond) // long enough for a check that does not wait for the lock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range changes {
		if err := <-results; err != nil {
			failed = append(failed, err)
		}
	}
	return failed
}

func TestSSODomainRulesHoldForRequestsAtTheSameTime(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	actor := &user.User{Sub: "actor"}
	id := e.org(t, "Acme", "owner")
	domains := func(orgID string) int {
		t.Helper()
		ds, err := e.repo.DomainsForOrg(ctx, orgID)
		if err != nil {
			t.Fatal(err)
		}
		return len(ds)
	}

	many := e.org(t, "Many", "owner")
	for i := range 19 {
		if _, err := e.svc.ClaimDomain(ctx, actor, many, "d"+strconv.Itoa(i)+".test"); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(domain string) func() error {
		return func() error { _, err := e.svc.ClaimDomain(ctx, actor, many, domain); return err }
	}
	if failed := e.atTheSameTime(t, many, claim("x.test"), claim("y.test")); len(failed) != 1 || domains(many) != 20 {
		t.Errorf("two claims with room for one: %d domains, refused %v", domains(many), failed)
	}

	e.verified(t, id, "one.test")
	e.verified(t, id, "two.test")
	enforce := func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"owner"} }
	e.configure(t, id, enforce)
	remove := func(domain string) func() error {
		return func() error { return e.svc.RemoveDomain(ctx, actor, id, domain) }
	}
	failed := e.atTheSameTime(t, id, remove("one.test"), remove("two.test"))
	if len(failed) != 1 || domains(id) != 1 {
		t.Fatalf("both last domains removed at once: %d left, refused %v", domains(id), failed)
	}
	wantStatus(t, failed[0], http.StatusBadRequest)

	// The last domain goes while a save that turns the enforcement on is between its check and the database.
	other := e.org(t, "Other", "owner")
	e.verified(t, other, "other.test")
	goes := sync.OnceFunc(func() {
		if err := e.svc.RemoveDomain(ctx, actor, other, "other.test"); err != nil {
			t.Error(err)
		}
	})
	e.kc.onMapper = func() bool { goes(); return true }
	req := sso.PutRequest{Protocol: "oidc", DiscoveryURL: e.kc.URL + "/realms/x/.well-known/openid-configuration", ClientID: "c", ClientSecret: "s", Enabled: true}
	enforce(&req)
	_, err := e.svc.Put(ctx, actor, other, req)
	wantStatus(t, err, http.StatusBadRequest)
	if p, err := e.repo.ProviderForOrg(ctx, other); err != nil || p != nil && p.EnforceSSO {
		t.Errorf("enforcing without a verified domain: %+v, %v", p, err)
	}
}
