package sso

import (
	"context"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (s *Service) syncProviderGroups(ctx context.Context, orgID string, rc *httpx.RequestContext, u *user.User) error {
	// Keycloak's session alias does not say who last wrote the account's groups.
	if rc.IdPGroupsAlias == "" || rc.IdPGroupsAlias != rc.IdP {
		return nil
	}
	return s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
		p, err := s.repo.ProviderForOrg(ctx, orgID)
		if err != nil || p == nil || p.Alias != rc.IdP || !p.Active() {
			return err
		}
		if retired, err := s.repo.aliasRetired(ctx, p.Alias); err != nil || retired {
			return err
		}
		member, err := s.orgs.FindMember(ctx, orgID, u.Sub)
		if err != nil || member == nil {
			return err
		}
		store := s.orgs.Access()
		mapped, err := store.MappedGroups(ctx, orgID)
		if err != nil || !slices.ContainsFunc(mapped, func(g access.Group) bool { return g.IDPAlias == p.Alias }) {
			return err
		}
		if rc.AuthTime.IsZero() {
			s.missingAuthTime.Do(func() { s.log.Warn("sso: provider groups require the auth_time claim") })
			return nil
		}
		// Two shared user attributes are not an atomic snapshot. Confirm their claim
		// against the protected attribute that only this provider's mapper can fill.
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		groups, found, err := s.kc.ProviderGroups(readCtx, u.Sub, p.Alias)
		if err != nil || !found || !slices.Equal(slices.Sorted(slices.Values(groups)), slices.Sorted(slices.Values(rc.IdPGroups))) {
			return err
		}
		switches, err := platformconfig.NewRepo(store.Groups.DB()).AccessSwitches(ctx)
		if err != nil {
			return err
		}
		sync := store.SyncProvider
		if !switches.Grants {
			sync = store.PruneProvider
		}
		joined, left, err := sync(ctx, orgID, p.Alias, u.Sub, member.ID, rc.IdPGroups, rc.SignInIssuedAt, rc.AuthTime)
		if err != nil || len(joined)+len(left) == 0 {
			return err
		}
		ev := s.orgEvent(u, orgID, audit.ActionUpdate, map[string]any{"joined": joined, "left": left})
		ev.ResourceType, ev.ResourceID = audit.ResourceAccessGroupMember, member.ID
		return s.audit.Log(ctx, ev)
	})
}
