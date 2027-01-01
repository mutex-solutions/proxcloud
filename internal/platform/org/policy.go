package org

import (
	"context"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Policy is the org policy checker: resolves a user's role in an org and checks
// permissions via the RBAC kernel (static roles) or the roleDefinition
// collection (custom roles).
type Policy struct{ repo *Repo }

func NewPolicy(repo *Repo) *Policy { return &Policy{repo: repo} }

func (p *Policy) Access() *access.Store { return p.repo.Access() }

// patterns is what a role of the organization grants. An error is the 503 of a read that failed.
func (p *Policy) patterns(ctx context.Context, orgID, role string) ([]string, error) {
	granted, err := p.repo.RolePatterns(ctx, orgID, role)
	return granted, httpx.AccessUnchecked(err)
}

// Facts collects what rbac.Decide needs to know about the person in the organization: the membership, its role and
// what the role grants (a built-in role from the table, a custom one from the roleDefinition collection). An error is
// the 503 to answer with, never a "no".
func (p *Policy) Facts(ctx context.Context, sub, orgID string) (rbac.Facts, error) {
	member, err := p.repo.FindMember(ctx, orgID, sub)
	if err != nil || member == nil {
		return rbac.Facts{}, httpx.AccessUnchecked(err)
	}
	granted, err := p.patterns(ctx, orgID, member.Role())
	if err != nil {
		return rbac.Facts{}, err
	}
	return rbac.Facts{Token: httpx.Token(ctx), OrgMember: true, MembershipID: member.ID, Role: member.Role(), Patterns: granted}, nil
}

// HasPermission reports whether the user's role in the org grants the perm key.
func (p *Policy) HasPermission(ctx context.Context, sub, orgID, permKey string) (bool, error) {
	f, err := p.Facts(ctx, sub, orgID)
	return rbac.Decide(f, permKey).Allowed, err
}

// UserRole returns the user's role and the RAW permission patterns it grants (what the org DTO's currentUserRole and
// currentUserPermissions expose): "" and none for somebody who is not a member.
func (p *Policy) UserRole(ctx context.Context, sub, orgID string) (role string, patterns []string, err error) {
	f, err := p.Facts(ctx, sub, orgID)
	return f.Role, f.Patterns, err
}

func (p *Policy) IsOwner(ctx context.Context, orgID, sub string) (bool, error) {
	m, err := p.repo.FindMember(ctx, orgID, sub)
	return m != nil && m.Role() == rbac.RoleOwner, httpx.AccessUnchecked(err)
}

// seesEveryProject reports whether the person sees the organization's projects that they are not in (rbac.Decide).
func seesEveryProject(f rbac.Facts) bool {
	f.Project = &rbac.ProjectFacts{}
	return rbac.Decide(f, "").Visible
}

// VisibleProjectIDs keeps the ids that are projects of the organization and that sub can see now: the projects somebody may
// put other people into. ids nil asks for every project: the answer is nil, every one, for somebody who sees them all, and
// the list of those they see, never nil, for anybody else.
func (p *Policy) VisibleProjectIDs(ctx context.Context, sub, orgID string, ids []string) ([]string, error) {
	f, err := p.Facts(ctx, sub, orgID)
	if err != nil {
		return nil, err
	}
	if seesEveryProject(f) {
		return p.repo.ProjectIDsInOrg(ctx, orgID, ids)
	}
	if !f.OrgMember {
		return []string{}, nil
	}
	match := projectsHolding(orgID, sub)
	if ids != nil {
		match["_id"] = pgdoc.M{"$in": ids}
	}
	seen, err := p.repo.projectIDs(ctx, match)
	return seen, httpx.AccessUnchecked(err)
}

// Place names the organization for a refusal. A name that cannot be read is left out: the refusal stands without it.
func (p *Policy) Place(ctx context.Context, orgID string) *rbac.Place {
	at := &rbac.Place{ID: orgID}
	if o, err := p.repo.FindByID(ctx, orgID); err == nil && o != nil {
		at.Name = o.Name
	}
	return at
}

// refuse is the 403 with text and, in its details, what is missing and what the person holds (rbac.Refusal).
func (p *Policy) refuse(ctx context.Context, f rbac.Facts, orgID, permKey, text string) error {
	d := rbac.Decide(f, permKey)
	var at *rbac.Place
	if d.Visible {
		at = p.Place(ctx, orgID)
	}
	return httpx.Forbidden(text).WithDetails(d.Refusal(permKey, nil, at))
}

// RequirePermission returns a 403 *HTTPError if the user lacks the permission (refuse), and a 503 when that could not be
// read.
func (p *Policy) RequirePermission(ctx context.Context, sub, orgID, permKey string) error {
	f, err := p.Facts(ctx, sub, orgID)
	if err != nil || rbac.Decide(f, permKey).Allowed {
		return err
	}
	return p.refuse(ctx, f, orgID, permKey, "You do not have permission to perform this action: "+rbac.Description(permKey))
}

// MayGive checks an organization-wide grant against the actor's own role. A project
// wildcard alone does not let a member give access to projects they cannot see.
func (p *Policy) MayGive(ctx context.Context, sub, orgID, level string) error {
	f, err := p.actor(ctx, sub, orgID)
	if err != nil {
		return err
	}
	if !rbac.Decide(f, rbac.OrganizationManageMembers).Allowed {
		return p.refuse(ctx, f, orgID, rbac.OrganizationManageMembers, "Giving access requires permission to manage organization members.")
	}
	if !seesEveryProject(f) {
		return httpx.Forbidden("Only an owner or admin can give access to every project of the organization.")
	}
	keys := rbac.TokenPermissions(level)
	if len(keys) == 0 {
		return httpx.Forbidden("Unknown permission level.")
	}
	if missing := rbac.Missing(f.Patterns, keys); missing != "" {
		return p.refuse(ctx, f, orgID, missing, "You cannot give a permission you do not hold.")
	}
	return nil
}

// RequireRoleWithinOwn checks the role being granted, including every new permission.
func (p *Policy) RequireRoleWithinOwn(ctx context.Context, actorSub, orgID, role string) error {
	return p.requireRoleChange(ctx, actorSub, orgID, role, false)
}

// ADMIN and * acquired iam:manage on upgrade, and ADMIN organization:audit and the Vault permissions (* always held the
// first and never holds the others). Keep the old comparison for removals and description edits, never for grants or roles with only explicit rights.
func existingRolePermissions(role string, patterns []string) []string {
	if role != rbac.RoleAdmin && !slices.Contains(patterns, "*") {
		return patterns
	}
	return slices.DeleteFunc(rbac.ExpandPatterns(patterns), func(key string) bool {
		return key == rbac.IAMManage || role == rbac.RoleAdmin && (key == rbac.OrganizationAudit || strings.HasPrefix(key, "vault:"))
	})
}

// requireRoleChange checks each side of a role change separately.
//
//   - OWNER is the owners' own: only an OWNER grants it, changes it or removes its holder. An ADMIN
//     holds organization:manage_roles and organization:manage_members, which without this rule is
//     enough to become OWNER and remove the real one.
//   - ADMIN sees every project of the organization, which no permission of a custom role gives: only
//     somebody who sees them all grants it.
//   - MEMBER and Basic are ordinary roles every member manager may give and take.
//   - Any other role, built-in or custom, must grant nothing the actor's own role does not.
func (p *Policy) requireRoleChange(ctx context.Context, actorSub, orgID, role string, revoking bool) error {
	actor, err := p.actor(ctx, actorSub, orgID)
	if err != nil {
		return err
	}
	if role == rbac.RoleOwner {
		if actor.Role != rbac.RoleOwner {
			return httpx.Forbidden("Only an owner of the organization can grant, change or remove the OWNER role")
		}
		return nil
	}
	if !roleRequiresManagement(role) {
		return nil
	}
	wanted, err := p.patterns(ctx, orgID, role)
	if err != nil {
		return err
	}
	if revoking {
		wanted = existingRolePermissions(role, wanted)
	}
	if missing := rbac.Missing(actor.Patterns, wanted); missing != "" {
		return p.refuse(ctx, actor, orgID, missing, "The role '"+role+"' holds permissions your own role does not, so you cannot grant, change or remove it")
	}
	if role == rbac.RoleAdmin && !revoking && !seesEveryProject(actor) {
		return httpx.Forbidden("The ADMIN role opens every project of the organization, so only an owner or admin of the organization can grant it")
	}
	return nil
}

// RequirePermissionsWithinOwn refuses a permission set that grants something the actor's own role
// does not: the rule for writing a custom role, which every holder of the role gets at once.
func (p *Policy) RequirePermissionsWithinOwn(ctx context.Context, actorSub, orgID string, permissions []string) error {
	actor, err := p.actor(ctx, actorSub, orgID)
	if err != nil {
		return err
	}
	if missing := rbac.Missing(actor.Patterns, permissions); missing != "" {
		return p.refuse(ctx, actor, orgID, missing, "A role cannot hold permissions your own role does not")
	}
	return nil
}

// actor is Facts of somebody who must be a member of the organization.
func (p *Policy) actor(ctx context.Context, sub, orgID string) (rbac.Facts, error) {
	f, err := p.Facts(ctx, sub, orgID)
	if err == nil && !f.OrgMember {
		err = httpx.Forbidden("You are not a member of this organization")
	}
	return f, err
}

// PromotionRedeemTarget resolves the organization and billing profile a promotion code is redeemed
// on (promotion.BillingProfileResolver). The caller must be a member of the organization that
// holds the profile, as before (a non-member gets the profile's 404), and must hold
// billing_profile:update there: redeeming mints credit on the profile and uses up the
// organization's one redemption of the code, which is a change to the profile and not a read of it.
func PromotionRedeemTarget(svc *Service, policy *Policy, users *user.Repo) func(ctx context.Context, billingProfileID, userSub string) (orgID, resolvedBPID string, err error) {
	return func(ctx context.Context, billingProfileID, userSub string) (string, string, error) {
		if _, err := users.Require(ctx, userSub); err != nil {
			return "", "", err
		}
		o, err := svc.GetOrganizationForBillingProfile(ctx, billingProfileID, userSub)
		if err != nil {
			return "", "", err
		}
		if err := policy.RequirePermission(ctx, userSub, o.ID, rbac.BillingProfileUpdate); err != nil {
			return "", "", err
		}
		return o.ID, billingProfileID, nil
	}
}
