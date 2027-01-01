//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func providerGroupEnv(t *testing.T) (*authzFixture, *ssoEnv, string, string) {
	t.Helper()
	f, id, groups := groupOrg(t)
	e := newSSOEnvOn(t, f.db)
	e.svc.SetMappedGroupCheck(f.projH.MayGiveMapped)
	sso.NewHandler(e.svc, f.orgPolicy, e.users, ssoIssuer, nil).Routes(f.router)
	a := account.NewHandler(e.users, audit.NewService(audit.NewRepo(f.db), slog.New(slog.DiscardHandler)), f.db.C("client_api_keys"))
	a.SetProvisioner(e.svc)
	a.Routes(f.router)
	return f, e, id, groups
}

func (e *ssoEnv) groupSignIn(sub, alias string, issued, signedIn time.Time, groups ...string) *httpx.RequestContext {
	rc := brokered(sub, alias, sub+"@example.invalid", groups...)
	rc.SignInIssuedAt, rc.AuthTime = issued, signedIn
	rc.IdPGroupsAlias = alias
	e.kc.setProviderGroups(rc)
	return rc
}

func (f *fakeKeycloak) setProviderGroups(rc *httpx.RequestContext) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.users[rc.Sub]
	if u == nil {
		u = &fakeKCUser{email: rc.Email}
		f.users[rc.Sub] = u
	}
	if u.attrs == nil {
		u.attrs = map[string][]string{}
	}
	u.attrs["idp_groups."+rc.IdP] = rc.IdPGroups
}

func TestSSOAccessGroupsFollowSignIn(t *testing.T) {
	f, e, id, groups := providerGroupEnv(t)
	ctx := t.Context()
	path := groups + "/" + f.newGroup("owner", groups, "Ops")
	people := path + "/members"
	f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 409)
	if _, err := e.svc.Draft(ctx, id); err != nil {
		t.Fatal(err)
	}
	f.want("owner", "POST", groups, `{"name":"Draft","idpGroup":"ops"}`, 409)
	f.want("owner", "PATCH", path, `{"idpGroup":"ops\u2028team"}`, 400)
	f.want("owner", "PATCH", path, `{"idpGroup":"`+strings.Repeat("é", 257)+`"}`, 400)
	p := e.configure(t, id, func(r *sso.PutRequest) { r.AutoProvision = false })
	f.want("owner", "POST", people, `{"sub":"bea"}`, 200)
	f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200) // setting a mapping clears the manual row
	type person struct {
		Sub        string
		SignedInAt *time.Time
		Lapsed     bool
	}
	list := func() []person { return answer[[]person](f, "owner", "GET", people, "") }
	if got := list(); len(got) != 0 {
		t.Fatalf("manual row survived mapping: %+v", got)
	}
	f.want("owner", "POST", people, `{"sub":"bea"}`, 409)
	f.want("owner", "DELETE", people+"/bea", "", 409)
	projectID := f.newProject(id, nil)
	groupID := strings.TrimPrefix(path, groups+"/")
	putDecisionGrant(t, f.orgs.Access(), groupGrant(id, projectID, groupID, "read"))
	counts := "/project/" + projectID + "/resources/counts"
	signIn := func(rc *httpx.RequestContext) {
		t.Helper()
		if code, out := f.doRC(rc, "POST", "/user", ""); code != http.StatusOK {
			t.Fatalf("sign-in rejected: %d %s", code, out)
		}
	}
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	old := base.Add(-8 * 24 * time.Hour)
	signIn(e.groupSignIn("bea", p.Alias, old, old, "ops"))
	signIn(e.groupSignIn("bea", p.Alias, base, old, "ops")) // refresh eight days later
	if got := list(); len(got) != 1 || got[0].SignedInAt == nil || !got[0].SignedInAt.Equal(old) || !got[0].Lapsed {
		t.Fatalf("refresh extended the original sign-in: %+v", got)
	}
	f.want("bea", "GET", counts, "", 404)
	join := e.groupSignIn("bea", p.Alias, base.Add(time.Minute), base.Add(time.Minute), "ops")
	signIn(join)
	f.want("bea", "GET", counts, "", 200)
	if got := list(); len(got) != 1 || got[0].Lapsed {
		t.Fatalf("new sign-in didn't restore access: %+v", got)
	}
	// Signing in through another org must not change the groups here, even for a member of both.
	other := f.org("Other", map[string]string{"bea": rbac.RoleBasic, "owner": rbac.RoleOwner})
	otherProvider := e.configure(t, other, func(r *sso.PutRequest) { r.AutoProvision = false })
	signIn(e.groupSignIn("bea", otherProvider.Alias, base.Add(2*time.Minute), base, "OPS"))
	signIn(e.groupSignIn("bea", p.Alias, base.Add(2*time.Minute), time.Time{}))
	f.want("bea", "GET", counts, "", 200)

	leave := e.groupSignIn("bea", p.Alias, base.Add(3*time.Minute), base.Add(3*time.Minute), "OPS") // exact match only
	signIn(leave)
	e.kc.setProviderGroups(join) // even if the provider now asserts these groups again
	signIn(join)                 // older iat must never put the member back
	e.kc.setProviderGroups(leave)
	// An A session can refresh after another provider wrote the account's groups.
	// Even a matching stamp cannot vouch for groups the scoped attribute doesn't confirm.
	for _, source := range []string{otherProvider.Alias, "", p.Alias} {
		refreshed := *join
		refreshed.SignInIssuedAt, refreshed.IdPGroupsAlias = base.Add(10*time.Minute), source
		signIn(&refreshed)
		if got := list(); len(got) != 0 {
			t.Fatalf("unproven group source %q populated the group: %+v", source, got)
		}
	}
	f.want("bea", "GET", counts, "", 404)
	if evs := f.groupEvents(audit.ResourceAccessGroupMember, audit.ActionUpdate); len(evs) != 2 {
		t.Fatalf("want one join and one leave audit, got %d", len(evs))
	} else {
		joined, left := 0, 0
		for _, ev := range evs {
			if ev.OrganizationID != id || ev.Actor.ID != "bea" {
				t.Fatalf("wrong audit subject: %+v", ev)
			}
			for key, n := range map[string]*int{"joined": &joined, "left": &left} {
				if names, ok := ev.ResourceMetadata[key].([]any); ok && len(names) == 1 && names[0] == "Ops" {
					*n++
				}
			}
		}
		if joined != 1 || left != 1 {
			t.Fatalf("wrong groups in audit: joins=%d, leaves=%d", joined, left)
		}
	}

	join = e.groupSignIn("bea", p.Alias, base.Add(4*time.Minute), base, "ops")
	leave = e.groupSignIn("bea", p.Alias, base.Add(5*time.Minute), base, "OPS")
	codes := make(chan int, 2)
	for _, rc := range []*httpx.RequestContext{join, leave} {
		go func() { code, _ := f.doRC(rc, "POST", "/user", ""); codes <- code }()
	}
	for range 2 {
		if code := <-codes; code != 200 {
			t.Fatalf("parallel sign-in failed: %d", code)
		}
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("newer token lost to older parallel sign-in: %+v", got)
	}

	cfg := sso.PutRequest{Protocol: p.Protocol, DiscoveryURL: p.DiscoveryURL, ClientID: p.ClientID}
	if _, err := e.svc.Put(ctx, &user.User{Sub: "owner"}, id, cfg); err != nil {
		t.Fatal(err)
	}
	join = e.groupSignIn("bea", p.Alias, base.Add(6*time.Minute), base, "ops")
	signIn(join)
	if got := list(); len(got) != 0 {
		t.Fatalf("disabled provider populated a group: %+v", got)
	}
	cfg.Enabled, cfg.AutoProvision = true, true
	if _, err := e.svc.Put(ctx, &user.User{Sub: "owner"}, id, cfg); err != nil {
		t.Fatal(err)
	}
	f.person("new")
	signIn(e.groupSignIn("new", p.Alias, base, base, "ops"))
	if got := list(); len(got) != 1 || got[0].Sub != "new" {
		t.Fatalf("newly provisioned member missing from group: %+v", got)
	}

	f.want("owner", "PATCH", path, `{"idpGroup":"other"}`, 200)
	if got := list(); len(got) != 0 {
		t.Fatalf("old provider rows survived remapping: %+v", got)
	}
	restore := unreadable(t, f.db, "access_signins")
	signIn(e.groupSignIn("bea", p.Alias, base.Add(7*time.Minute), base, "other"))
	restore()
	if got := list(); len(got) != 0 {
		t.Fatalf("failed sync partially populated the group: %+v", got)
	}
	signIn(e.groupSignIn("bea", p.Alias, base.Add(7*time.Minute), base, "other"))
	if got := list(); len(got) != 1 || got[0].SignedInAt == nil || !got[0].SignedInAt.Equal(base.Add(3*time.Minute)) {
		t.Fatalf("last actual sign-in moved backwards: %+v", got)
	}
	f.grantsSwitch(false)
	off := base.Add(8 * time.Minute)
	signIn(e.groupSignIn("mia", p.Alias, off, off, "other"))
	if got := list(); len(got) != 1 || got[0].Sub != "bea" {
		t.Fatalf("switch off allowed a join or removed an existing member: %+v", got)
	}
	signIn(e.groupSignIn("bea", p.Alias, off, off))
	if got := list(); len(got) != 0 {
		t.Fatalf("switch off blocked a departure: %+v", got)
	}
	f.grantsSwitch(true)
	signIn(e.groupSignIn("mia", p.Alias, off, off, "other"))
	if got := list(); len(got) != 1 || got[0].Sub != "mia" {
		t.Fatalf("switch on did not allow a join: %+v", got)
	}
	f.want("owner", "PATCH", path, `{"idpGroup":""}`, 200)
	if got := list(); len(got) != 0 {
		t.Fatalf("provider rows survived ending the mapping: %+v", got)
	}
	f.want("owner", "POST", people, `{"sub":"bea"}`, 200)
}

// A slow Keycloak must not hold the organization, and what changes while it answers is seen afterwards.
func TestSSOAccessGroupsAskKeycloakOutsideTheOrganizationLock(t *testing.T) {
	f, e, id, groups := providerGroupEnv(t)
	ctx := t.Context()
	p := e.configure(t, id, func(r *sso.PutRequest) { r.AutoProvision = false })
	groupID := f.newGroup("owner", groups, "Ops")
	path := groups + "/" + groupID
	f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200)
	projectID := f.newProject(id, nil)
	putDecisionGrant(t, f.orgs.Access(), groupGrant(id, projectID, groupID, "read"))
	counts := "/project/" + projectID + "/resources/counts"
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	// hold signs bea in with the group and runs fn while Keycloak holds its answer.
	// With snapshot, Keycloak has read the groups by then, and fn cannot change the answer.
	hold := func(snapshot bool, issued time.Time, fn func(ctx context.Context)) {
		t.Helper()
		gate := &e.kc.onUser
		if snapshot {
			gate = &e.kc.afterUser
		}
		asked, answer := make(chan struct{}), make(chan struct{})
		var once sync.Once
		wait := func() {
			first := false
			once.Do(func() { first = true })
			if first {
				close(asked)
				<-answer
			}
		}
		rc := e.groupSignIn("bea", p.Alias, issued, issued, "ops")
		gate.Store(&wait)
		defer gate.Store(nil)
		done := make(chan error, 1)
		go func() { done <- e.svc.Provision(ctx, rc, &user.User{Sub: "bea", Email: rc.Email}) }()
		release := sync.OnceFunc(func() { close(answer) })
		defer release()
		select {
		case <-asked:
		case err := <-done:
			t.Fatalf("the sign-in did not ask Keycloak: %v", err)
		}
		short, cancel := context.WithTimeout(ctx, 2*time.Second) // below the three seconds Keycloak may take
		defer cancel()
		fn(short)
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	during := func(issued time.Time, fn func(ctx context.Context)) { t.Helper(); hold(false, issued, fn) }
	apply := func(ctx context.Context, issued time.Time, groups ...string) {
		t.Helper()
		rc := e.groupSignIn("bea", p.Alias, issued, issued, groups...)
		if err := e.svc.Provision(ctx, rc, &user.User{Sub: "bea", Email: rc.Email}); err != nil {
			t.Fatal(err)
		}
	}
	members := func(want int) {
		t.Helper()
		if n, err := f.orgs.Access().Members.Count(ctx, nil); err != nil || n != int64(want) {
			t.Fatalf("group members: %d, want %d, %v", n, want, err)
		}
	}

	during(base, func(ctx context.Context) {
		if err := e.orgs.InOrganization(ctx, id, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("a sign-in holds the organization while Keycloak answers: %v", err)
		}
	})
	members(1)
	during(base.Add(time.Minute), func(ctx context.Context) { // a newer sign-in without the group is applied first
		apply(ctx, base.Add(2*time.Minute))
		members(0)
		e.groupSignIn("bea", p.Alias, base, base, "ops") // what the older sign-in reads still confirms its claim
	})
	members(0)
	during(base.Add(3*time.Minute), func(context.Context) { // the mapping ends
		f.want("owner", "PATCH", path, `{"idpGroup":""}`, 200)
	})
	members(0)
	f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200)
	hold(true, base.Add(190*time.Second), func(ctx context.Context) { // the last mapping ends and comes back
		f.want("owner", "PATCH", path, `{"idpGroup":""}`, 200)
		apply(ctx, base.Add(200*time.Second)) // without a mapping, this sign-in without the group is not stored
		f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200)
	})
	members(0)
	f.want("bea", "GET", counts, "", 404)
	hold(true, base.Add(205*time.Second), func(context.Context) { // the same, and Keycloak still confirms the groups
		f.want("owner", "PATCH", path, `{"idpGroup":""}`, 200)
		f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200)
	})
	members(1)
	f.want("bea", "GET", counts, "", 200)
	same := base.Add(210 * time.Second)
	for range 2 { // another sign-in of the same second is applied; the second time the stored times do not change
		hold(true, same, func(ctx context.Context) {
			apply(ctx, same)
			members(0)
		})
		members(0)
	}
	hold(true, same, func(ctx context.Context) { // Keycloak still confirms the groups when it is asked again
		apply(ctx, same)
		members(0)
		e.groupSignIn("bea", p.Alias, same, same, "ops")
	})
	members(1)
	for range 2 { // the second time no sign-in is stored before or after: only the membership tells them apart
		hold(true, base.Add(220*time.Second), func(ctx context.Context) { // the person leaves and joins again
			apply(ctx, base.Add(230*time.Second))
			if err := e.orgs.RemoveMember(ctx, id, "bea"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.orgs.AddMember(ctx, id, "bea", rbac.RoleBasic); err != nil {
				t.Fatal(err)
			}
		})
		members(0)
	}
	during(base.Add(4*time.Minute), func(ctx context.Context) { // the person leaves the organization
		if _, err := f.db.C("organization_members").DeleteMany(ctx, pgdoc.M{"organizationId": id, "sub": "bea"}); err != nil {
			t.Fatal(err)
		}
	})
	members(0)
}

func TestSSOAccessGroupDelegationWhenMappingTakesEffect(t *testing.T) {
	f, e, id, groups := providerGroupEnv(t)
	ctx := t.Context()
	staff, err := f.orgs.FindRoleByOrgAndName(ctx, id, "STAFF")
	if err != nil || staff == nil {
		t.Fatalf("staff role: %v", err)
	}
	staff.Permissions = append(staff.Permissions, rbac.OrganizationManageRoles)
	if err := f.orgs.SaveRole(ctx, staff); err != nil {
		t.Fatal(err)
	}
	e.kc.issuer = "https://login.microsoftonline.com/" + guestTenantID + "/v2.0"
	p := e.configure(t, id, func(r *sso.PutRequest) {
		r.DiscoveryURL = e.kc.URL + "/" + guestTenantID + "/v2.0/.well-known/openid-configuration"
		r.AutoProvision, r.Enabled = false, false
	})
	groupID := f.newGroup("owner", groups, "Ops")
	path := groups + "/" + groupID
	grant := groupGrant(id, f.newProject(id, nil), groupID, "read")
	putDecisionGrant(t, f.orgs.Access(), grant)
	f.want("staff", "PATCH", path, `{"idpGroup":"ops"}`, 403)
	f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200)
	f.want("staff", "PATCH", path, `{"idpGroup":"ops"}`, 403) // resubmitting still needs delegation

	url := "/organizations/" + id + "/sso"
	req := sso.PutRequest{Protocol: p.Protocol, DiscoveryURL: p.DiscoveryURL, ClientID: p.ClientID, GroupsClaim: p.GroupsClaim}
	save := func(status int) {
		t.Helper()
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		f.want("staff", "PUT", url, string(body), status)
	}
	req.GroupsClaim = "teams"
	save(403)
	req.GroupsClaim, req.Enabled = p.GroupsClaim, true
	save(403)
	req.Enabled, req.GuestAccess = false, new(sso.GuestsInvited)
	save(403)
	req.GuestAccess, req.ProviderName = nil, "Renamed"
	save(200)
	d, err := e.svc.ClaimDomain(ctx, &user.User{Sub: "staff"}, id, "company.test")
	if err != nil {
		t.Fatal(err)
	}
	e.setTXT(d.Domain, d.Token)
	f.want("staff", "POST", url+"/domains/"+d.Domain+"/verify", "", 403)
	if claim, err := e.repo.FindClaim(ctx, id, d.Domain); err != nil || claim == nil || claim.VerifiedAt != nil {
		t.Fatalf("domain verified without delegation: %+v, %v", claim, err)
	}

	// A grant is added while Keycloak writes the mapper. The check under the organization lock must see it.
	store := f.orgs.Access()
	if _, err := store.Grants.DeleteMany(ctx, pgdoc.M{"organizationId": id}); err != nil {
		t.Fatal(err)
	}
	e.kc.mu.Lock()
	e.kc.onMapper = func() bool {
		putDecisionGrant(t, store, grant)
		return true
	}
	e.kc.mu.Unlock()
	req.GroupsClaim = "teams"
	save(403)
	e.kc.mu.Lock()
	kcClaim := e.kc.mappers[p.Alias]["idp_groups"].Config["claim"]
	e.kc.mu.Unlock()
	stored, err := e.repo.ProviderForOrg(ctx, id)
	if err != nil || stored == nil || stored.GroupsClaim != p.GroupsClaim || kcClaim != p.GroupsClaim {
		t.Fatalf("groups mapper was not restored after rejected save: Keycloak=%q, err=%v", kcClaim, err)
	}
}

// A guest with "invited" joins by the invitation only, and as a member follows the mapped groups.
func TestSSOAccessGroupsOfGuests(t *testing.T) {
	f, e, id, groups := providerGroupEnv(t)
	p := e.entraProvider(t, id, sso.GuestsInvited)
	path := groups + "/" + f.newGroup("owner", groups, "Ops")
	f.want("owner", "PATCH", path, `{"idpGroup":"ops"}`, 200)
	e.markGuest(t, p, "guest", p.Alias)
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	signIn := func(want int, names ...string) {
		t.Helper()
		at = at.Add(time.Minute)
		rc := e.groupSignIn("guest", p.Alias, at, at, names...)
		rc.Email, rc.Entra = guestEmail, guestLogin(p, "guest").Entra
		if code := e.svc.Guard(t.Context(), rc); code != "" || rc.Guest == nil {
			t.Fatalf("guest refused: %q", code)
		}
		if code, out := f.doRC(rc, "POST", "/user", ""); code != http.StatusOK {
			t.Fatalf("sign-in: %d %s", code, out)
		}
		if got := answer[[]struct{ Sub string }](f, "owner", "GET", path+"/members", ""); len(got) != want {
			t.Fatalf("groups %v: %+v, want %d people", names, got, want)
		}
	}
	signIn(0, "ops")
	if role := f.role(id, "guest"); role != "" {
		t.Fatalf("a guest without an accepted invitation is %s", role)
	}
	if _, err := f.orgs.AddMember(t.Context(), id, "guest", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	signIn(1, "ops")
	signIn(0)

	// Added by hand, the guest's identity is in the audit log of their own organization, and in no other one.
	other := f.org("two", map[string]string{"owner": rbac.RoleOwner, "guest": rbac.RoleMember})
	for orgID, base := range map[string]string{id: groups, other: "/organizations/" + other + "/groups"} {
		people := base + "/" + f.newGroup("owner", base, "By hand") + "/members"
		f.want("owner", "POST", people, `{"sub":"guest"}`, 200)
		f.want("owner", "DELETE", people+"/guest", "", 200)
		for _, action := range []string{audit.ActionCreate, audit.ActionDelete} {
			ev := orgEvents(t, f.db, orgID, action, audit.ResourceAccessGroupMember, 1)[0]
			if _, told := ev.ResourceMetadata["member.guestObjectId"]; told != (orgID == id) || ev.ResourceMetadata["member.sub"] != "guest" {
				t.Errorf("%s in the guest's own organization %t: %+v", action, orgID == id, ev.ResourceMetadata)
			}
		}
	}
}
