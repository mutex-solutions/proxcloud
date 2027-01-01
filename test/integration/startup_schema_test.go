//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestConcurrentStartupSchema(t *testing.T) {
	db, ctx := freshPG(t), t.Context()
	col := db.C("thing")
	if err := col.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	index := func(ctx context.Context) error { return col.EnsureIndex(ctx, "name", false, pgdoc.F("name")) }
	holders := pve.NewHolderOperationRepo(db)
	for _, tc := range []struct {
		name          string
		first, second func(context.Context) error
	}{
		// Leave the first replica's new index uncommitted. The second must wait before touching the catalog.
		{"document index", index, index},
		{"lease table", func(tx context.Context) error { return db.LockXact(tx, "schema:operationLease") }, holders.Ensure},
		{"holder table and index", func(tx context.Context) error { return db.LockXact(tx, "schema:pveHolderOperation") }, holders.Ensure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			err := db.WithTx(ctx, func(tx context.Context) error {
				if err := tc.first(tx); err != nil {
					return err
				}
				go func() { done <- tc.second(ctx) }()
				waitBlocked(t, db, "advisory")
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
	for range 2 {
		mustInsert(t, db, col.Name(), pgdoc.M{"name": "duplicate"})
	}
	if err := col.EnsureIndex(ctx, "unique_name", true, pgdoc.F("name")); !pgdoc.IsDup(err) {
		t.Fatalf("unique index must reject duplicate data, got %v", err)
	}
}
