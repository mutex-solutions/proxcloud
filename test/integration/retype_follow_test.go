//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The interleaving the acceptance pass met on the lab: the move ends, the task poller's sync runs before the retype
// follows the disk (old volid gone, new one listed), then the follow, then the retype's own refresh. One row, the old
// id, nothing archived.
func TestRetypeKeepsOneRowWhenASyncRunsFirst(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo := cloud.NewRepo(db)
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	vol := func(ext string) cloud.CloudResource {
		return cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeVolume, ExternalID: ext,
			Data: map[string]any{"volume": map[string]any{"vmid": 101, "slot": "scsi1"}}}
	}
	moved := &reconcileProvScoped{typ: cloud.TypeVolume, projectID: "p", list: []cloud.CloudResource{vol("slow:vm-101-disk-0")}}
	seed := func(t *testing.T) *cloud.CloudResource {
		if _, err := db.C("cloudResource").DeleteMany(ctx, pgdoc.M{}); err != nil {
			t.Fatal(err)
		}
		r := vol("fast:vm-101-disk-1")
		r.CreatedAt, r.UpdatedAt = &past, &past
		row, err := repo.Insert(ctx, &r)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	rows := func(t *testing.T) []cloud.CloudResource {
		got, err := repo.FindByServiceAndType(ctx, "svc", cloud.TypeVolume)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("marked", func(t *testing.T) {
		row := seed(t)
		start := time.Now().UTC()
		if err := repo.MarkMoving(ctx, row, &start); err != nil {
			t.Fatal(err)
		}
		// The poller's sync: the old volid is gone, the new one is listed.
		if _, err := providers.Reconcile(ctx, moved, repo, "svc", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if got := rows(t); len(got) != 2 {
			t.Fatalf("the sync must keep the moving row and may add the new disk: %+v", got)
		}
		if _, err := db.C("cloudResource").SetByID(ctx, row.ID, pgdoc.M{"data": map[string]any{"volume": map[string]any{"vmid": 101, "slot": "scsi1", pve.VolumeLabel: "data"}}}, nil); err != nil {
			t.Fatal(err)
		}
		if err := repo.ChangeExternalID(ctx, row, "slow:vm-101-disk-0"); err != nil {
			t.Fatal(err)
		}
		// A sync that read no row for the new volid before the move committed upserts onto the moved row: the
		// tenant's name for the disk stays (seen live: it was lost that way).
		late := vol("slow:vm-101-disk-0")
		late.UpdatedAt = &start
		if _, err := repo.Upsert(ctx, &late, pve.CarryVolumeLabel); err != nil {
			t.Fatal(err)
		}
		if got, _ := repo.FindByID(ctx, row.ID); got == nil || got.Data["volume"].(map[string]any)[pve.VolumeLabel] != "data" {
			t.Fatalf("the late upsert dropped the name: %+v", got)
		}
		// The retype's refresh, then a later sync.
		for i := 0; i < 2; i++ {
			if _, err := providers.Reconcile(ctx, moved, repo, "svc", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}
		got := rows(t)
		if len(got) != 1 || got[0].ID != row.ID || got[0].ExternalID != "slow:vm-101-disk-0" || got[0].MovingSince != nil {
			t.Fatalf("want one row %s on the new volid, unmarked: %+v", row.ID, got)
		}
		if n, _ := db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": row.ID}); n != 0 {
			t.Fatalf("the disk was archived as deleted (%d)", n)
		}
	})

	// Without the mark (the code before the fix) the sync archives the row first. The follow must then leave the
	// sync's row alone: deleting it is how a third row came about.
	t.Run("unmarked", func(t *testing.T) {
		row := seed(t)
		if _, err := providers.Reconcile(ctx, moved, repo, "svc", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if err := repo.ChangeExternalID(ctx, row, "slow:vm-101-disk-0"); !errors.Is(err, cloud.ErrRowGone) {
			t.Fatalf("follow onto an archived row: %v", err)
		}
		if got := rows(t); len(got) != 1 || got[0].ID == row.ID {
			t.Fatalf("the sync's row must stay: %+v", got)
		}
	})

	// A mark left by a portal that died mid-move stops protecting the row after MoveKeepFor.
	t.Run("stale mark", func(t *testing.T) {
		row := seed(t)
		old := time.Now().UTC().Add(-cloud.MoveKeepFor - time.Minute)
		if err := repo.MarkMoving(ctx, row, &old); err != nil {
			t.Fatal(err)
		}
		if _, err := providers.Reconcile(ctx, moved, repo, "svc", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if got := rows(t); len(got) != 1 || got[0].ID == row.ID {
			t.Fatalf("a stale mark kept the row: %+v", got)
		}
	})
}

// A retype, an attach and a server's delete share no lock when they mark. The conditional mark writes only over the
// mark its caller read: a mover that marked in between keeps its mark, against a set and against a clear.
func TestMarkMovingIfUnchanged(t *testing.T) {
	ctx := context.Background()
	repo := cloud.NewRepo(freshPG(t))
	row, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p", Type: cloud.TypeVolume, ExternalID: "fast:vm-101-disk-1"})
	if err != nil {
		t.Fatal(err)
	}
	mine := time.Now().UTC()
	theirs := mine.Add(time.Second)
	stored := func() *time.Time {
		got, err := repo.FindByID(ctx, row.ID)
		if err != nil || got == nil {
			t.Fatalf("the row: %+v, %v", got, err)
		}
		return got.MovingSince
	}
	read, other := *row, *row // both read the row unmarked
	if err := repo.MarkMoving(ctx, &other, &theirs); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.MarkMovingIfUnchanged(ctx, &read, &mine); err != nil || ok || read.MovingSince != nil {
		t.Fatalf("set over a mark made since the read: %v, %v", ok, err)
	}
	read.MovingSince = &mine // as if its set had been the first, and the other's came over it
	if ok, err := repo.MarkMovingIfUnchanged(ctx, &read, nil); err != nil || ok {
		t.Fatalf("clear of a mark that is another's now: %v, %v", ok, err)
	}
	if got := stored(); got == nil || !got.Equal(theirs) {
		t.Fatalf("the other mover's mark: %v, want %s", got, theirs)
	}
	// The mark as read is the condition: over it the set and the clear write.
	if ok, err := repo.MarkMovingIfUnchanged(ctx, &other, &mine); err != nil || !ok || !stored().Equal(mine) {
		t.Fatalf("set over the mark that was read: %v, %v", ok, err)
	}
	if ok, err := repo.MarkMovingIfUnchanged(ctx, &other, nil); err != nil || !ok || stored() != nil || other.MovingSince != nil {
		t.Fatalf("clear of the own mark: %v, %v", ok, err)
	}
}
