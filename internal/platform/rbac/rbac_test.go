package rbac

import (
	"reflect"
	"testing"
)

func TestMatchesPattern(t *testing.T) {
	cases := []struct {
		pattern, key string
		want         bool
	}{
		{"*", "organization:read", true},
		{"organization:read", "organization:read", true},
		{"organization:read", "organization:update", false},
		{"project:*", "project:create", true},
		{"project:*", "project:cloud_resource:read", true},
		{"project:*", "billing_profile:read", false},
		{"project:cloud_resource:*", "project:cloud_resource:read", true},
		{"project:cloud_resource:*", "project:create", false}, // narrower wildcard
		{"", "project:create", false},
		{"project:*", "", false},
	}
	for _, c := range cases {
		if got := MatchesPattern(c.pattern, c.key); got != c.want {
			t.Errorf("MatchesPattern(%q,%q)=%v want %v", c.pattern, c.key, got, c.want)
		}
	}
}

func TestRoleHasPermission(t *testing.T) {
	cases := []struct {
		role, key string
		want      bool
	}{
		{RoleOwner, OrganizationDelete, true},
		{RoleOwner, BillingProfileAddFunds, true},
		{RoleAdmin, OrganizationUpdate, true},
		{RoleAdmin, OrganizationDelete, false}, // admin can't delete org (owner-only)
		{RoleAdmin, ProjectDelete, true},       // project:* covers it
		{RoleMember, OrganizationRead, true},
		{RoleMember, OrganizationUpdate, false},
		{RoleMember, ProjectCreate, true},
		{RoleMember, ProjectUpdate, false}, // only project:create + cloud_resource:*
		{RoleMember, ProjectCloudResourceManage, true},
		{RoleBilling, OrganizationRead, false}, // BILLING is not a static perm role
		{"NOPE", OrganizationRead, false},
	}
	for _, c := range cases {
		if got := RoleHasPermission(c.role, c.key); got != c.want {
			t.Errorf("RoleHasPermission(%q,%q)=%v want %v", c.role, c.key, got, c.want)
		}
	}
}

func TestBasicIsStaticWithoutPermissions(t *testing.T) {
	if RoleBasic != "Basic" || !IsStaticRole(RoleBasic) || IsStaticRole("BASIC") {
		t.Fatal("Basic must be built in without reserving the custom role BASIC")
	}
	for _, key := range AllPermissions {
		if RoleHasPermission(RoleBasic, key) {
			t.Errorf("Basic grants %s", key)
		}
	}
}

func TestRolePermissionsRaw(t *testing.T) {
	owner := RolePermissions(RoleOwner)
	want := []string{"organization:*", "project:*", "billing_profile:*", "iam:*", "vault:*"}
	if !reflect.DeepEqual(owner, want) {
		t.Errorf("OWNER patterns = %v, want %v", owner, want)
	}
	if len(RolePermissions("CUSTOM")) != 0 {
		t.Errorf("unknown role should have no static perms")
	}
}

func TestExpandPatterns_OwnerCoversAll(t *testing.T) {
	got := ExpandPatterns(RolePermissions(RoleOwner))
	if len(got) != len(AllPermissions) {
		t.Errorf("OWNER expands to %d perms, want all %d", len(got), len(AllPermissions))
	}
}

func TestVaultNeedsExplicitGrant(t *testing.T) {
	legacy := []string{"*"}
	if !IsValidPermission("vault:*") || Covers(legacy, RolePermissions(RoleAdmin)) || Covers(legacy, []string{"vault:*"}) {
		t.Fatal("legacy wildcard can delegate Vault")
	}
	for _, key := range []string{VaultRead, VaultWrite, VaultAdmin} {
		if !IsValidPermission(key) || Description(key) == "" || Covers(legacy, []string{key}) ||
			!Covers([]string{"vault:*"}, []string{key}) || RoleHasPermission(RoleMember, key) {
			t.Errorf("unexpected coverage for %s", key)
		}
		for _, role := range []string{RoleOwner, RoleAdmin, RoleMember, "CUSTOM"} {
			p := person{role: role, orgMember: true, projectRole: RoleMember, custom: legacy}
			if role != "CUSTOM" {
				p.custom = nil
			}
			if got := Decide(p.facts(true), key); !got.Visible || got.Allowed != (role == RoleOwner || role == RoleAdmin) {
				t.Errorf("%s: unexpected decision for %s", role, key)
			}
			p.projectRole = RoleOwner
			if !Decide(p.facts(true), key).Allowed {
				t.Errorf("project owner missing %s", key)
			}
		}
	}
}

func TestExpandPatterns_Member(t *testing.T) {
	got := ExpandPatterns(RolePermissions(RoleMember))
	// MEMBER: organization:read, project:create, project:cloud_resource:{read,manage,api_access},
	// billing_profile:{read,read_invoices,download_invoices,read_transactions} = 9 keys.
	if len(got) != 9 {
		t.Errorf("MEMBER expands to %d perms, want 9: %v", len(got), got)
	}
}

func TestIsStaticRole(t *testing.T) {
	for _, r := range []string{RoleOwner, RoleAdmin, RoleMember} {
		if !IsStaticRole(r) {
			t.Errorf("%s should be static", r)
		}
	}
	for _, r := range []string{RoleBilling, "CUSTOM", ""} {
		if IsStaticRole(r) {
			t.Errorf("%s should NOT be static", r)
		}
	}
}

func TestWhoCanManageServiceAccounts(t *testing.T) {
	const key = "iam:manage"
	old := []string{"organization:*", "project:*", "billing_profile:*"}
	if !IsValidPermission(key) || !IsValidPermission("iam:*") || Description(key) == "" || Covers(old, []string{"*"}) || !Covers(RolePermissions(RoleOwner), []string{"*"}) {
		t.Error("only a role that also holds iam:manage can cover *")
	}
	for _, role := range []string{RoleOwner, RoleAdmin, RoleMember, RoleBilling, "CUSTOM"} {
		for _, pattern := range append([]string{"*", "project:cloud_resource:*", ""}, old...) {
			p := person{orgMember: true, role: role}
			if role == "CUSTOM" {
				p.custom = []string{pattern}
			}
			want := role == RoleOwner || role == RoleAdmin || role == "CUSTOM" && pattern == "*"
			for _, p.projectRole = range []string{"", RoleMember, RoleOwner} {
				org, project := Decide(p.facts(false), key), Decide(p.facts(true), key)
				if org.Allowed != want || project.Allowed != (want && p.oldCanAccess() || p.projectRole == RoleOwner) {
					t.Errorf("%+v: organization=%t project=%t", p, org.Allowed, project.Allowed)
				}
			}
		}
	}
	for _, p := range []person{{projectRole: RoleOwner}, {noOrganization: true, projectRole: RoleOwner}} {
		if got := Decide(p.facts(true), key).Allowed; got != p.noOrganization {
			t.Errorf("%+v: project=%t", p, got)
		}
	}
}
