package rbac

// Built-in role names. BILLING is not a static permission role.
const (
	RoleOwner   = "OWNER"
	RoleAdmin   = "ADMIN"
	RoleMember  = "MEMBER"
	RoleBasic   = "Basic"
	RoleBilling = "BILLING"
)

// static role → granted permission patterns. ADMIN holds all of the organization's but its deletion.
var staticRolePermissions = map[string][]string{
	RoleBasic: {},
	RoleOwner: {"organization:*", "project:*", "billing_profile:*", "iam:*", "vault:*"},
	RoleAdmin: {
		"organization:read", "organization:update", "organization:manage_members",
		"organization:manage_roles", OrganizationAudit, "project:*", "billing_profile:*", IAMManage, "vault:*",
	},
	RoleMember: {
		"organization:read", "project:create", "project:cloud_resource:*",
		"billing_profile:read", "billing_profile:read_invoices",
		"billing_profile:download_invoices", "billing_profile:read_transactions",
	},
}

// IsStaticRole reports whether the organization role is built in.
func IsStaticRole(role string) bool {
	_, ok := staticRolePermissions[role]
	return ok
}

// RolePermissions returns a static role's raw granted patterns (the shape the
// org DTO's currentUserPermissions exposes), or empty for unknown roles.
func RolePermissions(role string) []string {
	if p, ok := staticRolePermissions[role]; ok {
		// copy so callers can't mutate the table
		out := make([]string, len(p))
		copy(out, p)
		return out
	}
	return []string{}
}

// RoleHasPermission reports whether a static role grants the permission key.
func RoleHasPermission(role, key string) bool {
	return Matches(RolePermissions(role), key)
}
