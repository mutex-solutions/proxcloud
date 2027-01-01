package project

import (
	"context"
	"log/slog"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

// ActivateBillingProjects enables the projects waiting for a billing profile. Both
// direct activation and the billing callback use it; each project is best-effort.
func (h *Handler) ActivateBillingProjects(ctx context.Context, bpID string) error {
	s := h.svc
	orgs, err := s.orgRepo.FindAllByBillingProfileID(ctx, bpID)
	if err != nil {
		return err
	}
	orgIDs := make([]string, 0, len(orgs))
	for _, o := range orgs {
		orgIDs = append(orgIDs, o.ID)
	}
	projects, err := s.repo.AllByBillingProfile(ctx, bpID, orgIDs)
	if err != nil {
		return err
	}
	for i := range projects {
		selected := &projects[i]
		// Projects on another profile than their organization's default keep their memberships.
		p, err := s.prepareBillingActivation(ctx, selected, bpID, slices.Contains(orgIDs, selected.OrganizationID))
		if err != nil {
			slog.Error("activate: prepare project", "project", selected.ID, "err", err)
			continue
		}
		if p != nil {
			if err := h.EnableAndBootstrap(ctx, p); err != nil {
				slog.Error("activate: bootstrap", "project", p.ID, "err", err)
			}
		}
	}
	return nil
}

func (s *Service) prepareBillingActivation(ctx context.Context, selected *Project, bpID string, refreshMembers bool) (p *Project, err error) {
	load := s.repo.FindByID
	if refreshMembers {
		load = s.repo.findForUpdate
	}
	prepare := func(ctx context.Context) error {
		// An earlier project's bootstrap can take minutes. Never re-enable a project
		// that moved, was disabled by an operator, or is on its way out.
		current, err := load(ctx, selected.ID)
		if err != nil || current == nil || current.OrganizationID != selected.OrganizationID || !current.IsDisabled() || current.DisabledByOperator {
			return err
		}
		if payer, err := PayingProfileID(ctx, s.orgRepo, current); err != nil || payer != bpID {
			return err
		}
		if refreshMembers {
			members, err := s.orgRepo.Members(ctx, current.OrganizationID)
			if err != nil {
				return err
			}
			memberships := make([]Membership, 0, len(members))
			for _, m := range members {
				role := RoleMember
				switch m.Role() {
				case rbac.RoleOwner:
					role = RoleOwner
				case rbac.RoleBasic:
					role = current.memberRole(m.Sub)
					if role == "" {
						continue
					}
				}
				memberships = append(memberships, Membership{Sub: m.Sub, Role: role})
			}
			current.Memberships = memberships
			if err := s.repo.Save(ctx, current); err != nil {
				return err
			}
		}
		p = current
		return nil
	}
	// Keep organization roles and the project's explicit memberships stable until the save.
	// Release the locks before doing any provider work.
	if refreshMembers {
		err = s.orgRepo.InOrganization(ctx, selected.OrganizationID, prepare)
	} else {
		err = prepare(ctx)
	}
	return p, err
}
