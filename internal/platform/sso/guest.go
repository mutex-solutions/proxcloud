package sso

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// guest checks an exception to the verified-domain rule. A guest's address
// proves nothing outside the invitation, even with Trust Email on.
func (s *Service) guest(ctx context.Context, _ *snapshot, p *Provider, account *user.User, rc *httpx.RequestContext) (code, detail string) {
	if p.GuestAccess != GuestsInvited && p.GuestAccess != GuestsAll {
		return RefusedDomain, ""
	}
	tenant, ok := s.guestTenant(p)
	if !ok {
		return RefusedDomain, ""
	}
	claims := rc.Entra
	if claims == nil || claims.Tenant != tenant {
		return RefusedGuestProof, "tenant"
	}
	object := httpx.EntraGUID(claims.Object)
	if object == "" {
		return RefusedGuestProof, "object"
	}
	home := httpx.EntraGUID(claims.Home)
	if home == "" || home == tenant || home == httpx.EntraPersonalTenant {
		return RefusedGuestProof, "home"
	}

	var g *httpx.Guest
	switch {
	case account != nil && account.Guest != nil:
		g = account.Guest // keep the original invitation address, not the current profile address
		if g.OrganizationID != p.OrganizationID || g.TenantID != tenant || g.ObjectID != object || g.HomeTenantID != home {
			return RefusedIdPMismatch, ""
		}
	case account != nil:
		switch user.OrgAlias(account.SSOAlias) {
		case "":
			return RefusedGuestAccount, ""
		case p.Alias:
			return RefusedDomain, ""
		default:
			return RefusedIdPMismatch, ""
		}
	default:
		email := user.NormalEmail(rc.Email)
		if !claims.EmailOwner || email == "" || user.NormalEmail(claims.Email) != email {
			return RefusedGuestProof, "address"
		}
		// The snapshot can be a minute old. Never make a new binding on
		// a stale grant, or after another organization verified the domain.
		fresh, err := s.repo.ProviderForOrg(ctx, p.OrganizationID)
		if err != nil {
			return RefusedUnavailable, ""
		}
		if fresh == nil || fresh.Alias != p.Alias || !fresh.Active() {
			return RefusedIdPDisabled, ""
		}
		if retired, err := s.repo.aliasRetired(ctx, p.Alias); err != nil {
			return RefusedUnavailable, ""
		} else if retired {
			return RefusedIdPDisabled, ""
		}
		if fresh.GuestAccess != GuestsInvited && fresh.GuestAccess != GuestsAll {
			return RefusedDomain, ""
		}
		domain := domainOf(email)
		if domain == "" || s.isReserved(domain) {
			return RefusedDomain, ""
		}
		if owner, err := s.repo.VerifiedOwner(ctx, domain); err != nil {
			return RefusedUnavailable, ""
		} else if owner != "" {
			return RefusedDomain, ""
		}
		if fresh.GuestAccess == GuestsInvited {
			if invited, err := s.orgs.HasPendingInvite(ctx, p.OrganizationID, email); err != nil {
				return RefusedUnavailable, ""
			} else if !invited {
				return RefusedGuestInvite, ""
			}
		}
		g = &httpx.Guest{OrganizationID: p.OrganizationID, TenantID: tenant, ObjectID: object, HomeTenantID: home, Email: email}
	}
	// Long responses recheck the same context while handlers read it.
	if rc.Guest == nil || *rc.Guest != *g {
		rc.Guest = g
	}
	return "", ""
}
