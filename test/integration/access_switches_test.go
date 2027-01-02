//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestAccessSwitches(t *testing.T) {
	ctx := context.Background()
	f := newAuthzFixture(t)
	o := f.org("access", map[string]string{"owner": rbac.RoleOwner, "member": rbac.RoleMember, "manager": "MANAGER"})
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: o, Name: "MANAGER", Permissions: []string{rbac.OrganizationManageMembers}}); err != nil {
		t.Fatal(err)
	}
	p, err := f.projSvc.CreateProject(ctx, "owner", "first", o, nil)
	if err != nil {
		t.Fatal(err)
	}
	const issuer, clientID = "operators", "operator-console"
	cfgs := platformconfig.NewRepo(f.db)
	admin.NewHandler(admin.NewRepo(f.db), nil, user.NewRepo(f.db), nil, nil, nil, nil, cfgs, nil, nil, "", issuer, clientID).Routes(f.router)
	operator := &httpx.RequestContext{Sub: "admin-sub", Issuer: issuer, Azp: clientID}
	mustInsert(t, f.db, "users", pgdoc.M{"_id": "operator-target", "sub": "target", "email": "target@example.invalid"})
	orgPath := "/admin/organizations/" + o
	assign := func(method, path, body string, want int) {
		t.Helper()
		if status, out := f.doRC(operator, method, orgPath+path, body); status != want {
			t.Fatalf("operator %s %s: %d %s, want %d", method, path, status, out, want)
		}
	}
	const current = "/admin/platform-configuration/current"
	put := func(body string, want int) {
		t.Helper()
		if status, out := f.doRC(operator, http.MethodPut, "/admin/platform-configuration/z-current", body); status != want {
			t.Fatalf("PUT %s: %d %s, want %d", body, status, out, want)
		}
	}
	check := func(grants, workload bool) {
		t.Helper()
		status, body := f.do("owner", http.MethodGet, "/init/"+p.ID, "")
		var out struct {
			Data struct {
				Access map[string]bool `json:"access"`
			} `json:"data"`
		}
		if status != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil ||
			len(out.Data.Access) != 2 || out.Data.Access["grants"] != grants || out.Data.Access["workloadIdentity"] != workload {
			t.Fatalf("/init: %d %s, want grants=%t, workloadIdentity=%t", status, body, grants, workload)
		}
		// Whoever manages the members and sees no project has no /init to ask.
		want := fmt.Sprintf(`"access":{"grants":%t,"workloadIdentity":%t}`, grants, workload)
		for _, path := range []string{"/organizations", "/organizations/" + o} {
			if status, body := f.do("manager", http.MethodGet, path, ""); status != http.StatusOK || !strings.Contains(body, want) {
				t.Fatalf("%s: %d %s, want %s", path, status, body, want)
			}
		}
	}
	check(false, false)
	f.want("owner", http.MethodPut, "/organizations/"+o+"/member/member/role", `{"role":"Basic"}`, http.StatusForbidden)
	// The switches come from the configuration the console edits, not an older non-default record.
	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"_id": "a-older"})
	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"_id": "z-current", "defaultConfiguration": true})
	check(false, false)
	put(`{"defaultConfiguration":true,"access":{"grants":true}}`, 200)
	check(true, false)
	put(`{"defaultConfiguration":true,"access":{"workloadIdentity":true}}`, 200)
	check(true, true)
	put(`{"defaultConfiguration":true,"name":"legacy client"}`, 200)
	check(true, true)
	if status, body := f.doRC(operator, http.MethodGet, current, ""); status != 200 || !strings.Contains(body, `"access":{"grants":true,"workloadIdentity":true}`) {
		t.Fatalf("GET current: %d %s", status, body)
	}
	for _, access := range []string{`{"grants":"true"}`, `{"workloadIdentity":1}`, `{"grants":null}`, `false`, `null`} {
		body := `{"defaultConfiguration":true,"access":` + access + `}`
		put(body, 400)
		if status, out := f.doRC(operator, http.MethodPost, "/admin/platform-configuration", body); status != 400 {
			t.Fatalf("POST %s: %d %s, want 400", body, status, out)
		}
	}
	put(`null`, 400)
	// What the typed readers could not read back would take the page and the switches away.
	for _, body := range []string{
		`{"projectProvisioningQuota":{"enabled":true,"limit":2.5}}`, `{"organizationProvisioningQuota":{"enabled":true,"limit":2.5}}`,
		`{"projectProvisioningQuota":{"enabled":true,"limit":-1}}`, `{"organizationProvisioningQuota":{"enabled":true,"limit":-1}}`,
		// As a float64 it is 2, and null would count as 0.
		`{"projectProvisioningQuota":{"enabled":true,"limit":2.0000000000000001}}`, `{"organizationProvisioningQuota":{"enabled":true,"limit":2.0000000000000001}}`,
		`{"projectProvisioningQuota":{"enabled":true,"limit":null}}`, `{"organizationProvisioningQuota":{"enabled":true,"limit":null}}`,
		`{"projectProvisioningQuota":{"limit":9007199254740993}}`,
		`{"projectProvisioningQuota":{"limit":"5"}}`, `{"organizationProvisioningQuota":5}`, `{"hiddenServices":"database"}`,
	} {
		put(body, 400)
		if status, out := f.doRC(operator, http.MethodPost, "/admin/platform-configuration", body); status != 400 {
			t.Fatalf("POST %s: %d %s, want 400", body, status, out)
		}
		if strings.Contains(body, "\"limit\":") {
			if _, out := f.doRC(operator, http.MethodPut, "/admin/platform-configuration/z-current", body); !strings.Contains(out, "ProvisioningQuota.limit must be a whole number, 0 or more") {
				t.Fatalf("PUT %s: %s", body, out)
			}
		}
	}
	for _, regions := range []string{`[{"serviceId":"s","region":"r","order":1.5}]`, `{}`} {
		if status, out := f.doRC(operator, http.MethodPut, "/admin/platform-configuration/z-current/regions", regions); status != 400 {
			t.Fatalf("PUT regions %s: %d %s, want 400", regions, status, out)
		}
	}
	if status, out := f.doRC(operator, http.MethodGet, current, ""); status != 200 || !strings.Contains(out, `"name":"legacy client"`) || strings.Contains(out, "ProvisioningQuota") {
		t.Fatalf("after the refused saves: %d %s", status, out)
	}
	check(true, true)
	put(`{"defaultConfiguration":true,"projectProvisioningQuota":{"enabled":true,"limit":9007199254740991}}`, 200)
	if _, out := f.doRC(operator, http.MethodGet, current, ""); !strings.Contains(out, `"limit":9007199254740991`) {
		t.Fatalf("the largest limit: %s", out)
	}
	// An older version stored fractions: the operator sees them and corrects them, and the switches stay.
	half := pgdoc.M{"enabled": true, "limit": 2.5}
	if _, err := f.db.C("platformConfiguration").SetByID(ctx, "z-current", pgdoc.M{"projectProvisioningQuota": half, "organizationProvisioningQuota": half}, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{current, "/admin/platform-configuration/z-current", "/admin/platform-configuration"} {
		if status, out := f.doRC(operator, http.MethodGet, path, ""); status != 200 || strings.Count(out, `"limit":2.5`) != 2 {
			t.Fatalf("GET %s: %d %s", path, status, out)
		}
	}
	check(true, true)
	if _, err := f.db.C("platformConfiguration").SetByID(ctx, "z-current", pgdoc.M{"projectProvisioningQuota": "broken"}, nil); err != nil {
		t.Fatal(err)
	}
	if access, err := cfgs.AccessSwitches(ctx); err != nil || !access.WorkloadIdentity {
		t.Fatalf("the switches beside a quota that cannot be read: %+v %v", access, err)
	}
	put(`{"defaultConfiguration":true,"projectProvisioningQuota":{"enabled":true,"limit":2},"organizationProvisioningQuota":{"enabled":false,"limit":0}}`, 200)
	if status, out := f.doRC(operator, http.MethodPut, "/admin/platform-configuration/z-current/regions", `[{"serviceId":"s","region":"r","order":1}]`); status != 200 {
		t.Fatalf("PUT regions: %d %s", status, out)
	}
	check(true, true)
	put(`{"defaultConfiguration":true,"access":{"grants":false}}`, 200)
	check(false, true)
	// One answer for everything the switch stops, after the question whether the caller may ask at all.
	const off = "The operator has not switched on access grants and groups."
	for _, c := range [][3]string{
		{http.MethodPost, "/organizations/" + o + "/grants", grantBody("member", "read")},
		{http.MethodPost, "/project/" + p.ID + "/grants", grantBody("member", "read")},
		{http.MethodPost, "/organizations/" + o + "/groups", `{"name":"night shift"}`},
		{http.MethodPut, "/organizations/" + o + "/member/member/role", `{"role":"Basic"}`},
	} {
		if status, body := f.do("owner", c[0], c[1], c[2]); status != http.StatusForbidden || !strings.Contains(body, off) {
			t.Fatalf("%s %s: %d %s, want 403 %q", c[0], c[1], status, body, off)
		}
	}
	f.person("outsider")
	f.want("outsider", http.MethodPost, "/organizations/"+o+"/grants", grantBody("member", "read"), http.StatusNotFound)
	assign(http.MethodPut, "/member/member/role", `{"role":"Basic"}`, 403)
	assign(http.MethodPost, "/member", `{"role":"Basic","userId":"operator-target"}`, 403)
	put(`{"defaultConfiguration":true,"access":{"grants":true}}`, 200)
	assign(http.MethodPut, "/member/member/role", `{"role":"Basic"}`, 200)
	assign(http.MethodPut, "/member/member/role", `{"role":"MEMBER"}`, 200)
	assign(http.MethodPost, "/member", `{"role":"Basic","userId":"operator-target"}`, 200)
	if status, body := f.doRC(operator, http.MethodGet, orgPath, ""); status != 200 || !strings.Contains(body, `"assignableMemberRoles":["OWNER","MEMBER","Basic"]`) {
		t.Fatalf("operator organization: %d %s", status, body)
	}
	// Simulate an unreadable typed configuration without taking down the other application tables.
	if _, err := f.db.C("platformConfiguration").SetByID(ctx, "z-current", pgdoc.M{"access": pgdoc.M{"grants": "broken"}}, nil); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	f.want("owner", http.MethodPut, "/organizations/"+o+"/member/member/role", `{"role":"Basic"}`, http.StatusServiceUnavailable)
}
