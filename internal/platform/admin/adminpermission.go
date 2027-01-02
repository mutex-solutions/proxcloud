package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// adminpermission.go serves the MUTATIONS of the admin-permissions surface
// (/api/v1/admin/admin-permissions): grant / update-role / revoke. The reads on this surface
// (the bare admin-user list, and /available-permissions) are already registered in handler.go
// (listRaw "adminPermission" + availablePermissions) — NOT re-registered here.
//
// All three mutations gate on "admin:permission:manage" and go through assignRole. The audit middleware writes their event.
//
// Response shape: grant + update return a single AdminPermission object — the RAW
// AdminPermission domain (null fields omitted): {sub, email?, role?, pending, createdAt?, updatedAt?}.
// Note the id field is `sub` (stored as the `id`), so the JSON key is `sub`, NOT `id`. revoke
// returns "Successful operation" and keeps the row, with the role REVOKED.

const adminPermissionManagePerm = "admin:permission:manage"

// routeAdminPermission registers ONLY the admin-permission mutations. The
// reads (bare GET list, GET /available-permissions) are registered in handler.go and skipped here.
func (h *Handler) routeAdminPermission(r chi.Router) {
	r.Post("/admin-permissions", h.grantAdminPermission)
	r.Put("/admin-permissions/{userSub}", h.updateAdminPermission)
	r.Delete("/admin-permissions/{userSub}", h.revokeAdminPermission)
}

// grantAdminPermissionRequest is the grant request ({sub required, role}).
// `sub` is the e-mail address or the account ID of the person.
type grantAdminPermissionRequest struct {
	Sub  string `json:"sub"`
	Role string `json:"role"`
}

// updateAdminPermissionRequest is the update request ({role}).
type updateAdminPermissionRequest struct {
	Role string `json:"role"`
}

// adminPermissionView is the JSON shape of a saved AdminPermission (single response):
// email/role omitted when blank, pending always present. createdAt/updatedAt are managed by
// auditing (deferred here — they are nullable and omitted, which is the value an
// unseeded greenfield read would also show; the comparison harness masks any *At key regardless).
type adminPermissionView struct {
	Sub     string `json:"sub,omitempty"`
	Email   string `json:"email,omitempty"`
	Role    string `json:"role,omitempty"`
	Pending bool   `json:"pending"`
}

// assignRole gives the person id the role: the one place that writes the list of operators, under one lock, so that what is
// checked is what is changed. byEmail also finds the row by its e-mail address. create nil (a change or a revoke of a row)
// takes the row with that very id first and refuses somebody without one.
func (h *Handler) assignRole(r *http.Request, id, role string, byEmail bool, create func(ctx context.Context) (*AdminPermission, error)) (*AdminPermission, error) {
	var out *AdminPermission
	before := map[string]any{}
	err := h.repo.db.WithTx(r.Context(), func(ctx context.Context) error {
		if err := h.repo.db.LockXact(ctx, "admin-permissions"); err != nil {
			return err
		}
		// The caller's own role as it is now, which also ties their row to their account.
		if err := h.withinOwn(r.WithContext(ctx), "You do not have the required permission: ", adminPermissionManagePerm); err != nil {
			return err
		}
		rows, err := h.repo.operators(ctx)
		if err != nil {
			return err
		}
		email := ""
		if byEmail {
			email = id
		}
		if i := slices.IndexFunc(rows, func(ap AdminPermission) bool { return create == nil && ap.Sub == id }); i >= 0 {
			out = &rows[i]
		} else {
			out = findOperator(rows, id, email)
		}
		self := httpx.RC(ctx)
		if self.Sub != "" && (id == self.Sub || strings.EqualFold(id, self.Email) || out != nil && findOperator([]AdminPermission{*out}, self.Sub, "") != nil) {
			if role == revokedRole {
				return httpx.BadRequest("Cannot revoke your own admin access")
			}
			return httpx.BadRequest("Cannot change your own role")
		}
		if out == nil && create == nil {
			return httpx.NotFound(fmt.Sprintf("Admin permission not found for user: %s", id))
		}
		// An account that is refused under its own ID would stay refused: a grant to its address does not reach it.
		if other := shownOperator(rows, email); out == nil && other != nil && other.Role == revokedRole {
			return httpx.BadRequest(fmt.Sprintf("The account %s in the list has this e-mail address and no access. Change the role there, or give the role to the ID of another account", other.Sub))
		}
		if h.adminIssuer == "" && role != revokedRole { // a delete of the user takes the same lock to remove the grant
			if ended, err := h.repo.accountEnded(ctx, id); err != nil {
				return err
			} else if ended {
				return httpx.BadRequest("This account was deleted")
			}
		}
		wanted, known, err := h.repo.RolePermissions(ctx, role)
		if err != nil {
			return err
		}
		if role == "" || !known {
			return httpx.BadRequest(fmt.Sprintf("There is no operator role '%s'", role))
		}
		var held []string
		if out != nil {
			if held, _, err = h.repo.RolePermissions(ctx, out.Role); err != nil {
				return err
			}
			before["role"] = out.Role
		} else if h.adminIssuer != "" {
			held = []string{"admin:*"} // what an account without a row holds
		}
		if err := h.withinOwn(r.WithContext(ctx), "You can only give, change or revoke a role that holds no more than your own; an account that is not in the list holds every permission. You do not have the permission: ",
			append(held, wanted...)...); err != nil {
			return err
		}
		if out == nil {
			out, err = create(ctx)
			return err
		}
		out.Role = role
		return h.repo.UpdateAdminPermissionRole(ctx, out.Sub, role)
	})
	if err != nil {
		return nil, err
	}
	audit.RecordSnapshots(r.Context(), before, map[string]any{"operator": out.Sub, "role": role})
	return out, nil
}

// grantAdminPermission handles the grant (POST). Somebody who is in the list already gets the new role on their row. With an
// operator issuer the row is keyed by what the caller typed, because the platform's users are the customers' realm:
// Repo.Operator finds it when the person signs in. Without one the sub or e-mail address is a user's, as before.
func (h *Handler) grantAdminPermission(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, adminPermissionManagePerm) {
		return
	}
	var req grantAdminPermissionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	id := strings.TrimSpace(req.Sub)
	if id == "" {
		httpx.WriteError(w, httpx.BadRequest("sub is required: the e-mail address or the account ID of the operator"))
		return
	}
	// Such a name fits no account, and somebody who is not in the list holds every permission.
	if strings.ContainsFunc(id, func(c rune) bool { return unicode.IsSpace(c) || c == ',' || c == ';' }) {
		httpx.WriteError(w, httpx.BadRequest("sub names one person: an e-mail address or an account ID, without spaces, commas or semicolons"))
		return
	}
	if strings.Contains(id, "@") {
		id = strings.ToLower(id) // it is the id of the row
	}
	email, resolvedSub := id, ""
	if h.adminIssuer == "" {
		u, err := h.users.FindBySub(r.Context(), id)
		if err == nil && u == nil {
			u, err = h.users.FindByEmail(r.Context(), id)
		}
		if httpx.WriteError(w, err) {
			return
		}
		if u != nil {
			id, resolvedSub = u.Sub, u.Sub
		}
	}
	saved, err := h.assignRole(r, id, req.Role, h.adminIssuer != "", func(ctx context.Context) (*AdminPermission, error) {
		return h.repo.SaveAdminPermission(ctx, resolvedSub, email, req.Role)
	})
	if httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, adminPermissionToView(saved))
}

// operatorRowID is the id of the row in the path: an e-mail address arrives escaped.
func operatorRowID(r *http.Request) string {
	raw := chi.URLParam(r, "userSub")
	if id, err := url.PathUnescape(raw); err == nil {
		return id
	}
	return raw
}

// updateAdminPermission handles the role update (PUT /{userSub}): 404 for somebody who is not in the list.
func (h *Handler) updateAdminPermission(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, adminPermissionManagePerm) {
		return
	}
	var req updateAdminPermissionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	saved, err := h.assignRole(r, operatorRowID(r), req.Role, false, nil)
	if httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, adminPermissionToView(saved))
}

// revokeAdminPermission handles the revoke (DELETE /{userSub}). The row stays, with a role that gives nothing: without it the
// account would hold every permission. Somebody who is not in the list is a 404, not a success that changed nothing.
func (h *Handler) revokeAdminPermission(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, adminPermissionManagePerm) {
		return
	}
	if _, err := h.assignRole(r, operatorRowID(r), revokedRole, false, nil); httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, "Successful operation")
}

// adminPermissionToView maps a stored AdminPermission to its single-response JSON shape.
func adminPermissionToView(ap *AdminPermission) adminPermissionView {
	if ap == nil {
		return adminPermissionView{}
	}
	return adminPermissionView{Sub: ap.Sub, Email: ap.Email, Role: ap.Role, Pending: ap.Pending}
}
