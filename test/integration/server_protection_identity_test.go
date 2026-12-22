//go:build integration

package integration

import (
	"fmt"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// protectionHours is what the profile pays for protection, over all its lines.
func (f *addonFixture) protectionHours() (hours int64) {
	f.t.Helper()
	for _, b := range billsOf(f.t, f.db, f.profileID) {
		for _, it := range b.Items {
			if it.ResourceType == "server_protection" {
				hours += *it.TimeUnits.Hour
			}
		}
	}
	return hours
}

// protections checks that no protection is both on the row and in the archive, and returns how many are on the row.
func (f *addonFixture) protections(when string) (live int) {
	f.t.Helper()
	h, err := f.repo.FindArchivedSince(f.ctx, "p", "s", time.Time{})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, a := range cloud.ServerAddons(f.row().Data) {
		if a.Kind != cloud.AddonProtection {
			continue
		}
		live++
		for i := range h {
			if h[i].CreatedAt.Equal(a.Started) {
				f.t.Errorf("%s: the protection from %s is live and ended", when, a.Started)
			}
		}
	}
	return live
}

// The protection column of the interleaving table: what a protection's tag and job can go through while the server is
// read, by each kind of writer, before and after its read. The start on the VM is a tag that a rollback, a restore or an
// operator changes and changes back. A protection that runs on is billed on, one that does not run is not.
func TestServerProtectionIsBilledWhateverItsTagSays(t *testing.T) {
	const day = 24 * time.Hour
	type wireState func(w *vmInventoryWire, now time.Time)
	since := func(ago time.Duration) wireState {
		return func(w *vmInventoryWire, now time.Time) {
			w.protectedSince, w.protectedUnstamped, w.protectedNoJob = now.Add(-ago).Unix(), false, false
		}
	}
	off := func(w *vmInventoryWire, _ time.Time) {
		w.protectedSince, w.protectedUnstamped, w.protectedNoJob = 0, false, false
	}
	unstamped := func(w *vmInventoryWire, _ time.Time) { w.protectedUnstamped = true }
	noJob := func(w *vmInventoryWire, _ time.Time) { w.protectedNoJob = true }
	running := since(0)
	for _, tc := range []struct {
		name          string
		before        wireState // on the row when the writer loads it
		during, after wireState // what the writer may read, and what is there in the end
		live          int       // on the row in the end
		least, most   int64     // hours billed by five hourly charges
	}{
		{"unchanged", running, running, running, 1, 5, 5},
		{"rollback brings back an older start, then the real one", running, since(2 * day), running, 1, 5, 5},
		{"rollback takes the start, then the real one", running, unstamped, running, 1, 5, 5},
		{"a start stamped during the rollback, then the real one", running, since(-time.Second), running, 1, 5, 5},
		{"a start stamped during the rollback stays", running, unstamped, since(-time.Second), 1, 5, 5},
		{"changed for good", running, since(2 * day), since(2 * day), 1, 5, 5},
		// Seen without its job it has ended; the job made again is a new one, as after a disable and an enable: the hour
		// both ran in is on two lines.
		{"job removed and made again", running, noJob, running, 1, 5, 6},
		{"job removed, made again under another start", running, noJob, since(2 * day), 1, 5, 6},
		{"job removed for good", running, noJob, noJob, 0, 1, 1},
		{"disabled", running, off, off, 0, 1, 1},
		// Before the upgrade: disabled then, so nothing is on record of it, or running since then.
		// Seen, it is one started hour. Seen again by a sync that read it before and writes after it went, one more.
		{"off, an old start comes back and goes", off, since(2 * day), off, 0, 0, 2},
		{"off, an old start comes back and stays", off, since(2 * day), since(2 * day), 1, 5, 5},
		{"enabled", off, off, running, 1, 5, 5},
	} {
		for _, writer := range []string{"refresh", "rename", "full sync", "sampled sync"} {
			for _, order := range []string{"before the read", "after the read", "around the read"} {
				t.Run(tc.name+"/"+writer+"/"+order, func(t *testing.T) {
					f := newAddonFixture(t)
					a := addons[1]
					now := time.Now().UTC().Truncate(time.Second)
					hour := now.Truncate(time.Hour).Add(time.Hour)
					f.mustSync()
					tc.before(f.wire, now)
					f.mustSync()
					// Another request sees each state too and writes it: the writer under test is the late one.
					during := func() { tc.during(f.wire, now); f.lateWrite(a, true, nothing, nothing) }
					after := func() { tc.after(f.wire, now); f.lateWrite(a, true, nothing, nothing) }
					loaded, read := func() { during(); after() }, nothing
					switch order {
					case "after the read":
						loaded, read = nothing, func() { during(); after() }
					case "around the read":
						loaded, read = during, after
					}
					switch writer {
					case "refresh":
						f.lateWrite(a, true, loaded, read)
					case "rename":
						f.lateWrite(a, false, loaded, read)
					default:
						f.syncBetween(a, writer == "sampled sync", loaded, read)
					}
					f.protections("after the write")
					f.mustSync()
					if live := f.protections("after the next sync"); live != tc.live {
						t.Errorf("%d protections on the row, want %d", live, tc.live)
					}
					for i := range 5 {
						f.charge(hour.Add(time.Duration(i) * time.Hour))
					}
					if got := f.protectionHours(); got < tc.least || got > tc.most {
						t.Errorf("%d hours billed, want %d to %d", got, tc.least, tc.most)
					}
				})
			}
		}
	}
}

// A replication job away for days and made again by hand keeps its tag. The days between were not protected.
func TestServerProtectionGapIsNotBilled(t *testing.T) {
	f := newAddonFixture(t)
	a := addons[1]
	now := time.Now().UTC().Truncate(time.Second)
	started, ended := now.Add(-72*time.Hour), now.Add(-70*time.Hour)
	row := f.row()
	row.Data["server"].(map[string]any)["protection"] = map[string]any{"state": "active", "diskGb": 8, "since": started.Format(time.RFC3339)}
	if _, err := f.db.C("cloudResource").SetByID(f.ctx, row.ID, pgdoc.M{"data": row.Data}, nil); err != nil {
		t.Fatal(err)
	}
	f.lateWrite(a, true, nothing, nothing) // no job
	if ok, err := f.db.C("cloudResourceHistory").SetFieldsOne(f.ctx, pgdoc.M{"type": cloud.TypeServerAddon}, pgdoc.M{"deletedAt": ended}, nil); err != nil || !ok {
		t.Fatalf("age the end: %v %v", ok, err)
	}
	f.wire.protectedSince = started.Unix()
	f.mustSync()
	if live := f.protections("made again"); live != 1 {
		t.Errorf("%d protections on the row, want 1", live)
	}
	f.charge(now.Truncate(time.Hour).Add(time.Hour))
	if got := f.protectionHours(); got < 1 || got > 4 {
		t.Errorf("%d hours billed, want the 2 it ran, 70 hours ago, and the one it runs in now", got)
	}
}

// One start comes and goes many times over, by hand: every time it runs it is on the row and billed, and no hour is
// billed for a time before.
func TestServerProtectionComesBackAgainAndAgain(t *testing.T) {
	f := newAddonFixture(t)
	a := addons[1]
	now := time.Now().UTC().Truncate(time.Second)
	hour := now.Truncate(time.Hour).Add(time.Hour)
	for i := range 3 {
		a.set(f.wire, now)
		f.mustSync()
		if live := f.protections(fmt.Sprintf("time %d", i)); live != 1 {
			t.Fatalf("time %d: %d protections on the row, want 1", i, live)
		}
		a.unset(f.wire)
		f.mustSync()
	}
	a.set(f.wire, now)
	f.mustSync()
	f.charge(hour)
	f.charge(hour.Add(time.Hour))
	if got := f.protectionHours(); got != 5 {
		t.Errorf("%d hours billed, want 5: one for each of the three that ended, two for the one that runs", got)
	}
}
