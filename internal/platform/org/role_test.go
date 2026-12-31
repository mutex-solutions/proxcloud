package org

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

// A role id owned by another org must be invisible to Update/Delete (org-scope guard, finding [9]).
func TestRoleInOrg_crossOrgRejected(t *testing.T) {
	foreign := &Role{ID: "r1", OrganizationID: "orgB"}
	if err := roleInOrg(foreign, "orgA"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("cross-org role = %v, want not-found", err)
	}
	if err := roleInOrg(nil, "orgA"); err == nil {
		t.Error("nil role must be not-found")
	}
	if err := roleInOrg(&Role{OrganizationID: "orgA"}, "orgA"); err != nil {
		t.Errorf("same-org role = %v, want nil", err)
	}
}

// Custom roles can carry any current or future permission: assigning one requires role
// management, just like the sibling role-update route. MEMBER invitations remain supported.
func TestRoleRequiresManagement(t *testing.T) {
	for _, r := range []string{rbac.RoleOwner, rbac.RoleAdmin, "FINANCE", "POWER", "", "owner"} {
		if !roleRequiresManagement(r) {
			t.Errorf("roleRequiresManagement(%q) = false, want true", r)
		}
	}
	if roleRequiresManagement(rbac.RoleMember) {
		t.Error("MEMBER invitation must not require role-management permission")
	}
}

func TestValidateRoleName(t *testing.T) {
	// reserved (static) names rejected
	for _, n := range []string{"OWNER", "ADMIN", "MEMBER"} {
		if err := validateRoleName(n); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("validateRoleName(%q) = %v, want reserved error", n, err)
		}
	}
	// pattern failures
	for _, n := range []string{"1FOO", "FOO BAR", "FOO-BAR", "_FOO"} {
		if err := validateRoleName(n); err == nil || !strings.Contains(err.Error(), "must start with a letter") {
			t.Errorf("validateRoleName(%q) = %v, want pattern error", n, err)
		}
	}
	// valid
	for _, n := range []string{"FINANCE", "BILLING", "FOO_BAR2"} {
		if err := validateRoleName(n); err != nil {
			t.Errorf("validateRoleName(%q) = %v, want nil", n, err)
		}
	}
}

func TestValidateRolePermissions(t *testing.T) {
	if err := validateRolePermissions(nil, nil); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Errorf("empty perms = %v, want must-not-be-empty", err)
	}
	if err := validateRolePermissions([]string{"organization:read", "project:*"}, nil); err != nil {
		t.Errorf("valid perms = %v, want nil", err)
	}
	if err := validateRolePermissions([]string{"organization:read", "bogus"}, nil); err == nil || !strings.Contains(err.Error(), "Invalid permission: 'bogus'") {
		t.Errorf("bad perm = %v, want invalid-permission", err)
	}
}

// Only an owner deletes an organization, so a custom role is not given that right; a role that got it earlier can still be
// edited.
func TestARoleIsNotGivenTheRightToDeleteTheOrganization(t *testing.T) {
	perms := []string{"organization:read", "organization:delete"}
	if err := validateRolePermissions(perms, []string{"organization:read"}); err == nil || !strings.Contains(err.Error(), "Only an organization owner") {
		t.Errorf("err = %v, want a refusal that names the owner", err)
	}
	if err := validateRolePermissions(perms, perms); err != nil {
		t.Errorf("a role that holds it already cannot be saved: %v", err)
	}
}

func TestRoleDtoStaticShape(t *testing.T) {
	b, _ := json.Marshal(roleDtoFromStatic("OWNER"))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["builtIn"] != true {
		t.Errorf("builtIn = %v, want true", m["builtIn"])
	}
	if m["id"] != "OWNER" || m["name"] != "OWNER" {
		t.Errorf("id/name = %v/%v", m["id"], m["name"])
	}
	// static role: no description / timestamps (omitted when null)
	for _, k := range []string{"description", "createdAt", "updatedAt"} {
		if _, ok := m[k]; ok {
			t.Errorf("static role should omit %q", k)
		}
	}
	perms, _ := m["permissions"].([]any)
	if len(perms) != 5 {
		t.Errorf("OWNER permissions = %v, want 5 patterns", m["permissions"])
	}
	if _, ok := m["expandedPermissions"].([]any); !ok {
		t.Errorf("expandedPermissions missing/!array: %v", m["expandedPermissions"])
	}
}

func TestRoleDtoCustomShape(t *testing.T) {
	b, _ := json.Marshal(roleDtoFromRole(&Role{ID: "abc", Name: "FINANCE", Description: "d", Permissions: []string{"project:create"}}))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["builtIn"] != false {
		t.Errorf("builtIn = %v, want false", m["builtIn"])
	}
	if m["description"] != "d" {
		t.Errorf("description = %v, want d", m["description"])
	}
	if exp, _ := m["expandedPermissions"].([]any); len(exp) != 1 || exp[0] != "project:create" {
		t.Errorf("expandedPermissions = %v, want [project:create]", m["expandedPermissions"])
	}
}
