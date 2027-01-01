package access

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type Store struct {
	Grants, Groups, Members, signins *pgdoc.Store
}

func NewStore(db *pgdoc.DB) *Store {
	return &Store{Grants: db.C("access_grants"), Groups: db.C("access_groups"), Members: db.C("access_group_members"), signins: db.C("access_signins")}
}

func (s *Store) Tables() []*pgdoc.Store {
	return []*pgdoc.Store{s.Grants, s.Groups, s.Members, s.signins}
}

func (s *Store) EnsureIndexes(ctx context.Context) error {
	for _, table := range s.Tables() {
		if err := table.Ensure(ctx); err != nil {
			return err
		}
	}
	if err := s.Grants.EnsureIndex(ctx, "principal", false, pgdoc.F("organizationId"), pgdoc.F("principal.id")); err != nil {
		return err
	}
	for _, key := range []string{"projectId", "resourceId"} {
		if err := s.Grants.EnsureIndex(ctx, key, false, pgdoc.F(key)); err != nil {
			return err
		}
	}
	if err := s.Groups.EnsureIndex(ctx, "organizationId", false, pgdoc.F("organizationId")); err != nil {
		return err
	}
	if err := s.Members.EnsureIndex(ctx, "membership", false, pgdoc.F("organizationId"), pgdoc.F("membershipId")); err != nil {
		return err
	}
	if err := s.Members.EnsureIndex(ctx, "groupId", false, pgdoc.F("groupId")); err != nil {
		return err
	}
	return s.signins.EnsureIndex(ctx, "org_sub", false, pgdoc.F("organizationId"), pgdoc.F("sub"))
}

// Live leaves grant expiry to Decide. Provider membership, unlike the grant itself,
// lapses seven days after the last sign-in.
func (s *Store) Live(ctx context.Context, q Query, now time.Time) ([]rbac.Grant, error) {
	var out []rbac.Grant
	err := s.held(ctx, []Membership{{q.OrganizationID, q.MembershipID}}, &q, now, func(_ string, g rbac.Grant) {
		out = append(out, g)
	})
	if err != nil {
		return nil, httpx.AccessUnchecked(err)
	}
	return out, nil
}

// Places lists only current access. Keep every server grant so a reader can decide
// between several levels and end dates for the same server.
func (s *Store) Places(ctx context.Context, ms []Membership, now time.Time) (Places, error) {
	var out Places
	seen := make(map[ProjectPlace]bool)
	err := s.held(ctx, ms, nil, now, func(orgID string, g rbac.Grant) {
		if !g.Active(now) {
			return
		}
		if g.ResourceID != "" {
			out.Servers = append(out.Servers, ServerPlace{orgID, g})
			return
		}
		place := ProjectPlace{orgID, g.ProjectID}
		if seen[place] {
			return
		}
		seen[place] = true
		if g.ProjectID == "" {
			out.OrganizationIDs = append(out.OrganizationIDs, orgID)
		} else {
			out.Projects = append(out.Projects, place)
		}
	})
	if err != nil {
		return Places{}, httpx.AccessUnchecked(err)
	}
	return out, nil
}

// Read groups and grants in one statement: a group removal followed by a new grant
// must not give somebody a right they never held. Unnest the two arrays in pairs,
// never matching a membership in one organization to a grant in another.
func (s *Store) held(ctx context.Context, ms []Membership, q *Query, now time.Time, add func(string, rbac.Grant)) error {
	var orgs, ids []string
	for _, m := range ms {
		if m.OrganizationID != "" && m.ID != "" {
			orgs, ids = append(orgs, m.OrganizationID), append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sql := `SELECT a.id, a.doc, person.membership, coalesce(team.name, ''), team.signed_in
		FROM unnest($1::text[], $2::text[]) AS person(org, membership)
		JOIN "access_grants" a ON a.doc->>'organizationId' = person.org
		LEFT JOIN (
			SELECT g.id, g.doc->>'name' AS name, m.doc->>'organizationId' AS org,
			       m.doc->>'membershipId' AS membership, m.doc->'signedInAt' AS signed_in
			FROM "access_group_members" m JOIN "access_groups" g
			  ON g.id = m.doc->>'groupId' AND g.doc->>'organizationId' = m.doc->>'organizationId'
		) team ON team.org = person.org AND team.membership = person.membership
		       AND a.doc->'principal'->>'type' = 'group' AND team.id = a.doc->'principal'->>'id'
		WHERE (team.id IS NOT NULL OR (a.doc->'principal'->>'type' = 'user' AND a.doc->>'membershipId' = person.membership))`
	args := []any{orgs, ids}
	if q != nil {
		sql += ` AND coalesce(a.doc->>'projectId', '') IN ('', $3) AND coalesce(a.doc->>'resourceId', '') = $4`
		args = append(args, q.ProjectID, q.ResourceID)
	}
	rows, err := s.Grants.DB().QueryTables(ctx, []*pgdoc.Store{s.Grants, s.Groups, s.Members}, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var doc Grant
		var g rbac.Grant
		var signedIn *time.Time
		if err := rows.Scan(&g.ID, &doc, &g.MembershipID, &g.Group, &signedIn); err != nil {
			return err
		}
		if Lapsed(signedIn, now) {
			continue
		}
		if len(rbac.GrantPermissions(doc.Level)) == 0 {
			continue
		}
		g.Level, g.ProjectID, g.ResourceID, g.ExpiresAt = doc.Level, doc.ProjectID, doc.ResourceID, doc.ExpiresAt
		add(doc.OrganizationID, g)
	}
	return rows.Err()
}

func (s *Store) GrantsOfGroup(ctx context.Context, orgID, groupID string) ([]Grant, error) {
	var grants []Grant
	err := s.Grants.Find(ctx, pgdoc.M{"organizationId": orgID, "principal.type": "group", "principal.id": groupID}, &grants)
	return grants, httpx.AccessUnchecked(err)
}

// DropMember, DropOrganization, DropProject and DropResources join the caller's transaction.
func (s *Store) DropMember(ctx context.Context, orgID, sub string) error {
	if _, err := s.Grants.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "principal.type": "user", "principal.id": sub}); err != nil {
		return err
	}
	for _, table := range []*pgdoc.Store{s.Members, s.signins} {
		if _, err := table.DeleteMany(ctx, pgdoc.M{"organizationId": orgID, "sub": sub}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) DropOrganization(ctx context.Context, orgID string) error {
	for _, table := range s.Tables() {
		if _, err := table.DeleteMany(ctx, pgdoc.M{"organizationId": orgID}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) DropProject(ctx context.Context, projectID string) error {
	if projectID == "" {
		return nil
	}
	_, err := s.Grants.DeleteMany(ctx, pgdoc.M{"projectId": projectID})
	return err
}

func (s *Store) DropResources(ctx context.Context, resourceIDs ...string) error {
	if len(resourceIDs) == 0 {
		return nil
	}
	_, err := s.Grants.DeleteMany(ctx, pgdoc.M{"resourceId": pgdoc.M{"$in": resourceIDs, "$ne": ""}})
	return err
}
