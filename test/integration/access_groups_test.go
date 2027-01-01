//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (f *authzFixture) grantsSwitch(on bool) {
	f.t.Helper()
	if err := f.db.C("platformConfiguration").Upsert(f.t.Context(), "cfg", pgdoc.M{"defaultConfiguration": true, "access": pgdoc.M{"grants": on}}); err != nil {
		f.t.Fatal(err)
	}
}

// groupOrg has an owner, a member mia, a Basic member bea, and staff: a custom role that manages members and holds nothing else.
func groupOrg(t *testing.T) (f *authzFixture, orgID, groups string) {
	f = newAuthzFixture(t)
	f.grantsSwitch(true)
	orgID = f.org("one", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember, "bea": rbac.RoleBasic, "staff": "STAFF"})
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: orgID, Name: "STAFF",
		Permissions: []string{rbac.OrganizationRead, rbac.OrganizationManageMembers}}); err != nil {
		t.Fatal(err)
	}
	return f, orgID, "/organizations/" + orgID + "/groups"
}

// answer is the data of a 200.
func answer[T any](f *authzFixture, sub, method, path, body string) T {
	f.t.Helper()
	status, out := f.do(sub, method, path, body)
	var env struct {
		Data T `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal([]byte(out), &env) != nil {
		f.t.Fatalf("%s %s as %s: %d %s", method, path, sub, status, out)
	}
	return env.Data
}

type groupAnswer struct {
	ID, Name, MadeBy        string
	MemberCount, GrantCount int
}

func (f *authzFixture) newGroup(sub, groups, name string) string {
	f.t.Helper()
	return answer[groupAnswer](f, sub, "POST", groups, `{"name":"`+name+`"}`).ID
}

func groupGrant(orgID, projectID, groupID, level string) access.Grant {
	return access.Grant{OrganizationID: orgID, ProjectID: projectID, Principal: access.Principal{Type: "group", ID: groupID}, Level: level}
}

func (f *authzFixture) groupEvents(resource, action string) []audit.AuditEvent {
	f.t.Helper()
	var evs []audit.AuditEvent
	if err := f.db.C("auditEvent").Find(f.t.Context(), pgdoc.M{"resourceType": resource, "action": action}, &evs); err != nil {
		f.t.Fatal(err)
	}
	return evs
}

func TestAccessGroupGivesAndTakesAccess(t *testing.T) {
	f, o, groups := groupOrg(t)
	p := f.newProject(o, nil)
	counts := "/project/" + p + "/resources/counts"
	id := f.newGroup("owner", groups, "Ops")
	putDecisionGrant(t, f.orgs.Access(), groupGrant(o, p, id, "read"))
	people := groups + "/" + id + "/members"

	f.want("mia", "GET", counts, "", 404)
	type person struct{ Sub, Name, Email, AddedBy string }
	want := person{"mia", "mia@example.invalid", "mia@example.invalid", "owner"}
	for range 2 { // the second time changes nothing
		if got := answer[person](f, "owner", "POST", people, `{"sub":"mia"}`); got != want {
			t.Fatalf("added: %+v", got)
		}
	}
	if evs := f.groupEvents("ACCESS_GROUP_MEMBER", "CREATE"); len(evs) != 1 || evs[0].OrganizationID != o || evs[0].ResourceID != id ||
		evs[0].Actor.ID != "owner" || evs[0].ResourceMetadata["member.sub"] != "mia" {
		t.Fatalf("audit of an added person: %+v", evs)
	}
	if got := answer[[]person](f, "owner", "GET", people, ""); len(got) != 1 || got[0] != want {
		t.Fatalf("people: %+v", got)
	}
	f.want("mia", "GET", counts, "", 200)
	f.want("owner", "DELETE", people+"/mia", "", 200)
	f.want("mia", "GET", counts, "", 404)
	f.want("owner", "DELETE", people+"/mia", "", 404)

	// Somebody who was removed and comes back is in no group, even if an older version left the row.
	f.want("owner", "POST", people, `{"sub":"mia"}`, 200)
	var left access.GroupMember
	if ok, err := f.orgs.Access().Members.FindOne(t.Context(), pgdoc.M{"sub": "mia"}, &left); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.want("owner", "DELETE", "/organizations/"+o+"/member/mia", "", 200)
	mustInsert(t, f.db, "access_group_members", left)
	f.want("owner", "DELETE", people+"/mia", "", 404)
	f.join("owner", o, "mia", `{"email":"mia@example.invalid","role":"MEMBER","projectIds":[]}`)
	f.want("mia", "GET", counts, "", 404)
	if got := answer[[]person](f, "owner", "GET", people, ""); len(got) != 0 {
		t.Fatalf("people after coming back: %+v", got)
	}
	if got := answer[[]groupAnswer](f, "owner", "GET", groups, ""); len(got) != 1 || got[0].MemberCount != 0 || got[0].GrantCount != 1 {
		t.Fatalf("groups after coming back: %+v", got)
	}
	f.want("owner", "DELETE", people+"/mia", "", 404)
	if evs := f.groupEvents("ACCESS_GROUP_MEMBER", "DELETE"); len(evs) != 1 { // the one from the start
		t.Fatalf("audit of a removal that did not happen: %+v", evs)
	}

	f.want("owner", "POST", people, `{"sub":"mia"}`, 200)
	f.want("mia", "GET", counts, "", 200)
	f.want("owner", "DELETE", groups+"/"+id, "", 200)
	f.want("mia", "GET", counts, "", 404)
	for _, table := range f.orgs.Access().Tables() {
		if n, err := table.Count(t.Context(), nil); err != nil || n != 0 {
			t.Errorf("%s: %d rows left, %v", table.Name(), n, err)
		}
	}
	evs := f.groupEvents("ACCESS_GROUP", "DELETE")
	if len(evs) != 1 || evs[0].ResourceDisplayName != "Ops" {
		t.Fatalf("audit of a deleted group: %+v", evs)
	}
	wantMeta(t, evs[0], map[string]any{"members": 2, "grants": 1})
}

func TestAccessGroupNeedsEveryGrant(t *testing.T) {
	f, o, groups := groupOrg(t)
	s := f.orgs.Access()
	// staff owns project A and does not see project B.
	a, b := f.newProject(o, map[string]string{"staff": project.RoleOwner}), f.newProject(o, nil)
	id := f.newGroup("staff", groups, "Team")
	people := groups + "/" + id + "/members"
	putDecisionGrant(t, s, groupGrant(o, a, id, "full"))
	f.want("staff", "POST", people, `{"sub":"mia"}`, 200)
	f.want("staff", "DELETE", people+"/mia", "", 200)

	g := groupGrant(o, b, id, "read")
	putDecisionGrant(t, s, g)
	status, body := f.do("staff", "POST", people, `{"sub":"mia"}`)
	if status != 403 || !strings.Contains(body, `"permission":"project:manage_members"`) || strings.Contains(body, b) || strings.Contains(body, `"project":`) {
		t.Fatalf("a grant at a hidden project: %d %s", status, body)
	}
	f.want("owner", "POST", people, `{"sub":"mia"}`, 200)
	f.want("staff", "DELETE", people+"/mia", "", 200) // taking away needs only the right

	// A grant that has ended does not count, nor one at a project that is now elsewhere.
	ended := time.Now().Add(-time.Minute)
	g.ExpiresAt = &ended
	putDecisionGrant(t, s, g)
	f.want("staff", "POST", people, `{"sub":"mia"}`, 200)
	f.want("staff", "DELETE", people+"/mia", "", 200)
	g.ExpiresAt = nil
	putDecisionGrant(t, s, g)
	if _, err := f.db.C("project").SetByID(t.Context(), b, pgdoc.M{"organizationId": f.org("two", nil)}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("staff", "POST", people, `{"sub":"mia"}`, 200)
	f.want("staff", "DELETE", people+"/mia", "", 200)

	// A grant for the whole organization is not staff's to give.
	putDecisionGrant(t, s, groupGrant(o, "", id, "read"))
	f.want("staff", "POST", people, `{"sub":"mia"}`, 403)
}

func TestAccessGroupLevelWithinOwn(t *testing.T) {
	f, o, groups := groupOrg(t)
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "LEAD", Permissions: []string{rbac.OrganizationRead,
		rbac.OrganizationManageMembers, rbac.ProjectManageMembers, rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage}}); err != nil {
		t.Fatal(err)
	}
	if err := f.orgs.UpdateMemberRole(t.Context(), o, "staff", "LEAD"); err != nil {
		t.Fatal(err)
	}
	p := f.newProject(o, map[string]string{"staff": project.RoleMember})
	id := f.newGroup("owner", groups, "Team")
	people := groups + "/" + id + "/members"
	putDecisionGrant(t, f.orgs.Access(), groupGrant(o, p, id, "manage"))
	f.want("staff", "POST", people, `{"sub":"mia"}`, 200)
	f.want("staff", "DELETE", people+"/mia", "", 200)
	f.want("staff", "POST", people, `{"sub":"staff"}`, 403)
	f.want("owner", "POST", people, `{"sub":"owner"}`, 403)

	// Somebody gives the group more while staff adds a person: staff waits for the lock and is then checked against the new grant.
	type result struct {
		status int
		body   string
	}
	done := make(chan result, 1)
	if err := f.orgs.InOrganization(t.Context(), o, func(ctx context.Context) error {
		g := groupGrant(o, p, id, "full")
		if err := f.orgs.Access().Grants.Upsert(ctx, access.GrantID(o, p, "", "group", id), g); err != nil {
			return err
		}
		go func() {
			status, body := f.do("staff", "POST", people, `{"sub":"mia"}`)
			done <- result{status, body}
		}()
		waitBlocked(t, f.db, "advisory")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.status != 403 || !strings.Contains(r.body, rbac.ProjectCloudResourceAPIAcc) {
		t.Fatalf("added beside a grant of full: %d %s", r.status, r.body)
	}
	if n, err := f.orgs.Access().Members.Count(t.Context(), nil); err != nil || n != 0 {
		t.Fatalf("people in the group: %d %v", n, err)
	}
}

func TestAccessGroupNamesLimitsAndSwitch(t *testing.T) {
	f, o, groups := groupOrg(t)
	ctx, s := t.Context(), f.orgs.Access()
	id := f.newGroup("owner", groups, " Ops ")
	path := groups + "/" + id
	f.want("owner", "POST", groups, `{"name":"ops"}`, 409)
	other := f.newGroup("owner", groups, "Dev")
	f.want("owner", "PATCH", groups+"/"+other, `{"name":"OPS"}`, 409)
	if g := answer[groupAnswer](f, "owner", "PATCH", path, `{"name":"OPS"}`); g.Name != "OPS" || g.ID != id {
		t.Fatalf("renamed: %+v", g)
	}
	f.want("owner", "PATCH", path, `{"name":"OPS"}`, 200)
	if evs := f.groupEvents("ACCESS_GROUP", "UPDATE"); len(evs) != 1 || len(evs[0].Changes) != 1 || evs[0].Changes[0].Field != "name" {
		t.Fatalf("audit of a rename: %+v", evs)
	}
	for _, body := range []string{`{}`, `{"name":" "}`, `{"name":"a\nb"}`, `{"name":5}`, `x`} {
		f.want("owner", "POST", groups, body, 400)
	}
	f.want("owner", "POST", groups, `{"name":"x","idpGroup":"admins"}`, 409)
	f.want("owner", "PATCH", path, `{"idpGroup":"admins"}`, 409)
	f.want("owner", "POST", path+"/members", `{}`, 400)
	f.want("owner", "POST", path+"/members", `{"sub":"nobody"}`, 404)

	// Parallel creates of one name: one of them wins.
	codes := make(chan int, 4)
	for range cap(codes) {
		go func() { code, _ := f.do("owner", "POST", groups, `{"name":"Same"}`); codes <- code }()
	}
	made := 0
	for range cap(codes) {
		if code := <-codes; code == 200 {
			made++
		} else if code != 409 {
			t.Errorf("parallel create: %d", code)
		}
	}
	if made != 1 {
		t.Errorf("%d groups of one name", made)
	}

	for i := 3; i < 50; i++ {
		mustInsert(t, f.db, s.Groups.Name(), access.Group{OrganizationID: o, Name: fmt.Sprintf("g%d", i)})
	}
	f.want("owner", "POST", groups, `{"name":"one more"}`, 409)
	for i := range 200 {
		sub := fmt.Sprintf("m%d", i)
		m := mustInsertID(t, f.db, "organization_members", org.Member{OrganizationID: o, Sub: sub, Roles: []string{rbac.RoleBasic}})
		mustInsert(t, f.db, s.Members.Name(), access.GroupMember{ID: id + "/" + m, OrganizationID: o, GroupID: id, Sub: sub, MembershipID: m})
	}
	f.want("owner", "POST", path+"/members", `{"sub":"mia"}`, 409)
	f.want("owner", "POST", path+"/members", `{"sub":"m7"}`, 200) // in it already

	f.grantsSwitch(false)
	f.want("owner", "POST", path+"/members", `{"sub":"mia"}`, 403)
	f.want("owner", "POST", groups, `{"name":"late"}`, 403)
	f.want("owner", "PATCH", path, `{"name":"late"}`, 403)
	f.want("owner", "GET", groups, "", 200)
	f.want("owner", "GET", path+"/members", "", 200)
	f.want("owner", "DELETE", path+"/members/m7", "", 200)

	// No audit event, no change.
	restore := unreadable(t, f.db, "auditEvent")
	if code, _ := f.do("owner", "DELETE", path, ""); code < 500 {
		t.Errorf("deleted without an audit event: %d", code)
	}
	restore()
	if ok, err := s.Groups.Exists(ctx, pgdoc.M{"_id": id}); err != nil || !ok {
		t.Errorf("the group went without its audit event: %v", err)
	}
	f.want("owner", "DELETE", path, "", 200)

	if _, err := f.db.C("platformConfiguration").SetByID(ctx, "cfg", pgdoc.M{"access": pgdoc.M{"grants": "broken"}}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("owner", "POST", groups, `{"name":"late"}`, 503)
}

func TestAccessGroupRoutesAreTheManagers(t *testing.T) {
	f, o, groups := groupOrg(t)
	id := f.newGroup("owner", groups, "Ops")
	f.want("owner", "POST", groups+"/"+id+"/members", `{"sub":"mia"}`, 200)
	two := f.org("two", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember})
	token := &httpx.ProjectToken{ProjectID: f.newProject(o, nil), MembershipID: f.grantMembership(o, "owner").ID, Level: "full", ReadRequest: true}
	f.person("stranger")

	if got := answer[[]map[string]any](f, "mia", "GET", groups, ""); len(got) != 1 || got[0]["name"] != "Ops" || got[0]["memberCount"] != 1.0 || got[0]["madeBy"] != nil {
		t.Errorf("groups for a MEMBER: %v", got)
	}
	if got := answer[[]groupAnswer](f, "owner", "GET", groups, ""); len(got) != 1 || got[0].MadeBy != "owner" {
		t.Errorf("groups for the owner: %+v", got)
	}
	f.want("bea", "GET", groups, "", 403)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "", ""},
		{"POST", "", `{"name":"x"}`},
		{"PATCH", "/" + id, `{"name":"x"}`},
		{"GET", "/" + id + "/members", ""},
		{"POST", "/" + id + "/members", `{"sub":"bea"}`},
		{"DELETE", "/" + id + "/members/mia", ""},
		{"DELETE", "/" + id, ""},
	} {
		f.want("stranger", tc.method, groups+tc.path, tc.body, 404)
		if code, body := f.doRC(&httpx.RequestContext{Sub: "owner", ProjectToken: token}, tc.method, groups+tc.path, tc.body); code != 403 {
			t.Errorf("%s %s with a project token: %d %s", tc.method, tc.path, code, body)
		}
		if tc.path != "" {
			f.want("owner", tc.method, "/organizations/"+two+"/groups"+tc.path, tc.body, 404)
		}
		if tc.method != "GET" || tc.path != "" {
			f.want("mia", tc.method, groups+tc.path, tc.body, 403)
		}
	}
	f.want("owner", "DELETE", groups+"/"+id+"/members/mia", "", 200) // nothing above removed them
}
