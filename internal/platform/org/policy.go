package org

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Policy is the org policy checker: resolves a user's role in an org and checks
// permissions via the RBAC kernel (static roles) or the roleDefinition
// collection (custom roles).
type Policy struct{ repo *Repo }

func NewPolicy(repo *Repo) *Policy { return &Policy{repo: repo} }

func (p *Policy) role(ctx context.Context, orgID, sub string) (string, bool) {
	m, err := p.repo.FindMember(ctx, orgID, sub)
	if err != nil || m == nil {
		return "", false
	}
	return m.Role(), true
}

// HasPermission reports whether the user's role in the org grants the perm key.
// Static roles resolve via the rbac kernel; custom roles via the roleDefinition
// patterns.
func (p *Policy) HasPermission(ctx context.Context, sub, orgID, permKey string) bool {
	role, ok := p.role(ctx, orgID, sub)
	if !ok {
		return false
	}
	if rbac.IsStaticRole(role) {
		return rbac.RoleHasPermission(role, permKey)
	}
	perms, _ := p.repo.RolePermissions(ctx, orgID, role)
	return rbac.Matches(perms, permKey)
}

// UserPermissionKeys returns the RAW permission patterns for the user's role
// (what the org DTO's currentUserPermissions exposes): static role patterns, or
// the custom role's permission set. Empty if no role.
func (p *Policy) UserPermissionKeys(ctx context.Context, sub, orgID string) []string {
	role, ok := p.role(ctx, orgID, sub)
	if !ok {
		return []string{}
	}
	if rbac.IsStaticRole(role) {
		return rbac.RolePermissions(role)
	}
	perms, _ := p.repo.RolePermissions(ctx, orgID, role)
	if perms == nil {
		perms = []string{}
	}
	return perms
}

func (p *Policy) IsMember(ctx context.Context, orgID, sub string) bool {
	_, ok := p.role(ctx, orgID, sub)
	return ok
}

func (p *Policy) IsOwner(ctx context.Context, orgID, sub string) bool {
	role, ok := p.role(ctx, orgID, sub)
	return ok && role == rbac.RoleOwner
}

func (p *Policy) IsAdmin(ctx context.Context, orgID, sub string) bool {
	role, ok := p.role(ctx, orgID, sub)
	return ok && (role == rbac.RoleAdmin || role == rbac.RoleOwner)
}

func (p *Policy) UserRole(ctx context.Context, orgID, sub string) string {
	role, _ := p.role(ctx, orgID, sub)
	return role
}

// RequirePermission returns a 403 *HTTPError if the user lacks the permission.
func (p *Policy) RequirePermission(ctx context.Context, sub, orgID, permKey string) error {
	if !p.HasPermission(ctx, sub, orgID, permKey) {
		return httpx.Forbidden("You do not have permission to perform this action: " + rbac.Description(permKey))
	}
	return nil
}

// RequireRoleWithinOwn is the rule for giving a role, and for changing or removing a member who
// holds it: nobody hands out, or takes away, more than they hold themselves.
//
//   - OWNER is the owners' own: only an OWNER grants it, changes it or removes its holder. An ADMIN
//     holds organization:manage_roles and organization:manage_members, which without this rule is
//     enough to become OWNER and remove the real one.
//   - MEMBER is the ordinary role every member manager may give and take (its permissions are the
//     baseline of belonging to the organization, not a delegation of the manager's own).
//   - Any other role, built-in or custom, must grant nothing the actor's own role does not.
func (p *Policy) RequireRoleWithinOwn(ctx context.Context, actorSub, orgID, role string) error {
	actor, ok := p.role(ctx, orgID, actorSub)
	if !ok {
		return httpx.Forbidden("You are not a member of this organization")
	}
	if role == rbac.RoleOwner {
		if actor != rbac.RoleOwner {
			return httpx.Forbidden("Only an owner of the organization can grant, change or remove the OWNER role")
		}
		return nil
	}
	if role == rbac.RoleMember {
		return nil
	}
	own, err := p.repo.RolePatterns(ctx, orgID, actor)
	if err != nil {
		return err
	}
	wanted, err := p.repo.RolePatterns(ctx, orgID, role)
	if err != nil {
		return err
	}
	if !rbac.Covers(own, wanted) {
		return httpx.Forbidden("The role '" + role + "' holds permissions your own role does not, so you cannot grant, change or remove it")
	}
	return nil
}

// RequirePermissionsWithinOwn refuses a permission set that grants something the actor's own role
// does not: the rule for writing a custom role, which every holder of the role gets at once.
func (p *Policy) RequirePermissionsWithinOwn(ctx context.Context, actorSub, orgID string, permissions []string) error {
	actor, ok := p.role(ctx, orgID, actorSub)
	if !ok {
		return httpx.Forbidden("You are not a member of this organization")
	}
	own, err := p.repo.RolePatterns(ctx, orgID, actor)
	if err != nil {
		return err
	}
	if !rbac.Covers(own, permissions) {
		return httpx.Forbidden("A role cannot hold permissions your own role does not")
	}
	return nil
}

// PromotionRedeemTarget resolves the organization and billing profile a promotion code is redeemed
// on (promotion.BillingProfileResolver). The caller must be a member of the organization that
// holds the profile, as before (a non-member gets the profile's 404), and must hold
// billing_profile:update there: redeeming mints credit on the profile and uses up the
// organization's one redemption of the code, which is a change to the profile and not a read of it.
func PromotionRedeemTarget(svc *Service, policy *Policy) func(ctx context.Context, billingProfileID, userSub string) (orgID, resolvedBPID string, err error) {
	return func(ctx context.Context, billingProfileID, userSub string) (string, string, error) {
		o, err := svc.GetOrganizationForBillingProfile(ctx, billingProfileID, userSub)
		if err != nil {
			return "", "", err
		}
		if err := policy.RequirePermission(ctx, userSub, o.ID, rbac.BillingProfileUpdate); err != nil {
			return "", "", err
		}
		return o.ID, o.BillingProfileID, nil
	}
}
