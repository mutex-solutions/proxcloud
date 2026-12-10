package org

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// invite.go: joining an organization takes the person's consent. POST /organizations/{id}/member
// stores an invitation bound to an email address, never a membership, and answers the same whether
// or not an account has that address, so the route tells nobody which addresses are registered.
// The person joins when an account whose address the identity provider has verified as the invited
// one accepts it before it expires. The operator console's add (admin.organizationAddMember) still
// adds directly.

// inviteTTL is how long an organization invitation can be accepted.
const inviteTTL = 7 * 24 * time.Hour

// Invite is a document in the `organizationInvite` collection.
type Invite struct {
	ID             string    `json:"id,omitempty"`
	OrganizationID string    `json:"organizationId"`
	Email          string    `json:"email"`
	Role           string    `json:"role"`
	ProjectIDs     []string  `json:"projectIds"` // nil: every project of the organization
	Token          string    `json:"token"`
	InvitedBy      string    `json:"invitedBy"`
	ExpiresAt      time.Time `json:"expiresAt"`
}

// Notifier sends a templated mail (mail.Service satisfies it).
type Notifier interface {
	SendTemplate(ctx context.Context, key string, to []string, vars map[string]any) error
}

// SetInviteMail wires the invitation mail and the console address its link points at.
func (h *Handler) SetInviteMail(n Notifier, uiBaseURL string) { h.notifier, h.uiBaseURL = n, uiBaseURL }

func inviteEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// callerEmail is the address the caller's invitations are matched on: blank, which matches
// nothing, until the identity provider has verified it.
func callerEmail(u *user.User) string {
	if !u.EmailVerified() {
		return ""
	}
	return inviteEmail(u.Email)
}

func pendingInvites(f pgdoc.M) pgdoc.M {
	f["expiresAt"] = pgdoc.M{"$gt": time.Now().UTC()}
	return f
}

// saveInvite stores inv in place of the organization's earlier invitations of the same address and
// drops the lapsed ones.
func (r *Repo) saveInvite(ctx context.Context, inv *Invite) error {
	if _, err := r.invites.DeleteMany(ctx, pgdoc.M{"$or": []pgdoc.M{
		{"expiresAt": pgdoc.M{"$lte": time.Now().UTC()}},
		{"organizationId": inv.OrganizationID, "email": inv.Email},
	}}); err != nil {
		return err
	}
	id, err := r.invites.InsertOne(ctx, inv)
	inv.ID = id
	return err
}

func (r *Repo) findInvite(ctx context.Context, email, token string) (*Invite, error) {
	if email == "" || token == "" {
		return nil, nil
	}
	var inv Invite
	found, err := r.invites.FindOne(ctx, pendingInvites(pgdoc.M{"email": email, "token": token}), &inv)
	if err != nil || !found {
		return nil, err
	}
	return &inv, nil
}

func (r *Repo) invitesFor(ctx context.Context, email string) ([]Invite, error) {
	out := []Invite{}
	if email == "" {
		return out, nil
	}
	err := r.invites.Find(ctx, pendingInvites(pgdoc.M{"email": email}), &out)
	return out, err
}

func (r *Repo) deleteInvites(ctx context.Context, orgID, email string) error {
	_, err := r.invites.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "email": email})
	return err
}

// ProjectIDsInOrg keeps the ids that are projects of the organization now. nil stays nil: every
// project.
func (r *Repo) ProjectIDsInOrg(ctx context.Context, orgID string, ids []string) ([]string, error) {
	if ids == nil {
		return nil, nil
	}
	var ps []struct {
		ID string `json:"id"`
	}
	if err := r.projects.Find(ctx, pgdoc.M{"organizationId": orgID, "_id": pgdoc.M{"$in": ids}}, &ps); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.ID)
	}
	return out, nil
}

// mayGrant is what giving role in the organization takes: organization:manage_members, and for any
// role but MEMBER organization:manage_roles and a role within the caller's own. It is checked when
// an invitation is made, and again for its sender when it is accepted.
func (h *Handler) mayGrant(ctx context.Context, sub, orgID, role string) error {
	if err := h.policy.RequirePermission(ctx, sub, orgID, rbac.OrganizationManageMembers); err != nil {
		return err
	}
	// Adding an ordinary MEMBER is membership management. Assigning any other role is role
	// management, including custom roles whose permissions can change after assignment.
	if roleRequiresManagement(role) {
		if err := h.policy.RequirePermission(ctx, sub, orgID, rbac.OrganizationManageRoles); err != nil {
			return err
		}
	}
	if err := h.requireKnownRole(ctx, orgID, role); err != nil {
		return err
	}
	// organization:manage_roles is not enough for every role: OWNER is granted by an OWNER only,
	// and no role is granted that holds more than the caller's own (Policy.RequireRoleWithinOwn).
	return h.policy.RequireRoleWithinOwn(ctx, sub, orgID, role)
}

func (h *Handler) inviteURL(inv *Invite) string {
	return h.uiBaseURL + "/join-organization?invite-token=" + inv.Token
}

// mailDelivers reports whether an invitation mail leaves the site at all.
func (h *Handler) mailDelivers(ctx context.Context) bool {
	c, ok := h.notifier.(interface{ Configured(context.Context) bool })
	return ok && c.Configured(ctx)
}

// sendInvite mails the invitation, best effort: the answer carries the link either way.
func (h *Handler) sendInvite(ctx context.Context, o *Organization, inv *Invite) {
	if h.notifier == nil {
		return
	}
	name := ""
	if o != nil {
		name = o.Name
	}
	_ = h.notifier.SendTemplate(ctx, "send_invite_to_organization", []string{inv.Email}, map[string]any{
		"organizationName":      name,
		"organizationInviteUrl": h.inviteURL(inv),
		"email":                 inv.Email,
		"expiryDays":            int(inviteTTL / (24 * time.Hour)),
	})
}

// invite is POST /organizations/{id}/member {email, role, projectIds}: 202 with the invitation. What
// the answer holds comes from the request and the clock only, so it is the same for a registered
// address and an unknown one.
func (h *Handler) invite(w http.ResponseWriter, r *http.Request, u *user.User, orgID, email, role string, projectIDs []string) {
	ctx := r.Context()
	if err := h.mayGrant(ctx, u.Sub, orgID, role); err != nil {
		h.fail(w, err)
		return
	}
	if email == "" {
		h.fail(w, httpx.BadRequest("email is required"))
		return
	}
	if projectIDs != nil {
		kept, err := h.repo.ProjectIDsInOrg(ctx, orgID, projectIDs)
		if err != nil {
			h.fail(w, err)
			return
		}
		have := map[string]bool{}
		for _, id := range kept {
			have[id] = true
		}
		for _, id := range projectIDs {
			if !have[id] {
				h.fail(w, httpx.BadRequest("Project IDs do not belong to this organization: "+id))
				return
			}
		}
	}
	inv := &Invite{OrganizationID: orgID, Email: email, Role: role, ProjectIDs: projectIDs, Token: uuid.NewString(),
		InvitedBy: u.Sub, ExpiresAt: time.Now().UTC().Add(inviteTTL)}
	if err := h.repo.saveInvite(ctx, inv); err != nil {
		h.fail(w, err)
		return
	}
	o, _ := h.svc.GetOrganization(ctx, orgID)
	h.sendInvite(ctx, o, inv)
	h.memberAudit(u, o, orgID, audit.ActionInvite, map[string]any{"invitedEmail": email, "role": role})
	view := map[string]any{"id": inv.ID, "email": inv.Email, "role": inv.Role, "expiresAt": inv.ExpiresAt,
		"mailConfigured": h.mailDelivers(ctx), "inviteUrl": h.inviteURL(inv)}
	httpx.Raw(w, http.StatusAccepted, httpx.Response[map[string]any]{Data: &view})
}

// inviteManager is the organization of the list route when the caller holds
// organization:manage_members there. Otherwise it writes the refusal: 400 for an organization the
// caller is not in, as the other organization routes answer, else 403.
func (h *Handler) inviteManager(w http.ResponseWriter, r *http.Request, u *user.User) (string, bool) {
	orgID := chi.URLParam(r, "id")
	if _, err := h.svc.GetOrganizationForUser(r.Context(), orgID, u.Sub); err != nil {
		h.fail(w, err)
		return "", false
	}
	if err := h.policy.RequirePermission(r.Context(), u.Sub, orgID, rbac.OrganizationManageMembers); err != nil {
		h.fail(w, err)
		return "", false
	}
	return orgID, true
}

// listInvites is GET /organizations/{id}/invites: the organization's pending invitations, each with
// its link, since a mail that was sent has not always arrived. projectIds null: every project.
func (h *Handler) listInvites(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	orgID, ok := h.inviteManager(w, r, u)
	if !ok {
		return
	}
	invs := []Invite{}
	if err := h.repo.invites.Find(r.Context(), pendingInvites(pgdoc.M{"organizationId": orgID}), &invs,
		pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
		h.fail(w, err)
		return
	}
	mail := h.mailDelivers(r.Context())
	out := make([]map[string]any, 0, len(invs))
	for i := range invs {
		inv := &invs[i]
		out = append(out, map[string]any{"id": inv.ID, "email": inv.Email, "role": inv.Role, "projectIds": inv.ProjectIDs,
			"invitedBy": inv.InvitedBy, "expiresAt": inv.ExpiresAt, "mailConfigured": mail, "inviteUrl": h.inviteURL(inv)})
	}
	w.Header().Set("Cache-Control", "no-store") // each inviteUrl is a bearer link
	httpx.List(w, out)
}

// inviteeView is an invitation as the invitee sees it.
func (h *Handler) inviteeView(ctx context.Context, inv *Invite) map[string]any {
	out := map[string]any{"token": inv.Token, "organizationId": inv.OrganizationID, "email": inv.Email,
		"role": inv.Role, "expiresAt": inv.ExpiresAt}
	if o, _ := h.svc.GetOrganization(ctx, inv.OrganizationID); o != nil {
		out["organizationName"] = o.Name
	}
	return out
}

// myInvites is GET /organization-invites/mine: the pending invitations of the caller's verified
// address, so an invitee who signs in without the link still finds them.
func (h *Handler) myInvites(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	invs, err := h.repo.invitesFor(r.Context(), callerEmail(u))
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]map[string]any, 0, len(invs))
	for i := range invs {
		out = append(out, h.inviteeView(r.Context(), &invs[i]))
	}
	httpx.List(w, out)
}

// getInvite is GET /organization-invites/{token}: the caller's invitation, {} when there is none.
func (h *Handler) getInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	inv, err := h.repo.findInvite(r.Context(), callerEmail(u), chi.URLParam(r, "token"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if inv == nil {
		httpx.Empty(w)
		return
	}
	httpx.OK(w, h.inviteeView(r.Context(), inv))
}

// acceptInvite is POST /organization-invites/accept/{token}: the caller joins with the invited role
// and, as asked, the organization's projects. Someone who is already a member keeps their role.
func (h *Handler) acceptInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !u.EmailVerified() {
		h.fail(w, httpx.Forbidden("Verify your email address before accepting an organization invite"))
		return
	}
	inv, err := h.repo.findInvite(ctx, callerEmail(u), chi.URLParam(r, "token"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if inv == nil {
		h.fail(w, httpx.NotFound("Organization invite not found"))
		return
	}
	orgID := inv.OrganizationID
	// An invitation does not outlive its sender's right to give the role.
	if err := h.mayGrant(ctx, inv.InvitedBy, orgID, inv.Role); err != nil {
		var he *httpx.HTTPError
		if errors.As(err, &he) {
			err = httpx.Forbidden("Whoever sent this invitation can no longer give this role. Ask for a new invitation.")
		}
		h.fail(w, err)
		return
	}
	m, err := h.repo.FindMember(ctx, orgID, u.Sub)
	if err != nil {
		h.fail(w, err)
		return
	}
	if m == nil {
		if _, err := h.repo.AddMember(ctx, orgID, u.Sub, inv.Role); err != nil {
			h.fail(w, err)
			return
		}
		if h.projectMembers != nil {
			// A project asked for and deleted since is left out, not an error the invitee cannot fix.
			ids, err := h.repo.ProjectIDsInOrg(ctx, orgID, inv.ProjectIDs)
			if err == nil {
				err = h.projectMembers.AddMemberToOrgProjects(ctx, orgID, u.Sub, ids)
			}
			if err != nil {
				h.fail(w, err)
				return
			}
		}
	}
	if err := h.repo.deleteInvites(ctx, orgID, inv.Email); err != nil {
		h.fail(w, err)
		return
	}
	o, _ := h.svc.GetOrganization(ctx, orgID)
	h.memberAudit(u, o, orgID, audit.ActionAcceptInvite, memberSnapshot(u, "role", inv.Role))
	httpx.Accepted(w)
}

// declineInvite is POST /organization-invites/decline/{token}: the invitation is deleted. 202 also
// when there is none.
func (h *Handler) declineInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	inv, err := h.repo.findInvite(r.Context(), callerEmail(u), chi.URLParam(r, "token"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if inv != nil {
		if err := h.repo.deleteInvites(r.Context(), inv.OrganizationID, inv.Email); err != nil {
			h.fail(w, err)
			return
		}
	}
	httpx.Accepted(w)
}
