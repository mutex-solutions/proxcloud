package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/access"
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
// otherwise fall back to the user's org-level permission, which counts only in a
// project they can see. Denies with the project-scoped 403 message and what is
// missing in its details (rbac.Refusal), with the 404 of a project that does not
// exist to somebody who cannot see it, and with a 503 when that could not be read.
func (p *Policy) RequireProjectPermission(ctx context.Context, sub string, proj *Project, permKey string) error {
	d, err := p.decide(ctx, sub, proj, permKey)
	if err != nil {
		return err
	}
	return p.require(ctx, d, proj, permKey)
}

func (p *Policy) require(ctx context.Context, d rbac.Decision, proj *Project, key string) error {
	if d.Allowed {
		return nil
	}
	return p.refuse(ctx, d, proj, key, "You do not have permission to perform this action on this project: "+rbac.Description(key))
}

// RequireOwnPermission and HasOwnPermission check rights held without grants.
func (p *Policy) RequireOwnPermission(ctx context.Context, sub string, proj *Project, key string) error {
	return p.requireOwnPermissions(ctx, sub, proj, key)
}

func (p *Policy) HasOwnPermission(ctx context.Context, sub string, proj *Project, key string) (bool, error) {
	f, err := p.facts(ctx, sub, proj)
	return rbac.Decide(f, key).Allowed, err
}

// MayGive checks the whole level against one grant-free reading of the actor's rights.
// Giving power over one server requires the right to manage resources, not just read them.
func (p *Policy) MayGive(ctx context.Context, sub string, proj *Project, level string) error {
	if level == "operate" {
		level = "manage"
	}
	keys := rbac.TokenPermissions(level)
	if len(keys) == 0 {
		return httpx.Forbidden("Unknown permission level.")
	}
	return p.requireOwnPermissions(ctx, sub, proj, append([]string{rbac.ProjectManageMembers}, keys...)...)
}

func (p *Policy) requireOwnPermissions(ctx context.Context, sub string, proj *Project, keys ...string) error {
	f, err := p.facts(ctx, sub, proj)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := p.require(ctx, rbac.Decide(f, key), proj, key); err != nil {
			return err
		}
	}
	return nil
}

// refuse is the 403 with text and, in its details, what is missing and what the person holds (rbac.Refusal). Somebody who
// cannot see the project is told what they are told everywhere: there is none.
func (p *Policy) refuse(ctx context.Context, d rbac.Decision, proj *Project, permKey, text string) error {
	if !d.Visible {
		return errNoProject(proj.ID)
	}
	var in *rbac.Place
	if proj.OrganizationID != "" {
		in = p.org.Place(ctx, proj.OrganizationID)
	}
	return httpx.Forbidden(text).WithDetails(d.Refusal(permKey, &rbac.Place{ID: proj.ID, Name: proj.Name}, in))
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

// HasProjectPermission is RequireProjectPermission as a yes or no. An error is a read that failed: not a no. It also answers
// for somebody who is not the caller, as a background job asks before it works on their authority: no once they left the project.
func (p *Policy) HasProjectPermission(ctx context.Context, sub string, proj *Project, permKey string) (bool, error) {
	d, err := p.decide(ctx, sub, proj, permKey)
	return d.Allowed, err
}

// decide collects the facts about sub in the project and its organization and asks rbac.Decide.
func (p *Policy) decide(ctx context.Context, sub string, proj *Project, permKey string) (rbac.Decision, error) {
	f, err := p.facts(ctx, sub, proj)
	if err != nil {
		return rbac.Decision{}, err
	}
	d := rbac.Decide(f, permKey)
	if !d.Allowed && f.MayUseGrants(permKey) {
		return decideWithGrants(ctx, p.org.Access(), f, proj.OrganizationID, permKey)
	}
	return d, nil
}

func decideWithGrants(ctx context.Context, store *access.Store, f rbac.Facts, orgID, key string) (rbac.Decision, error) {
	q := access.Query{OrganizationID: orgID, MembershipID: f.MembershipID, ProjectID: f.Project.ID, ResourceID: f.Resource}
	f.Now = time.Now()
	grants, err := store.Live(ctx, q, f.Now)
	if err != nil {
		return rbac.Decision{}, err
	}
	f.Grants = grants
	return rbac.Decide(f, key), nil
}

// facts never includes grants: delegation, credentials and Vault use only the actor's own rights.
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
