package project

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Policy is the project-side permission checker. Org-level permission resolution is
// delegated to the org Policy; project-level checks add the rule that a
// project OWNER is treated as an ADMIN for permission purposes (even if their
// org role is MEMBER), as long as they still belong to the project's organization.
type Policy struct{ org *org.Policy }

func NewPolicy(orgPolicy *org.Policy) *Policy { return &Policy{org: orgPolicy} }

// RequireOrgPermission gates an org-level permission (e.g. project:create is
// granted at the org level).
func (p *Policy) RequireOrgPermission(ctx context.Context, sub, orgID, permKey string) error {
	return p.org.RequirePermission(ctx, sub, orgID, permKey)
}

// RequireProjectPermission: a project OWNER always has ADMIN-level permissions;
// otherwise fall back to the user's org-level permission. Denies with the
// project-scoped 403 message and what is missing in its details (rbac.Refusal);
// a 503 when that could not be read.
func (p *Policy) RequireProjectPermission(ctx context.Context, sub string, proj *Project, permKey string) error {
	d, err := p.decide(ctx, sub, proj, permKey)
	if err != nil || d.Allowed {
		return err
	}
	return p.refuse(ctx, d, proj, permKey, "You do not have permission to perform this action on this project: "+rbac.Description(permKey))
}

// refuse is the 403 with text and, in its details, what is missing and what the person holds (rbac.Refusal).
func (p *Policy) refuse(ctx context.Context, d rbac.Decision, proj *Project, permKey, text string) error {
	var at, in *rbac.Place
	if d.Visible {
		at = &rbac.Place{ID: proj.ID, Name: proj.Name}
		if proj.OrganizationID != "" {
			in = p.org.Place(ctx, proj.OrganizationID)
		}
	}
	return httpx.Forbidden(text).WithDetails(d.Refusal(permKey, at, in))
}

// OwnerCheck is the rule for the project role OWNER, given, changed or taken away by sub: whoever does it must hold on the
// project all that an OWNER of it holds. The 403 names the first permission that is missing.
func (p *Policy) OwnerCheck(sub string) OwnerCheck {
	return func(ctx context.Context, proj *Project) error {
		f, err := p.facts(ctx, sub, proj)
		if err != nil {
			return err
		}
		for _, key := range rbac.ExpandPatterns(rbac.RolePermissions(rbac.RoleAdmin)) {
			if d := rbac.Decide(f, key); !d.Allowed {
				return p.refuse(ctx, d, proj, key, "The project role OWNER holds permissions you do not hold on this project, so you cannot grant, change or remove it")
			}
		}
		return nil
	}
}

// HasProjectPermission is RequireProjectPermission as a yes or no. An error is a read that failed: not a no.
func (p *Policy) HasProjectPermission(ctx context.Context, sub string, proj *Project, permKey string) (bool, error) {
	d, err := p.decide(ctx, sub, proj, permKey)
	return d.Allowed, err
}

// StillManages reports whether sub, who is not the caller, may manage the project's resources today: what a background job
// asks before it works on somebody's authority. HasProjectPermission is not enough there: without a caller who was let into
// the project first, it says yes for a member of the organization who was removed from the project.
func (p *Policy) StillManages(ctx context.Context, sub string, proj *Project) (bool, error) {
	d, err := p.decide(ctx, sub, proj, rbac.ProjectCloudResourceManage)
	return d.Visible && d.Allowed, err
}

// decide collects the facts about sub in the project and its organization and asks rbac.Decide.
func (p *Policy) decide(ctx context.Context, sub string, proj *Project, permKey string) (rbac.Decision, error) {
	f, err := p.facts(ctx, sub, proj)
	if err != nil {
		return rbac.Decision{}, err
	}
	return rbac.Decide(f, permKey), nil
}

func (p *Policy) facts(ctx context.Context, sub string, proj *Project) (rbac.Facts, error) {
	var f rbac.Facts
	token := httpx.Token(ctx)
	if proj != nil && sub != "" {
		if proj.OrganizationID != "" && !token.IsServiceAccount() {
			var err error
			if f, err = p.org.Facts(ctx, sub, proj.OrganizationID); err != nil {
				return rbac.Facts{}, err
			}
		}
		f.Project = projectFacts(proj, sub, token)
	}
	f.Token = token
	return f, nil
}

func projectFacts(p *Project, sub string, token *httpx.ProjectToken) *rbac.ProjectFacts {
	if token.IsServiceAccount() {
		sa := token.ServiceAccount
		return &rbac.ProjectFacts{ID: p.ID, ServiceAccount: sa.ID == sub && sa.OrganizationID == p.OrganizationID && !p.Deleting()}
	}
	return &rbac.ProjectFacts{ID: p.ID, NoOrganization: p.OrganizationID == "", Member: p.IsMember(sub), Owner: p.IsUserOwner(sub)}
}
