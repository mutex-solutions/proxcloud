package org

import (
	"cmp"
	"context"
	"sort"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// OrganizationDto carries Organization plus a few extras.
// billingProfile (full object) is never set by the controller → omitted.
type OrganizationDto struct {
	ID                     string         `json:"id,omitempty"`
	Name                   string         `json:"name"`
	Description            string         `json:"description,omitempty"`
	BillingProfileID       string         `json:"billingProfileId,omitempty"`
	CustomInfo             map[string]any `json:"customInfo"`
	CreatedAt              *time.Time     `json:"createdAt,omitempty"`
	UpdatedAt              *time.Time     `json:"updatedAt,omitempty"`
	CurrentUserRole        string         `json:"currentUserRole,omitempty"`
	ProjectCount           int64          `json:"projectCount"`
	MemberCount            int64          `json:"memberCount"`
	CurrentUserPermissions []string       `json:"currentUserPermissions"`
	// SSOConfigured is told only to who manages the members: GET /organizations/{id}/sso is for role managers and makes a draft.
	SSOConfigured bool `json:"ssoConfigured,omitempty"`
	// Access is what GET /init/{projectId} says too, for somebody who sees no project of the organization.
	Access platformconfig.Access `json:"access"`
}

// MemberDto describes an organization member.
type MemberDto struct {
	Sub       string       `json:"sub"`
	FirstName string       `json:"firstName,omitempty"`
	LastName  string       `json:"lastName,omitempty"`
	Email     string       `json:"email,omitempty"`
	Role      string       `json:"role,omitempty"`
	Joined    *Joined      `json:"joined,omitempty"`
	Guest     *MemberGuest `json:"guest,omitempty"`
}

// MemberGuest is visible only in the organization that vouched for this guest.
type MemberGuest struct {
	HomeTenantID string `json:"homeTenantId"`
}

// toDto builds the org DTO with the per-user computed fields. An error is the caller's role or a count that could not be read:
// a page answers it, because a console told "no role" hides everything. The answer of a write that is done already leaves
// them out instead, or the caller would do it twice.
func (h *Handler) toDto(ctx context.Context, o *Organization, userSub string) (OrganizationDto, error) {
	ci := o.CustomInfo
	if ci == nil {
		ci = map[string]any{}
	}
	role, perms, err := h.policy.UserRole(ctx, userSub, o.ID)
	if perms == nil {
		perms = []string{}
	}
	sort.Strings(perms)
	members, merr := h.repo.Members(ctx, o.ID)
	projectCount, perr := h.repo.CountProjects(ctx, o.ID)
	var sso bool
	var serr error
	if rbac.Matches(perms, rbac.OrganizationManageMembers) {
		sso, serr = h.repo.ssoConfigured(ctx, o.ID)
	}
	access, _ := h.repo.AccessSwitches(ctx) // off when it cannot be read, as in /init
	return OrganizationDto{
		ID:                     o.ID,
		Name:                   o.Name,
		Description:            o.Description,
		BillingProfileID:       o.BillingProfileID,
		CustomInfo:             ci,
		CreatedAt:              o.CreatedAt,
		UpdatedAt:              o.UpdatedAt,
		CurrentUserRole:        role,
		ProjectCount:           projectCount,
		MemberCount:            int64(len(members)),
		CurrentUserPermissions: perms,
		SSOConfigured:          sso,
		Access:                 access,
	}, httpx.AccessUnchecked(cmp.Or(err, merr, perr, serr))
}
