package org

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type Service struct {
	repo        *Repo
	billing     *billing.Repo
	platformcfg *platformconfig.Repo // organization-provisioning-quota (default config); nil-safe
}

func NewService(repo *Repo, b *billing.Repo, pc *platformconfig.Repo) *Service {
	return &Service{repo: repo, billing: b, platformcfg: pc}
}

// CreateOrganization:
// quota gate → save org → add creator as OWNER → create a BillingProfile
// (owner-populated) → set its id → save.
func (s *Service) CreateOrganization(ctx context.Context, creator *user.User, name, description string) (*Organization, error) {
	name, err := httpx.Name(name)
	if err != nil {
		return nil, err
	}
	quota, err := s.organizationsQuota(ctx) // before the transaction, which a missing table would abort
	if err != nil {
		return nil, err
	}
	o := &Organization{Name: name, Description: description, CustomInfo: map[string]any{}}
	err = s.repo.createFor(ctx, creator.Sub, func(ctx context.Context) error {
		exceeded, err := s.quotaReached(ctx, creator.Sub, quota)
		if err != nil {
			return err
		}
		if exceeded {
			return httpx.BadRequest("Your organizations limit has been reached")
		}
		if _, err := s.repo.Insert(ctx, o); err != nil {
			return err
		}
		_, err = s.repo.AddMember(ctx, o.ID, creator.Sub, rbac.RoleOwner)
		return err
	})
	if err != nil {
		return nil, err
	}
	bpID, err := s.billing.CreateForOrganization(ctx, o.ID, billing.Owner{
		Sub: creator.Sub, Email: creator.Email, FirstName: creator.FirstName,
		LastName: creator.LastName, FullName: creator.FullName(),
	})
	if err != nil {
		return nil, err
	}
	o.BillingProfileID = bpID
	if err := s.repo.Save(ctx, o); err != nil {
		return nil, err
	}
	return o, nil
}

// CanCreateOrganization reports whether the user may self-create another organization
// under the platform org-provisioning quota — the read the client onboarding/UI gates on
// (same check CreateOrganization enforces, so the form and the API can't disagree).
func (s *Service) CanCreateOrganization(ctx context.Context, sub string) (bool, error) {
	quota, err := s.organizationsQuota(ctx)
	if err != nil {
		return false, err
	}
	exceeded, err := s.quotaReached(ctx, sub, quota)
	return !exceeded, err
}

// organizationsQuota gates self-service org creation on the platform
// default config's organizationProvisioningQuota: when enabled, a user may OWN
// at most `limit` organizations (0 = self-service creation off — operators
// create orgs and assign members). Disabled/absent = nil, unlimited (the default).
func (s *Service) organizationsQuota(ctx context.Context) (*platformconfig.ProvisioningQuota, error) {
	if s.platformcfg == nil {
		return nil, nil
	}
	cfg, err := s.platformcfg.FindDefault(ctx)
	if err != nil || cfg == nil || cfg.OrganizationProvisioningQuota == nil || !cfg.OrganizationProvisioningQuota.Enabled {
		return nil, err
	}
	return cfg.OrganizationProvisioningQuota, nil
}

// quotaReached reports whether sub has used up the quota (nil = unlimited). Memberships in orgs the
// user does not own never count against it.
func (s *Service) quotaReached(ctx context.Context, sub string, quota *platformconfig.ProvisioningQuota) (bool, error) {
	if quota == nil {
		return false, nil
	}
	ms, err := s.repo.MembersForSub(ctx, sub)
	if err != nil {
		return false, err
	}
	owned := 0
	for _, m := range ms {
		if m.Role() == rbac.RoleOwner {
			owned++
		}
	}
	return owned >= quota.Limit, nil
}

func (s *Service) GetOrganization(ctx context.Context, id string) (*Organization, error) {
	o, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, httpx.NotFound("Organization not found")
	}
	return o, nil
}

// FindOrganization returns the org by id, or (nil,nil) if absent — lets a caller supply
// its own not-found answer (e.g. the order read, which answers 404 either way).
func (s *Service) FindOrganization(ctx context.Context, id string) (*Organization, error) {
	return s.repo.FindByID(ctx, id)
}

// GetOrganizationForUser: 404 if missing, 400 if the user is not a member.
func (s *Service) GetOrganizationForUser(ctx context.Context, id, userSub string) (*Organization, error) {
	o, err := s.GetOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	m, err := s.repo.FindMember(ctx, id, userSub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if m == nil {
		return nil, httpx.BadRequest("User is not a member of this organization")
	}
	return o, nil
}

// GetOrganizationForBillingProfile resolves the organization that owns a billing profile (the
// profile's organizationId) for a caller who is a member of it: the one organization every route
// of a profile asks. Another organization an operator has set to pay with the profile opens
// nothing of it. A missing profile, a missing owner and a non-member all yield 404 "Billing
// Profile not found" (capital P, no 400).
func (s *Service) GetOrganizationForBillingProfile(ctx context.Context, bpID, userSub string) (*Organization, error) {
	notFound := httpx.NotFound("Billing Profile not found")
	bp, err := s.billing.FindByIDReadOnly(ctx, bpID)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if bp == nil || bp.OrganizationID == "" {
		return nil, notFound
	}
	o, err := s.repo.FindByID(ctx, bp.OrganizationID)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if o == nil {
		return nil, notFound
	}
	m, err := s.repo.FindMember(ctx, o.ID, userSub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if m == nil {
		return nil, notFound
	}
	return o, nil
}

// Members returns an org's members (delegate for the billing-profile create flow,
// which resolves the org OWNER to populate a new profile).
func (s *Service) Members(ctx context.Context, orgID string) ([]Member, error) {
	return s.repo.Members(ctx, orgID)
}

func (s *Service) GetOrganizationsForUser(ctx context.Context, userSub string) ([]Organization, error) {
	ids, err := s.repo.OrgIDsForSub(ctx, userSub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if len(ids) == 0 {
		return []Organization{}, nil
	}
	return s.repo.FindByIDs(ctx, ids)
}

// UpdateOrganization sets the name (httpx.Name) and the description; "" leaves either as it is.
func (s *Service) UpdateOrganization(ctx context.Context, id, userSub, name, description string) (*Organization, error) {
	o, err := s.GetOrganizationForUser(ctx, id, userSub)
	if err != nil {
		return nil, err
	}
	m, err := s.repo.FindMember(ctx, id, userSub)
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	if m == nil || !(m.Role() == rbac.RoleAdmin || m.Role() == rbac.RoleOwner) {
		return nil, httpx.BadRequest("User must be an owner or admin to update organization")
	}
	if name != "" {
		if o.Name, err = httpx.Name(name); err != nil {
			return nil, err
		}
	}
	if description != "" {
		o.Description = description
	}
	if err := s.repo.Save(ctx, o); err != nil {
		return nil, err
	}
	return o, nil
}

func (s *Service) DeleteOrganization(ctx context.Context, id, userSub string) error {
	_, err := s.GetOrganizationForUser(ctx, id, userSub)
	if err != nil {
		return err
	}
	m, err := s.repo.FindMember(ctx, id, userSub)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if m == nil || m.Role() != rbac.RoleOwner {
		return httpx.BadRequest("Only organization owner can delete the organization")
	}
	_, err = s.repo.DeleteOrganization(ctx, id)
	return err
}
