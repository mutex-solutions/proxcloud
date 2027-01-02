package sso

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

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
		if rc.Guest == nil { // a token can make others: user.Repo.GrantToGuest must know whose this request was
			rc.Guest = account.Guest
		}
	}
	// An account that never completed Entra sign-in must not become a regular account
	// by switching to a password or realm-wide provider while it still has those claims.
	if account == nil && rc.Entra != nil && user.OrgAlias(rc.IdP) == "" {
		if _, ok := snap.tenants[rc.Entra.Tenant]; ok {
			return RefusedIdPMismatch
		}
	}
	return ""
}

// FirstSight runs before the first row of a person is written (user.Repo.SetFirstSight). In a session that no organization's
// provider opened, the token may call an address verified although only such a provider said so (Trust Email), to a guest or
// to anybody else whom the guard refused. The mark of the provider on the Keycloak account tells (EnsureOriginMapper): while
// the provider exists the person is refused, unless it speaks for the address's domain. When it is gone, the proof goes too:
// the account starts unconfirmed as of now, so that no token of before confirms it. It reads the database and Keycloak, not
// the cached rules, which may be older than the provider.
func (s *Service) FirstSight(ctx context.Context, c *user.Claims) error {
	if !c.EmailVerified || user.OrgAlias(c.IdP) != "" {
		return nil
	}
	providers, err := s.repo.AllProviders(ctx)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if !slices.ContainsFunc(providers, func(p Provider) bool { return p.Configured() }) {
		if retired, err := s.repo.retiredAliases(ctx); err != nil || len(retired) == 0 {
			return httpx.AccessUnchecked(err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	unavailable := func(err error) error {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, RefusedUnavailable).WithCause(err)
	}
	account, err := s.kc.account(ctx, c.Sub)
	if err != nil {
		return unavailable(err)
	}
	if account != nil && account.verified {
		origin, err := s.originOf(ctx, account, c.Sub, providers)
		if err != nil {
			return unavailable(err)
		}
		if origin == "" {
			return nil // proven without an organization's provider
		}
		if i := slices.IndexFunc(providers, func(p Provider) bool { return p.Alias == origin }); i >= 0 {
			orgID := providers[i].OrganizationID
			owner, err := s.repo.VerifiedOwner(ctx, domainOf(user.NormalEmail(c.Email)))
			if err != nil {
				return httpx.AccessUnchecked(err)
			}
			if owner == orgID {
				return nil
			}
			return httpx.Forbidden(s.refuse(&httpx.RequestContext{Sub: c.Sub}, orgID, RefusedIdPMismatch, ""))
		}
		if err := s.kc.MarkEmailUnverified(ctx, c.Sub); err != nil {
			return unavailable(err)
		}
	}
	c.EmailVerified, c.IssuedAt = false, time.Now().UTC()
	return nil
}

// originOf names the organization provider that made the Keycloak account, "" for none. Until a provider's accounts are
// marked (Provider.MarksAccounts), a link to it counts as the mark.
func (s *Service) originOf(ctx context.Context, account *kcAccount, sub string, providers []Provider) (string, error) {
	if alias := user.OrgAlias(account.origin()); alias != "" {
		return alias, nil
	}
	if !slices.ContainsFunc(providers, func(p Provider) bool { return p.Configured() && !p.MarksAccounts }) {
		return "", nil
	}
	links, err := s.kc.FederatedIdentities(ctx, sub)
	if err != nil {
		return "", err
	}
	for _, l := range links {
		if slices.ContainsFunc(providers, func(p Provider) bool { return p.Alias == l.IdentityProvider && !p.MarksAccounts }) {
			return l.IdentityProvider, nil
		}
	}
	return "", nil
}

// unseenAccounts runs fn, which writes the account, for the Keycloak accounts with a link to the provider that have no row
// here. One that Keycloak refuses to write back (errAccountRefused) is deleted when it holds nothing but that link: nobody
// has used it, and it would stop the caller each time. One that gets its row meanwhile stays. When the answer to the delete is
// lost, nobody gets in with that account until the caller's next try. An account that fails does not keep fn from the others.
func (s *Service) unseenAccounts(ctx context.Context, alias string, fn func(ctx context.Context, sub string) error) error {
	accounts, err := s.kc.UsersOfIdP(ctx, alias, true) // one that is missed is never looked at again
	if err != nil {
		return err
	}
	var failed []error
	for _, a := range accounts {
		if row, err := s.users.FindBySub(ctx, a.ID); err != nil {
			return errors.Join(append(failed, err)...)
		} else if row != nil {
			continue
		}
		err := fn(ctx, a.ID)
		disposable := false
		if refused := err; errors.Is(refused, errAccountRefused) {
			var derr error
			if disposable, derr = s.kc.IsDisposable(ctx, a.ID, alias); derr != nil {
				err = errors.Join(err, derr)
			} else if disposable {
				err = s.users.EndUnseen(ctx, a.ID, func(ctx context.Context) (kept bool, err error) {
					s.log.Warn("sso: deleting a keycloak account that was never used here and holds only its link", "alias", alias, "err", refused)
					err = s.kc.DeleteUser(ctx, a.ID)
					var answer *kcStatusError
					return errors.As(err, &answer) && answer.status < 500, err
				})
			}
		}
		if err == nil && !disposable || errors.Is(err, errAccountRefused) { // it stays, whatever an earlier pass began
			err = errors.Join(err, s.users.KeepUnseen(ctx, a.ID))
		}
		if err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// markAccounts prepares a provider from before the mark: new accounts get it from the mapper, and those of before get it
// here when their address counts as verified. Whether such an old account proved its address itself cannot be told any more;
// it is taken for the provider's. Once, inside Repo.exclusive.
func (s *Service) markAccounts(ctx context.Context, p *Provider) error {
	if declared, err := s.kc.originDeclared(ctx); err != nil || !declared {
		return err // the realm job has not run yet: links count until then
	}
	if err := s.kc.EnsureOriginMapper(ctx, p.Alias, p.TrustEmail); err != nil {
		return err
	}
	if err := s.unseenAccounts(ctx, p.Alias, func(ctx context.Context, sub string) error { return s.kc.markOrigin(ctx, sub, p.Alias) }); err != nil {
		return err
	}
	return s.repo.setMarksAccounts(ctx, p.ID)
}
