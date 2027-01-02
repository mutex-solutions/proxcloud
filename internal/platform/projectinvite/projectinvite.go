// Package projectinvite handles project invites: create an
// invite (+ the "send_invite_to_project" mail + INVITE audit), look one up by its token for an
// account whose proven address is the invited one (user.MayTakeInvitation), and accept/decline it.
// A missing invite on GET → null project → empty envelope {}.
package projectinvite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type Repo struct {
	invites  *pgdoc.Store
	canceler inviteCanceler
}

func NewRepo(db *pgdoc.DB) *Repo { return &Repo{invites: db.C("projectInvite")} }

// purgeExpired deletes lapsed invites (PG has no TTL index; this reproduces the
// an opportunistic TTL self-cleanup opportunistically before reads and on insert).
func (r *Repo) purgeExpired(ctx context.Context) error {
	if err := r.invites.Ensure(ctx); err != nil {
		return err
	}
	_, err := r.deleteInvites(ctx, projectInvites{expiredOnly: true})
	return err
}

// ByToken finds a pending invite by its token. nil when none.
func (r *Repo) ByToken(ctx context.Context, token string) (pgdoc.M, error) {
	if token == "" {
		return nil, nil
	}
	if err := r.purgeExpired(ctx); err != nil {
		return nil, err
	}
	var doc pgdoc.M
	found, err := r.invites.FindOne(ctx, pgdoc.M{"token": token}, &doc)
	if err != nil || !found {
		return nil, err
	}
	return doc, nil
}

// ByEmail lists the pending (non-expired) invites for an email.
func (r *Repo) ByEmail(ctx context.Context, email string) ([]pgdoc.M, error) {
	if email == "" {
		return nil, nil
	}
	if err := r.purgeExpired(ctx); err != nil {
		return nil, err
	}
	var docs []pgdoc.M
	if err := r.invites.Find(ctx, pgdoc.M{"email": email}, &docs); err != nil {
		return nil, err
	}
	return docs, nil
}

// ByProject lists the pending (non-expired) invites of a project.
func (r *Repo) ByProject(ctx context.Context, projectID string) ([]pgdoc.M, error) {
	if err := r.purgeExpired(ctx); err != nil {
		return nil, err
	}
	var docs []pgdoc.M
	if err := r.invites.Find(ctx, pgdoc.M{"projectId": projectID}, &docs); err != nil {
		return nil, err
	}
	return docs, nil
}

// DeleteByEmailAndProjectID removes all invites for an email+project.
func (r *Repo) DeleteByEmailAndProjectID(ctx context.Context, email, projectID string) error {
	if err := r.invites.Ensure(ctx); err != nil {
		return err
	}
	_, err := r.deleteInvites(ctx, projectInvites{projectIDs: []string{projectID}, email: email})
	return err
}

// DeleteOfPerson removes the invites of an address to these projects and cancels their queued mail, in the caller's
// transaction: a leg of the person's removal from the organization (org.Repo.SetProjectInviteCleanup).
func (r *Repo) DeleteOfPerson(tc context.Context, email string, projectIDs []string) error {
	if err := r.invites.Ensure(tc); err != nil {
		return err
	}
	if err := r.invites.DB().LockXact(tc, inviteDecisionLock); err != nil {
		return err
	}
	_, err := r.deleteInvitesTx(tc, projectInvites{projectIDs: projectIDs, email: email})
	return err
}

// DeleteForProject removes every invite of a project and cancels their queued mail: a leg of the project's teardown.
func (r *Repo) DeleteForProject(ctx context.Context, projectID string) error {
	if err := r.invites.Ensure(ctx); err != nil {
		return err
	}
	_, err := r.deleteInvites(ctx, projectInvites{projectIDs: []string{projectID}, everyEmail: true})
	return err
}

// requireLiveProject refuses an invite into a project that is being deleted (409) or gone (404). It runs in the
// transaction that inserts the invite, under inviteDecisionLock: DeleteForProject takes the same lock once the project is
// DELETE_IN_PROGRESS, so an invite either is there for it to remove or is refused here.
func (r *Repo) requireLiveProject(tc context.Context, projectID string) error {
	var p project.Project
	found, err := r.invites.DB().C("project").Get(tc, projectID, &p)
	switch {
	case err != nil:
		return err
	case !found:
		return httpx.NotFound(fmt.Sprintf("The project with id %s was not found. ", projectID))
	case p.Deleting():
		return project.ErrProjectDeleting
	}
	return nil
}

// errNoInvite answers for an invite that was revoked, used up, has expired or never was.
var errNoInvite = httpx.NotFound("Project invite not found")

// Revoke removes one invite of a project and cancels its queued mail, as an accept or a decline does. One that is gone
// by now is a 404: the person may have joined with it.
func (r *Repo) Revoke(ctx context.Context, inv pgdoc.M) error {
	email, _ := inv["email"].(string)
	projectID, _ := inv["projectId"].(string)
	n, err := r.deleteInvites(ctx, projectInvites{projectIDs: []string{projectID}, email: email, onlyID: inviteDocID(inv)})
	if err == nil && n == 0 {
		err = errNoInvite
	}
	return err
}

// usePendingTx is the decision of an accept or a decline, under inviteDecisionLock: it looks inv up again, as it may have been
// revoked or used up since it was read (errNoInvite), and deletes it with the other invites of its address to the project.
func (r *Repo) usePendingTx(tc context.Context, inv pgdoc.M) error {
	pending, err := r.invites.Exists(tc, pgdoc.M{"_id": inviteDocID(inv), "expiresAt": pgdoc.M{"$gt": time.Now().UTC()}})
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if !pending {
		return errNoInvite
	}
	email, _ := inv["email"].(string)
	projectID, _ := inv["projectId"].(string)
	_, err = r.deleteInvitesTx(tc, projectInvites{projectIDs: []string{projectID}, email: email})
	return err
}

// Create inserts a new invite doc, returning its generated id.
// Also purges lapsed invites (the TTL-index replacement).
func (r *Repo) Create(ctx context.Context, doc pgdoc.M) (string, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return "", err
	}
	if err := r.purgeExpired(ctx); err != nil {
		return "", err
	}
	var id string
	err := r.invites.DB().WithTx(ctx, func(tc context.Context) error {
		tx, err := r.invites.DB().Tx(tc)
		if err != nil {
			return err
		}
		if err = lockInvites(tc, r.invites.DB(), tx); err != nil {
			return err
		}
		projectID, _ := doc["projectId"].(string)
		if err = r.requireLiveProject(tc, projectID); err != nil {
			return err
		}
		id, err = r.invites.InsertOne(tc, doc)
		return err
	})
	return id, err
}

// EnsureIndexes creates the table + the expiresAt index (a document-store TTL index would have
// no PG equivalent; expiry is enforced by purgeExpired, this index serves it).
func (r *Repo) EnsureIndexes(ctx context.Context) error {
	if err := r.invites.Ensure(ctx); err != nil {
		return err
	}
	return r.invites.EnsureIndex(ctx, "expiresAt", false, pgdoc.IndexField{Field: "expiresAt", Kind: pgdoc.KTime})
}

// Notifier sends a templated email (mail.Service satisfies it; nil-safe at the call site).
type Notifier interface {
	SendTemplate(ctx context.Context, key string, to []string, vars map[string]any) error
}

type Handler struct {
	repo       *Repo
	users      *user.Repo
	projectSvc *project.Service
	orgRepo    *org.Repo
	audit      *audit.Service
	notifier   Notifier
	outbox     InviteOutbox
	uiBaseURL  string
	// authorizer gates the HTTP invite() on project:manage_members. Nil (production default) → the
	// real project policy is built from orgRepo in authz(); tests inject a fake.
	authorizer projectAuthorizer
	tokens     *httpx.Limiter // invitation token lookups per account
	sends      *org.InviteLimiter
	// outsideSSO reports whether an organization requires SSO and an address is outside its verified
	// domains (sso.Service.OutsideRequiredSSO); nil without per-organization SSO.
	outsideSSO func(ctx context.Context, orgID, email string) (bool, error)
}

// SetSSORule wires the rule of an organization that requires SSO (TD3).
func (h *Handler) SetSSORule(f func(ctx context.Context, orgID, email string) (bool, error)) {
	h.outsideSSO = f
}

// projectAuthorizer gates a project-scoped permission for a caller. *project.Policy satisfies it.
type projectAuthorizer interface {
	RequireProjectPermission(ctx context.Context, sub string, proj *project.Project, permKey string) error
}

// SetAuthorizer overrides the project authorizer (tests). Production leaves it nil and authz()
// builds the real policy from orgRepo.
func (h *Handler) SetAuthorizer(a projectAuthorizer) { h.authorizer = a }

// authz returns the project authorizer — the injected one, else the real policy built from the
// org repo (secure by default; no extra wiring required).
func (h *Handler) authz() projectAuthorizer {
	if h.authorizer != nil {
		return h.authorizer
	}
	return project.NewPolicy(org.NewPolicy(h.orgRepo))
}

// requireInvitePermission enforces project:manage_members for the caller on proj (the HTTP-invite
// authorization boundary — separated for unit testing without the datastore). Somebody who cannot
// see the project gets the 404 of a project that does not exist, whatever their role holds.
func (h *Handler) requireInvitePermission(ctx context.Context, sub string, proj *project.Project) error {
	return h.authz().RequireProjectPermission(ctx, sub, proj, rbac.ProjectManageMembers)
}

// mayInvite is what sending a project invitation to email takes, checked when it is made and again
// for its sender when it is accepted: project:manage_members in a project they can see, and in an
// organization that requires SSO, organization:manage_members for an address outside its verified domains (TD3).
func (h *Handler) mayInvite(ctx context.Context, sub string, proj *project.Project, email string) error {
	if err := h.requireInvitePermission(ctx, sub, proj); err != nil {
		return err
	}
	if h.outsideSSO == nil || proj.OrganizationID == "" {
		return nil
	}
	outside, err := h.outsideSSO(ctx, proj.OrganizationID, email)
	if err != nil || !outside {
		return err
	}
	err = org.NewPolicy(h.orgRepo).RequirePermission(ctx, sub, proj.OrganizationID, rbac.OrganizationManageMembers)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusForbidden {
		return httpx.Forbidden("This organization requires single sign-on: inviting an address outside its domains takes the right to manage its members").
			WithDetails(he.Details)
	}
	return err
}

func NewHandler(repo *Repo, users *user.Repo, projectSvc *project.Service, orgRepo *org.Repo, a *audit.Service, notifier Notifier, uiBaseURL string) *Handler {
	return &Handler{repo: repo, users: users, projectSvc: projectSvc, orgRepo: orgRepo, audit: a, notifier: notifier, uiBaseURL: uiBaseURL,
		tokens: httpx.NewLimiter(org.InviteLookupsPerMinute), sends: org.NewInviteLimiter()}
}

// inviteDocID renders the raw _id as the id string for the audit event.
func inviteDocID(inv map[string]any) string {
	v, _ := inv["_id"].(string)
	return v
}

// auditInvite emits the invite audit event (CLIENT_AREA user actor, PROJECT context,
// resource PROJECT_INVITE). The organization's audit log finds it by orgID. A nil u is the
// operator: the organization learns that, and the operator's own audit log says which one.
// Best-effort; nil audit → no-op.
func (h *Handler) auditInvite(u *user.User, action, inviteID, orgID, projectID, projectName string, meta map[string]any) {
	if h.audit == nil {
		return
	}
	ev := audit.AuditEvent{RequestInterface: audit.InterfaceClientArea, Actor: &audit.AuditActor{Type: audit.ActorAdmin, DisplayName: "Operator"}}
	if u != nil {
		ev = audit.ClientUserEvent(u.Sub, u.FullName())
	}
	ev.EventContext = audit.ContextProject
	ev.Action = action
	ev.ResourceType = audit.ResourceProjectInvite
	ev.ResourceID = inviteID
	ev.ResourceDisplayName = projectName
	ev.OrganizationID = orgID
	ev.ProjectID = projectID
	ev.ResourceMetadata = meta
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

func (h *Handler) Routes(r chi.Router) {
	r.Post("/project-invites/invite", h.invite)
	r.Get("/project-invites/project/{projectId}", h.listForProject)
	r.Delete("/project-invites/project/{projectId}/{inviteId}", h.revoke)
	r.Get("/project-invites/mine", h.mine) // static — precedes /{token}
	r.Get("/project-invites/{token}", h.get)
	r.Post("/project-invites/accept/{token}", h.accept)
	r.Post("/project-invites/decline/{token}", h.decline)
}

// invite handles the invite-to-project request:
// project-by-id 404, already-a-member 400 ("User is already added to project"), then save
// {email, projectId, token: UUID, expiresAt: +24h}, send the "send_invite_to_project" mail with
// the join-project deep link, and audit INVITE (resourceMetadata.invitedEmail). The caller must
// hold what mayInvite asks on the target project, and stay within org.InviteLimiter (429). 202 Accepted, with
// the invitation as the list route shows it, link included: on a site that sends no mail that is
// the only place the inviter gets the link from.
func (h *Handler) invite(w http.ResponseWriter, r *http.Request) {
	u, err := h.users.Require(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	var req struct {
		Email     string `json:"email"`
		ProjectID string `json:"projectId"`
	}
	if !httpx.Decode(w, r, &req) {
		return
	}
	// Authorize the caller on the TARGET project before minting an invite — without this a member
	// of any project could mint invites into an arbitrary project by id.
	proj, err := h.projectSvc.GetProjectByID(r.Context(), req.ProjectID)
	if err != nil {
		httpx.WriteError(w, httpx.AccessUnchecked(err))
		return
	}
	email := user.NormalEmail(req.Email)
	if err := h.mayInvite(r.Context(), u.Sub, proj, email); err != nil {
		httpx.WriteError(w, err)
		return
	}
	if email == "" {
		httpx.WriteError(w, httpx.BadRequest("email is required"))
		return
	}
	if err := h.sends.Allow(u.Sub, email); err != nil {
		httpx.WriteError(w, err)
		return
	}
	inv, err := h.createInvite(r.Context(), u, email, req.ProjectID, false)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	view := h.inviteView(inv, h.mailDelivers(r.Context()))
	httpx.Raw(w, http.StatusAccepted, httpx.Response[map[string]any]{Data: &view})
}

// mailDelivers reports whether an invitation mail really leaves the site. The durable outbox only
// queues: no dispatcher is registered (cmd/api/main.go), so with it on nothing is sent.
func (h *Handler) mailDelivers(ctx context.Context) bool {
	if h.outbox != nil {
		return false
	}
	c, ok := h.notifier.(interface{ Configured(context.Context) bool })
	return ok && c.Configured(ctx)
}

// inviteView is an invitation as its inviter or a project admin sees it, always with its link.
// mailConfigured only words the answer ("sent" or "copy the link"): a configured gateway does not mean the mail arrived (a failed send, a disabled template, an invite
// made before the gateway was set), and the link is then the only way left. It is not enough to
// join: accept also needs an account whose address the identity provider has verified as the
// invited one, and that account finds the invitation without the link (/project-invites/mine).
func (h *Handler) inviteView(inv pgdoc.M, mailDelivers bool) map[string]any {
	out := map[string]any{
		"id": inviteDocID(inv), "email": inv["email"], "projectId": inv["projectId"],
		"expiresAt": inv["expiresAt"], "mailConfigured": mailDelivers,
	}
	if token, _ := inv["token"].(string); token != "" {
		out["inviteUrl"] = h.uiBaseURL + "/join-project?invite-token=" + token
	}
	return out
}

// inviteAccess resolves the project of the list and revoke routes and says how much the caller may
// see: every invitation with project:manage_members, only their own as another member of the
// project. Anyone else gets the 404 of a project that does not exist.
func (h *Handler) inviteAccess(ctx context.Context, sub, projectID string) (proj *project.Project, all bool, err error) {
	if proj, err = h.projectSvc.GetProjectByID(ctx, projectID); err != nil {
		return nil, false, httpx.AccessUnchecked(err)
	}
	if err = h.requireInvitePermission(ctx, sub, proj); err == nil {
		return proj, true, nil
	}
	var he *httpx.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusForbidden {
		return nil, false, err
	}
	return proj, false, nil // a 403 is for somebody who sees the project
}

// visibleInvites are the project's pending invitations the caller may list and revoke.
func (h *Handler) visibleInvites(ctx context.Context, sub, projectID string) (*project.Project, []pgdoc.M, error) {
	proj, all, err := h.inviteAccess(ctx, sub, projectID)
	if err != nil {
		return nil, nil, err
	}
	invs, err := h.repo.ByProject(ctx, proj.ID)
	if err != nil {
		return nil, nil, err
	}
	if all {
		return proj, invs, nil
	}
	own := invs[:0]
	for _, inv := range invs {
		if by, _ := inv["invitedBy"].(string); by == sub {
			own = append(own, inv)
		}
	}
	return proj, own, nil
}

// listForProject answers the pending invitations of a project: {mailConfigured, invites}.
func (h *Handler) listForProject(w http.ResponseWriter, r *http.Request) {
	u, err := h.users.Require(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	_, invs, err := h.visibleInvites(r.Context(), u.Sub, chi.URLParam(r, "projectId"))
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	mailDelivers := h.mailDelivers(r.Context())
	out := make([]map[string]any, 0, len(invs))
	for _, inv := range invs {
		out = append(out, h.inviteView(inv, mailDelivers))
	}
	httpx.OK(w, map[string]any{"mailConfigured": mailDelivers, "invites": out})
}

// revoke deletes one pending invitation: its link stops working and a queued mail is cancelled.
// An id the caller may not see answers 404, as an id that does not exist.
func (h *Handler) revoke(w http.ResponseWriter, r *http.Request) {
	u, err := h.users.Require(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	proj, invs, err := h.visibleInvites(r.Context(), u.Sub, chi.URLParam(r, "projectId"))
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	for _, inv := range invs {
		if inviteDocID(inv) != chi.URLParam(r, "inviteId") {
			continue
		}
		if err := h.repo.Revoke(r.Context(), inv); err != nil {
			httpx.WriteError(w, err)
			return
		}
		h.auditInvite(u, audit.ActionDelete, inviteDocID(inv), proj.OrganizationID, proj.ID, proj.Name, map[string]any{"invitedEmail": inv["email"]})
		httpx.Empty(w)
		return
	}
	httpx.WriteError(w, errNoInvite)
}

// InviteToProject is the service leg of invite for the operator console (the admin user-create
// projectIds loop and the project manager): the invitation is the operator's, so its acceptance
// checks no customer's right again. Returns *httpx.HTTPError on project-404 / already-a-member-400.
func (h *Handler) InviteToProject(ctx context.Context, u *user.User, email, projectID string) error {
	_, err := h.createInvite(ctx, u, email, projectID, true)
	return err
}

// createInvite stores the invite, hands its mail to the outbox or the notifier, and audits it. It
// returns the stored document. invitedBy is who may list and revoke it besides a project admin;
// byOperator marks an invitation from the operator console, which records no sender: the console
// passes the invitee as u.
func (h *Handler) createInvite(ctx context.Context, u *user.User, email, projectID string, byOperator bool) (pgdoc.M, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return nil, err
	}
	email = user.NormalEmail(email)
	sender := u
	if byOperator {
		sender = nil
	}
	proj, err := h.projectSvc.GetProjectByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if proj.Deleting() {
		return nil, project.ErrProjectDeleting
	}
	// Check only for a duplicate here. Taking an invitation still requires proof of the address.
	subs := make([]string, 0, len(proj.Memberships))
	for _, m := range proj.Memberships {
		subs = append(subs, m.Sub)
	}
	if member, err := h.users.MemberHasEmail(ctx, subs, email); err != nil {
		return nil, httpx.AccessUnchecked(err)
	} else if member {
		return nil, httpx.BadRequest("User is already added to project")
	}
	if h.outbox != nil {
		doc, err := h.createDurableInvite(ctx, email, u.Sub, proj, byOperator)
		if err != nil {
			return nil, err // never fall back to the best-effort notifier
		}
		h.auditInvite(sender, audit.ActionInvite, inviteDocID(doc), proj.OrganizationID, proj.ID, proj.Name, map[string]any{"invitedEmail": email})
		return doc, nil
	}
	token := uuid.NewString()
	doc := pgdoc.M{
		"email":        email,
		"projectId":    proj.ID,
		"token":        token,
		"expiresAt":    time.Now().UTC().Add(24 * time.Hour),
		"deliveryMode": "legacy",
	}
	if byOperator {
		doc["invitedByOperator"] = true
	} else {
		doc["invitedBy"] = u.Sub
	}
	inviteID, err := h.repo.Create(ctx, doc)
	if err != nil {
		return nil, err
	}
	doc["_id"] = inviteID
	// Send the project-invitation mail → messageKey send_invite_to_project (best-effort).
	if h.notifier != nil && email != "" {
		_ = h.notifier.SendTemplate(ctx, "send_invite_to_project", []string{email}, map[string]any{
			"projectName":      proj.Name,
			"projectInviteUrl": h.uiBaseURL + "/join-project?invite-token=" + token,
			"email":            email,
			"expiryHours":      24,
		})
	}
	h.auditInvite(sender, audit.ActionInvite, inviteID, proj.OrganizationID, proj.ID, proj.Name, map[string]any{"invitedEmail": email})
	return doc, nil
}

// invitation returns the pending invitation if the caller may take it, or nil if absent.
// Only a guest needs the project to check the invitation; return it for reuse at accept.
func (h *Handler) invitation(w http.ResponseWriter, r *http.Request, u *user.User) (pgdoc.M, *project.Project, bool) {
	if !h.tokens.Allow(u.Sub) {
		httpx.Err(w, http.StatusTooManyRequests, http.StatusTooManyRequests, "Too many requests")
		return nil, nil, false
	}
	inv, err := h.repo.ByToken(r.Context(), chi.URLParam(r, "token"))
	if httpx.WriteError(w, err) || inv == nil {
		return nil, nil, err == nil
	}
	var proj *project.Project
	var orgID string
	if u.Guest != nil {
		projectID, _ := inv["projectId"].(string)
		proj, err = h.projectSvc.GetProjectByID(r.Context(), projectID)
		if err != nil && !httpx.IsAccessUnchecked(err) {
			err = errNoInvite // the guest may not see the missing project's ID
		}
		if httpx.WriteError(w, httpx.AccessUnchecked(err)) {
			return nil, nil, false
		}
		orgID = proj.OrganizationID
	}
	email, _ := inv["email"].(string)
	if httpx.WriteError(w, u.MayTakeInvitation(email, orgID)) {
		return nil, nil, false
	}
	return inv, proj, true
}

// accept resolves the caller's invite by its token, adds them to the project's organization (if
// needed) and the project (MEMBER) and deletes the invite(s), all of it or nothing. The sender must
// still be allowed to send it (mayInvite), unless the operator console sent it. The new
// organization membership and the audit event record how the caller signed in.
func (h *Handler) accept(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, err := h.users.RequireCurrent(ctx, httpx.RC(ctx).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	inv, proj, ok := h.invitation(w, r, u)
	if !ok {
		return
	}
	if inv == nil {
		httpx.WriteError(w, errNoInvite)
		return
	}
	projectID, _ := inv["projectId"].(string)
	if proj == nil {
		proj, err = h.projectSvc.GetProjectByID(ctx, projectID)
		if httpx.WriteError(w, httpx.AccessUnchecked(err)) {
			return
		}
	}
	email, _ := inv["email"].(string)
	by, _ := inv["invitedBy"].(string)
	byOperator, _ := inv["invitedByOperator"].(bool)
	maySend := func(ctx context.Context, p *project.Project) error {
		if byOperator {
			return nil
		}
		err := h.mayInvite(ctx, by, p, email)
		if err != nil && !httpx.IsAccessUnchecked(err) { // a right that could not be read is not a no
			err = httpx.Forbidden("Whoever sent this invitation can no longer invite to this project. Ask for a new invitation.")
		}
		return err
	}
	if httpx.WriteError(w, maySend(ctx, proj)) {
		return
	}
	method := user.SignInMethod(httpx.RC(ctx))
	meta := map[string]any{"signInMethod": method}
	// One transaction: a refused project join (a suspended project) leaves no organization membership, and the invitation
	// stays. It is read again and used up under the locks that a removal from the organization, a revoke and a decline take,
	// and the sender's right is read with it: one of them that came first wins.
	join := func(tc context.Context) error {
		if err := h.repo.invites.DB().LockXact(tc, inviteDecisionLock); err != nil {
			return err
		}
		if err := h.repo.usePendingTx(tc, inv); err != nil {
			return err
		}
		p, err := h.projectSvc.GetProjectByID(tc, projectID)
		if err != nil {
			return httpx.AccessUnchecked(err)
		}
		// The project can move between the token lookup and the lock.
		if err := u.MayTakeInvitation(email, p.OrganizationID); err != nil {
			return err
		}
		if p.OrganizationID != proj.OrganizationID {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The project changed meanwhile. Try again")
		}
		if err := maySend(tc, p); err != nil { // the sender can have left while this waited
			return err
		}
		inProject := p.IsMember(u.Sub)
		if proj.OrganizationID != "" {
			m, err := h.orgRepo.FindMember(tc, proj.OrganizationID, u.Sub)
			if err != nil {
				return httpx.AccessUnchecked(err)
			}
			if m == nil {
				joined := &org.Joined{Invitation: "project", Method: method, InvitedBy: by, At: time.Now().UTC()}
				if _, err := h.orgRepo.AddMemberJoined(tc, proj.OrganizationID, u.Sub, rbac.RoleMember, joined); err != nil {
					return err
				}
				meta["joinedOrganization"] = true
				inProject = false // joining drops what an earlier time in the organization left
			}
		}
		if !inProject {
			if _, err := h.projectSvc.AddMember(tc, projectID, u.Sub, project.RoleMember, nil); err != nil {
				return err
			}
		}
		return nil
	}
	err = h.users.GrantToGuest(ctx, u, func(ctx context.Context) error {
		if proj.OrganizationID == "" {
			return h.repo.invites.DB().WithTx(ctx, join)
		}
		return h.orgRepo.InOrganization(ctx, proj.OrganizationID, join)
	})
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	// Audit ACCEPT_INVITE on PROJECT_INVITE (project context, invite id, project name); the actor is the caller's sub.
	if by != "" {
		meta["invitedBy"] = by
	}
	h.auditInvite(u, audit.ActionAcceptInvite, inviteDocID(inv), proj.OrganizationID, projectID, proj.Name, meta)
	httpx.Accepted(w)
}

// decline deletes the invite if present (no 404). 202.
func (h *Handler) decline(w http.ResponseWriter, r *http.Request) {
	u, err := h.users.RequireCurrent(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	inv, proj, ok := h.invitation(w, r, u)
	if !ok {
		return
	}
	if inv != nil {
		projectID, _ := inv["projectId"].(string)
		email, _ := inv["email"].(string)
		err := h.repo.decide(r.Context(), func(tc context.Context) error { return h.repo.usePendingTx(tc, inv) })
		if errors.Is(err, errNoInvite) { // revoked or accepted meanwhile: nothing was declined
			httpx.Accepted(w)
			return
		}
		if httpx.WriteError(w, err) {
			return
		}
		// Audit DELETE on PROJECT_INVITE for a declined invite.
		orgID, projName := "", ""
		if proj == nil {
			proj, _ = h.projectSvc.GetProjectByID(r.Context(), projectID)
		}
		if proj != nil {
			orgID, projName = proj.OrganizationID, proj.Name
		}
		h.auditInvite(u, audit.ActionDelete, inviteDocID(inv), orgID, projectID, projName, map[string]any{"invitedEmail": email, "declined": true})
	}
	httpx.Accepted(w)
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	u, err := h.users.RequireCurrent(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	inv, _, ok := h.invitation(w, r, u)
	if !ok {
		return
	}
	if inv == nil {
		httpx.Empty(w) // single(null) → {}
		return
	}
	httpx.OK(w, inv) // deferred: resolve + return the invited Project
}

// mine lists the project invitations the caller may take without a link. For a guest
// the project must still belong to the organization that vouched for the account.
func (h *Handler) mine(w http.ResponseWriter, r *http.Request) {
	u, err := h.users.RequireCurrent(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		httpx.WriteError(w, err)
		return
	}
	invs, err := h.repo.ByEmail(r.Context(), u.InvitationEmail())
	if httpx.WriteError(w, err) {
		return
	}
	out := make([]map[string]any, 0, len(invs))
	for _, inv := range invs {
		projectID, _ := inv["projectId"].(string)
		p, err := h.projectSvc.GetProjectByID(r.Context(), projectID)
		if u.Guest != nil {
			email, _ := inv["email"].(string)
			if err != nil || u.MayTakeInvitation(email, p.OrganizationID) != nil {
				continue
			}
		}
		item := map[string]any{"token": inv["token"], "projectId": projectID}
		if exp, ok := inv["expiresAt"]; ok {
			item["expiresAt"] = exp
		}
		if p != nil {
			item["projectName"] = p.Name
		}
		out = append(out, item)
	}
	httpx.List(w, r, out)
}
