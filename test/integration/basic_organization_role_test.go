//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

func TestBasicOrganizationRole(t *testing.T) {
	ctx := context.Background()
	f := newAuthzFixture(t)
	on := false
	f.orgs.SetAccessSwitches(func(context.Context) (platformconfig.Access, error) {
		return platformconfig.Access{Grants: on}, nil
	})
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "manager": "MANAGER", "member": rbac.RoleMember, "custom": "BASIC"})
	for name, key := range map[string]string{"MANAGER": rbac.OrganizationManageMembers, "BASIC": rbac.OrganizationRead} {
		if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: o, Name: name, Permissions: []string{key}}); err != nil {
			t.Fatal(err)
		}
	}
	f.person("unnamed", "named", "outsider", "pending")
	p, err := f.projSvc.CreateProject(ctx, "owner", "before", o, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := "/organizations/" + o
	rolesContainBasic := func(want bool) {
		t.Helper()
		code, body := f.do("owner", http.MethodGet, at+"/roles", "")
		if code != 200 || strings.Contains(body, `"id":"Basic"`) != want || !strings.Contains(body, `"name":"BASIC"`) {
			t.Fatalf("roles: %d %s; want Basic=%t and custom BASIC", code, body, want)
		}
	}
	rolesContainBasic(false)
	unnamed := `{"email":"unnamed@example.invalid","role":"Basic"}`
	f.want("manager", http.MethodPost, at+"/member", unnamed, 403)
	on = true
	rolesContainBasic(true)
	f.join("manager", o, "unnamed", unnamed)
	f.join("owner", o, "named", fmt.Sprintf(`{"email":"named@example.invalid","role":"Basic","projectIds":[%q]}`, p.ID))
	for _, sub := range []string{"named", "unnamed"} {
		if role := f.role(o, sub); role != "Basic" || f.project(p.ID).IsMember(sub) {
			t.Fatalf("invited member %s: role=%q, memberships=%v", sub, role, f.project(p.ID).Memberships)
		}
	}
	// The propagation helper must not even try to resolve project IDs for Basic.
	if err := f.projSvc.AddMemberToOrgProjects(ctx, o, "named", []string{"not-in-this-org"}); err != nil {
		t.Fatal(err)
	}
	implicit, err := f.projSvc.CreateProject(ctx, "owner", "implicit", o, nil)
	if err != nil || implicit.IsMember("unnamed") || implicit.IsMember("named") || !implicit.IsMember("custom") {
		t.Fatalf("implicit project: %+v, %v", implicit, err)
	}
	explicit, err := f.projSvc.CreateProject(ctx, "owner", "explicit", o, []string{"named"})
	if err != nil || !explicit.IsMember("named") || !explicit.IsMember("owner") || explicit.IsMember("unnamed") {
		t.Fatalf("explicit project: %+v, %v", explicit, err)
	}
	f.want("manager", http.MethodPut, at+"/member/admin/role", `{"role":"Basic"}`, 403)
	f.want("manager", http.MethodPut, at+"/member/member/role", `{"role":"Basic"}`, 200)
	f.want("manager", http.MethodPut, at+"/member/member/role", `{"role":"MEMBER"}`, 200)
	f.want("owner", http.MethodPost, at+"/member", `{"email":"pending@example.invalid","role":"Basic"}`, 202)
	on = false
	f.want("owner", http.MethodPut, at+"/member/member/role", `{"role":"Basic"}`, 403)
	f.want("pending", http.MethodPost, "/organization-invites/accept/"+f.inviteToken("pending", o), "", 403)
	rolesContainBasic(true)
	f.want("named", http.MethodDelete, at+"/member/member", "", 403)
	f.want("named", http.MethodDelete, at+"/member/named", "", 200)
	f.want("manager", http.MethodPut, at+"/member/unnamed/role", `{"role":"MEMBER"}`, 200)
	rolesContainBasic(false)
}

func TestBasicBillingActivationKeepsOnlyNamedProjectMembers(t *testing.T) {
	ctx := t.Context()
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "alice": rbac.RoleBasic, "bob": rbac.RoleBasic, "custom": "BASIC"})
	const bpID = "profile"
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"_id": "default", "baseCurrency": "USD"})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": bpID, "organizationId": o, "status": billing.StatusNew, "currency": "USD"})
	if err := f.orgs.Update(ctx, o, pgdoc.M{"billingProfileId": bpID}); err != nil {
		t.Fatal(err)
	}
	projects := map[string]string{}
	for _, sub := range []string{"alice", "bob"} {
		p, err := f.projSvc.CreateProject(ctx, "owner", "project-"+sub, o, []string{sub})
		if err != nil || !p.IsDisabled() {
			t.Fatalf("expected a project waiting on billing: %+v, %v", p, err)
		}
		projects[sub] = p.ID
	}
	bp, err := f.billing.FindByID(ctx, bpID)
	if err != nil || bp == nil {
		t.Fatalf("read billing profile: %v", err)
	}
	activation := billing.NewActivationService(f.billing, nil, nil)
	activation.SetActivateProjects(f.projH.ActivateBillingProjects)
	if err := activation.Activate(ctx, bp, billing.SourceAdmin); err != nil || bp.Status != billing.StatusActive {
		t.Fatalf("expected an active profile: %s, %v", bp.Status, err)
	}
	for named, id := range projects {
		p := f.project(id)
		if !p.IsEnabled() || !p.IsUserOwner("owner") || !p.IsMember("custom") {
			t.Fatalf("activation did not enable %s with its regular members: %+v", id, p)
		}
		for sub := range projects {
			if got, want := p.IsMember(sub), sub == named; got != want {
				t.Errorf("project %s membership for %s: got %t, want %t", p.Name, sub, got, want)
			}
		}
	}
}

func TestBasicCannotReadOrganizationOrBillingRecords(t *testing.T) {
	ctx := context.Background()
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "member": rbac.RoleMember, "basic": "Basic", "custom": "BASIC"})
	f.person("outsider")
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: o, Name: "BASIC", Permissions: []string{rbac.OrganizationRead}}); err != nil {
		t.Fatal(err)
	}
	const bp = "profile"
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": bp, "organizationId": o, "status": billing.StatusActive, "currency": "USD"})
	if err := f.orgs.Update(ctx, o, pgdoc.M{"billingProfileId": bp}); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "accountCreditTransaction", pgdoc.M{"_id": "record", "billingProfileId": bp})
	at := "/organizations/" + o
	for _, path := range []string{at, "/organizations"} {
		f.want("basic", http.MethodGet, path, "", 200)
	}
	for _, path := range []string{"/members", "/roles", "/roles/permissions", "/roles/BASIC", "/invites", "/audit", "/audit/export"} {
		f.want("basic", http.MethodGet, at+path, "", 403)
	}
	reads := chi.NewRouter()
	h := org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", user.NewRepo(f.db), nil)
	h.Routes(reads)
	h.Routes(f.router)
	for _, sub := range []string{"member", "custom"} {
		f.want(sub, http.MethodGet, "/billing-profile/"+bp, "", 200)
	}
	// An explicit project membership still must not expose the organization's balance through the project summary.
	p, err := f.projSvc.CreateProject(ctx, "owner", "explicit", o, []string{"basic", "custom"})
	if err != nil {
		t.Fatal(err)
	}
	for sub, full := range map[string]bool{"basic": false, "custom": true} {
		code, body := f.do(sub, http.MethodGet, "/project/"+p.ID+"/billing", "")
		if code != 200 || strings.Contains(body, `"fullName":`) != full {
			t.Fatalf("project billing as %s: %d %s", sub, code, body)
		}
	}
	_, outsider := f.do("outsider", http.MethodGet, "/billing-profile/"+bp, "")
	if code, body := f.do("basic", http.MethodGet, "/billing-profile/"+bp, ""); code != 404 || body != outsider {
		t.Fatalf("Basic saw a different profile response from outsiders: %d %s", code, body)
	}
	params := regexp.MustCompile(`\{[^}]+\}`)
	if err := chi.Walk(reads, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method != http.MethodGet {
			return nil
		}
		switch route {
		case "/billing-profile": // The person's profile list stays available, but empty.
			if code, body := f.do("basic", method, route, ""); code != 200 || !strings.Contains(body, `"data":[]`) {
				t.Errorf("profile list: %d %s", code, body)
			}
			return nil
		case "/billing-profile/countries", "/bill/gateways": // Site-wide reference data, not records of an organization.
			return nil
		case "/account-credit-transactions", "/collect-transactions", "/savings-plans":
			f.want("basic", method, route+"?billingProfileId="+bp, "", 404)
			return nil
		}
		path := strings.NewReplacer("{billingProfileId}", bp, "{gateway}", "stripe", "{transactionId}/download/", bp+"/download/").Replace(route)
		f.want("basic", method, params.ReplaceAllString(path, "record"), "", 404)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBefore019RemovesOnlyBasic(t *testing.T) {
	ctx := context.Background()
	f := newAuthzFixture(t)
	f.orgs.SetAccessSwitches(func(context.Context) (platformconfig.Access, error) {
		return platformconfig.Access{Grants: true}, nil
	})
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "member": rbac.RoleMember, "custom": "BASIC"})
	f.person("basic", "again")
	request := `{"email":"basic@example.invalid","role":"Basic"}`
	f.join("owner", o, "basic", request)
	f.want("owner", http.MethodPost, "/organizations/"+o+"/member", `{"email":"again@example.invalid","role":"Basic"}`, 202)
	f.want("owner", http.MethodPost, "/organizations/"+o+"/member", `{"email":"member@example.invalid","role":"MEMBER"}`, 202)
	before, err := f.orgs.FindMember(ctx, o, "basic")
	if err != nil || before == nil {
		t.Fatalf("membership before rollback: %+v, %v", before, err)
	}
	custom, err := f.orgs.FindMember(ctx, o, "custom")
	if err != nil || custom == nil {
		t.Fatalf("custom membership before rollback: %+v, %v", custom, err)
	}
	for _, table := range []string{"access_grants", "access_group_members"} {
		mustInsert(t, f.db, table, pgdoc.M{"membershipId": before.ID})
		mustInsert(t, f.db, table, pgdoc.M{"membershipId": custom.ID})
	}
	script, err := os.ReadFile("../../deploy/scripts/before-0.19-remove-basic.sql")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := f.db.Pool.Exec(ctx, string(script)); err != nil {
			t.Fatal(err)
		}
	}
	for sub, role := range map[string]string{"owner": "OWNER", "admin": "ADMIN", "member": "MEMBER", "custom": "BASIC", "basic": ""} {
		if got := f.role(o, sub); got != role {
			t.Errorf("%s after rollback: got %q, want %q", sub, got, role)
		}
	}
	// 0.19 treated membership alone as enough to see a profile and enrolled all members when no project members were named.
	members, err := f.orgs.Members(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	legacyProject := project.Project{}
	for _, m := range members {
		role := project.RoleMember
		if m.Role() == rbac.RoleOwner || m.Role() == rbac.RoleAdmin {
			role = project.RoleOwner
		}
		legacyProject.Memberships = append(legacyProject.Memberships, project.Membership{Sub: m.Sub, Role: role})
		if m.Sub == "basic" { // the billing profile's 0.19 membership check
			t.Fatal("former member could read the profile in 0.19")
		}
	}
	if legacyProject.IsMember("basic") || !legacyProject.IsMember("custom") {
		t.Fatalf("legacy project membership: %+v", legacyProject.Memberships)
	}
	f.join("owner", o, "basic", request)
	after, err := f.orgs.FindMember(ctx, o, "basic")
	if err != nil || after == nil || after.ID == before.ID {
		t.Fatalf("membership after rejoining: %+v, %v", after, err)
	}
	for _, table := range []string{"access_grants", "access_group_members", "organizationInvite"} {
		var rows []pgdoc.M
		if err := f.db.C(table).Find(ctx, nil, &rows); err != nil || len(rows) != 1 {
			t.Fatalf("%s has %d rows, want only the unrelated row: %v", table, len(rows), err)
		}
		if table == "organizationInvite" && rows[0]["role"] != "MEMBER" || table != "organizationInvite" && rows[0]["membershipId"] != custom.ID {
			t.Fatalf("%s left the wrong row", table)
		}
	}
	t.Run("without access tables", func(t *testing.T) {
		if _, err := freshPG(t).Pool.Exec(ctx, string(script)); err != nil {
			t.Fatal(err)
		}
	})
}
