package project

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) accessGrantRoutes(r chi.Router) {
	register := func(path string, atProject bool) {
		handle := func(w http.ResponseWriter, r *http.Request) { h.accessGrants(w, r, atProject) }
		r.Get(path, handle)
		r.Post(path, handle)
		r.Delete(path+"/{grantId}", handle)
	}
	register("/organizations/{id}/grants", false)
	register("/project/{id}/grants", true)
}

func (h *Handler) accessGrants(w http.ResponseWriter, r *http.Request, atProject bool) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPost {
		switches, err := h.svc.AccessSwitches(ctx)
		if err != nil {
			h.fail(w, httpx.AccessUnchecked(err))
			return
		}
		if !switches.Grants {
			h.fail(w, httpx.Forbidden("The operator has disabled new access grants."))
			return
		}
	}
	var g access.Grant
	if atProject {
		p, ok := h.project(w, r, u, rbac.ProjectManageMembers)
		if !ok {
			return
		}
		if p.OrganizationID == "" {
			h.fail(w, errNoProject(p.ID))
			return
		}
		g.OrganizationID, g.ProjectID = p.OrganizationID, p.ID
	} else {
		g.OrganizationID = chi.URLParam(r, "id")
		if _, err := h.orgSvc.GetOrganizationForUser(ctx, g.OrganizationID, u.Sub); err != nil {
			h.fail(w, httpx.AccessUnchecked(err))
			return
		}
		if err := h.policy.RequireOrgPermission(ctx, u.Sub, g.OrganizationID, rbac.OrganizationManageMembers); err != nil {
			h.fail(w, err)
			return
		}
	}
	remove := r.Method == http.MethodDelete
	switch r.Method {
	case http.MethodPost:
		if err := decodeAccessGrant(r, &g); err != nil {
			h.fail(w, err)
			return
		}
		if g.ResourceID != "" {
			cr, err := h.ownedResourceRow(ctx, g.ResourceID, g.ProjectID)
			if err == nil {
				_, err = h.sharedServerProvider(ctx, cr)
			}
			if err != nil {
				h.fail(w, err)
				return
			}
		}
	case http.MethodDelete:
		g.ID = chi.URLParam(r, "grantId")
	default:
		rows, err := h.listAccessGrants(ctx, u.Sub, g.OrganizationID, g.ProjectID, r.URL.Query().Get("all") == "true")
		if err != nil {
			h.fail(w, httpx.AccessUnchecked(err))
			return
		}
		httpx.List(w, r, rows)
		return
	}
	row, err := h.writeAccessGrant(ctx, u, g, remove)
	if err != nil {
		h.fail(w, err)
		return
	}
	if remove {
		httpx.Empty(w)
		return
	}
	httpx.OK(w, row)
}

func decodeAccessGrant(r *http.Request, g *access.Grant) error {
	var in struct {
		Principal  access.Principal `json:"principal"`
		Level      string           `json:"level"`
		ResourceID jsontext.Value   `json:"resourceId"`
		ExpiresAt  jsontext.Value   `json:"expiresAt"`
	}
	// Never turn a misspelled expiry or a narrower scope into an unlimited grant.
	if json.UnmarshalRead(r.Body, &in, json.RejectUnknownMembers(true)) != nil ||
		(in.Principal.Type != "user" && in.Principal.Type != "group") || strings.TrimSpace(in.Principal.ID) == "" {
		return httpx.BadRequest("Expected a user or group principal with an id, a level and an optional expiresAt.")
	}
	if in.ResourceID != nil {
		if g.ProjectID == "" || json.Unmarshal(in.ResourceID, &g.ResourceID) != nil || strings.TrimSpace(g.ResourceID) == "" ||
			(in.Level != "read" && in.Level != "operate") {
			return httpx.BadRequest("A server grant requires a project, a resourceId and a level of read or operate.")
		}
	} else if len(rbac.TokenPermissions(in.Level)) == 0 {
		return httpx.BadRequest("Expected a level of read, manage or full.")
	}
	if in.ExpiresAt != nil {
		var end time.Time
		if json.Unmarshal(in.ExpiresAt, &end) != nil || !end.After(time.Now()) {
			return httpx.BadRequest("expiresAt must be an RFC 3339 time in the future.")
		}
		g.ExpiresAt = &end
	}
	g.Principal, g.Level = in.Principal, in.Level
	g.ID = access.GrantID(g.OrganizationID, g.ProjectID, g.ResourceID, g.Principal.Type, g.Principal.ID)
	return nil
}

// Recheck inside InOrganization. MayGive includes the member-management check;
// removal needs only that check, even on a suspended or deleting project.
func (h *Handler) checkGrantWrite(ctx context.Context, sub string, g access.Grant, remove bool) error {
	if g.ProjectID == "" {
		if remove {
			return h.policy.RequireOrgPermission(ctx, sub, g.OrganizationID, rbac.OrganizationManageMembers)
		}
		return h.policy.org.MayGive(ctx, sub, g.OrganizationID, g.Level)
	}
	p, err := h.svc.repo.findForUpdate(ctx, g.ProjectID)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if p == nil || p.OrganizationID != g.OrganizationID {
		return errNoProject(g.ProjectID)
	}
	if remove {
		return h.policy.RequireOwnPermission(ctx, sub, p, rbac.ProjectManageMembers)
	}
	if err := refuseNewUsage(p); err != nil {
		return err
	}
	if err := h.policy.MayGive(ctx, sub, p, g.Level); err != nil || g.ResourceID == "" {
		return err
	}
	// Retirement takes the same row lock and drops grants before it commits.
	var cr cloud.CloudResource
	_, found, err := h.cloud.DB().C("cloudResource").FindOneForUpdate(ctx, pgdoc.M{
		"_id": g.ResourceID, "projectId": p.ID, "type": cloud.TypeServer,
	}, &cr)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if !found {
		return errNoSharedServer
	}
	_, err = h.sharedServerProvider(ctx, &cr)
	return err
}

func (h *Handler) bindGrantPrincipal(ctx context.Context, sub string, g *access.Grant) error {
	missing := httpx.NotFound("Access grant principal not found")
	self := httpx.Forbidden("You cannot give access to yourself or to a group you belong to.")
	repo := h.svc.orgRepo
	// Use the same membership id as the permission decision, including for
	// the actor's membership in a group. A previous join does not count.
	who := g.Principal.ID
	if g.Principal.Type == "group" {
		who = sub
	}
	m, err := repo.FindMember(ctx, g.OrganizationID, who)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if m == nil {
		return missing
	}
	if g.Principal.Type == "user" {
		if m.Sub == sub {
			return self
		}
		g.MembershipID = m.ID
		return nil
	}
	s := repo.Access()
	found, err := s.Groups.Exists(ctx, pgdoc.M{"organizationId": g.OrganizationID, "_id": g.Principal.ID})
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if !found {
		return missing
	}
	member, err := s.Members.Exists(ctx, pgdoc.M{"organizationId": g.OrganizationID, "groupId": g.Principal.ID, "membershipId": m.ID})
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if member {
		return self
	}
	return nil
}

func (h *Handler) writeAccessGrant(ctx context.Context, u *user.User, g access.Grant, remove bool) (grantView, error) {
	var out grantView
	grants := h.svc.orgRepo.Access().Grants
	if err := grants.DB().C("auditEvent").Ensure(ctx); err != nil {
		return out, err
	}
	err := h.svc.orgRepo.InOrganization(ctx, g.OrganizationID, func(ctx context.Context) error {
		if err := h.checkGrantWrite(ctx, u.Sub, g, remove); err != nil {
			return err
		}
		if !remove {
			if err := h.bindGrantPrincipal(ctx, u.Sub, &g); err != nil {
				return err
			}
		}
		var old access.Grant
		found, err := grants.Get(ctx, g.ID, &old)
		if err != nil {
			return httpx.AccessUnchecked(err)
		}
		missing := httpx.NotFound("Access grant not found")
		if found && (old.OrganizationID != g.OrganizationID || old.ProjectID != g.ProjectID ||
			!remove && (old.ResourceID != g.ResourceID || old.Principal != g.Principal)) {
			return missing
		}
		action := audit.ActionCreate
		if remove {
			if !found {
				return missing
			}
			g, action = old, audit.ActionDelete
			if deleted, err := grants.DeleteByID(ctx, g.ID); err != nil {
				return err
			} else if !deleted {
				return missing
			}
		} else {
			if found {
				action = audit.ActionUpdate
			} else if n, err := grants.Count(ctx, pgdoc.M{"organizationId": g.OrganizationID}); err != nil {
				return httpx.AccessUnchecked(err)
			} else if n >= 200 {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "This organization already has 200 access grants.")
			}
			g.MadeBy, g.CreatedAt = u.Sub, time.Now().UTC()
			if g.ExpiresAt != nil && !g.ExpiresAt.After(g.CreatedAt) {
				return httpx.BadRequest("expiresAt must be in the future.")
			}
			if err := grants.Upsert(ctx, g.ID, g); err != nil {
				return err
			}
			rows, err := h.grantViews(ctx, g.OrganizationID, g.ProjectID, []access.Grant{g})
			if err != nil {
				return httpx.AccessUnchecked(err)
			}
			out = rows[0]
		}
		ev := projectEvent(u)
		ev.EventContext = audit.ContextOrganization
		if g.ProjectID != "" {
			ev.EventContext = audit.ContextProject
		}
		ev.OrganizationID, ev.ProjectID = g.OrganizationID, g.ProjectID
		ev.ResourceType, ev.ResourceID, ev.Action, ev.Outcome = "ACCESS_GRANT", g.ID, action, audit.OutcomeSuccess
		ev.ResourceMetadata = map[string]any{"principalType": g.Principal.Type, "principalId": g.Principal.ID,
			"level": g.Level, "organizationId": g.OrganizationID, "projectId": g.ProjectID, "expiresAt": g.ExpiresAt}
		if g.ResourceID != "" {
			ev.ResourceMetadata["resourceId"] = g.ResourceID
		}
		return h.audit.Log(ctx, ev)
	})
	return out, err
}

func (h *Handler) listAccessGrants(ctx context.Context, sub, orgID, projectID string, all bool) ([]grantView, error) {
	filter := pgdoc.M{"organizationId": orgID}
	if projectID != "" {
		inherited, err := h.policy.org.HasPermission(ctx, sub, orgID, rbac.OrganizationManageMembers)
		if err != nil {
			return nil, err
		}
		if inherited {
			filter["$or"] = []pgdoc.M{{"projectId": projectID}, {"projectId": nil}}
		} else {
			filter["projectId"] = projectID
		}
	} else {
		filter["projectId"] = nil
		if all {
			ids, err := h.policy.org.VisibleProjectIDs(ctx, sub, orgID, nil)
			if err != nil {
				return nil, err
			}
			if ids == nil { // All projects, not just those the caller belongs to.
				delete(filter, "projectId")
			}
		}
	}
	var grants []access.Grant
	if err := h.svc.orgRepo.Access().Grants.Find(ctx, filter, &grants, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime), pgdoc.Asc("_id"))); err != nil {
		return nil, err
	}
	return h.grantViews(ctx, orgID, projectID, grants)
}

type grantPrincipal struct {
	access.Principal
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
}

type grantView struct {
	ID           string         `json:"id"`
	Principal    grantPrincipal `json:"principal"`
	Level        string         `json:"level"`
	ProjectID    string         `json:"projectId,omitempty"`
	ResourceID   string         `json:"resourceId,omitempty"`
	ResourceName string         `json:"resourceName,omitempty"`
	ExpiresAt    *time.Time     `json:"expiresAt,omitempty"`
	Expired      bool           `json:"expired"`
	Inherited    bool           `json:"inherited,omitempty"`
	MadeBy       string         `json:"madeBy"`
	CreatedAt    time.Time      `json:"createdAt"`
}

// Resolve current names in batches. Neither names nor email addresses are saved in a grant.
func (h *Handler) grantViews(ctx context.Context, orgID, projectID string, grants []access.Grant) ([]grantView, error) {
	var subs, ids, resourceIDs []string
	for _, g := range grants {
		if g.ResourceID != "" {
			resourceIDs = append(resourceIDs, g.ResourceID)
		}
		if g.Principal.Type == "user" {
			subs = append(subs, g.Principal.ID)
		} else {
			ids = append(ids, g.Principal.ID)
		}
	}
	s := h.svc.orgRepo.Access()
	people := map[string]user.User{}
	if len(subs) != 0 {
		var users []user.User
		if err := s.Grants.DB().C("users").Find(ctx, pgdoc.M{"sub": pgdoc.M{"$in": subs}}, &users); err != nil {
			return nil, err
		}
		for _, u := range users {
			people[u.Sub] = u
		}
	}
	names := map[string]string{}
	if len(ids) != 0 {
		var groups []access.Group
		if err := s.Groups.Find(ctx, pgdoc.M{"organizationId": orgID, "_id": pgdoc.M{"$in": ids}}, &groups); err != nil {
			return nil, err
		}
		for _, group := range groups {
			names[group.ID] = group.Name
		}
	}
	servers, err := h.sharedServerRows(ctx, resourceIDs)
	if err != nil {
		return nil, err
	}
	serverNames := map[[2]string]string{}
	for i := range servers {
		if servers[i].project.OrganizationID == orgID {
			cr := &servers[i].server
			serverNames[[2]string{cr.ProjectID, cr.ID}] = cloudResourceName(cr)
		}
	}
	now := time.Now()
	out := make([]grantView, 0, len(grants))
	for _, g := range grants {
		principal := grantPrincipal{Principal: g.Principal}
		if g.Principal.Type == "user" {
			u := people[g.Principal.ID]
			principal.Name, principal.Email = u.FullName(), u.Email
		} else {
			principal.Name = names[g.Principal.ID]
		}
		out = append(out, grantView{ID: g.ID, Principal: principal, Level: g.Level, ProjectID: g.ProjectID,
			ResourceID: g.ResourceID, ResourceName: serverNames[[2]string{g.ProjectID, g.ResourceID}],
			ExpiresAt: g.ExpiresAt, Expired: g.ExpiresAt != nil && !g.ExpiresAt.After(now), Inherited: projectID != "" && g.ProjectID == "",
			MadeBy: g.MadeBy, CreatedAt: g.CreatedAt})
	}
	return out, nil
}
