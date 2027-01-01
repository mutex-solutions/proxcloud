package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Groups of organization members. The routes are here and not in org: adding a person gives them every grant of the
// group, and only the project policy can say who may give the ones at a project.

const (
	maxAccessGroups       = 50  // per organization
	maxAccessGroupMembers = 200 // per group
)

func (h *Handler) accessGroupRoutes(r chi.Router) {
	r.Get("/organizations/{id}/groups", h.accessGroupList)
	r.Post("/organizations/{id}/groups", h.accessGroupCreate)
	r.Patch("/organizations/{id}/groups/{groupId}", h.accessGroupUpdate)
	r.Delete("/organizations/{id}/groups/{groupId}", h.accessGroupDelete)
	r.Get("/organizations/{id}/groups/{groupId}/members", h.accessGroupMemberList)
	r.Post("/organizations/{id}/groups/{groupId}/members", h.accessGroupMemberAdd)
	r.Delete("/organizations/{id}/groups/{groupId}/members/{sub}", h.accessGroupMemberRemove)
}

type accessGroupView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	IDPGroup    string    `json:"idpGroup,omitempty"`
	IDPAlias    string    `json:"-"`
	MemberCount int       `json:"memberCount"`
	GrantCount  int       `json:"grantCount"`
	MadeBy      string    `json:"madeBy,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

type accessGroupMemberView struct {
	Sub        string     `json:"sub"`
	Name       string     `json:"name"`
	Email      string     `json:"email"`
	SignedInAt *time.Time `json:"signedInAt,omitempty"`
	Lapsed     bool       `json:"lapsed"`
	AddedBy    string     `json:"addedBy"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// accessGroups lists the groups of an organization, or the one with groupID. Like access.Store, it counts only people
// whose membership is the current one: an older version may have removed somebody without knowing these tables.
func (h *Handler) accessGroups(ctx context.Context, orgID, groupID string) ([]accessGroupView, error) {
	store := h.svc.orgRepo.Access()
	db := store.Groups.DB()
	rows, err := db.QueryTables(ctx, []*pgdoc.Store{store.Groups, store.Members, store.Grants, db.C("organization_members")}, `SELECT g.id, g.doc, coalesce(g.doc->>'idpAlias', ''),
			(SELECT count(*) FROM "access_group_members" m JOIN "organization_members" o ON o.id = m.doc->>'membershipId'
			  WHERE m.doc->>'groupId' = g.id AND o.doc->>'organizationId' = $1),
			(SELECT count(*) FROM "access_grants" a WHERE a.doc->>'organizationId' = $1
			  AND a.doc->'principal'->>'type' = 'group' AND a.doc->'principal'->>'id' = g.id)
		FROM "access_groups" g WHERE g.doc->>'organizationId' = $1 AND ($2 = '' OR g.id = $2)
		ORDER BY lower(g.doc->>'name'), g.id`, orgID, groupID)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	defer rows.Close()
	var out []accessGroupView
	for rows.Next() {
		var id string
		var g accessGroupView
		if err := rows.Scan(&id, &g, &g.IDPAlias, &g.MemberCount, &g.GrantCount); err != nil {
			return nil, httpx.AccessUnchecked(err)
		}
		g.ID = id
		out = append(out, g)
	}
	return out, httpx.AccessUnchecked(rows.Err())
}

// accessGroup answers 404 also for a group of another organization.
func (h *Handler) accessGroup(ctx context.Context, orgID, groupID string) (accessGroupView, error) {
	groups, err := h.accessGroups(ctx, orgID, groupID)
	if err != nil {
		return accessGroupView{}, err
	}
	if groupID == "" || len(groups) == 0 {
		return accessGroupView{}, httpx.NotFound("Group not found")
	}
	return groups[0], nil
}

// accessGroupMembers lists the people of a group, or only sub.
func (h *Handler) accessGroupMembers(ctx context.Context, orgID, groupID, sub string) ([]accessGroupMemberView, error) {
	members := h.svc.orgRepo.Access().Members
	db := members.DB()
	rows, err := db.QueryTables(ctx, []*pgdoc.Store{members, db.C("organization_members"), db.C("users")}, `SELECT m.doc, coalesce(u.doc, '{}')
		FROM "access_group_members" m
		JOIN "organization_members" o ON o.id = m.doc->>'membershipId' AND o.doc->>'organizationId' = $1
		LEFT JOIN "users" u ON u.doc->>'sub' = m.doc->>'sub'
		WHERE m.doc->>'organizationId' = $1 AND m.doc->>'groupId' = $2 AND ($3 = '' OR m.doc->>'sub' = $3)
		ORDER BY lower(u.doc->>'email'), m.id`, orgID, groupID, sub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	defer rows.Close()
	var out []accessGroupMemberView
	now := time.Now()
	for rows.Next() {
		var m accessGroupMemberView
		var u user.User
		if err := rows.Scan(&m, &u); err != nil {
			return nil, httpx.AccessUnchecked(err)
		}
		m.Name, m.Email = u.FullName(), u.Email
		m.Lapsed = access.Lapsed(m.SignedInAt, now)
		out = append(out, m)
	}
	return out, httpx.AccessUnchecked(rows.Err())
}

// accessGroupCaller is the caller with a right in the organization of the path. An outsider gets the 404 of no organization.
func (h *Handler) accessGroupCaller(w http.ResponseWriter, r *http.Request, key string) (u *user.User, orgID string, ok bool) {
	if u, ok = h.principal(w, r); !ok {
		return nil, "", false
	}
	orgID = chi.URLParam(r, "id")
	_, err := h.orgSvc.GetOrganizationForUser(r.Context(), orgID, u.Sub)
	if err == nil {
		err = h.policy.RequireOrgPermission(r.Context(), u.Sub, orgID, key)
	}
	return u, orgID, !httpx.WriteError(w, err)
}

// writeAccessGroup runs write under the lock every grant and group of the organization is written under, so that "add a
// person" and "give the group more" cannot pass each other. It asks for the right and the switch there, and commits the
// audit event with the change. write names what it changed in the event; without a ResourceID nothing was.
func (h *Handler) writeAccessGroup(ctx context.Context, u *user.User, orgID, action, resource string, write func(context.Context, *audit.AuditEvent) error) error {
	if err := h.svc.orgRepo.Access().Groups.DB().C("auditEvent").Ensure(ctx); err != nil {
		return err
	}
	return h.svc.orgRepo.InOrganization(ctx, orgID, func(ctx context.Context) error {
		if err := h.policy.RequireOrgPermission(ctx, u.Sub, orgID, rbac.OrganizationManageMembers); err != nil {
			return err
		}
		if action != audit.ActionDelete {
			if on, err := h.svc.AccessSwitches(ctx); err != nil {
				return httpx.AccessUnchecked(err)
			} else if !on.Grants {
				return httpx.Forbidden("Access grants and groups are not switched on")
			}
		}
		ev := projectEvent(u)
		ev.EventContext, ev.OrganizationID = audit.ContextOrganization, orgID
		ev.Action, ev.ResourceType, ev.Outcome = action, resource, audit.OutcomeSuccess
		if err := write(ctx, &ev); err != nil || ev.ResourceID == "" {
			return err
		}
		return h.audit.Log(ctx, ev)
	})
}

// mayGiveGroup asks whether the actor may give every grant of the group that has not ended: whoever comes into the group
// gets them all. Otherwise the manager of one project could let a person into another one through a group.
func (h *Handler) mayGiveGroup(ctx context.Context, actorSub, orgID, groupID string) error {
	grants, err := h.svc.orgRepo.Access().GrantsOfGroup(ctx, orgID, groupID)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, g := range grants {
		if !(rbac.Grant{ExpiresAt: g.ExpiresAt}).Active(now) {
			continue // making it count again is a new grant, with a check of its own
		}
		if g.ProjectID == "" {
			if err := h.policy.org.MayGive(ctx, actorSub, orgID, g.Level); err != nil {
				return err
			}
			continue
		}
		p, err := h.svc.repo.FindByID(ctx, g.ProjectID)
		if err != nil {
			return httpx.AccessUnchecked(err)
		}
		if p == nil || p.OrganizationID != orgID {
			continue // such a grant gives nothing
		}
		err = h.policy.MayGive(ctx, actorSub, p, g.Level)
		var he *httpx.HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			// The actor does not see the project, so they learn what they lack and not where.
			return httpx.Forbidden("This group gives access that you cannot give: " + rbac.Description(rbac.ProjectManageMembers)).
				WithDetails(rbac.Decision{Code: rbac.CodePermissionMissing}.Refusal(rbac.ProjectManageMembers, nil, nil))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// MayGiveMapped checks delegation when an SSO change can bring new people into mapped groups.
func (h *Handler) MayGiveMapped(ctx context.Context, actorSub, orgID string) error {
	groups, err := h.svc.orgRepo.Access().MappedGroups(ctx, orgID)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	for _, g := range groups {
		if err := h.mayGiveGroup(ctx, actorSub, orgID, g.ID); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) mappingAlias(ctx context.Context, actorSub, orgID, groupID, idpGroup string) (string, error) {
	if idpGroup == "" {
		return "", nil
	}
	alias, err := sso.NewRepo(h.svc.orgRepo.Access().Groups.DB()).ProviderAliasForMapping(ctx, orgID)
	if err != nil {
		return "", err
	}
	return alias, h.mayGiveGroup(ctx, actorSub, orgID, groupID)
}

func (h *Handler) accessGroupList(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationRead)
	if !ok {
		return
	}
	groups, err := h.accessGroups(r.Context(), orgID, "")
	if err != nil {
		h.fail(w, err)
		return
	}
	manager, err := h.policy.org.HasPermission(r.Context(), u.Sub, orgID, rbac.OrganizationManageMembers)
	if err != nil {
		h.fail(w, err)
		return
	}
	for i := range groups {
		if !manager { // names and counts only
			groups[i].MadeBy, groups[i].IDPGroup = "", ""
		}
	}
	httpx.List(w, r, groups)
}

type accessGroupRequest struct {
	Name     *string `json:"name"`
	IDPGroup *string `json:"idpGroup"`
}

// read checks the body. A nil name is one that was not sent.
func (req *accessGroupRequest) read(w http.ResponseWriter, r *http.Request) bool {
	if !httpx.Decode(w, r, req) {
		return false
	}
	if req.IDPGroup != nil && (utf8.RuneCountInString(*req.IDPGroup) > 256 || strings.ContainsAny(*req.IDPGroup, "\x00\r\n\v\f\u0085\u2028\u2029")) {
		return !httpx.WriteError(w, httpx.BadRequest("idpGroup must be one line of at most 256 characters"))
	}
	if req.Name == nil {
		return true
	}
	name, err := httpx.Name(*req.Name)
	*req.Name = name
	return !httpx.WriteError(w, err)
}

func groupNameFree(groups []accessGroupView, name, exceptID string) error {
	if slices.ContainsFunc(groups, func(g accessGroupView) bool { return g.ID != exceptID && strings.EqualFold(g.Name, name) }) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The organization already has a group with this name.")
	}
	return nil
}

func (h *Handler) accessGroupCreate(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationManageMembers)
	if !ok {
		return
	}
	var req accessGroupRequest
	if !req.read(w, r) {
		return
	}
	if req.Name == nil {
		h.fail(w, httpx.BadRequest("A group needs a name"))
		return
	}
	g := access.Group{ID: "grp_" + pgdoc.NewID(), OrganizationID: orgID, Name: *req.Name, MadeBy: u.Sub, CreatedAt: time.Now().UTC()}
	err := h.writeAccessGroup(r.Context(), u, orgID, audit.ActionCreate, audit.ResourceAccessGroup, func(ctx context.Context, ev *audit.AuditEvent) error {
		groups, err := h.accessGroups(ctx, orgID, "")
		if err != nil {
			return err
		}
		if err := groupNameFree(groups, g.Name, ""); err != nil {
			return err
		}
		if len(groups) >= maxAccessGroups {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("An organization can have at most %d groups.", maxAccessGroups))
		}
		if req.IDPGroup != nil {
			g.IDPGroup = *req.IDPGroup
			if g.IDPAlias, err = h.mappingAlias(ctx, u.Sub, orgID, g.ID, g.IDPGroup); err != nil {
				return err
			}
		}
		ev.ResourceID, ev.ResourceDisplayName = g.ID, g.Name
		_, err = h.svc.orgRepo.Access().Groups.InsertOne(ctx, g)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, accessGroupView{ID: g.ID, Name: g.Name, IDPGroup: g.IDPGroup, MadeBy: g.MadeBy, CreatedAt: g.CreatedAt})
}

func (h *Handler) accessGroupUpdate(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationManageMembers)
	if !ok {
		return
	}
	var req accessGroupRequest
	if !req.read(w, r) {
		return
	}
	id := chi.URLParam(r, "groupId")
	var g accessGroupView
	err := h.writeAccessGroup(r.Context(), u, orgID, audit.ActionUpdate, audit.ResourceAccessGroup, func(ctx context.Context, ev *audit.AuditEvent) (err error) {
		if g, err = h.accessGroup(ctx, orgID, id); err != nil {
			return err
		}
		store := h.svc.orgRepo.Access()
		was := g
		set := pgdoc.M{}
		var unset []string
		if req.Name != nil && *req.Name != g.Name {
			groups, err := h.accessGroups(ctx, orgID, "")
			if err != nil {
				return err
			}
			if err := groupNameFree(groups, *req.Name, id); err != nil {
				return err
			}
			g.Name = *req.Name
			set["name"] = g.Name
		}
		if req.IDPGroup != nil {
			g.IDPGroup = *req.IDPGroup
			if g.IDPAlias, err = h.mappingAlias(ctx, u.Sub, orgID, id, g.IDPGroup); err != nil {
				return err
			}
			if g.IDPGroup != was.IDPGroup || g.IDPAlias != was.IDPAlias {
				if _, err := store.Members.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "groupId": id}); err != nil {
					return err
				}
				g.MemberCount = 0
				if g.IDPGroup == "" {
					unset = []string{"idpGroup", "idpAlias"}
				} else {
					set["idpGroup"], set["idpAlias"] = g.IDPGroup, g.IDPAlias
				}
			}
		}
		if len(set)+len(unset) == 0 {
			return nil
		}
		ev.ResourceID, ev.ResourceDisplayName = id, g.Name
		ev.Changes = audit.DiffSnapshots(map[string]any{"name": was.Name, "idpGroup": was.IDPGroup}, map[string]any{"name": g.Name, "idpGroup": g.IDPGroup})
		_, err = store.Groups.SetByID(ctx, id, set, unset)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, g)
}

func (h *Handler) accessGroupDelete(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationManageMembers)
	if !ok {
		return
	}
	id := chi.URLParam(r, "groupId")
	err := h.writeAccessGroup(r.Context(), u, orgID, audit.ActionDelete, audit.ResourceAccessGroup, func(ctx context.Context, ev *audit.AuditEvent) error {
		g, err := h.accessGroup(ctx, orgID, id)
		if err != nil {
			return err
		}
		store := h.svc.orgRepo.Access()
		grants, err := store.Grants.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "principal.type": "group", "principal.id": id})
		if err != nil {
			return err
		}
		members, err := store.Members.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "groupId": id})
		if err != nil {
			return err
		}
		ev.ResourceID, ev.ResourceDisplayName = id, g.Name
		ev.ResourceMetadata = map[string]any{"members": members, "grants": grants}
		_, err = store.Groups.DeleteByID(ctx, id)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{})
}

func (h *Handler) accessGroupMemberList(w http.ResponseWriter, r *http.Request) {
	_, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationManageMembers)
	if !ok {
		return
	}
	g, err := h.accessGroup(r.Context(), orgID, chi.URLParam(r, "groupId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	people, err := h.accessGroupMembers(r.Context(), orgID, g.ID, "")
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.List(w, r, people)
}

func (h *Handler) accessGroupMemberAdd(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationManageMembers)
	if !ok {
		return
	}
	var req struct {
		Sub string `json:"sub"`
	}
	if !httpx.Decode(w, r, &req) {
		return
	}
	if req.Sub == "" {
		h.fail(w, httpx.BadRequest("sub is required"))
		return
	}
	id := chi.URLParam(r, "groupId")
	var added accessGroupMemberView
	err := h.writeAccessGroup(r.Context(), u, orgID, audit.ActionCreate, audit.ResourceAccessGroupMember, func(ctx context.Context, ev *audit.AuditEvent) error {
		g, err := h.accessGroup(ctx, orgID, id)
		if err != nil {
			return err
		}
		if g.IDPGroup != "" {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The identity provider fills this group")
		}
		m, err := h.svc.orgRepo.FindMember(ctx, orgID, req.Sub)
		if err != nil {
			return httpx.AccessUnchecked(err)
		}
		if m == nil {
			return httpx.NotFound("User is not a member of this organization")
		}
		if m.Sub == u.Sub {
			return httpx.Forbidden("You cannot add yourself to a group")
		}
		if err := h.mayGiveGroup(ctx, u.Sub, orgID, id); err != nil {
			return err
		}
		people, err := h.accessGroupMembers(ctx, orgID, id, m.Sub)
		if err != nil {
			return err
		}
		if len(people) > 0 {
			added = people[0]
			return nil
		}
		if g.MemberCount >= maxAccessGroupMembers {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf("A group can have at most %d people.", maxAccessGroupMembers))
		}
		person, err := h.users.FindBySub(ctx, m.Sub)
		if err != nil {
			return err
		}
		row := access.GroupMember{ID: id + "/" + m.ID, OrganizationID: orgID, GroupID: id, Sub: m.Sub, MembershipID: m.ID, AddedBy: u.Sub, CreatedAt: time.Now().UTC()}
		added = accessGroupMemberView{Sub: row.Sub, AddedBy: row.AddedBy, CreatedAt: row.CreatedAt}
		if person != nil {
			added.Name, added.Email = person.FullName(), person.Email
		}
		ev.ResourceID, ev.ResourceDisplayName = id, g.Name
		ev.ResourceMetadata = org.MemberSnapshot(m.Sub, person)
		_, err = h.svc.orgRepo.Access().Members.InsertOne(ctx, row)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, added)
}

func (h *Handler) accessGroupMemberRemove(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.accessGroupCaller(w, r, rbac.OrganizationManageMembers)
	if !ok {
		return
	}
	id, sub := chi.URLParam(r, "groupId"), chi.URLParam(r, "sub")
	err := h.writeAccessGroup(r.Context(), u, orgID, audit.ActionDelete, audit.ResourceAccessGroupMember, func(ctx context.Context, ev *audit.AuditEvent) error {
		g, err := h.accessGroup(ctx, orgID, id)
		if err != nil {
			return err
		}
		if g.IDPGroup != "" {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The identity provider fills this group")
		}
		m, err := h.svc.orgRepo.FindMember(ctx, orgID, sub)
		if err != nil {
			return httpx.AccessUnchecked(err)
		}
		var n int64
		if m != nil { // a row of an earlier membership puts nobody in the group
			n, err = h.svc.orgRepo.Access().Members.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "groupId": id, "membershipId": m.ID})
			if err != nil {
				return err
			}
		}
		if n == 0 {
			return httpx.NotFound("The user is not in this group")
		}
		person, err := h.users.FindBySub(ctx, sub)
		if err != nil {
			return err
		}
		ev.ResourceID, ev.ResourceDisplayName = id, g.Name
		ev.ResourceMetadata = org.MemberSnapshot(sub, person)
		return nil
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{})
}
