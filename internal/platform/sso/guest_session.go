package sso

import (
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (s *Service) guestSession(snap *snapshot, rc *httpx.RequestContext, account *user.User) string {
	if account != nil && account.Guest != nil {
		alias := user.OrgAlias(account.SSOAlias)
		if !rc.PAT {
			if alias == "" || rc.IdP != alias {
				return RefusedIdPMismatch
			}
			return ""
		}
		p := snap.byAlias[alias]
		if p == nil || !p.Active() || p.GuestAccess == "" {
			return RefusedDomain
		}
		if _, ok := s.guestTenant(p); !ok {
			return RefusedDomain
		}
	}
	// An account that never completed Entra sign-in must not become a regular account
	// by switching to a password or realm-wide provider while it still has those claims.
	if account == nil && rc.Entra != nil && user.OrgAlias(rc.IdP) == "" {
		if len(snap.byAlias) == 0 { // the last configured Entra provider is being removed
			return RefusedIdPMismatch
		}
		for _, p := range snap.byAlias {
			if tenant, ok := s.guestTenant(p); ok && tenant == rc.Entra.Tenant {
				return RefusedIdPMismatch
			}
		}
	}
	return ""
}
