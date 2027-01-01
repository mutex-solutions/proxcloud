package rbac

import (
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Facts is all a decision needs to know about one person, read by the caller. A read that failed is an error of the
// caller (httpx.AccessUnchecked), never a Facts with less in it.
type Facts struct {
	// OrgMember: the person is a member of the organization, which for a question about a project is the project's.
	OrgMember    bool
	MembershipID string
	Role         string   // their role there
	Patterns     []string // what that role grants
	// Project is set when the question is about a project.
	Project  *ProjectFacts
	Token    *httpx.ProjectToken
	Grants   []Grant // only from the project's current organization
	Resource string  // one server, or empty for the project
	Now      time.Time
}

// Grant is a level held by one current membership, directly or through a named group.
// An empty ProjectID covers the organization. ResourceID must match the question exactly.
type Grant struct {
	ID, Level, ProjectID, ResourceID, MembershipID, Group string
	ExpiresAt                                             *time.Time
}

func (g Grant) Active(now time.Time) bool {
	return g.ExpiresAt == nil || !now.IsZero() && g.ExpiresAt.After(now)
}

// ProjectFacts is what the project itself says about the person.
type ProjectFacts struct {
	ID             string
	NoOrganization bool // the project belongs to no organization, so it is reached by its members alone
	Member         bool // an entry in the project, whatever its role
	Owner          bool // an entry with the role OWNER
	ServiceAccount bool // a live service account of this project and its current organization
}

// Where the role that decided was found (Decision.Via).
const (
	ViaOrganization = "organization"
	ViaProject      = "project"
	ViaGrant        = "grant"
	ViaPlatform     = "platform" // an operator's role; not decided here, only named in a Refusal
)

// Why something is not allowed (Decision.Code, and errors.details.code of the 403).
const (
	CodeNotMember         = "not_a_member"       // the person does not see the place: whoever is outside gets this one code
	CodePermissionMissing = "permission_missing" // the role they have does not hold the key
)

// Decision is the answer about one key. Nothing is Allowed in a place that is not Visible: a role of the organization may
// hold a project key for somebody who is not in the project, and it opens the projects they are in, not this one.
type Decision struct {
	// WithinToken is the ceiling alone. The router can refuse before loading a person or a project;
	// passing that check never grants anything. The handler still needs Allowed.
	WithinToken bool
	Visible     bool
	Allowed     bool
	Code        string // why Allowed is false; "" when it is true
	Role        string // the role that decided, "" without one
	Via         string // where that role was found

	held []string // what the person's role in the organization grants, also when a project role decided (Refusal)
}

// TokenPermissions is also the list the person must hold to issue this level. Unknown levels have no keys.
func TokenPermissions(level string) []string {
	switch level {
	case "metrics", "read":
		return []string{ProjectCloudResourceRead}
	case "manage":
		return []string{ProjectCloudResourceRead, ProjectCloudResourceManage}
	case "full":
		return []string{ProjectCloudResourceRead, ProjectCloudResourceManage, ProjectCloudResourceAPIAcc}
	}
	return nil
}

// ServerPower is internal to single-server grants, not a permission offered to roles.
const ServerPower = "project:cloud_resource:power"

// GrantPermissions has no keys for "metrics": only a token can be limited to the scrape.
func GrantPermissions(level string) []string {
	switch level {
	case "operate":
		return []string{ProjectCloudResourceRead, ServerPower}
	case "metrics":
		return nil
	}
	return TokenPermissions(level)
}

// GrantKey also limits visibility: even a full grant must not reveal a project on a membership check.
func GrantKey(key string) bool {
	return key == ProjectCloudResourceRead || key == ProjectCloudResourceManage || key == ProjectCloudResourceAPIAcc || key == ServerPower
}

// MayUseGrants tells a caller when a second decision with grants could change the answer.
func (f Facts) MayUseGrants(key string) bool {
	return GrantKey(key) && f.Token == nil && f.Project != nil && !f.Project.NoOrganization && f.OrgMember && f.MembershipID != ""
}

// Decide is the one place that says what a person may see and do. Pure: the same facts give the same answer.
//
//   - A project role counts only while its holder is a member of the project's organization: the entry is removed with
//     the organization membership (org.Repo.RemoveMemberChecked), and this is what holds when one was left behind
//     anyway. A project with no organization has no membership to lose.
//   - A project OWNER holds what an ADMIN holds, whatever their role in the organization; for anybody else the role in
//     the organization decides.
//   - A project is visible to the people in it and to an OWNER or ADMIN of its organization.
//
// Not decided here: which of the visible projects a list holds (project.Service.ListForSub reads them by the same rule), and
// who may give a role to whom (Covers, org.Policy).
func Decide(f Facts, key string) Decision {
	d := Decision{WithinToken: true}
	if t := f.Token; t != nil {
		// A bare visibility check has no permission to intersect. Even full is not an account or project admin.
		if f.Project == nil || t.ProjectID == "" || f.Project.ID != t.ProjectID || key == "" {
			return Decision{Code: CodeNotMember}
		}
		// The router knows no membership. At the project, a rejoin or a move must not revive old tokens.
		if (f.OrgMember || f.Project.NoOrganization) && t.MembershipID != f.MembershipID {
			return Decision{Code: CodeNotMember}
		}
		d.WithinToken = (t.Level != "read" || t.ReadRequest) && (t.Level != "metrics" || t.ScrapeRequest) &&
			slices.Contains(TokenPermissions(t.Level), key)
	}
	var granted []string
	if f.Token.IsServiceAccount() {
		// A machine never falls back to a human role, even if the subject strings happen to match.
		d.Visible = f.Project.ServiceAccount
		granted = TokenPermissions(f.Token.ServiceAccount.Level)
	} else if f.OrgMember {
		d.Role, d.Via, d.held, granted = f.Role, ViaOrganization, f.Patterns, f.Patterns
		d.Visible = f.Project == nil || f.Project.Member || f.Role == RoleOwner || f.Role == RoleAdmin
	}
	if p := f.Project; p != nil && !f.Token.IsServiceAccount() {
		if p.NoOrganization {
			if d.Visible = p.Member; d.Visible {
				d.Role, d.Via = RoleMember, ViaProject // the role of its members grants nothing by itself
			}
		}
		if p.Owner && (p.NoOrganization || f.OrgMember) {
			d.Role, d.Via, granted = RoleOwner, ViaProject, staticRolePermissions[RoleAdmin]
		}
	}
	d.Allowed = d.WithinToken && d.Visible && Matches(granted, key)
	// Test the role before a grant can make the project visible. Otherwise a MEMBER's
	// cloud wildcard would turn a read grant into full access.
	if !d.Allowed && f.MayUseGrants(key) {
		for _, g := range f.Grants {
			if g.MembershipID != f.MembershipID || g.ProjectID != "" && g.ProjectID != f.Project.ID ||
				g.ResourceID != f.Resource || !g.Active(f.Now) {
				continue
			}
			keys := GrantPermissions(g.Level)
			if len(keys) == 0 {
				continue
			}
			// When only grants give visibility, explain a refusal with the broadest level held.
			if !d.Visible || d.Via == ViaGrant && len(keys) > len(GrantPermissions(d.Role)) {
				d.Visible, d.Role, d.Via = true, g.Level, ViaGrant
			}
			if slices.Contains(keys, key) {
				d.Allowed = true
				break
			}
		}
	}
	switch {
	case d.Allowed:
	case !d.WithinToken:
		d.Code = CodePermissionMissing
	case !d.Visible:
		d.Code = CodeNotMember
	default:
		d.Code = CodePermissionMissing
	}
	return d
}

// Place names a project or an organization in a Refusal.
type Place struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Refusal is errors.details of the 403 for a missing permission: what is missing, where, and what the caller holds. It says
// which roles can give it and never who holds them. The name of a place is what its members see everywhere else.
type Refusal struct {
	Code         string   `json:"code"`
	Permission   string   `json:"permission"`
	Description  string   `json:"description,omitempty"`
	Project      *Place   `json:"project,omitempty"`
	Organization *Place   `json:"organization,omitempty"`
	Role         string   `json:"role,omitempty"`      // the caller's own
	RoleIn       string   `json:"roleIn,omitempty"`    // where they have it: organization, project, grant or platform
	GrantedBy    []string `json:"grantedBy,omitempty"` // the built-in roles of the organization whose holders can give it to the caller
}

// Refusal explains a decision that is not Allowed. Somebody who may not see the place learns nothing about it: only the
// key they asked for. project is nil for a question about the organization itself.
func (d Decision) Refusal(key string, project, organization *Place) Refusal {
	r := Refusal{Code: d.Code, Permission: key, Description: Description(key)}
	if !d.Visible {
		return r
	}
	r.Project, r.Organization, r.Role, r.RoleIn = project, organization, d.Role, d.Via
	if organization != nil {
		for _, role := range []string{RoleOwner, RoleAdmin} {
			// Nobody gives more than they hold, nor changes the role of somebody who holds more (org.Policy.RequireRoleWithinOwn).
			if own := staticRolePermissions[role]; Matches(own, key) && Covers(own, d.held) {
				r.GrantedBy = append(r.GrantedBy, role)
			}
		}
	}
	return r
}
