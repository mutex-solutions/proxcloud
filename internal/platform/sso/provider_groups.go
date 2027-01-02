package sso

import (
	"context"
	"slices"
	"time"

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
	for {
		again, err := s.syncConfirmedGroups(ctx, orgID, rc, u)
		if err != nil || !again {
			return err
		}
	}
}

// syncConfirmedGroups asks Keycloak outside the transaction, so a slow answer holds no connection or lock. It reports
// again when another sign-in of the membership was applied or a mapping changed meanwhile: the answer may be older, and a
// sign-in that found no mapping left no trace.
func (s *Service) syncConfirmedGroups(ctx context.Context, orgID string, rc *httpx.RequestContext, u *user.User) (again bool, err error) {
	store := s.orgs.Access()
	asked, err := s.orgs.FindMember(ctx, orgID, u.Sub)
	if err != nil || asked == nil {
		return false, err
	}
	version, err := store.SyncVersion(ctx, orgID, rc.IdP, asked.ID)
	if err != nil || version == "" {
		return false, err
	}
	if rc.AuthTime.IsZero() {
		s.missingAuthTime.Do(func() { s.log.Warn("sso: provider groups require the auth_time claim") })
		return false, nil
	}
	// Two shared user attributes are not an atomic snapshot. Confirm their claim
	// against the protected attribute that only this provider's mapper can fill.
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	groups, found, err := s.kc.ProviderGroups(readCtx, u.Sub, rc.IdP)
	if err != nil || !found || !slices.Equal(slices.Sorted(slices.Values(groups)), slices.Sorted(slices.Values(rc.IdPGroups))) {
		return false, err
	}
	err = s.orgs.InOrganization(ctx, orgID, func(ctx context.Context) error {
		p, err := s.repo.ProviderForOrg(ctx, orgID)
		if err != nil || p == nil || p.Alias != rc.IdP || !p.Active() {
			return err
		}
		if retired, err := s.repo.aliasRetired(ctx, p.Alias); err != nil || retired {
			return err
		}
		member, err := s.orgs.FindMember(ctx, orgID, u.Sub)
		if err != nil || member == nil || member.ID != asked.ID { // who left and joined again starts without groups
			return err
		}
		if now, err := store.SyncVersion(ctx, orgID, p.Alias, member.ID); err != nil || now != version {
			again = err == nil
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
	return again, err
}
