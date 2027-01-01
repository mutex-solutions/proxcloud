//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

// Who manages the members learns whether a group can follow the identity provider, without the right to read its settings.
func TestOrganizationTellsMemberManagersOfProvider(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("sso", map[string]string{"owner": rbac.RoleOwner, "member": rbac.RoleMember, "people": "PEOPLE"})
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "PEOPLE", Permissions: []string{rbac.OrganizationManageMembers}}); err != nil {
		t.Fatal(err)
	}
	check := func(sub string, want bool) {
		t.Helper()
		var list struct{ Data []map[string]any }
		var one struct{ Data map[string]any }
		status, body := f.do(sub, http.MethodGet, "/organizations", "")
		if status != http.StatusOK || json.Unmarshal([]byte(body), &list) != nil || len(list.Data) != 1 {
			t.Fatalf("%s: list: %d %s", sub, status, body)
		}
		status, body = f.do(sub, http.MethodGet, "/organizations/"+o, "")
		if status != http.StatusOK || json.Unmarshal([]byte(body), &one) != nil {
			t.Fatalf("%s: organization: %d %s", sub, status, body)
		}
		for _, row := range []map[string]any{list.Data[0], one.Data} {
			if got, there := row["ssoConfigured"]; there != want || (want && got != true) {
				t.Errorf("%s: ssoConfigured = %v, want %t", sub, got, want)
			}
		}
	}
	check("owner", false)
	// Opening the page for single sign-on leaves a draft: that is no provider yet.
	mustInsert(t, f.db, "org_identity_provider", pgdoc.M{"_id": "idp", "organizationId": o, "alias": "org-idp"})
	check("people", false)
	if _, err := f.db.C("org_identity_provider").SetByID(t.Context(), "idp", pgdoc.M{"protocol": "oidc"}, nil); err != nil {
		t.Fatal(err)
	}
	check("owner", true)
	check("people", true)
	check("member", false)
}
