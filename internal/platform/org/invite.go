package org

import (
	"context"
	"fmt"
	"net/http"
	"slices"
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
// one (user.MayTakeInvitation) accepts it before it expires. The operator console's add
// (admin.organizationAddMember) still adds directly.

// errNoInvite answers for an invitation that was revoked, used up, has expired or never was.
var errNoInvite = httpx.NotFound("Organization invite not found")

// inviteTTL is how long an organization invitation can be accepted.
const inviteTTL = 7 * 24 * time.Hour

// Invite is a document in the `organizationInvite` collection.
type Invite struct {
	ID             string    `json:"id,omitempty"`
	OrganizationID string    `json:"organizationId"`
	Email          string    `json:"email"`
	Role           string    `json:"role"`
	ProjectIDs     []string  `json:"projectIds"` // nil: every project the sender sees at accept (Policy.VisibleProjectIDs)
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

// InviteLookupsPerMinute bounds an account's lookups of invitations by token (get, accept and
// decline), here and for project invitations.
const InviteLookupsPerMinute = 30

// InvitesPerMinute bounds the invitations of one kind that an account sends, and InvitesPerAddress those it sends to one
// address in an hour.
const (
	InvitesPerMinute  = 20
	InvitesPerAddress = 10
)

// InviteLimiter bounds the invitations, and with them the mail, that one account sends. The project invitations have one
// of their own. Like every httpx.Limiter it counts per API replica.
type InviteLimiter struct{ sender, address *httpx.Limiter }

func NewInviteLimiter() *InviteLimiter {
	return &InviteLimiter{sender: httpx.NewLimiter(InvitesPerMinute), address: httpx.NewLimiterPer(InvitesPerAddress, time.Hour)}
}

// Allow counts one invitation of email by sub and answers 429 past a limit. An address that no account can have is a 400
// and not counted: the limiter keeps each address in memory.
func (l *InviteLimiter) Allow(sub, email string) error {
	if len(email) > user.MaxAddress {
		return httpx.BadRequest(fmt.Sprintf("email is longer than %d bytes", user.MaxAddress))
	}
	if !l.sender.Allow(sub) {
		return httpx.NewError(http.StatusTooManyRequests, http.StatusTooManyRequests, "You sent many invitations in a short time. Try again in a minute.")
	}
	if !l.address.Allow(sub + " " + email) {
		return httpx.NewError(http.StatusTooManyRequests, http.StatusTooManyRequests,
			"You invited this address many times within an hour. Copy the link of its pending invitation, or try again later.")
	}
	return nil
}

func pendingInvites(f pgdoc.M) pgdoc.M {
	f["expiresAt"] = pgdoc.M{"$gt": time.Now().UTC()}
	return f
}

// saveInvite stores inv in place of the organization's earlier invitations of the same address and
// drops the lapsed ones. mayRevoke decides about each pending one that it replaces.
func (r *Repo) saveInvite(ctx context.Context, inv *Invite, mayRevoke func(ctx context.Context, old *Invite) error) error {
	return r.InOrganization(ctx, inv.OrganizationID, func(ctx context.Context) error {
		var old []Invite
		if err := r.invites.Find(ctx, pendingInvites(pgdoc.M{"organizationId": inv.OrganizationID, "email": inv.Email}), &old); err != nil {
			return err
		}
		for i := range old {
			if err := mayRevoke(ctx, &old[i]); err != nil {
				return err
			}
		}
		if _, err := r.invites.DeleteMany(ctx, pgdoc.M{"$or": []pgdoc.M{
			{"expiresAt": pgdoc.M{"$lte": time.Now().UTC()}},
			{"organizationId": inv.OrganizationID, "email": inv.Email},
		}}); err != nil {
			return err
		}
		id, err := r.invites.InsertOne(ctx, inv)
		inv.ID = id
		return err
	})
}

// HasPendingInvite checks the organization's unexpired invitations, not project invitations.
func (r *Repo) HasPendingInvite(ctx context.Context, orgID, email string) (bool, error) {
	if email = user.NormalEmail(email); email == "" || orgID == "" {
		return false, nil
	}
	return r.invites.Exists(ctx, pendingInvites(pgdoc.M{"organizationId": orgID, "email": email}))
}

// PendingInvite returns the unexpired invitation for token, or nil.
func (r *Repo) PendingInvite(ctx context.Context, token string) (*Invite, error) {
	if token == "" {
		return nil, nil
	}
	var inv Invite
	found, err := r.invites.FindOne(ctx, pendingInvites(pgdoc.M{"token": token}), &inv)
	if err != nil || !found {
		return nil, err
	}
	return &inv, nil
}

// invitation is the pending invitation of the request's token when u may take it: nil when there is
// none. Otherwise it writes the refusal and answers false: too many lookups, an address u has not
// proven, or another address (masked).
func (h *Handler) invitation(w http.ResponseWriter, r *http.Request, u *user.User) (*Invite, bool) {
	if !h.tokens.Allow(u.Sub) {
		h.fail(w, httpx.NewError(http.StatusTooManyRequests, http.StatusTooManyRequests, "Too many requests"))
		return nil, false
	}
	inv, err := h.repo.PendingInvite(r.Context(), chi.URLParam(r, "token"))
	if err == nil && inv != nil {
		err = u.MayTakeInvitation(inv.Email, inv.OrganizationID)
	}
	if err != nil {
		h.fail(w, err)
		return nil, false
	}
	return inv, true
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

// dropInvitesOf deletes the organization's invitations that sub may take: they are for somebody who is not a member
// yet, and must not bring back one who was removed.
func (r *Repo) dropInvitesOf(ctx context.Context, orgID, sub string) error {
	email, err := r.invitationEmail(ctx, orgID, sub)
	if err != nil || email == "" {
		return err
	}
	return r.deleteInvites(ctx, orgID, email)
}

// invitationEmail is the address whose invitations of the organization sub may take, "" for none.
func (r *Repo) invitationEmail(ctx context.Context, orgID, sub string) (string, error) {
	var u user.User
	if found, err := r.users.FindOne(ctx, pgdoc.M{"sub": sub}, &u); err != nil || !found || u.MayTakeInvitation(u.InvitationEmail(), orgID) != nil {
		return "", err
	}
	return u.InvitationEmail(), nil
}

// ProjectInviteCleanup deletes the invitations of an address to these projects in the caller's transaction
// (projectinvite.Repo.DeleteOfPerson; that package imports this one).
type ProjectInviteCleanup func(ctx context.Context, email string, projectIDs []string) error

// SetProjectInviteCleanup wires what a removal from an organization does with the person's project invitations. Every Repo
// that removes members needs it.
func (r *Repo) SetProjectInviteCleanup(f ProjectInviteCleanup) { r.projectInvites = f }

// dropProjectInvitesOf deletes the pending invitations to projects of these organizations that sub may take: accepting one
// makes a person a member of the organization too. Not part of dropInvitesOf, which a join runs as well. The caller holds
// the member locks of all the organizations and has no project row locked: an accept takes the locks in this order.
func (r *Repo) dropProjectInvitesOf(ctx context.Context, sub string, orgIDs ...string) error {
	if r.projectInvites == nil {
		return nil
	}
	for _, orgID := range orgIDs {
		email, err := r.invitationEmail(ctx, orgID, sub)
		if err != nil {
			return err
		}
		if email == "" {
			continue
		}
		ids, err := r.projectIDs(ctx, pgdoc.M{"organizationId": orgID})
		if err != nil {
			return err
		}
		if err := r.projectInvites(ctx, email, ids); err != nil {
			return err
		}
	}
	return nil
}

// ProjectIDsInOrg keeps the ids that are projects of the organization now. nil stays nil: every
// project.
func (r *Repo) ProjectIDsInOrg(ctx context.Context, orgID string, ids []string) ([]string, error) {
	if ids == nil {
		return nil, nil
	}
	return r.projectIDs(ctx, pgdoc.M{"organizationId": orgID, "_id": pgdoc.M{"$in": ids}})
}

// projectIDs is the ids of the projects that match, never nil.
func (r *Repo) projectIDs(ctx context.Context, match pgdoc.M) ([]string, error) {
	var ps []struct {
		ID string `json:"id"`
	}
	if err := r.projects.Find(ctx, match, &ps); err != nil {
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
	// Adding a MEMBER or Basic member is membership management. Assigning any other role is role
	// management, including custom roles whose permissions can change after assignment.
	if roleRequiresManagement(role) {
		if err := h.policy.RequirePermission(ctx, sub, orgID, rbac.OrganizationManageRoles); err != nil {
			return err
		}
	}
	if err := h.repo.RequireKnownRole(ctx, orgID, role); err != nil {
		return httpx.AccessUnchecked(err)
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
// address and an unknown one. Replacing a pending invitation takes what revoking it takes (403), and InviteLimiter bounds
// how many one account sends (429).
func (h *Handler) invite(w http.ResponseWriter, r *http.Request, u *user.User, orgID, email, role string, projectIDs []string) {
	ctx := r.Context()
	if err := h.mayGrant(ctx, u.Sub, orgID, role); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.repo.RequireRoleEnabled(ctx, role); err != nil {
		h.fail(w, err)
		return
	}
	if email == "" {
		h.fail(w, httpx.BadRequest("email is required"))
		return
	}
	// The sender puts people only into projects they can see; another one answers as one that does not exist.
	seen, err := h.policy.VisibleProjectIDs(ctx, u.Sub, orgID, projectIDs)
	if err != nil {
		h.fail(w, err)
		return
	}
	for _, id := range projectIDs {
		if !slices.Contains(seen, id) {
			h.fail(w, httpx.BadRequest("Project IDs do not belong to this organization: "+id))
			return
		}
	}
	if projectIDs == nil {
		projectIDs = seen // what "every project" is for this sender today; nil for one who sees all
	}
	inv := &Invite{OrganizationID: orgID, Email: email, Role: role, ProjectIDs: projectIDs, Token: uuid.NewString(),
		InvitedBy: u.Sub, ExpiresAt: time.Now().UTC().Add(inviteTTL)}
	if err := h.sends.Allow(u.Sub, email); err != nil {
		h.fail(w, err)
		return
	}
	if err := h.repo.saveInvite(ctx, inv, func(ctx context.Context, old *Invite) error {
		return h.policy.requireRoleChange(ctx, u.Sub, orgID, old.Role, true)
	}); err != nil {
		h.fail(w, err)
		return
	}
	o, _ := h.svc.GetOrganization(ctx, orgID)
	h.sendInvite(ctx, o, inv)
	meta := map[string]any{"invitedEmail": email, "role": role}
	if len(projectIDs) > 0 {
		meta["projectIds"] = projectIDs
	}
	h.memberAudit(u, o, orgID, audit.ActionInvite, meta)
	view := map[string]any{"id": inv.ID, "email": inv.Email, "role": inv.Role, "expiresAt": inv.ExpiresAt,
		"mailConfigured": h.mailDelivers(ctx), "inviteUrl": h.inviteURL(inv)}
	httpx.Raw(w, http.StatusAccepted, httpx.Response[map[string]any]{Data: &view})
}

// inviteManager is the organization of the list and revoke routes when the caller holds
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
// its link, since a mail that was sent has not always arrived. projectIds null: every project that
// the sender can see when it is accepted.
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
	httpx.List(w, r, out)
}

// revokeInvite is DELETE /organizations/{id}/invites/{inviteId}: the invitation is deleted and its
// token admits nobody. Revoking takes what removing a member with its role takes
// (Policy.requireRoleChange): an invitation to OWNER is revoked by an OWNER only. An id that is
// not a pending invitation of this organization answers 404.
func (h *Handler) revokeInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	orgID, ok := h.inviteManager(w, r, u)
	if !ok {
		return
	}
	ctx := r.Context()
	var inv Invite
	// Under the lock that an accept takes: either the person has joined and there is nothing to revoke, or nobody joins.
	err := h.repo.InOrganization(ctx, orgID, func(ctx context.Context) error {
		found, err := h.repo.invites.FindOne(ctx, pendingInvites(pgdoc.M{"_id": chi.URLParam(r, "inviteId"), "organizationId": orgID}), &inv)
		if err != nil {
			return err
		}
		if !found {
			return errNoInvite
		}
		if err := h.policy.requireRoleChange(ctx, u.Sub, orgID, inv.Role, true); err != nil {
			return err
		}
		_, err = h.repo.invites.DeleteByID(ctx, inv.ID)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	o, _ := h.svc.GetOrganization(ctx, orgID)
	h.memberAudit(u, o, orgID, audit.ActionRevokeInvite, map[string]any{"invitedEmail": inv.Email, "role": inv.Role})
	httpx.Empty(w)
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

// myInvites is GET /organization-invites/mine: the invitations the caller may take without a link.
func (h *Handler) myInvites(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	invs, err := h.repo.invitesFor(r.Context(), u.InvitationEmail())
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]map[string]any, 0, len(invs))
	for i := range invs {
		inv := &invs[i]
		if u.MayTakeInvitation(inv.Email, inv.OrganizationID) == nil {
			out = append(out, h.inviteeView(r.Context(), inv))
		}
	}
	httpx.List(w, r, out)
}

// getInvite is GET /organization-invites/{token}: the caller's invitation, {} when there is none.
func (h *Handler) getInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	inv, ok := h.invitation(w, r, u)
	if !ok {
		return
	}
	if inv == nil {
		httpx.Empty(w)
		return
	}
	httpx.OK(w, h.inviteeView(r.Context(), inv))
}

// acceptInvite is POST /organization-invites/accept/{token}: the caller joins with the invited role
// and, as asked, those of the organization's projects that the sender still sees. Someone who is
// already a member keeps their role. The membership records how the caller signed in, and the audit
// event too.
func (h *Handler) acceptInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	inv, ok := h.invitation(w, r, u)
	if !ok {
		return
	}
	if inv == nil {
		h.fail(w, errNoInvite)
		return
	}
	orgID := inv.OrganizationID
	var meta map[string]any
	// The invitation is read again under the member lock, which a revoke, a new invitation and a removal take too, and the
	// membership is written with its deletion: all of it or nothing.
	accept := func(ctx context.Context) (err error) {
		if inv, err = h.repo.PendingInvite(ctx, inv.Token); err != nil {
			return httpx.AccessUnchecked(err)
		}
		if inv == nil {
			return errNoInvite
		}
		meta, err = h.join(ctx, u, inv)
		return err
	}
	// Around the transaction, so that it is committed before a removal of the guest's provider can look for memberships.
	err := h.users.GrantToGuest(ctx, u, func(ctx context.Context) error { return h.repo.InOrganization(ctx, orgID, accept) })
	if err != nil {
		h.fail(w, err)
		return
	}
	o, _ := h.svc.GetOrganization(ctx, orgID)
	h.memberAudit(u, o, orgID, audit.ActionAcceptInvite, meta)
	httpx.Accepted(w)
}

// join makes u a member on inv and uses the invitation up, in the caller's transaction. It answers the audit metadata.
func (h *Handler) join(ctx context.Context, u *user.User, inv *Invite) (map[string]any, error) {
	orgID := inv.OrganizationID
	// An invitation does not outlive its sender's right to give the role.
	if err := h.mayGrant(ctx, inv.InvitedBy, orgID, inv.Role); err != nil {
		if !httpx.IsAccessUnchecked(err) { // a right that could not be read is not a no
			err = httpx.Forbidden("Whoever sent this invitation can no longer give this role. Ask for a new invitation.")
		}
		return nil, err
	}
	method := user.SignInMethod(httpx.RC(ctx))
	meta := MemberSnapshot(orgID, u.Sub, u, "role", inv.Role, "signInMethod", method, "invitedBy", inv.InvitedBy)
	m, err := h.repo.FindMember(ctx, orgID, u.Sub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if m == nil {
		if err := h.repo.RequireRoleEnabled(ctx, inv.Role); err != nil {
			return nil, err
		}
		// A project that was deleted since, or that the sender no longer sees, is left out, not an error the invitee cannot fix.
		ids, err := h.policy.VisibleProjectIDs(ctx, inv.InvitedBy, orgID, inv.ProjectIDs)
		if err != nil {
			return nil, err
		}
		joined := &Joined{Invitation: "organization", Method: method, InvitedBy: inv.InvitedBy, At: time.Now().UTC()}
		if _, err := h.repo.AddMemberJoined(ctx, orgID, u.Sub, inv.Role, joined); err != nil {
			return nil, err
		}
		if h.projectMembers != nil {
			if len(ids) > 0 {
				meta["projectIds"] = ids
			}
			if err := h.projectMembers.AddMemberToOrgProjects(ctx, orgID, u.Sub, ids); err != nil {
				return nil, err
			}
		}
	}
	return meta, h.repo.deleteInvites(ctx, orgID, inv.Email)
}

// declineInvite is POST /organization-invites/decline/{token}: this invitation is deleted, and not one that
// has replaced it meanwhile. 202 also when there is none.
func (h *Handler) declineInvite(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	inv, ok := h.invitation(w, r, u)
	if !ok {
		return
	}
	declined := false
	if inv != nil {
		// Under the lock that an accept takes: either the person has joined and there is nothing to decline, or nobody joins.
		if err := h.repo.memberTx(r.Context(), inv.OrganizationID, func(ctx context.Context) (err error) {
			declined, err = h.repo.invites.DeleteByID(ctx, inv.ID)
			return err
		}); err != nil {
			h.fail(w, err)
			return
		}
	}
	if declined {
		o, _ := h.svc.GetOrganization(r.Context(), inv.OrganizationID)
		h.memberAudit(u, o, inv.OrganizationID, audit.ActionRevokeInvite,
			map[string]any{"invitedEmail": inv.Email, "role": inv.Role, "declined": true})
	}
	httpx.Accepted(w)
}
