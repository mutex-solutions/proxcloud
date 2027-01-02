package access

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type signIn struct {
	OrganizationID string    `json:"organizationId"`
	Sub            string    `json:"sub"`
	ClaimsAt       time.Time `json:"claimsAt"`
	SignedInAt     time.Time `json:"signedInAt"`
}

// Lapsed reports whether a provider membership no longer gives access. Manual memberships have no sign-in time.
func Lapsed(signedIn *time.Time, now time.Time) bool {
	return signedIn != nil && (now.IsZero() || !signedIn.Add(7*24*time.Hour).After(now))
}

func (s *Store) MappedGroups(ctx context.Context, orgID string) ([]Group, error) {
	var groups []Group
	err := s.Groups.Find(ctx, pgdoc.M{"organizationId": orgID, "idpGroup": pgdoc.M{"$ne": nil, "$nin": []string{""}}},
		&groups, pgdoc.Sort(pgdoc.Asc("name")))
	return groups, err
}

// SyncVersion names the database row versions behind a sync of the membership: the groups mapped for alias and the last
// sign-in applied. It is empty without a mapped group. A caller that learned the groups outside the organization lock
// compares it under the lock: a mapping ended and set again, and two sign-ins in one second, leave equal values behind.
func (s *Store) SyncVersion(ctx context.Context, orgID, alias, membershipID string) (string, error) {
	rows, err := s.Groups.DB().QueryTables(ctx, []*pgdoc.Store{s.Groups, s.signins}, `SELECT coalesce(
			string_agg(id || ':' || xmin::text, ',' ORDER BY id) || '/' || coalesce((SELECT xmin::text FROM "access_signins" WHERE id = $3), ''), '')
		FROM "access_groups" WHERE doc->>'organizationId' = $1 AND doc->>'idpAlias' = $2`, orgID, alias, orgID+"/"+membershipID)
	if err != nil {
		return "", err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowTo[string])
}

// SyncProvider replaces one membership's provider groups. The caller holds the organization lock.
func (s *Store) SyncProvider(ctx context.Context, orgID, alias, sub, membershipID string, groups []string, claimsAt, signedInAt time.Time) (joined, left []string, err error) {
	return s.syncProvider(ctx, orgID, alias, sub, membershipID, groups, claimsAt, signedInAt, true)
}

// PruneProvider updates existing provider memberships without adding people while access grants are off.
func (s *Store) PruneProvider(ctx context.Context, orgID, alias, sub, membershipID string, groups []string, claimsAt, signedInAt time.Time) (joined, left []string, err error) {
	return s.syncProvider(ctx, orgID, alias, sub, membershipID, groups, claimsAt, signedInAt, false)
}

func (s *Store) syncProvider(ctx context.Context, orgID, alias, sub, membershipID string, groups []string, claimsAt, signedInAt time.Time, allowJoin bool) (joined, left []string, err error) {
	mapped, err := s.MappedGroups(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	mapped = slices.DeleteFunc(mapped, func(g Group) bool { return g.IDPAlias != alias })
	if len(mapped) == 0 {
		return nil, nil, nil
	}
	id := orgID + "/" + membershipID
	var last signIn
	if _, err := s.signins.Get(ctx, id, &last); err != nil {
		return nil, nil, err
	}
	if claimsAt.Before(last.ClaimsAt) {
		return nil, nil, nil
	}
	if last.SignedInAt.After(signedInAt) {
		signedInAt = last.SignedInAt
	}
	var rows []GroupMember
	if err := s.Members.Find(ctx, pgdoc.M{"organizationId": orgID, "membershipId": membershipID, "signedInAt": pgdoc.M{"$ne": nil}}, &rows); err != nil {
		return nil, nil, err
	}
	current := make(map[string]GroupMember, len(rows))
	for _, row := range rows {
		current[row.GroupID] = row
	}
	claimed := make(map[string]bool, len(groups))
	for _, name := range groups {
		claimed[name] = true
	}
	for _, g := range mapped {
		row, present := current[g.ID]
		switch {
		case claimed[g.IDPGroup] && !present && allowJoin:
			_, err = s.Members.InsertOne(ctx, GroupMember{ID: g.ID + "/" + membershipID, OrganizationID: orgID, GroupID: g.ID,
				Sub: sub, MembershipID: membershipID, SignedInAt: &signedInAt, AddedBy: "sso", CreatedAt: time.Now().UTC()})
			joined = append(joined, g.Name)
		case claimed[g.IDPGroup] && present && !row.SignedInAt.Equal(signedInAt):
			_, err = s.Members.SetByID(ctx, row.ID, pgdoc.M{"signedInAt": signedInAt}, nil)
		case !claimed[g.IDPGroup] && present:
			_, err = s.Members.DeleteByID(ctx, row.ID)
			left = append(left, g.Name)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	// Also with unchanged times: SyncVersion has to see every sync.
	if err := s.signins.Upsert(ctx, id, signIn{orgID, sub, claimsAt, signedInAt}); err != nil {
		return nil, nil, err
	}
	return joined, left, nil
}

// DropProvider ends all mappings and clears sign-ins in the same locked transaction as provider deletion.
func (s *Store) DropProvider(ctx context.Context, orgID string) error {
	groups, err := s.MappedGroups(ctx, orgID)
	if err != nil {
		return err
	}
	if len(groups) > 0 {
		ids := make([]string, 0, len(groups))
		for _, g := range groups {
			ids = append(ids, g.ID)
		}
		if _, err := s.Members.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "groupId": pgdoc.M{"$in": ids}}); err != nil {
			return err
		}
		if _, err := s.Groups.SetFields(ctx, pgdoc.M{"organizationId": orgID, "_id": pgdoc.M{"$in": ids}}, nil, []string{"idpGroup", "idpAlias"}); err != nil {
			return err
		}
	}
	_, err = s.signins.DeleteMany(ctx, pgdoc.M{"organizationId": orgID})
	return err
}
