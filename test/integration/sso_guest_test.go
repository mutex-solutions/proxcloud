//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func guestLogin(p *sso.Provider, sub string) *httpx.RequestContext {
	rc := brokered(sub, p.Alias, guestEmail)
	rc.Entra = httpx.NewEntraClaims(guestTenantID, guestObjectID, "https://sts.windows.net/"+guestHomeID+"/", " Person@Partner.test ", "1")
	return rc
}

func TestSSOGuestRules(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id, other := e.org(t, "Acme", "owner"), e.org(t, "Other", "other-owner")
	e.verified(t, id, "acme.test")
	e.verified(t, other, "other.test")
	p := e.entraProvider(t, id, sso.GuestsInvited)
	q := e.entraProvider(t, other, sso.GuestsAll)
	off := e.entraProvider(t, e.org(t, "Off", "owner"), "")
	for _, inv := range []org.Invite{
		{OrganizationID: id, Email: guestEmail},
		{OrganizationID: id, Email: "expired@partner.test", ExpiresAt: time.Now().Add(-time.Hour)},
		{OrganizationID: other, Email: "other@partner.test"},
		{OrganizationID: id, Email: "person@acme.test"},
		{OrganizationID: id, Email: "person@other.test"},
		{OrganizationID: id, Email: "person@ops.test"},
	} {
		if inv.ExpiresAt.IsZero() {
			inv.ExpiresAt = time.Now().Add(time.Hour)
		}
		mustInsert(t, e.db, "organizationInvite", inv)
	}
	project := mustInsertID(t, e.db, "project", pgdoc.M{"organizationId": id})
	mustInsert(t, e.db, "projectInvite", pgdoc.M{"projectId": project, "email": "project@partner.test", "expiresAt": time.Now().Add(time.Hour)})
	e.markGuest(t, p, "known", p.Alias)
	for _, u := range []user.User{
		{Sub: "password", Email: guestEmail},
		{Sub: "employee", Email: "employee@acme.test", SSOAlias: p.Alias},
		{Sub: "elsewhere", Email: guestEmail, SSOAlias: q.Alias},
	} {
		mustInsert(t, e.db, "users", u)
	}
	address := func(email string) func(*httpx.RequestContext) {
		return func(rc *httpx.RequestContext) { rc.Email, rc.Entra.Email = email, email }
	}
	for _, c := range []struct {
		name, sub string
		change    func(*httpx.RequestContext)
		want      string
	}{
		{"off", "new", func(r *httpx.RequestContext) { r.IdP = off.Alias }, sso.RefusedDomain},
		{"no claims", "new", func(r *httpx.RequestContext) { r.Entra = nil }, sso.RefusedGuestProof},
		{"wrong tenant", "new", func(r *httpx.RequestContext) { r.Entra.Tenant = guestHomeID }, sso.RefusedGuestProof},
		{"no object", "new", func(r *httpx.RequestContext) { r.Entra.Object = "" }, sso.RefusedGuestProof},
		{"bad object", "new", func(r *httpx.RequestContext) { r.Entra.Object = "bad" }, sso.RefusedGuestProof},
		{"no home", "new", func(r *httpx.RequestContext) { r.Entra.Home = "" }, sso.RefusedGuestProof},
		{"same tenant", "new", func(r *httpx.RequestContext) { r.Entra.Home = guestTenantID }, sso.RefusedGuestProof},
		{"personal", "new", func(r *httpx.RequestContext) { r.Entra.Home = httpx.EntraPersonalTenant }, sso.RefusedGuestProof},
		{"known without address proof", "known", func(r *httpx.RequestContext) { r.Entra.EmailOwner, r.Entra.Email = false, "" }, ""},
		{"known new address", "known", address("person@acme.test"), ""},
		{"known in domain still needs proof", "known", func(r *httpx.RequestContext) { r.Email, r.Entra = "person@acme.test", nil }, sso.RefusedGuestProof},
		{"known new object", "known", func(r *httpx.RequestContext) { r.Entra.Object = guestHomeID }, sso.RefusedIdPMismatch},
		{"known new home", "known", func(r *httpx.RequestContext) { r.Entra.Home = guestObjectID }, sso.RefusedIdPMismatch},
		{"known other provider", "known", func(r *httpx.RequestContext) { r.IdP = q.Alias }, sso.RefusedIdPMismatch},
		{"existing password account", "password", nil, sso.RefusedGuestAccount},
		{"employee now foreign", "employee", nil, sso.RefusedDomain},
		{"another binding", "elsewhere", nil, sso.RefusedIdPMismatch},
		{"no address proof", "new", func(r *httpx.RequestContext) { r.Entra.EmailOwner = false }, sso.RefusedGuestProof},
		{"no token email", "new", func(r *httpx.RequestContext) { r.Entra.Email = "" }, sso.RefusedGuestProof},
		{"different token email", "new", func(r *httpx.RequestContext) { r.Entra.Email = "other@partner.test" }, sso.RefusedGuestProof},
		{"blank addresses", "new", address(" "), sso.RefusedGuestProof},
		{"unverified own address", "new", func(r *httpx.RequestContext) { address("person@acme.test")(r); r.EmailVerified = false }, sso.RefusedDomain},
		{"another domain", "new", address("person@other.test"), sso.RefusedDomain},
		{"reserved", "new", address("person@ops.test"), sso.RefusedDomain},
		{"no invitation", "new", address("new@partner.test"), sso.RefusedGuestInvite},
		{"expired", "new", address("expired@partner.test"), sso.RefusedGuestInvite},
		{"other invitation", "new", address("other@partner.test"), sso.RefusedGuestInvite},
		{"project only", "new", address("project@partner.test"), sso.RefusedGuestInvite},
		{"invited", "new", nil, ""},
		{"without trust email", "new", func(r *httpx.RequestContext) { r.EmailVerified = false }, ""},
		{"all without invitation", "new", func(r *httpx.RequestContext) { r.IdP = q.Alias }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			rc := guestLogin(p, c.sub)
			if c.change != nil {
				c.change(rc)
			}
			if got := e.svc.Guard(ctx, rc); got != c.want {
				t.Fatalf("Guard = %q, want %q", got, c.want)
			}
			if c.want != "" {
				if rc.Guest != nil {
					t.Fatal("refused request marked as guest")
				}
				return
			}
			orgID := id
			if rc.IdP == q.Alias {
				orgID = other
			}
			want := httpx.Guest{OrganizationID: orgID, TenantID: guestTenantID, ObjectID: guestObjectID, HomeTenantID: guestHomeID, Email: guestEmail}
			if rc.EmailVerified || rc.Guest == nil || *rc.Guest != want {
				t.Fatal("wrong binding or globally verified address")
			}
			// Long-lived responses share this context with the handler. A
			// recheck must not write even an identical value (run with -race).
			mark := rc.Guest
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					if code := e.svc.Guard(ctx, rc); code != "" || rc.Guest != mark || rc.EmailVerified {
						t.Errorf("guard recheck changed request: %q", code)
					}
				})
			}
			wg.Wait()
		})
	}
	own := brokered("employee", p.Alias, "employee@acme.test")
	if got := e.svc.Guard(ctx, own); got != "" || own.Guest != nil || !own.EmailVerified {
		t.Errorf("own-domain sign-in changed: %q", got)
	}
	for _, table := range []string{"users", "org_identity_provider", "org_sso_retired_alias", "org_sso_domain", "organizationInvite"} {
		restore := unreadable(t, e.db, table)
		if got := e.svc.Guard(ctx, guestLogin(p, "new")); got != sso.RefusedUnavailable {
			t.Errorf("unreadable %s: %q", table, got)
		}
		if table != "users" {
			if got := e.svc.Guard(ctx, guestLogin(p, "known")); got != "" {
				t.Errorf("known guest reread %s: %q", table, got)
			}
		}
		restore()
	}
}

func TestSSOGuestConfiguration(t *testing.T) {
	f := newAuthzFixture(t)
	e := newSSOEnvOn(t, f.db)
	sso.NewHandler(e.svc, f.orgPolicy, e.users, ssoIssuer, nil).Routes(f.router)
	id := f.org("Acme", map[string]string{"owner": rbac.RoleOwner})
	f.org("Other", map[string]string{"outsider": rbac.RoleOwner})
	base := "/organizations/" + id
	f.want("owner", http.MethodPost, base+"/roles", `{"name":"ROLES","permissions":["organization:manage_roles"]}`, 200)
	f.person("editor")
	if _, err := f.orgs.AddMember(t.Context(), id, "editor", "ROLES"); err != nil {
		t.Fatal(err)
	}
	f.want("owner", http.MethodPost, base+"/roles", `{"name":"AUDITOR","permissions":["organization:audit"]}`, 200)
	path := base + "/sso"
	e.kc.issuer = "https://login.microsoftonline.com/" + guestTenantID + "/v2.0"
	config := `{"protocol":"oidc","discoveryUrl":"` + e.kc.URL + `/` + guestTenantID + `/v2.0/.well-known/openid-configuration","clientId":"c","clientSecret":"s","enabled":true,"autoProvision":true,"groupRoleMap":{"audit":"AUDITOR"}`
	invited, all := config+`,"guestAccess":"invited"}`, config+`,"guestAccess":"all"}`
	f.want("outsider", http.MethodGet, path, "", 403)
	f.want("outsider", http.MethodPut, path, all, 403)
	for body, msg := range map[string]string{
		config + `,"guestAccess":"on"}`:                  "Guest access must be empty, invited or all",
		strings.Replace(all, guestTenantID, "common", 1): "Guests need a Microsoft Entra provider with the address of your own tenant",
		strings.Replace(all, "oidc", "saml", 1):          "Guests need a Microsoft Entra provider with the address of your own tenant",
	} {
		if code, out := f.do("owner", http.MethodPut, path, body); code != 400 || !strings.Contains(out, msg) {
			t.Errorf("invalid configuration: %d, want 400 %q", code, msg)
		}
	}
	view := func(method, body, want string) string {
		t.Helper()
		code, out := f.do("owner", method, path, body)
		var response struct {
			Data struct {
				Alias, GuestAccess, GuestSignInPath string
				GuestsPossible                      bool
			}
		}
		if code != 200 || json.Unmarshal([]byte(out), &response) != nil {
			t.Fatalf("%s SSO status %d", method, code)
		}
		v := response.Data
		if !v.GuestsPossible || v.GuestAccess != want || want == "" && strings.Contains(out, "guestSignInPath") || want != "" && v.GuestSignInPath != "/sso/"+v.Alias {
			t.Fatalf("wrong guest view for %s", method)
		}
		return v.Alias
	}
	alias := view(http.MethodPut, invited, sso.GuestsInvited)
	wantMeta(t, orgEvents(t, e.db, id, "sso.updated", "SSO", 1)[0], map[string]any{"guestAccess": sso.GuestsInvited})
	view(http.MethodPut, config+`}`, sso.GuestsInvited)
	view(http.MethodGet, "", sso.GuestsInvited)
	rows, err := e.svc.OperatorList(t.Context())
	if err != nil || len(rows) != 1 || rows[0].GuestAccess != sso.GuestsInvited {
		t.Fatalf("operator list missing guest setting: %v", err)
	}
	f.want("editor", http.MethodPut, path, all, 403)
	f.want("editor", http.MethodPut, path, strings.Replace(all, `"autoProvision":true`, `"autoProvision":false`, 1), 200)
	f.want("editor", http.MethodPut, path, all, 403)
	view(http.MethodPut, all, sso.GuestsAll)
	f.want("editor", http.MethodPut, path, all, 200) // unchanged grant
	e.markGuest(t, &sso.Provider{OrganizationID: id}, "guest-owner", alias)
	if _, err := e.orgs.AddMember(t.Context(), id, "guest-owner", rbac.RoleOwner); err != nil {
		t.Fatal(err)
	}
	if code, out := f.do("owner", http.MethodPut, path, config+`,"breakGlassSubs":["guest-owner"]}`); code != 400 || !strings.Contains(out, "A guest cannot be a break-glass owner") {
		t.Errorf("guest break-glass owner: %d", code)
	}
	view(http.MethodPut, config+`,"guestAccess":""}`, "")
}

func TestSSOGuestMembership(t *testing.T) {
	for _, tc := range []struct {
		name, access string
		auto         bool
	}{
		{"invitation", sso.GuestsInvited, true},
		{"automatic", sso.GuestsAll, true},
		{"account only", sso.GuestsAll, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAuthzFixture(t)
			f.projH.SetProjectTokens(f.db.C("project_tokens"), 90)
			e := newSSOEnvWithProjects(t, f.db, f.projSvc)
			h := account.NewHandler(e.users, nil, nil)
			h.SetProvisioner(e.svc)
			h.Routes(f.router)
			sso.NewHandler(e.svc, f.orgPolicy, e.users, ssoIssuer, nil).Routes(f.router)
			id := f.org("Acme", map[string]string{"actor": rbac.RoleOwner})
			other := f.org("Other", map[string]string{"other-owner": rbac.RoleOwner})
			invited, byDefault, foreign := f.newProject(id, nil), f.newProject(id, nil), f.newProject(other, nil)
			base := "/organizations/" + id
			f.want("actor", http.MethodPost, base+"/roles", `{"name":"READER","permissions":["organization:read"]}`, 200)
			entra := e.entraProvider(t, id, tc.access)
			p := e.configure(t, id, func(r *sso.PutRequest) {
				r.DiscoveryURL, r.AutoProvision = entra.DiscoveryURL, tc.auto
				r.DefaultRole, r.DefaultProjectIDs = "READER", &[]string{byDefault}
			})
			var token string
			if tc.access == sso.GuestsInvited {
				token = f.sendInvite("actor", base+"/member", `{"email":"`+guestEmail+`","role":"MEMBER","projectIds":["`+invited+`"]}`)
			}
			request := func(method, path string) int {
				t.Helper()
				rc := guestLogin(p, "guest")
				if code := e.svc.Guard(ctx, rc); code != "" {
					t.Fatalf("guest refused: %s", code)
				}
				status, _ := f.doRC(rc, method, path, "")
				return status
			}
			if code := request(http.MethodPost, "/user"); code != 200 {
				t.Fatalf("POST /user: %d", code)
			}
			u, err := e.users.FindBySub(ctx, "guest")
			if err != nil || u == nil || u.Guest == nil || u.Guest.OrganizationID != id || u.Guest.Email != guestEmail || u.SSOAlias != p.Alias || u.EmailVerified() {
				t.Fatalf("guest account not bound: %v", err)
			}
			wantRole := ""
			if token != "" {
				if f.role(id, u.Sub) != "" || request(http.MethodPost, "/organization-invites/accept/"+token) != 202 {
					t.Fatal("expected membership only after accepting the invitation")
				}
				wantRole = rbac.RoleMember
			} else if tc.auto {
				wantRole = "READER"
				wantMeta(t, orgEvents(t, e.db, id, "member.auto_provisioned", "SSO", 1)[0], map[string]any{
					"tenantId": guestTenantID, "objectId": guestObjectID, "homeTenantId": guestHomeID,
				})
			}
			if f.role(id, u.Sub) != wantRole || f.project(invited).IsMember(u.Sub) != (token != "") || f.project(byDefault).IsMember(u.Sub) != (wantRole == "READER") {
				t.Fatal("wrong role or project membership")
			}
			for _, suffix := range []string{"", "/members", "/invites", "/roles", "/roles/permissions", "/audit", "/audit/export", "/sso"} {
				if code := request(http.MethodGet, "/organizations/"+other+suffix); code != 403 && code != 404 {
					t.Errorf("other organization %s: %d", suffix, code)
				}
			}
			for _, suffix := range []string{"", "/members", "/access-tokens", "/service-accounts"} {
				if code := request(http.MethodGet, "/project/"+foreign+suffix); code != 403 && code != 404 {
					t.Errorf("other project %s: %d", suffix, code)
				}
			}
			// The partner can still require its own provider for this address.
			e.verified(t, other, "partner.test")
			e.configure(t, other, func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"other-owner"} })
			if got := e.svc.Guard(ctx, guestLogin(p, "guest")); got != sso.RefusedRequired {
				t.Errorf("partner enforcement: %q", got)
			}
			event := orgEvents(t, e.db, other, "sso.login_refused", "SSO", 1)[0]
			data, _ := json.Marshal(event)
			for _, private := range []string{id, p.Alias, guestEmail, guestHomeID, guestTenantID, guestObjectID} {
				if strings.Contains(string(data), private) {
					t.Error("partner audit disclosed guest identity")
				}
			}
		})
	}
}

// A guest's request that passed every check and then waits, while the provider is removed, must give no membership.
func TestSSOGuestGrantDuringRemoval(t *testing.T) {
	for _, tc := range []struct {
		name, access, held string // held: the table that the way in reads after its checks of the guest and before it writes
		status             int
	}{
		{"automatic", sso.GuestsAll, "roleDefinition", 200},
		{"organization invitation", sso.GuestsInvited, "organizationInvite", 403}, // it reads the role under the provider's lock
		{"project invitation", sso.GuestsInvited, "roleDefinition", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAuthzFixture(t)
			e := newSSOEnvWithProjects(t, f.db, f.projSvc)
			h := account.NewHandler(e.users, nil, nil)
			h.SetProvisioner(e.svc)
			h.Routes(f.router)
			id := f.org("Acme", map[string]string{"actor": rbac.RoleOwner})
			base := "/organizations/" + id
			f.want("actor", http.MethodPost, base+"/roles", `{"name":"READER","permissions":["organization:read"]}`, 200)
			f.want("actor", http.MethodPost, base+"/roles", `{"name":"SENDER","permissions":["organization:read","project:manage_members"]}`, 200)
			f.person("sender")
			if _, err := f.orgs.AddMember(ctx, id, "sender", "SENDER"); err != nil {
				t.Fatal(err)
			}
			project := f.newProject(id, map[string]string{"sender": "MEMBER"})
			entra := e.entraProvider(t, id, tc.access)
			p := e.configure(t, id, func(r *sso.PutRequest) {
				r.DiscoveryURL, r.AutoProvision = entra.DiscoveryURL, true
				r.DefaultRole, r.DefaultProjectIDs = "READER", &[]string{project}
			})
			e.markGuest(t, p, "guest", p.Alias)
			path := "/user"
			switch tc.name {
			case "organization invitation":
				path = "/organization-invites/accept/" + f.sendInvite("actor", base+"/member", `{"email":"`+guestEmail+`","role":"READER"}`)
			case "project invitation":
				path = "/project-invites/accept/" + f.sendInvite("sender", "/project-invites/invite", `{"email":"`+guestEmail+`","projectId":"`+project+`"}`)
			}
			rc := guestLogin(p, "guest")
			if code := e.svc.Guard(ctx, rc); code != "" {
				t.Fatalf("guest refused: %s", code)
			}

			// Hold the read, so that the whole removal happens meanwhile.
			tx, err := f.db.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, `LOCK TABLE "`+tc.held+`" IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			answer := make(chan int, 1)
			go func() {
				code, _ := f.doRC(rc, http.MethodPost, path, "")
				answer <- code
			}()
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				var waits bool
				if err := f.db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil {
					t.Fatal(err)
				}
				if waits {
					break
				}
				if time.Now().After(end) || len(answer) > 0 {
					t.Fatal("the grant did not wait for the read")
				}
			}
			removal, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			if err := e.svc.Delete(removal, &user.User{Sub: "actor"}, id); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if code := <-answer; code != tc.status {
				t.Errorf("answer %d, want %d", code, tc.status)
			}
			if f.role(id, "guest") != "" || f.project(project).IsMember("guest") {
				t.Error("a membership outlived the provider")
			}
			if u, err := e.users.FindBySub(ctx, "guest"); err != nil || u == nil || u.Guest != nil {
				t.Errorf("the binding was not released: %v", err)
			}
		})
	}
}

// A grant that is being written when the removal starts is finished first, and then taken away with the others.
func TestSSOGuestRemovalWaitsForGrant(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	p := e.entraProvider(t, id, sso.GuestsAll)
	e.markGuest(t, p, "guest", p.Alias)
	u, err := e.users.FindBySub(ctx, "guest")
	if err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	if err := e.users.GrantToGuest(ctx, u, func(ctx context.Context) error {
		go func() { removed <- e.svc.Delete(t.Context(), &user.User{Sub: "owner"}, id) }()
		select {
		case err := <-removed:
			t.Errorf("the removal did not wait: %v", err)
			removed <- err
		case <-time.After(500 * time.Millisecond):
		}
		_, err := e.orgs.AddMember(ctx, id, "guest", rbac.RoleMember)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if m, err := e.orgs.FindMember(ctx, id, "guest"); err != nil || m != nil {
		t.Errorf("a membership outlived the provider: %v", err)
	}
}

// An operator who adds a guest again while the removal waits for Keycloak waits too, and is refused.
func TestSSOGuestOperatorAddDuringRemoval(t *testing.T) {
	for _, api := range []string{"operator console", "Admin API"} {
		t.Run(api, func(t *testing.T) {
			e := newSSOEnv(t)
			ctx := t.Context()
			id := e.org(t, "Acme", "owner")
			p := e.entraProvider(t, id, sso.GuestsAll)
			e.markGuest(t, p, "guest", p.Alias)
			u, err := e.users.FindBySub(ctx, "guest")
			if err != nil {
				t.Fatal(err)
			}
			const iss, cid = "operators", "console"
			router := chi.NewRouter()
			admin.NewHandler(admin.NewRepo(e.db), nil, e.users, nil, nil, nil, nil, nil, nil, nil, "", iss, cid).Routes(router)
			add := func() (int, string) {
				if api == "Admin API" {
					return adminAPICall(t, e.db, http.MethodPost, "/organizations/"+id+"/members", `{"sub":"guest","role":"MEMBER"}`)
				}
				req := httptest.NewRequest(http.MethodPost, "/admin/organizations/"+id+"/member", strings.NewReader(`{"userId":"`+u.ID+`","role":"MEMBER"}`))
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "operator", Issuer: iss, Azp: cid})))
				return w.Code, w.Body.String()
			}
			if code, body := add(); code >= 300 {
				t.Fatalf("adding a guest of a provider that stays: %d %s", code, body)
			}
			answer := make(chan string, 1)
			e.kc.mu.Lock()
			e.kc.users["guest"] = &fakeKCUser{email: guestEmail, links: []string{p.Alias}, verified: true, origin: p.Alias}
			e.kc.onUserPut = func() { // the membership is gone, the mark is not
				e.kc.mu.Lock()
				e.kc.onUserPut = nil
				e.kc.mu.Unlock()
				go func() {
					code, body := add()
					answer <- fmt.Sprint(code, " ", body)
				}()
				time.Sleep(500 * time.Millisecond)
			}
			e.kc.mu.Unlock()
			if err := e.svc.Delete(ctx, &user.User{Sub: "owner"}, id); err != nil {
				t.Fatal(err)
			}
			if got := <-answer; !strings.HasPrefix(got, "403 ") || !strings.Contains(got, "This guest sign-in was removed") {
				t.Errorf("answer %s, want 403", got)
			}
			if m, err := e.orgs.FindMember(ctx, id, "guest"); err != nil || m != nil {
				t.Errorf("a membership outlived the provider: %v", err)
			}
		})
	}
}

func TestSSOGuestWarmReplica(t *testing.T) {
	for _, c := range []struct{ change, first, known string }{
		{"off", sso.RefusedDomain, sso.RefusedDomain},
		{"disabled", sso.RefusedIdPDisabled, sso.RefusedIdPDisabled},
		{"retired", sso.RefusedIdPDisabled, sso.RefusedIdPDisabled},
		{"deleted", sso.RefusedIdPDisabled, sso.RefusedIdPDisabled},
		{"partner", sso.RefusedDomain, sso.RefusedRequired},
		{"invited", sso.RefusedGuestInvite, ""},
	} {
		t.Run(c.change, func(t *testing.T) {
			ctx := t.Context()
			e := newSSOEnv(t)
			id := e.org(t, "Acme", "owner")
			p := e.entraProvider(t, id, sso.GuestsAll)
			e.markGuest(t, p, "known", p.Alias)
			second := restartedSSOService(t, e, e.kc.URL)
			// A change to an unrelated domain will force the second replica to
			// refresh the same snapshot that expires after a minute.
			e.verified(t, id, "refresh.test")
			if got := second.Guard(ctx, guestLogin(p, "known")); got != "" {
				t.Fatalf("warming second replica: %q", got)
			}
			switch c.change {
			case "off", "invited":
				access := ""
				if c.change == "invited" {
					access = sso.GuestsInvited
				}
				e.entraProvider(t, id, access)
			case "disabled":
				if err := e.svc.OperatorSetDisabled(ctx, "operator", id, true); err != nil {
					t.Fatal(err)
				}
			case "retired":
				mustInsert(t, e.db, "org_sso_retired_alias", pgdoc.M{"id": p.Alias})
			case "deleted":
				if err := e.svc.Delete(ctx, &user.User{Sub: "owner"}, id); err != nil {
					t.Fatal(err)
				}
			case "partner":
				partner := e.org(t, "Partner", "partner-owner")
				e.verified(t, partner, "partner.test")
				e.configure(t, partner, func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"partner-owner"} })
			}
			rc := guestLogin(p, "new")
			if got := second.Guard(ctx, rc); got != c.first || rc.Guest != nil {
				t.Fatalf("first guest with warm cache: %q, want %q", got, c.first)
			}
			if u, err := e.users.FindBySub(ctx, rc.Sub); u != nil || err != nil {
				t.Fatalf("account on refusal: %v", err)
			}
			if c.change == "invited" {
				mustInsert(t, e.db, "organizationInvite", org.Invite{OrganizationID: id, Email: guestEmail, ExpiresAt: time.Now().Add(time.Hour)})
				if got := second.Guard(ctx, rc); got != "" {
					t.Fatalf("invited: %q", got)
				}
				u, err := e.users.FromClaims(ctx, user.ClaimsOf(rc))
				if err != nil || second.Provision(ctx, rc, u) != nil {
					t.Fatal("could not initialize guest")
				}
				if m, err := e.orgs.FindMember(ctx, id, u.Sub); m != nil || err != nil {
					t.Fatalf("stale all granted membership: %v", err)
				}
			}
			if err := second.OperatorReleaseDomain(ctx, "operator", "refresh.test"); err != nil {
				t.Fatal(err)
			}
			if got := second.Guard(ctx, guestLogin(p, "known")); got != c.known {
				t.Fatalf("known guest after cache refresh: %q, want %q", got, c.known)
			}
		})
	}
}

// The site's first provider is younger than the rules another replica keeps. Its first people are checked there too, and a
// guest gets the mark.
func TestSSOGuestFirstProviderWarmReplica(t *testing.T) {
	for access, want := range map[string]string{sso.GuestsAll: "", sso.GuestsInvited: sso.RefusedGuestInvite, "": sso.RefusedDomain} {
		t.Run("guests "+access, func(t *testing.T) {
			ctx := t.Context()
			e := newSSOEnv(t)
			id := e.org(t, "Acme", "owner")
			second := restartedSSOService(t, e, e.kc.URL)
			if got := second.Guard(ctx, local("anybody", "anybody@plain.test")); got != "" {
				t.Fatalf("warming second replica: %q", got)
			}
			p := e.entraProvider(t, id, access)
			rc := guestLogin(p, "new")
			if got := second.Guard(ctx, rc); got != want || (rc.Guest != nil) != (want == "") {
				t.Fatalf("first guest: %q, want %q; %+v", got, want, rc.Guest)
			}
			if want != "" {
				return
			}
			if u, err := e.users.FromClaims(ctx, user.ClaimsOf(rc)); err != nil || u.Guest == nil {
				t.Fatalf("account without the mark: %+v, %v", u, err)
			}
			if got := second.Guard(ctx, guestLogin(p, "new")); got != "" {
				t.Errorf("second request: %q", got)
			}
		})
	}
}

// Rules from before the site's first provider do not let a guest's other sessions through, nor a refused guest who sets a
// password. The guest's own token works.
func TestSSOGuestOtherSessionWarmReplica(t *testing.T) {
	refused := local("refused", "refused@partner.test")
	refused.EmailVerified, refused.Entra = false, httpx.NewEntraClaims(guestTenantID, guestObjectID, "https://sts.windows.net/"+guestHomeID+"/", "refused@partner.test", "1")
	for name, c := range map[string]struct {
		rc    *httpx.RequestContext
		other bool // the site has another organization's provider already
		want  string
	}{
		"password":                          {local("known", guestEmail), false, sso.RefusedIdPMismatch},
		"password, next to another":         {local("known", guestEmail), true, sso.RefusedIdPMismatch},
		"provider for everybody":            {brokered("known", "google", guestEmail), false, sso.RefusedIdPMismatch},
		"token":                             {&httpx.RequestContext{Sub: "known", Issuer: ssoIssuer, PAT: true}, false, ""},
		"password of a guest without a row": {refused, false, sso.RefusedIdPMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			e := newSSOEnv(t)
			e.realmProvider("google", true)
			if c.other {
				e.configure(t, e.org(t, "Other", "other-owner"), nil)
			}
			id := e.org(t, "Acme", "owner")
			second := restartedSSOService(t, e, e.kc.URL)
			if got := second.Guard(ctx, local("anybody", "anybody@plain.test")); got != "" {
				t.Fatalf("warming second replica: %q", got)
			}
			p := e.entraProvider(t, id, sso.GuestsAll)
			e.markGuest(t, p, "known", p.Alias)
			if got := second.Guard(ctx, c.rc); got != c.want {
				t.Errorf("Guard = %q, want %q", got, c.want)
			}
		})
	}
}

// Keycloak has the instance of a first save shortly before the save is stored. Nobody gets an account through it until then,
// nor while it is left there by a save that failed; the next save lets guests in with their mark.
func TestSSOGuestFirstSaveBreaksOff(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	draft, err := e.svc.Draft(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	second := restartedSSOService(t, e, e.kc.URL)
	if got := second.Guard(ctx, local("anybody", "anybody@plain.test")); got != "" {
		t.Fatalf("warming second replica: %q", got)
	}
	refused := func(when string) {
		t.Helper()
		for name, svc := range map[string]*sso.Service{"first": e.svc, "second": second} {
			if got := svc.Guard(ctx, guestLogin(draft, "new")); got != sso.RefusedIdPDisabled {
				t.Errorf("%s, %s replica: %q, want %q", when, name, got, sso.RefusedIdPDisabled)
			}
		}
	}
	instance := func() map[string]any {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		return e.kc.instances[draft.Alias]
	}
	save, cancel := context.WithCancel(ctx)
	defer cancel()
	saved := make(chan error, 1)
	if err := e.orgs.InOrganization(ctx, id, func(context.Context) error { // the save waits for this before it is stored
		go func() {
			_, err := e.svc.Put(save, &user.User{Sub: "owner"}, id, sso.PutRequest{Protocol: "oidc", ClientID: "c", ClientSecret: "s",
				DiscoveryURL: e.kc.URL + "/x/.well-known/openid-configuration", DefaultRole: rbac.RoleMember, Enabled: true})
			saved <- err
		}()
		for end := time.Now().Add(20 * time.Second); instance()["enabled"] != true; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the save did not reach Keycloak")
			}
		}
		refused("save not stored yet")
		cancel()
		if err := <-saved; err == nil {
			t.Error("the cancelled save was stored")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if left := instance(); left != nil {
		t.Errorf("a cancelled save left its instance: %v", left)
	}
	e.put(map[string]any{"alias": draft.Alias, "enabled": true}) // Keycloak did not answer the cleanup either
	refused("instance left behind")
	p := e.entraProvider(t, id, sso.GuestsAll)
	rc := guestLogin(p, "new")
	if got := second.Guard(ctx, rc); got != "" || p.Alias != draft.Alias {
		t.Fatalf("after the next save: %q", got)
	}
	if u, err := e.users.FromClaims(ctx, user.ClaimsOf(rc)); err != nil || u.Guest == nil {
		t.Fatalf("account without the mark: %+v, %v", u, err)
	}
}

func TestSSOGuestProofAudit(t *testing.T) {
	e := newSSOEnv(t)
	id := e.org(t, "Acme", "owner")
	p := e.entraProvider(t, id, sso.GuestsAll)
	for _, missing := range []string{"tenant", "object", "home", "address"} {
		rc := guestLogin(p, "new")
		switch missing {
		case "tenant":
			rc.Entra.Tenant = guestHomeID
		case "object":
			rc.Entra.Object = ""
		case "home":
			rc.Entra.Home = ""
		case "address":
			rc.Entra = httpx.NewEntraClaims(guestTenantID, guestObjectID, "https://sts.windows.net/"+guestHomeID+"/", guestEmail, nil)
		}
		for range 2 {
			if code := e.svc.Guard(t.Context(), rc); code != sso.RefusedGuestProof {
				t.Fatalf("missing %s: %q", missing, code)
			}
		}
	}
	var details []string
	for _, event := range orgEvents(t, e.db, id, "sso.login_refused", "SSO", 4) {
		detail, _ := event.ResourceMetadata["detail"].(string)
		details = append(details, detail)
		data, _ := json.Marshal(event)
		for _, private := range []string{guestEmail, guestHomeID, guestTenantID, guestObjectID} {
			if strings.Contains(strings.ToLower(string(data)), private) {
				t.Error("refusal disclosed an address or Entra identifier")
			}
		}
	}
	slices.Sort(details)
	if !slices.Equal(details, []string{"address", "home", "object", "tenant"}) {
		t.Errorf("audit details: %v", details)
	}
	e.markGuest(t, p, "known", p.Alias)
	other := e.entraProvider(t, e.org(t, "Other", "other-owner"), sso.GuestsAll)
	if code := e.svc.Guard(t.Context(), guestLogin(other, "known")); code != sso.RefusedIdPMismatch {
		t.Fatalf("wrong provider: %q", code)
	}
	data, _ := json.Marshal(orgEvents(t, e.db, id, "sso.login_refused", "SSO", 5))
	if strings.Contains(string(data), other.Alias) || strings.Contains(string(data), guestEmail) {
		t.Fatal("refusal exposed another provider's alias or address")
	}
}
