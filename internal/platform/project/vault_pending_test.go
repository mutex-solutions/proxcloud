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
		!l.Secrets[path].CreatedAt.Equal(h.CreatedAt) || !l.Keys[name].RotatedAt.Equal(rotated) || l.Secrets[path].Version != 1 || l.Keys[name].Version != 2 {
		t.Fatal("repair did not settle each reservation exactly once")
	}
	rotate.version = 2
	if _, err := l.execute(t.Context(), fake, "child", "service", rotate, &audit); err != errVaultRotatedLately || rotations != 1 {
		t.Fatal("repair reset the rotation cooldown")
	}
}

// A rotation that did not happen starts no waiting time, and gives back the one that ran before it.
func TestVaultFailedRotationKeepsTheEarlierCooldown(t *testing.T) {
	for _, before := range []time.Time{{}, time.Now().UTC().Add(-2 * time.Hour)} {
		original := vaultSlot{ID: pgdoc.NewID(), RotatedAt: before, Version: 3}
		l := vaultQuota{vaultLedger: vaultLedger{Keys: map[string]vaultSlot{"key": original}}, keyLimit: 1, growth: true, save: func(context.Context, vaultLedger) error { return nil }}
		key, down := vault.Key{Name: "key", Latest: 3, MinDecryption: 1}, true
		fake := fixtureVaultData{
			key: func(string, string) (vault.Key, error) { return key, nil },
			rotate: func(string, string, uint64) (vault.Key, error) {
				if down {
					return vault.Key{}, vault.ErrUnavailable
				}
				key.Latest++
				return key, nil
			},
		}
		rotate := vaultRequest{action: vaultRotate, key: "key", version: 3}
		if _, err := l.execute(t.Context(), fake, "child", "service", rotate, new(vaultAudit)); err != vault.ErrUnavailable || !l.Keys["key"].Pending {
			t.Fatal("failed rotation:", err)
		}
		if err := l.repairPending(t.Context(), fake, "service", time.Now().UTC()); err != nil || l.Keys["key"] != original {
			t.Fatalf("slot after the repair: %+v, %v", l.Keys["key"], err)
		}
		down = false
		if _, err := l.execute(t.Context(), fake, "child", "service", rotate, new(vaultAudit)); err != nil || l.Keys["key"].Version != 4 {
			t.Fatal("the next rotation was refused:", err)
		}
		rotate.version = 4
		if _, err := l.execute(t.Context(), fake, "child", "service", rotate, new(vaultAudit)); err != errVaultRotatedLately {
			t.Fatal("a rotation that happened started no waiting time:", err)
		}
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

type keyChangeFixture struct {
	fixtureVaultData
	quota     *vaultQuota
	deleted   bool
	uncertain bool
}

func (f *keyChangeFixture) SetMinDecryption(_ context.Context, token, name string, expected, minimum uint64) (vault.Key, error) {
	if token != "child" || !f.quota.Keys[name].Pending || expected != 2 || minimum != 2 {
		return vault.Key{}, vault.ErrInvalid
	}
	return vault.Key{Name: name, Latest: expected, MinDecryption: minimum}, nil
}

func (f *keyChangeFixture) DeleteKey(_ context.Context, token, name, confirm string, expected uint64) error {
	slot := f.quota.Keys[name]
	if token != "child" || confirm != name || !slot.Pending || slot.DeleteVersion != expected || expected != 2 || f.deleted {
		return vault.ErrInvalid
	}
	if f.uncertain {
		return vault.ErrUnavailable
	}
	f.deleted = true
	return nil
}

func (f *keyChangeFixture) RecoverKeyDelete(_ context.Context, token, name string, expected uint64) (bool, error) {
	if token != "service" || name != "demo" || expected != 2 || f.uncertain {
		return false, vault.ErrUnavailable
	}
	return f.deleted, nil
}

func TestVaultKeyChangesFenceUntilVerified(t *testing.T) {
	ctx := t.Context()
	original := vaultSlot{ID: pgdoc.NewID(), RotatedAt: time.Now(), Version: 2}
	l := vaultQuota{vaultLedger: vaultLedger{Keys: map[string]vaultSlot{"demo": original}}, keyLimit: 1, save: func(context.Context, vaultLedger) error { return nil }}
	fake := &keyChangeFixture{quota: &l}
	fake.key = func(token, name string) (vault.Key, error) {
		if token != "child" || name != "demo" || fake.deleted {
			t.Fatal("unexpected key lookup")
		}
		return vault.Key{Name: name, Latest: 2, MinDecryption: 1}, nil
	}
	a := new(vaultAudit)
	apply := func(q vaultRequest) error {
		_, err := l.execute(ctx, fake, "child", "service", q, a)
		return err
	}
	config := vaultRequest{action: vaultKeyConfig, key: "demo", version: 1, minimum: 1}
	remove := vaultRequest{action: vaultKeyDelete, key: "demo", version: 1, confirm: "demo"}
	if apply(config) != vault.ErrConflict || apply(remove) != vault.ErrConflict || l.Keys["demo"] != original {
		t.Fatal("stale version changed the slot")
	}
	config.version, config.minimum, remove.version = 2, 2, 2
	if apply(config) != nil || l.Keys["demo"] != original || a.version != 2 {
		t.Fatal("configuration changed identity or rotation cooldown")
	}
	fake.uncertain = true
	encrypt := vaultRequest{action: vaultEncrypt, key: "demo", plaintext: []byte("fixture")}
	if apply(remove) != vault.ErrUnavailable || apply(encrypt) != vault.ErrUnavailable || !l.hasPending() || len(l.Keys) != 1 {
		t.Fatal("uncertain deletion released or reused the slot")
	}
	l.growth = true
	newKey := vaultRequest{action: vaultCreate, key: "new"}
	if _, err := l.admit(ctx, newKey, time.Now()); err != vault.ErrConflict {
		t.Fatal("pending key not counted")
	}
	fake.uncertain = false
	if err := l.repairPending(ctx, fake, "service", time.Now()); err != nil || l.Keys["demo"] != original {
		t.Fatal("failed deletion did not settle to the original slot", err)
	}
	if err := apply(remove); err != nil || len(l.Keys) != 0 || a.item != original.ID || !fake.deleted {
		t.Fatal("confirmed delete did not release the key", err)
	}
	if apply(encrypt) != vault.ErrNotFound || len(l.Keys) != 0 {
		t.Fatal("encrypt recreated a missing key")
	}
	if _, err := l.admit(ctx, newKey, time.Now()); err != nil {
		t.Fatal("cannot reuse freed capacity", err)
	}
}

func TestVaultDeletedKeyRecoversLostInventorySave(t *testing.T) {
	ctx := t.Context()
	l := vaultQuota{vaultLedger: vaultLedger{Keys: map[string]vaultSlot{"demo": {ID: pgdoc.NewID()}}}}
	fake := &keyChangeFixture{quota: &l}
	fake.key = func(_, name string) (vault.Key, error) {
		return vault.Key{Name: name, Latest: 2, MinDecryption: 1}, nil
	}
	l.save = func(_ context.Context, row vaultLedger) error {
		if len(row.Keys) == 0 {
			return vault.ErrUnavailable
		}
		return nil
	}
	q := vaultRequest{action: vaultKeyDelete, key: "demo", version: 2, confirm: "demo"}
	if answer, err := l.execute(ctx, fake, "child", "service", q, new(vaultAudit)); err != vault.ErrUnavailable || answer != nil || !fake.deleted || !l.hasPending() {
		t.Fatal("lost inventory save did not leave a pending deletion")
	}
	l.save = func(context.Context, vaultLedger) error { return nil }
	if err := l.repairPending(ctx, fake, "service", time.Now()); err != nil || len(l.Keys) != 0 {
		t.Fatal("verified absence did not settle the slot", err)
	}
}

// Vault has no route for these names, so it never confirms that the key is absent.
func TestVaultRepairReleasesUnroutableKeys(t *testing.T) {
	now := time.Now().UTC()
	slot := func() vaultSlot { return vaultSlot{ID: pgdoc.NewID(), Pending: true, ReservedAt: now} }
	b := vault.Binding{ID: "owned"}
	l := vaultQuota{vaultLedger: vaultLedger{Binding: b, Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{"orders-": slot(), "orders.": slot(), "-orders": slot(), "orders": slot()}},
		save: func(context.Context, vaultLedger) error { return nil }}
	if !l.valid(b) {
		t.Fatal("an inventory with a stuck name is no longer accepted")
	}
	fake := fixtureVaultData{key: func(string, string) (vault.Key, error) { return vault.Key{}, vault.ErrUnavailable }}
	if err := l.repairPending(t.Context(), fake, "service", now); err == nil || len(l.Keys) != 1 || !l.Keys["orders"].Pending {
		t.Fatal("wrong slots released", err, l.Keys)
	}
}
