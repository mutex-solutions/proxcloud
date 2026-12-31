package rbac

import "testing"

func TestCovers(t *testing.T) {
	owner, admin, member := RolePermissions(RoleOwner), RolePermissions(RoleAdmin), RolePermissions(RoleMember)
	for _, c := range []struct {
		name            string
		granted, wanted []string
		want            bool
	}{
		{"owner covers everything", owner, []string{"*"}, true},
		{"owner covers admin", owner, admin, true},
		{"admin covers member", admin, member, true},
		{"admin covers itself", admin, admin, true},
		{"admin does not cover owner", admin, owner, false},
		{"admin does not cover a wildcard", admin, []string{"*"}, false},
		{"admin does not cover organization:*", admin, []string{"organization:*"}, false},
		{"admin does not cover organization:delete", admin, []string{OrganizationDelete}, false},
		{"admin covers organization:audit", admin, []string{OrganizationAudit}, true},
		{"member does not cover organization:audit", member, []string{OrganizationAudit}, false},
		{"member does not cover admin", member, admin, false},
		{"nothing wanted", nil, nil, true},
		{"nothing granted", nil, []string{OrganizationRead}, false},
		{"a pattern that grants nothing asks for nothing", member, []string{"no:such"}, true},
	} {
		if got := Covers(c.granted, c.wanted); got != c.want {
			t.Errorf("%s: Covers = %v, want %v", c.name, got, c.want)
		}
	}
}

// The cloud read routes of a project require project:cloud_resource:read. Every built-in role must hold it, or the
// gate would shut ordinary members out of their projects.
func TestBuiltInRolesReadCloudResources(t *testing.T) {
	for _, role := range []string{RoleOwner, RoleAdmin, RoleMember} {
		for _, perm := range []string{ProjectCloudResourceRead, ProjectCloudResourceManage} {
			if !RoleHasPermission(role, perm) {
				t.Errorf("%s lacks %s", role, perm)
			}
		}
	}
	if RoleHasPermission(RoleMember, BillingProfileUpdate) {
		t.Error("MEMBER holds billing_profile:update, which redeeming a promotion code requires")
	}
}
