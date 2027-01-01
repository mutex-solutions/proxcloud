package org

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type Handler struct {
	svc            *Service
	policy         *Policy
	repo           *Repo
	users          *user.Repo
	audit          *audit.Service
	projectMembers ProjectMemberAdder // nil-safe; set post-construction (avoids the org→project cycle)
	onMemberRemove func(ctx context.Context, orgID, sub string)
	notifier       Notifier // invitation mail; nil sends none (SetInviteMail)
	uiBaseURL      string
	tokens         *httpx.Limiter // invitation token lookups per account
	sends          *InviteLimiter
}

// ProjectMemberAdder propagates a new organization member onto the org's projects.
// Implemented by project.Service, injected via a
// setter (org must not import project — import cycle).
type ProjectMemberAdder interface {
	AddMemberToOrgProjects(ctx context.Context, orgID, userSub string, projectIDs []string) error
}

func NewHandler(svc *Service, policy *Policy, repo *Repo, users *user.Repo, a *audit.Service) *Handler {
	return &Handler{svc: svc, policy: policy, repo: repo, users: users, audit: a, tokens: httpx.NewLimiter(InviteLookupsPerMinute), sends: NewInviteLimiter()}
}

// SetProjectMemberAdder wires the project-membership propagation (called from main.go after the
// project service is constructed).
func (h *Handler) SetProjectMemberAdder(p ProjectMemberAdder) { h.projectMembers = p }

// SetMemberRemovedHook is called after a member leaves an organization (SSO revokes API tokens there).
func (h *Handler) SetMemberRemovedHook(f func(ctx context.Context, orgID, sub string)) {
	h.onMemberRemove = f
}

// Routes registers the organization endpoints under the /api/v1 group.
// The static /self-service segment precedes the /{id} param route (chi matches static first).
func (h *Handler) Routes(r chi.Router) {
	r.Get("/organizations", h.list)
	r.Get("/organizations/self-service", h.selfService)
	r.Post("/organizations", h.create)
	r.Get("/organizations/{id}", h.get)
	r.Put("/organizations/{id}", h.update)
	r.Delete("/organizations/{id}", h.delete)
	r.Post("/organizations/{id}/member", h.addMember)
	r.Delete("/organizations/{id}/member/{sub}", h.removeMember)
	r.Put("/organizations/{id}/member/{sub}/role", h.updateMemberRole)
	r.Get("/organizations/{id}/members", h.getMembers)
	r.Get("/organizations/{id}/invites", h.listInvites)
	r.Delete("/organizations/{id}/invites/{inviteId}", h.revokeInvite)
	r.Get("/organization-invites/mine", h.myInvites)
	r.Get("/organization-invites/{token}", h.getInvite)
	r.Post("/organization-invites/accept/{token}", h.acceptInvite)
	r.Post("/organization-invites/decline/{token}", h.declineInvite)
}

// fail writes a typed *HTTPError envelope, else a 500.
func (h *Handler) fail(w http.ResponseWriter, err error) {
	httpx.WriteError(w, err)
}

// principal loads the initialized User (400 if not).
func (h *Handler) principal(w http.ResponseWriter, r *http.Request) (*user.User, bool) {
	u, err := h.users.RequireCurrent(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		h.fail(w, err)
		return nil, false
	}
	return u, true
}

// selfService reports whether the caller may self-create an organization under the
// platform org-provisioning quota — the client onboarding gates its create form on this
// (limit 0 + enabled = operator-only mode, the form hides and shows a contact note).
func (h *Handler) selfService(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	can, err := h.svc.CanCreateOrganization(r.Context(), u.Sub)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{"canCreateOrganization": can})
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	orgs, err := h.svc.GetOrganizationsForUser(r.Context(), u.Sub)
	if err != nil {
		h.fail(w, err)
		return
	}
	dtos := make([]OrganizationDto, 0, len(orgs))
	for i := range orgs {
		dto, err := h.toDto(r.Context(), &orgs[i], u.Sub)
		if err != nil {
			h.fail(w, err)
			return
		}
		dtos = append(dtos, dto)
	}
	httpx.List(w, r, dtos)
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !httpx.Decode(w, r, &req) {
		return
	}
	o, err := h.svc.CreateOrganization(r.Context(), u, req.Name, req.Description)
	if err != nil {
		h.fail(w, err)
		return
	}
	ev := audit.ClientUserEvent(u.Sub, u.FullName())
	ev.EventContext = audit.ContextOrganization
	ev.Action = audit.ActionCreate
	ev.ResourceType = audit.ResourceOrganization
	ev.ResourceID = o.ID
	ev.ResourceDisplayName = o.Name
	ev.OrganizationID = o.ID
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
	dto, _ := h.toDto(r.Context(), o, u.Sub) // done: no error after a write
	httpx.OK(w, dto)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	o, err := h.svc.GetOrganizationForUser(r.Context(), chi.URLParam(r, "id"), u.Sub)
	if err != nil {
		h.fail(w, err)
		return
	}
	dto, err := h.toDto(r.Context(), o, u.Sub)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, dto)
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.svc.GetOrganizationForUser(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationUpdate); err != nil {
		h.fail(w, err)
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !httpx.DecodeOptional(w, r, &req) {
		return
	}
	o, err := h.svc.UpdateOrganization(r.Context(), id, u.Sub, req.Name, req.Description)
	if err != nil {
		h.fail(w, err)
		return
	}
	ev := audit.ClientUserEvent(u.Sub, u.FullName())
	ev.EventContext = audit.ContextOrganization
	ev.Action = audit.ActionUpdate
	ev.ResourceType = audit.ResourceOrganization
	ev.ResourceID = o.ID
	ev.ResourceDisplayName = o.Name
	ev.OrganizationID = o.ID
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
	dto, _ := h.toDto(r.Context(), o, u.Sub) // done: no error after a write
	httpx.OK(w, dto)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	o, err := h.svc.GetOrganizationForUser(r.Context(), id, u.Sub)
	if err != nil {
		h.fail(w, err)
		return
	}
	if err := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationDelete); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.svc.DeleteOrganization(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return
	}
	ev := audit.ClientUserEvent(u.Sub, u.FullName())
	ev.EventContext = audit.ContextOrganization
	ev.Action = audit.ActionDelete
	ev.ResourceType = audit.ResourceOrganization
	ev.ResourceID = id
	ev.ResourceDisplayName = o.Name
	ev.OrganizationID = id
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
	httpx.OK(w, "Successful operation")
}

// addMember invites a person to the organization (invite.go): nobody becomes a member here.
func (h *Handler) addMember(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.svc.GetOrganizationForUser(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationManageMembers); err != nil {
		h.fail(w, err)
		return
	}
	var req struct {
		Email      string   `json:"email"`
		Role       string   `json:"role"`
		ProjectIDs []string `json:"projectIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("invalid request body"))
		return
	}
	h.invite(w, r, u, id, user.NormalEmail(req.Email), req.Role, req.ProjectIDs)
}

// memberAudit emits an ORGANIZATION member-management event.
func (h *Handler) memberAudit(u *user.User, o *Organization, orgID, action string, metadata map[string]any) {
	ev := audit.ClientUserEvent(u.Sub, u.FullName())
	ev.EventContext = audit.ContextOrganization
	ev.Action = action
	ev.ResourceType = audit.ResourceOrganization
	ev.ResourceID = orgID
	if o != nil {
		ev.ResourceDisplayName = o.Name
	}
	ev.OrganizationID = orgID
	ev.ResourceMetadata = metadata
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

// roleRequiresManagement covers custom as well as built-in privileged roles. A custom role may
// carry arbitrary permissions now, or acquire them later; MEMBER and Basic are ordinary invite roles.
func roleRequiresManagement(role string) bool {
	return role != rbac.RoleMember && role != rbac.RoleBasic
}

// MemberSnapshotIn keeps another organization's guest identity out of this organization's audit log.
func MemberSnapshotIn(orgID, sub string, m *user.User, extra ...string) map[string]any {
	if m != nil && m.Guest != nil && m.Guest.OrganizationID != orgID {
		profile := *m
		profile.Guest = nil
		m = &profile
	}
	return MemberSnapshot(sub, m, extra...)
}

// MemberSnapshot records a member in their own organization's audit log. Use MemberSnapshotIn
// when the account may be a guest of another organization.
func MemberSnapshot(sub string, m *user.User, extra ...string) map[string]any {
	md := map[string]any{"member.sub": sub}
	if m != nil {
		md["member.id"] = m.ID
		md["member.firstName"] = m.FirstName
		md["member.lastName"] = m.LastName
		md["member.email"] = m.Email
		if g := m.Guest; g != nil {
			md["member.guestTenantId"] = g.TenantID
			md["member.guestObjectId"] = g.ObjectID
			md["member.guestHomeTenantId"] = g.HomeTenantID
		}
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] != "" {
			md[extra[i]] = extra[i+1]
		}
	}
	return md
}

func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.svc.GetOrganizationForUser(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return
	}
	sub := chi.URLParam(r, "sub")
	if sub != u.Sub {
		if err := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationManageMembers); err != nil {
			h.fail(w, err)
			return
		}
	}
	// The membership and the member's project memberships in this organization go in one
	// transaction; the check runs on the membership as it stands under the member lock. An OWNER is
	// removed by an OWNER only, the last owner by nobody. Check the role being revoked under that lock.
	removed, err := h.repo.RemoveMemberChecked(r.Context(), id, sub, func(ctx context.Context, target *Member) error {
		if sub == u.Sub {
			if target.Role() == rbac.RoleBasic { // Basic can leave, but cannot remove anyone else.
				return nil
			}
			if err := h.policy.RequirePermission(ctx, u.Sub, id, rbac.OrganizationManageMembers); err != nil {
				return err
			}
		}
		return h.policy.requireRoleChange(ctx, u.Sub, id, target.Role(), true)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	if removed != nil && h.onMemberRemove != nil {
		h.onMemberRemove(r.Context(), id, sub)
	}
	o, _ := h.svc.GetOrganization(r.Context(), id)
	// Only a member is looked up: of anybody else the organization's log holds the id that the caller sent.
	var member *user.User
	oldRole := ""
	if removed != nil {
		member, _ = h.users.FindBySub(r.Context(), sub)
		oldRole = removed.Role()
	}
	h.memberAudit(u, o, id, audit.ActionRemoveMember, MemberSnapshotIn(id, sub, member, "oldRole", oldRole))
	dto, _ := h.toDto(r.Context(), o, u.Sub) // done: no error after a write
	httpx.OK(w, dto)
}

func (h *Handler) updateMemberRole(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.svc.GetOrganizationForUser(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return
	}
	rolesErr := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationManageRoles)
	if httpx.IsAccessUnchecked(rolesErr) {
		h.fail(w, rolesErr)
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("invalid request body"))
		return
	}
	if rolesErr != nil {
		// Member managers may change between MEMBER and Basic, but may not demote a privileged role.
		if roleRequiresManagement(req.Role) {
			h.fail(w, rolesErr)
			return
		}
		if err := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationManageMembers); err != nil {
			if httpx.IsAccessUnchecked(err) {
				rolesErr = err
			}
			h.fail(w, rolesErr)
			return
		}
	}
	if err := h.repo.RequireKnownRole(r.Context(), id, req.Role); err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	sub := chi.URLParam(r, "sub")
	// Both ends of the change are checked: the role given, and the role the member holds now. So an
	// ADMIN can neither make anyone OWNER nor demote one, and the last owner stays an owner. A
	// change that takes permissions away also resets the member's project OWNER memberships
	// (Repo.ChangeMemberRole).
	was, err := h.repo.ChangeMemberRole(r.Context(), id, sub, req.Role, func(ctx context.Context, target *Member) error {
		if rolesErr != nil {
			old := target.Role()
			if roleRequiresManagement(old) || old != rbac.RoleBasic && req.Role != rbac.RoleBasic {
				return rolesErr
			}
			return h.policy.RequirePermission(ctx, u.Sub, id, rbac.OrganizationManageMembers)
		}
		if err := h.policy.RequirePermission(ctx, u.Sub, id, rbac.OrganizationManageRoles); err != nil {
			return err
		}
		if err := h.policy.RequireRoleWithinOwn(ctx, u.Sub, id, req.Role); err != nil {
			return err
		}
		return h.policy.requireRoleChange(ctx, u.Sub, id, target.Role(), true)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	if was == nil {
		h.fail(w, httpx.NotFound("User is not a member of this organization"))
		return
	}
	o, _ := h.svc.GetOrganization(r.Context(), id)
	member, _ := h.users.FindBySub(r.Context(), sub)
	h.memberAudit(u, o, id, audit.ActionChangeRole, MemberSnapshotIn(id, sub, member, "oldRole", was.Role(), "newRole", req.Role))
	dto, _ := h.toDto(r.Context(), o, u.Sub) // done: no error after a write
	httpx.OK(w, dto)
}

func (h *Handler) getMembers(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.svc.GetOrganizationForUser(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.policy.RequirePermission(r.Context(), u.Sub, id, rbac.OrganizationRead); err != nil {
		h.fail(w, err)
		return
	}
	members, err := h.repo.Members(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	dtos := make([]MemberDto, 0, len(members))
	for _, m := range members {
		d := MemberDto{Sub: m.Sub, Role: m.Role(), Joined: m.Joined}
		if mu, _ := h.users.FindBySub(r.Context(), m.Sub); mu != nil {
			d.FirstName, d.LastName, d.Email = mu.FirstName, mu.LastName, mu.Email
			if g := mu.Guest; g != nil && g.OrganizationID == id {
				d.Guest = &MemberGuest{HomeTenantID: g.HomeTenantID}
			}
		}
		dtos = append(dtos, d)
	}
	httpx.List(w, r, dtos)
}
