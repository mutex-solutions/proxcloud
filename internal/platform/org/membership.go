package org

import (
	"context"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// membership.go holds every write of an organization membership. Each one keeps two rules that a
// single statement on organization_members cannot: an organization always has an owner, and what a
// person holds in the organization's projects follows what they hold in the organization.
//
// A project membership is embedded in the project document as {sub, role}, role OWNER or MEMBER
// (project.Membership; this package cannot import project). It does not record whether an OWNER
// came from the organization role at creation or from a later explicit grant, so the two cannot be
// told apart afterwards.

// ErrLastOwner refuses a removal or a role change that would leave an organization with no owner.
var ErrLastOwner = httpx.BadRequest("An organization must keep at least one owner")

// ErrProjectOwner refuses the operator console's deletion of a user who still owns a project.
var ErrProjectOwner = httpx.BadRequest("User is in use for projects")

// MemberCheck authorizes a membership write on the membership as it stands under the
// organization's member lock, with a ctx that reads on the same transaction.
type MemberCheck func(ctx context.Context, target *Member) error

// memberTx runs fn in a transaction that holds the organization's member lock, so two membership
// writes of one organization never interleave (two owners removing each other, a role change
// between a check and its write).
func (r *Repo) memberTx(ctx context.Context, orgID string, fn func(ctx context.Context) error) error {
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	db := r.members.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, "org-members:"+orgID); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// ErrNotFound refuses a write into an organization that does not exist, or no longer does (InOrganization).
var ErrNotFound = httpx.NotFound("Organization not found")

// InOrganization runs fn, a write of a row that names orgID, in a transaction that holds the member lock of orgID and
// of the organizations in also, and refuses it with 404 when orgID has no organization any more. DeleteOrganization
// holds the same lock, so a row can neither be missed by a delete nor point at an organization already deleted. Every
// writer that puts a member, a role, an invitation, a project or an SSO row into an organization goes through here.
// Inside a caller's WithTx it joins that transaction (which must be READ COMMITTED, the default, to see the delete it
// waited for).
func (r *Repo) InOrganization(ctx context.Context, orgID string, fn func(ctx context.Context) error, also ...string) error {
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	ids := slices.Compact(slices.Sorted(slices.Values(append(also, orgID)))) // one order, so two moves cannot deadlock
	db := r.orgs.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		for _, id := range ids {
			if err := db.LockXact(ctx, "org-members:"+id); err != nil {
				return err
			}
		}
		if found, err := r.orgs.Exists(ctx, pgdoc.M{"_id": orgID}); err != nil {
			return err
		} else if !found {
			return ErrNotFound
		}
		return fn(ctx)
	})
}

// createFor runs fn, the creation of an organization by sub, in a transaction that lets one person create one organization
// at a time: a count of what they own holds until fn's writes are in.
func (r *Repo) createFor(ctx context.Context, sub string, fn func(ctx context.Context) error) error {
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	db := r.orgs.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, "org-create:"+sub); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// ensureTables makes the tables a membership write touches, once per Repo. A store creates its
// table on first use, but not inside a transaction (a failed statement aborts it), and every
// membership write is one. Tables made in a caller's transaction go with it when it rolls back, so that is not remembered.
func (r *Repo) ensureTables(ctx context.Context) error {
	r.tablesMu.Lock()
	defer r.tablesMu.Unlock()
	if r.tablesOK {
		return nil
	}
	for _, s := range r.tables() {
		if err := s.Ensure(ctx); err != nil {
			return err
		}
	}
	r.tablesOK = pgdoc.RejectInheritedTransaction(ctx) == nil
	return nil
}

// projectsHolding selects the organization's projects that carry a membership of sub.
func projectsHolding(orgID, sub string) pgdoc.M {
	return pgdoc.M{"organizationId": orgID, "memberships": pgdoc.M{"$contains": pgdoc.M{"sub": sub}}}
}

// ResetProjectOwnerships turns sub's project OWNER memberships in the organization's projects into
// MEMBER ones.
func (r *Repo) ResetProjectOwnerships(ctx context.Context, orgID, sub string) error {
	if orgID == "" || sub == "" {
		return nil
	}
	_, err := r.projects.MergeIntoArray(ctx, projectsHolding(orgID, sub), "memberships",
		pgdoc.M{"sub": sub, "role": "OWNER"}, pgdoc.M{"role": "MEMBER"})
	return err
}

// DropProjectMemberships removes sub from every project of the organization and ends what acts as sub there.
func (r *Repo) DropProjectMemberships(ctx context.Context, orgID, sub string) error {
	if orgID == "" || sub == "" {
		return nil
	}
	if _, err := r.projects.PullFromArray(ctx, projectsHolding(orgID, sub), "memberships", pgdoc.M{"sub": sub}); err != nil {
		return err
	}
	// Every project: an OWNER or ADMIN of the organization makes tokens in projects they have no membership of.
	var ps []struct {
		ID string `json:"id"`
	}
	if err := r.projects.Find(ctx, pgdoc.M{"organizationId": orgID}, &ps); err != nil {
		return err
	}
	ids := make([]string, len(ps))
	for i := range ps {
		ids[i] = ps[i].ID
	}
	return r.EndProjectCredentials(ctx, sub, ids...)
}

// EndProjectCredentials deletes the project tokens, sandbox keys and registry tokens that act as who in these projects, so
// that they do not work again when the person comes back. who is a sub, or a condition on it. What belongs to a service
// account, a cluster or a build stays, whoever made it. It joins the caller's transaction.
func (r *Repo) EndProjectCredentials(ctx context.Context, who any, projectIDs ...string) error {
	if who == "" || len(projectIDs) == 0 {
		return nil
	}
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	in := pgdoc.M{"$in": projectIDs}
	if _, err := r.accessTokens.DeleteMany(ctx, pgdoc.M{"projectId": in, "principal.type": "user", "principal.id": who}); err != nil {
		return err
	}
	if _, err := r.sandboxKeys.DeleteMany(ctx, pgdoc.M{"projectId": in, "kind": nil, "sub": who}); err != nil {
		return err
	}
	logins := pgdoc.M{"projectId": in, "kind": registry.KindUser, "sub": who}
	var used []struct {
		ProjectID  string `json:"projectId"`
		RegistryID string `json:"registryId"`
	}
	if err := r.registryTokens.Find(ctx, logins, &used); err != nil {
		return err
	}
	if _, err := r.registryTokens.DeleteMany(ctx, logins); err != nil {
		return err
	}
	for _, t := range used {
		if err := RememberRegistryUse(ctx, r.registryTokens, t.ProjectID, t.RegistryID); err != nil {
			return err
		}
	}
	return nil
}

// RememberRegistryUse keeps one row that is no login for a registry the project has used: a project that did may go on
// using it after the operator stops offering it to others.
func RememberRegistryUse(ctx context.Context, tokens *pgdoc.Store, projectID, registryID string) error {
	row := pgdoc.M{"projectId": projectID, "kind": "revoked"}
	if registryID != "" {
		row["registryId"] = registryID
	}
	return tokens.Upsert(ctx, "revoked/"+projectID+"/"+registryID, row)
}

// AddMember makes sub a member, which uses up the organization's invitations of their address. Someone who is not a member holds nothing in the organization's
// projects, so a project membership or token left from an earlier time in the organization is dropped
// in the same transaction: a person who comes back starts from the projects they are given now, not
// from the project OWNER they once were.
func (r *Repo) AddMember(ctx context.Context, orgID, sub, role string) (*Member, error) {
	return r.AddMemberJoined(ctx, orgID, sub, role, nil)
}

// AddMemberJoined is AddMember for a person who accepted an invitation: j is stored with it.
func (r *Repo) AddMemberJoined(ctx context.Context, orgID, sub, role string, j *Joined) (*Member, error) {
	now := time.Now().UTC()
	m := &Member{OrganizationID: orgID, Sub: sub, Roles: []string{role}, Joined: j, CreatedAt: &now, UpdatedAt: &now}
	err := r.InOrganization(ctx, orgID, func(ctx context.Context) error {
		if err := r.DropProjectMemberships(ctx, orgID, sub); err != nil {
			return err
		}
		if err := r.dropInvitesOf(ctx, orgID, sub); err != nil {
			return err
		}
		id, err := r.members.InsertOne(ctx, m)
		m.ID = id
		return err
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (r *Repo) ownerCount(ctx context.Context, orgID string) (int, error) {
	members, err := r.Members(ctx, orgID)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range members {
		if members[i].Role() == rbac.RoleOwner {
			n++
		}
	}
	return n, nil
}

// keepsAnOwner refuses taking the OWNER role from the organization's only owner.
func (r *Repo) keepsAnOwner(ctx context.Context, orgID string, m *Member) error {
	if m.Role() != rbac.RoleOwner {
		return nil
	}
	owners, err := r.ownerCount(ctx, orgID)
	if err != nil {
		return err
	}
	if owners <= 1 {
		return ErrLastOwner
	}
	return nil
}

// RolePatterns returns the permission patterns of a role of the organization, built-in or custom.
// A role that does not exist grants nothing.
func (r *Repo) RolePatterns(ctx context.Context, orgID, role string) ([]string, error) {
	if rbac.IsStaticRole(role) {
		return rbac.RolePermissions(role), nil
	}
	return r.RolePermissions(ctx, orgID, role)
}

// SetAccessSwitches wires the platform switch reader without importing project.
func (r *Repo) SetAccessSwitches(read func(context.Context) (platformconfig.Access, error)) {
	r.accessSwitches = read
}

// AccessSwitches is what the operator has switched on: nothing until SetAccessSwitches has wired the reader.
func (r *Repo) AccessSwitches(ctx context.Context) (platformconfig.Access, error) {
	if r.accessSwitches == nil {
		return platformconfig.Access{}, nil
	}
	access, err := r.accessSwitches(ctx)
	return access, httpx.AccessUnchecked(err)
}

// RequireAccessGrants refuses while the operator's switch is off.
func (r *Repo) RequireAccessGrants(ctx context.Context) error {
	access, err := r.AccessSwitches(ctx)
	if err == nil && !access.Grants {
		return httpx.Forbidden("The operator has not switched on access grants and groups.")
	}
	return err
}

// RequireRoleEnabled checks new assignments. Existing memberships and SSO mappings can still use Basic.
func (r *Repo) RequireRoleEnabled(ctx context.Context, role string) error {
	if role != rbac.RoleBasic {
		return nil
	}
	return r.RequireAccessGrants(ctx)
}

// RequireKnownRole refuses a role that is neither built in nor a custom role of the organization with a 400
// httpx.HTTPError naming the role; any other error is the store's.
func (r *Repo) RequireKnownRole(ctx context.Context, orgID, role string) error {
	if rbac.IsStaticRole(role) {
		return nil
	}
	def, err := r.FindRoleByOrgAndName(ctx, orgID, role)
	if err != nil {
		return err
	}
	if def == nil {
		return httpx.BadRequest("No role named '" + role + "' in this organization")
	}
	return nil
}

// UpdateMemberRole changes a member's role with no authorization of its own (ChangeMemberRole).
func (r *Repo) UpdateMemberRole(ctx context.Context, orgID, sub, role string) error {
	_, err := r.ChangeMemberRole(ctx, orgID, sub, role, nil)
	return err
}

// ChangeMemberRole changes a member's role and answers the membership as it was, nil when sub is
// not a member (nothing is written). The only owner keeps the OWNER role (ErrLastOwner).
//
// A change that takes permissions away also resets the member's project OWNER memberships in the
// organization's projects to MEMBER, in the same transaction. A project OWNER holds admin-level
// permissions on that project whatever their organization role, and an organization admin can give
// themselves project OWNER anywhere, so a demotion that left those in place would demote nothing.
// The reset cannot spare an explicit grant (see the top of this file); an owner or admin grants
// project OWNER again where it is still wanted.
func (r *Repo) ChangeMemberRole(ctx context.Context, orgID, sub, role string, check MemberCheck) (*Member, error) {
	var was *Member
	err := r.memberTx(ctx, orgID, func(ctx context.Context) error {
		m, err := r.FindMember(ctx, orgID, sub)
		if err != nil || m == nil {
			return err
		}
		if check != nil {
			if err := check(ctx, m); err != nil {
				return err
			}
		}
		old := m.Role()
		if old == role {
			was = m
			return nil
		}
		if err := r.RequireRoleEnabled(ctx, role); err != nil {
			return err
		}
		if role != rbac.RoleOwner {
			if err := r.keepsAnOwner(ctx, orgID, m); err != nil {
				return err
			}
		}
		before, err := r.RolePatterns(ctx, orgID, old)
		if err != nil {
			return err
		}
		after, err := r.RolePatterns(ctx, orgID, role)
		if err != nil {
			return err
		}
		if _, err := r.members.SetFieldsOne(ctx, pgdoc.M{"organizationId": orgID, "sub": sub},
			pgdoc.M{"roles": []string{role}, "updatedAt": time.Now().UTC()}, nil); err != nil {
			return err
		}
		if !rbac.Covers(after, before) {
			if err := r.ResetProjectOwnerships(ctx, orgID, sub); err != nil {
				return err
			}
		}
		was = m
		return nil
	})
	if err != nil {
		return nil, err
	}
	return was, nil
}

// ChangeRole runs write, which changes or deletes the custom role roleID of the organization, under the member lock.
// When the role then grants less than before, the project OWNER memberships of everybody who holds it are reset, as
// ChangeMemberRole does for one member. Every writer of a stored role goes through here.
func (r *Repo) ChangeRole(ctx context.Context, orgID, roleID string, write func(ctx context.Context) error) error {
	return r.memberTx(ctx, orgID, func(ctx context.Context) error {
		role, err := r.FindRoleByID(ctx, roleID)
		if err != nil {
			return err
		}
		if err := write(ctx); err != nil || role == nil {
			return err
		}
		after, err := r.RolePermissions(ctx, orgID, role.Name) // empty when it is deleted
		if err != nil || rbac.Covers(after, role.Permissions) {
			return err
		}
		members, err := r.Members(ctx, orgID)
		if err != nil {
			return err
		}
		for i := range members {
			if members[i].Role() != role.Name {
				continue
			}
			if err := r.ResetProjectOwnerships(ctx, orgID, members[i].Sub); err != nil {
				return err
			}
		}
		return nil
	})
}

// RemoveMember removes a member with no authorization of its own (RemoveMemberChecked).
func (r *Repo) RemoveMember(ctx context.Context, orgID, sub string) error {
	_, err := r.RemoveMemberChecked(ctx, orgID, sub, nil)
	return err
}

// RemoveMemberChecked removes sub from the organization and, in the same transaction, from every
// project of the organization, with their tokens for it: a project membership must not outlive the
// organization membership it came with. The pending invitations of their address to the organization and to its projects go
// too, so that only a new one brings them back. It answers the membership as it was, nil when sub was not a member; the project
// memberships are dropped in that case too, which clears what an earlier removal left behind. The
// only owner cannot be removed (ErrLastOwner).
func (r *Repo) RemoveMemberChecked(ctx context.Context, orgID, sub string, check MemberCheck) (*Member, error) {
	var was *Member
	err := r.memberTx(ctx, orgID, func(ctx context.Context) error {
		m, err := r.removeOrgMembership(ctx, orgID, sub, check)
		if err != nil {
			return err
		}
		was = m
		if m != nil {
			if err := r.dropProjectInvitesOf(ctx, sub, orgID); err != nil {
				return err
			}
		}
		if err := r.DropProjectMemberships(ctx, orgID, sub); err != nil {
			return err
		}
		return r.access.DropMember(ctx, orgID, sub)
	})
	if err != nil {
		return nil, err
	}
	return was, nil
}

// removeOrgMembership removes the organization membership, and the organization's invitations that would bring the person
// back, under the caller's member lock. Both callers then run dropProjectInvitesOf.
// Both callers drop grants after project rows and tokens, in the same order as project.Repo.Delete.
func (r *Repo) removeOrgMembership(ctx context.Context, orgID, sub string, check MemberCheck) (*Member, error) {
	m, err := r.FindMember(ctx, orgID, sub)
	if err != nil || m == nil {
		return nil, err
	}
	if check != nil {
		if err := check(ctx, m); err != nil {
			return nil, err
		}
	}
	if err := r.keepsAnOwner(ctx, orgID, m); err != nil {
		return nil, err
	}
	if _, err := r.members.DeleteOne(ctx, pgdoc.M{"organizationId": orgID, "sub": sub}); err != nil {
		return nil, err
	}
	return m, r.dropInvitesOf(ctx, orgID, sub)
}

// OnlyOwnerOf returns an organization sub is the only owner of, nil when there is none: LeaveAll refuses such a sub
// (ErrLastOwner). It reads under no lock, so a caller that must not start what LeaveAll would refuse asks it first,
// and LeaveAll checks again.
func (r *Repo) OnlyOwnerOf(ctx context.Context, sub string) (*Organization, error) {
	ms, err := r.MembersForSub(ctx, sub)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		err := r.keepsAnOwner(ctx, ms[i].OrganizationID, &ms[i])
		if err == ErrLastOwner {
			o, err := r.FindByID(ctx, ms[i].OrganizationID)
			if o == nil && err == nil {
				o = &Organization{ID: ms[i].OrganizationID}
			}
			return o, err
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// EndCredentials lets user deletion run project.EndPersonCredentials between project and grant cleanup.
type EndCredentials func(context.Context, *pgdoc.DB, string) (int64, error)

// LeaveAll removes sub from every organization and project in one transaction. An organization's only owner stays.
func (r *Repo) LeaveAll(ctx context.Context, sub string, endCredentials EndCredentials) error {
	return r.leaveAll(ctx, sub, false, endCredentials)
}

// LeaveAllUnlessProjectOwner is the operator console's stricter delete: the cleanup itself must not remove an OWNER.
func (r *Repo) LeaveAllUnlessProjectOwner(ctx context.Context, sub string, endCredentials EndCredentials) error {
	return r.leaveAll(ctx, sub, true, endCredentials)
}

func (r *Repo) leaveAll(ctx context.Context, sub string, keepProjectOwners bool, endCredentials EndCredentials) error {
	if sub == "" {
		return nil
	}
	if err := r.ensureTables(ctx); err != nil {
		return err
	}
	return r.members.DB().WithTx(ctx, func(ctx context.Context) error {
		ids, err := r.OrgIDsForSub(ctx, sub)
		if err != nil {
			return err
		}
		slices.Sort(ids) // member locks in one order, so two concurrent calls cannot deadlock
		for _, id := range ids {
			// Drop all project memberships together below, while the organization locks are still held.
			if err := r.memberTx(ctx, id, func(ctx context.Context) error {
				_, err := r.removeOrgMembership(ctx, id, sub, nil)
				return err
			}); err != nil {
				return err
			}
		}
		if err := r.dropProjectInvitesOf(ctx, sub, ids...); err != nil {
			return err
		}
		if err := removeUserProjectMemberships(ctx, r.projects, sub, keepProjectOwners); err != nil {
			return err
		}
		// A person can have a token and a grant without holding a project membership.
		if _, err := endCredentials(ctx, r.members.DB(), sub); err != nil {
			return err
		}
		for _, id := range ids {
			if err := r.access.DropMember(ctx, id, sub); err != nil {
				return err
			}
		}
		return nil
	})
}

type projectMembershipStore interface {
	Exists(context.Context, pgdoc.M) (bool, error)
	PullFromArray(context.Context, pgdoc.M, string, pgdoc.M) (int64, error)
}

func holdingMembership(match pgdoc.M) pgdoc.M {
	return pgdoc.M{"memberships": pgdoc.M{"$contains": match}}
}

// OwnsAnyProject checks for the subject and OWNER on the same membership, not the project's historical creator.
func (r *Repo) OwnsAnyProject(ctx context.Context, sub string) (bool, error) {
	return ownsAnyProject(ctx, r.projects, sub)
}

func ownsAnyProject(ctx context.Context, projects projectMembershipStore, sub string) (bool, error) {
	if sub == "" {
		return false, nil
	}
	return projects.Exists(ctx, holdingMembership(pgdoc.M{"sub": sub, "role": "OWNER"}))
}

func removeUserProjectMemberships(ctx context.Context, projects projectMembershipStore, sub string, keepOwners bool) error {
	member := pgdoc.M{"sub": sub}
	match := member
	if keepOwners {
		// Match the role in the write itself: a MEMBER promoted since the provider call stays in the project.
		match = pgdoc.M{"sub": sub, "role": "MEMBER"}
	}
	if _, err := projects.PullFromArray(ctx, holdingMembership(match), "memberships", match); err != nil {
		return err
	}
	if keepOwners {
		// Roll back every membership removal if there's an OWNER (or an unrecognized role) left.
		if remains, err := projects.Exists(ctx, holdingMembership(member)); err != nil {
			return err
		} else if remains {
			return ErrProjectOwner
		}
	}
	return nil
}
