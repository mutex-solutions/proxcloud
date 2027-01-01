//go:build integration

package integration

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
)

// Three pages forward and back again show the same rows.
func TestCursorPagesForwardAndBack(t *testing.T) {
	db, ctx := freshPG(t), t.Context()
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("e%d", i)
		mustInsert(t, db, "auditEvent", pgdoc.M{"_id": id, "action": "CREATE"})
		mustInsert(t, db, "pages", pgdoc.M{"_id": id})
	}
	type doc struct {
		ID string `json:"id"`
	}
	for name, page := range map[string]func(after, before string) ([]string, *string, *string, error){
		"lists": func(after, before string) (ids []string, next, prev *string, err error) {
			rows, next, prev, err := paging.Keyset(ctx, db.C("pages"), nil, paging.Params{Limit: 2, After: after, Before: before}, func(d doc) string { return d.ID })
			for _, r := range rows {
				ids = append(ids, r.ID)
			}
			return ids, next, prev, err
		},
		"audit log": func(after, before string) (ids []string, next, prev *string, err error) {
			rows, next, prev, err := audit.NewRepo(db).Query(ctx, audit.Filter{}, after, before, 2)
			for _, r := range rows {
				ids = append(ids, r.ID)
			}
			return ids, next, prev, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			after, before := "", ""
			for i, want := range [][]string{{"e6", "e5"}, {"e4", "e3"}, {"e2", "e1"}, {"e4", "e3"}, {"e6", "e5"}} {
				ids, next, prev, err := page(after, before)
				if err != nil || !slices.Equal(ids, want) {
					t.Fatalf("step %d: %v, %v, want %v", i, ids, err, want)
				}
				marker := next
				if i >= 2 {
					marker = prev
				}
				if i == 4 {
					if prev != nil {
						t.Errorf("the first page names one before it: %s", *prev)
					}
					break
				}
				if marker == nil {
					t.Fatalf("step %d: no marker", i)
				}
				if after, before = *marker, ""; i >= 2 {
					after, before = "", *marker
				}
			}
		})
	}
}

// The recovery of ISO operations goes through more rows than one pass takes in the order of its cursor, so it skips none.
func TestMediaRecoveryPagesSkipNothing(t *testing.T) {
	db, ctx := freshPG(t), t.Context()
	const rows, limit = 150, 64
	var want []string
	for i := range rows {
		id := fmt.Sprintf("m%03d", i*67%rows) // not in the order of the ids
		mustInsert(t, db, "pveCustomerMedia", pgdoc.M{"_id": id, "state": media.Checking})
		want = append(want, id)
	}
	slices.Sort(want)
	var got []string
	for after := ""; ; after = got[len(got)-1] {
		page, err := media.NewRepo(db).RecoveryPage(ctx, after, "", time.Now(), limit)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page {
			got = append(got, r.ID)
		}
		if len(page) < limit {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("visited %d of %d rows, in order %v: %v", len(got), rows, slices.IsSorted(got), got)
	}
}
