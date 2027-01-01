package org

import (
	"context"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// RoleHandler serves the custom-role endpoints under
// /api/v1/organizations/{id}/roles. The {id}
// param name matches the org handler's so chi shares the param node.
type RoleHandler struct {
	roleSvc *RoleService
	orgSvc  *Service
	policy  *Policy
	users   *user.Repo
	audit   *audit.Service
}

func NewRoleHandler(roleSvc *RoleService, orgSvc *Service, policy *Policy, users *user.Repo, a *audit.Service) *RoleHandler {
	return &RoleHandler{roleSvc: roleSvc, orgSvc: orgSvc, policy: policy, users: users, audit: a}
}

// roleAudit emits an ORGANIZATION_ROLE event with what the role granted before and after (nil: there was, or is, none).
func (h *RoleHandler) roleAudit(sub, displayName, action, orgID, roleID, roleName string, before, after *Role) {
	state := func(r *Role) map[string]any {
		if r == nil {
			return nil
		}
		return map[string]any{"description": r.Description, "permissions": r.Permissions}
	}
	ev := audit.ClientUserEvent(sub, displayName)
	ev.EventContext = audit.ContextOrganization
	ev.Action = action
	ev.ResourceType = audit.ResourceOrganizationRole
	ev.ResourceID = roleID
	ev.ResourceDisplayName = roleName
	ev.Changes = audit.DiffSnapshots(state(before), state(after))
	ev.OrganizationID = orgID
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

func (h *RoleHandler) Routes(r chi.Router) {
	r.Get("/organizations/{id}/roles", h.listRoles)
	r.Get("/organizations/{id}/roles/permissions", h.listPermissions)
	r.Get("/organizations/{id}/roles/{roleId}", h.getRole)
	r.Post("/organizations/{id}/roles", h.createRole)
	r.Put("/organizations/{id}/roles/{roleId}", h.updateRole)
	r.Delete("/organizations/{id}/roles/{roleId}", h.deleteRole)
}

func (h *RoleHandler) fail(w http.ResponseWriter, err error) {
	httpx.WriteError(w, err)
}

// org loads the initialized user + the org (member-gated) + enforces a permission,
// returning (user, orgID, ok). On failure it has already written the response.
func (h *RoleHandler) org(w http.ResponseWriter, r *http.Request, permKey string) (*user.User, string, bool) {
	u, err := h.users.Require(r.Context(), httpx.RC(r.Context()).Sub)
	if err != nil {
		h.fail(w, err)
		return nil, "", false
	}
	id := chi.URLParam(r, "id")
	if _, err := h.orgSvc.GetOrganizationForUser(r.Context(), id, u.Sub); err != nil {
		h.fail(w, err)
		return nil, "", false
	}
	if err := h.policy.RequirePermission(r.Context(), u.Sub, id, permKey); err != nil {
		h.fail(w, err)
		return nil, "", false
	}
	return u, id, true
}

func (h *RoleHandler) listRoles(w http.ResponseWriter, r *http.Request) {
	_, orgID, ok := h.org(w, r, rbac.OrganizationRead)
	if !ok {
		return
	}
	dtos := []RoleDto{
		roleDtoFromStatic(rbac.RoleOwner),
		roleDtoFromStatic(rbac.RoleAdmin),
		roleDtoFromStatic(rbac.RoleMember),
	}
	access, _ := h.roleSvc.repo.AccessSwitches(r.Context())
	on := access.Grants
	if !on {
		var err error
		on, err = h.roleSvc.repo.members.Exists(r.Context(), pgdoc.M{"organizationId": orgID, "roles.0": rbac.RoleBasic})
		if err != nil {
			h.fail(w, err)
			return
		}
	}
	if on {
		dtos = append(dtos, roleDtoFromStatic(rbac.RoleBasic))
	}
	custom, err := h.roleSvc.ListByOrg(r.Context(), orgID)
	if err != nil {
		h.fail(w, err)
		return
	}
	for i := range custom {
		dtos = append(dtos, roleDtoFromRole(&custom[i]))
	}
	httpx.List(w, r, dtos)
}

func (h *RoleHandler) listPermissions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.org(w, r, rbac.OrganizationRead); !ok {
		return
	}
	httpx.List(w, r, rbac.AllPermissionMeta())
}

func (h *RoleHandler) getRole(w http.ResponseWriter, r *http.Request) {
	_, orgID, ok := h.org(w, r, rbac.OrganizationRead)
	if !ok {
		return
	}
	role, err := h.roleSvc.GetByID(r.Context(), orgID, chi.URLParam(r, "roleId"))
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, roleDtoFromRole(role))
}

// writeRole checks the caller and both sides of the grant under the member lock.
// InsertRole and ChangeRole join this transaction, including the service's validation.
func (h *RoleHandler) writeRole(ctx context.Context, sub, orgID, roleID string, grants []string, write func(context.Context) error) (*Role, error) {
	var before *Role
	err := h.roleSvc.repo.memberTx(ctx, orgID, func(ctx context.Context) error {
		if err := h.policy.RequirePermission(ctx, sub, orgID, rbac.OrganizationManageRoles); err != nil {
			return err
		}
		if roleID != "" {
			role, err := h.roleSvc.repo.FindRoleByID(ctx, roleID)
			if err != nil {
				return httpx.AccessUnchecked(err)
			}
			if err := roleInOrg(role, orgID); err != nil {
				return err
			}
			before = role
			grants = slices.Concat(grants, existingRolePermissions(role.Name, role.Permissions))
		}
		if err := h.policy.RequirePermissionsWithinOwn(ctx, sub, orgID, grants); err != nil {
			return err
		}
		return write(ctx)
	})
	return before, err
}

func (h *RoleHandler) createRole(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.org(w, r, rbac.OrganizationManageRoles)
	if !ok {
		return
	}
	var req struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Permissions []string `json:"permissions"`
	}
	if !httpx.Decode(w, r, &req) {
		return
	}
	var role *Role
	_, err := h.writeRole(r.Context(), u.Sub, orgID, "", req.Permissions, func(ctx context.Context) (err error) {
		role, err = h.roleSvc.Create(ctx, orgID, req.Name, req.Description, req.Permissions)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	h.roleAudit(u.Sub, u.FullName(), audit.ActionCreate, orgID, role.ID, role.Name, nil, role)
	httpx.OK(w, roleDtoFromRole(role))
}

func (h *RoleHandler) updateRole(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.org(w, r, rbac.OrganizationManageRoles)
	if !ok {
		return
	}
	var req struct {
		Description *string  `json:"description"`
		Permissions []string `json:"permissions"`
	}
	if !httpx.DecodeOptional(w, r, &req) {
		return
	}
	roleID := chi.URLParam(r, "roleId")
	// The console echoes permissions with every description. Never write that echo
	// back over a change that commits while we wait for the member lock.
	if req.Permissions != nil {
		cur, err := h.roleSvc.GetByID(r.Context(), orgID, roleID)
		if err != nil {
			h.fail(w, httpx.AccessUnchecked(err))
			return
		}
		if samePermissions(req.Permissions, cur.Permissions) {
			req.Permissions = nil
		}
	}
	var role *Role
	cur, err := h.writeRole(r.Context(), u.Sub, orgID, roleID, req.Permissions, func(ctx context.Context) (err error) {
		role, err = h.roleSvc.Update(ctx, roleID, orgID, req.Description, req.Permissions)
		return err
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	h.roleAudit(u.Sub, u.FullName(), audit.ActionUpdate, role.OrganizationID, role.ID, role.Name, cur, role)
	httpx.OK(w, roleDtoFromRole(role))
}

// samePermissions compares two lists of patterns as sets.
func samePermissions(a, b []string) bool {
	within := func(a, b []string) bool {
		return !slices.ContainsFunc(a, func(p string) bool { return !slices.Contains(b, p) })
	}
	return within(a, b) && within(b, a)
}

func (h *RoleHandler) deleteRole(w http.ResponseWriter, r *http.Request) {
	u, orgID, ok := h.org(w, r, rbac.OrganizationManageRoles)
	if !ok {
		return
	}
	roleID := chi.URLParam(r, "roleId")
	role, err := h.writeRole(r.Context(), u.Sub, orgID, roleID, nil, func(ctx context.Context) error {
		return h.roleSvc.Delete(ctx, roleID, orgID)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	h.roleAudit(u.Sub, u.FullName(), audit.ActionDelete, orgID, roleID, role.Name, role, nil)
	httpx.OK(w, "Successful operation")
}
