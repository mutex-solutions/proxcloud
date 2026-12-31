package project

import (
	"context"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestVaultRepairsLostMutationReplies(t *testing.T) {
	const path, name = "shop/db", "key"
	saves, writes, stamps, rotations := 0, 0, 0, 0
	l := vaultQuota{vaultLedger: vaultLedger{
		Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{name: {ID: pgdoc.NewID()}},
	}, secretLimit: 1, keyLimit: 1, growth: true, save: func(context.Context, vaultLedger) error { saves++; return nil }}
	var h vault.History
	key := vault.Key{Name: name, Latest: 1, MinDecryption: 1}
	fake := fixtureVaultData{
		write: func(token, got string, cas uint64, _ map[string]string) (uint64, error) {
			if token != "child" || got != path || cas != 0 || !l.Secrets[path].Pending {
				t.Fatal("unexpected data write")
			}
			writes++
			// Bao committed the write, but its clock is behind the portal's.
			h = vault.History{Current: 1, Versions: []vault.Version{{Number: 1}}, CreatedAt: l.Secrets[path].ReservedAt.Add(-50 * time.Millisecond)}
			return 0, vault.ErrUnavailable
		},
		history: func(token, got string) (vault.History, error) {
			if got != path || token != "service" && token != "child" {
				t.Fatal("unexpected metadata read")
			}
			return h, nil
		},
		stamp: func(token, got, id string) error {
			if token != "service" || got != path || h.ItemID != "" {
				t.Fatal("retried stamp or wrong metadata scope")
			}
			stamps++
			h.ItemID = id
			return nil
		},
		key: func(token, got string) (vault.Key, error) {
			if got != name || token != "service" && token != "child" {
				t.Fatal("unexpected key read")
			}
			return key, nil
		},
		rotate: func(token, got string, expected uint64) (vault.Key, error) {
			if token != "child" || got != name || expected != 1 || !l.Keys[name].Pending {
				t.Fatal("unexpected rotation")
			}
			rotations++
			key.Latest++
			return vault.Key{}, vault.ErrUnavailable
		},
	}
	var audit vaultAudit
	write := vaultRequest{action: vaultWrite, path: path, fields: map[string]string{"secret": "fixture"}}
	rotate := vaultRequest{action: vaultRotate, key: name, version: 1}
	for _, q := range []vaultRequest{write, rotate} {
		if _, err := l.execute(t.Context(), fake, "child", "service", q, &audit); err != vault.ErrUnavailable {
			t.Fatalf("lost response: %v", err)
		}
	}
	if saves != 2 || !l.Secrets[path].Pending || !l.Keys[name].Pending {
		t.Fatal("lost response did not leave durable reservations")
	}
	rotated := l.Keys[name].RotatedAt
	// A regular read repairs its own pending slot before using its child role.
	if _, err := l.execute(t.Context(), fake, "child", "service", vaultRequest{action: vaultVersions, path: path}, &audit); err != nil {
		t.Fatalf("read did not repair its pending slot: %v", err)
	}
	for range 2 {
		if err := l.repairPending(t.Context(), fake, "service", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if l.hasPending() || saves != 4 || writes != 1 || stamps != 1 || rotations != 1 || l.Secrets[path].ID != h.ItemID ||
		!l.Secrets[path].CreatedAt.Equal(h.CreatedAt) || !l.Keys[name].RotatedAt.Equal(rotated) {
		t.Fatal("repair did not settle each reservation exactly once")
	}
	rotate.version = 2
	if _, err := l.execute(t.Context(), fake, "child", "service", rotate, &audit); err != vault.ErrConflict || rotations != 1 {
		t.Fatal("repair reset the rotation cooldown")
	}
}

func TestVaultRepairRequiresProof(t *testing.T) {
	now := time.Now().UTC()
	for _, test := range []string{"recent 404", "old 404", "legacy 404", "unverified 404", "different item", "different timestamp", "pre-existing item"} {
		t.Run(test, func(t *testing.T) {
			slot := vaultSlot{ID: pgdoc.NewID(), Pending: true, ReservedAt: now.Add(-time.Minute)}
			var saved int
			l := vaultQuota{vaultLedger: vaultLedger{Secrets: map[string]vaultSlot{"db": slot}}, save: func(context.Context, vaultLedger) error { saved++; return nil }}
			h := vault.History{Current: 1, Versions: []vault.Version{{Number: 1}}, CreatedAt: now}
			var upstream, want error
			var released bool
			fake := fixtureVaultData{
				history: func(string, string) (vault.History, error) { return h, upstream },
				stamp:   func(string, string, string) error { t.Fatal("unexpected stamp"); return nil },
			}
			switch test {
			case "recent 404":
				slot.ReservedAt, upstream = now.Add(-time.Minute+time.Second), vault.ErrNotFound
			case "old 404":
				upstream, released = vault.ErrNotFound, true
			case "legacy 404":
				slot.ReservedAt, upstream = time.Time{}, vault.ErrNotFound
			case "unverified 404":
				upstream, want = vault.ErrUnavailable, vault.ErrUnavailable
			case "different item":
				h.ItemID, want = pgdoc.NewID(), vault.ErrIdentity
			case "different timestamp":
				fake.stamp = func(_, _, id string) error {
					h.ItemID, h.CreatedAt = id, now.Add(time.Second)
					return nil
				}
				want = vault.ErrIdentity
			case "pre-existing item":
				h.CreatedAt, want = slot.ReservedAt.Add(-6*time.Minute), vault.ErrIdentity
			}
			l.Secrets["db"] = slot
			err := l.repairSlot(t.Context(), fake, "service", vaultRequest{path: "db"}, now)
			if err != want || l.hasPending() == released || (len(l.Secrets) == 0) != released {
				t.Fatalf("incorrect proof decision: %v", err)
			}
			if test == "legacy 404" && !l.Secrets["db"].ReservedAt.Equal(now) {
				t.Fatal("legacy reservation had no grace period")
			}
			if (saved == 1) != (released || test == "legacy 404") {
				t.Fatalf("unexpected saves: %d", saved)
			}
		})
	}
}
