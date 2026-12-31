package project

import (
	"context"
	"errors"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// personCredentials are the stored credentials that act as a person, each with the SQL of the sub it acts for. What a
// service account, a cluster, a build or a Vault application login holds belongs to the project and is not here, whoever
// made it. A GitHub connection hangs on its maker's current rights (github_links.go) and stops with the memberships.
var personCredentials = []struct{ table, sub, kind string }{
	{"client_api_keys", `c.doc->>'sub'`, `true`},
	{"access_tokens", `c.doc#>>'{principal,id}'`, `c.doc#>>'{principal,type}' = 'user'`},
	{"sandbox_api_keys", `c.doc->>'sub'`, `COALESCE(c.doc->>'kind', '') = ''`},
	{"registry_tokens", `c.doc->>'sub'`, `c.doc->>'kind' = '` + registry.KindUser + `'`},
}

// EndPersonCredentials deletes every credential that acts as the person and returns how many there were. It joins the
// caller's transaction.
func EndPersonCredentials(ctx context.Context, db *pgdoc.DB, sub string) (int64, error) {
	if sub == "" {
		return 0, nil
	}
	return endCredentials(ctx, db, func(owner string) string { return owner + ` = $1` }, sub)
}

// EndOrphanedCredentials deletes the credentials of people who are gone: a user delete before v0.20.0 left them. One that
// is older than its person's row belongs to them too: a key that outlived the delete made the row again when it was used,
// and a row is otherwise always there before its first key. The minute allows for the clocks of two replicas.
func EndOrphanedCredentials(ctx context.Context, db *pgdoc.DB) (int64, error) {
	if err := db.C("users").Ensure(ctx); err != nil {
		return 0, err
	}
	return endCredentials(ctx, db, func(owner string) string {
		return `NOT EXISTS (SELECT 1 FROM users u WHERE u.doc->>'sub' = ` + owner + `
			AND COALESCE(pgdoc_ts(c.doc->>'createdAt') >= pgdoc_ts(u.doc->>'createdAt') - interval '1 minute', true))`
	})
}

func endCredentials(ctx context.Context, db *pgdoc.DB, where func(owner string) string, args ...any) (int64, error) {
	var ensured error
	for _, c := range personCredentials {
		ensured = errors.Join(ensured, db.C(c.table).Ensure(ctx))
	}
	if ensured != nil {
		return 0, ensured
	}
	var ended int64
	err := db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		for _, c := range personCredentials {
			rows, err := tx.Query(ctx, `DELETE FROM `+c.table+` c WHERE `+c.kind+` AND `+where(c.sub)+`
				RETURNING COALESCE(c.doc->>'projectId', ''), COALESCE(c.doc->>'registryId', '')`, args...)
			if err != nil {
				return err
			}
			used := map[[2]string]bool{}
			for rows.Next() {
				var at [2]string
				if err := rows.Scan(&at[0], &at[1]); err != nil {
					rows.Close()
					return err
				}
				used[at] = true
				ended++
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if c.table != "registry_tokens" {
				continue
			}
			for at := range used { // the project keeps the registry it has used, as when a member revokes a token
				if err := rememberRegistryUse(ctx, db.C(c.table), at[0], at[1]); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return ended, err
}
