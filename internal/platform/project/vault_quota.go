package project

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// One budget per service/project per portal replica, not per user, key,
// namespace generation, or operation. Do not allocate for unverified IDs.
type vaultRates struct{ requestRates }

func (v *vaultRates) allow(id string, now time.Time) bool {
	return v.take(id, now, 20, 20, 0)
}

type requestRates struct {
	mu      sync.Mutex
	buckets map[string]*rate.Limiter
	swept   time.Time
}

func (v *requestRates) take(id string, now time.Time, limit rate.Limit, burst, maxKeys int) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.buckets == nil {
		v.buckets = map[string]*rate.Limiter{}
	}
	if now.Sub(v.swept) >= time.Minute {
		maps.DeleteFunc(v.buckets, func(_ string, b *rate.Limiter) bool { return b.TokensAt(now) >= float64(b.Burst()) })
		v.swept = now
	}
	if v.buckets[id] == nil {
		if maxKeys > 0 && len(v.buckets) >= maxKeys {
			return false
		}
		v.buckets[id] = rate.NewLimiter(limit, burst)
	}
	return v.buckets[id].AllowN(now, 1)
}

// The provisioning/reconciliation owner must seed a complete, generation-bound
// inventory. No row is NOT an empty vault. Only metadata goes into PostgreSQL.
type vaultLedger struct {
	Binding vault.Binding        `json:"binding"`
	Secrets map[string]vaultSlot `json:"secrets"`
	Keys    map[string]vaultSlot `json:"keys"`
	// Every durable reservation/completion changes this revision. A restored
	// or legacy ledger without revision does not prove a continuous hour.
	InventoryRevision string `json:"inventoryRevision,omitempty"`
	// Names that a restore brought and that this ledger did not know. Vault holds
	// them, so they take a place in the limit, but without a slot nothing can use them.
	QuarantinedSecrets []string `json:"quarantinedSecrets,omitempty"`
	QuarantinedKeys    []string `json:"quarantinedKeys,omitempty"`
}

type vaultSlot struct {
	ID            string    `json:"id"`
	Pending       bool      `json:"pending"`
	DeleteVersion uint64    `json:"deleteVersion,omitempty"`
	ReservedAt    time.Time `json:"reservedAt,omitzero"`
	RotatedAt     time.Time `json:"rotatedAt,omitempty"`
	// Of a pending rotation: the version it starts from, and RotatedAt before it. A rotation that did not happen gives
	// the time back.
	RotateVersion uint64    `json:"rotateVersion,omitempty"`
	RotatedBefore time.Time `json:"rotatedBefore,omitzero"`
	CreatedAt     time.Time `json:"createdAt,omitzero"`
	// Version is the newest one that the portal knows of. After a restore, a
	// lower one in Vault says that later values were lost.
	Version uint64 `json:"version,omitempty"`
}

func (l vaultLedger) valid(b vault.Binding) bool {
	if n := l.counts(); l.Binding != b || l.Secrets == nil || l.Keys == nil || n.Secrets > 100 || n.Keys > 10 {
		return false
	}
	ids := map[string]bool{}
	for _, group := range []struct {
		items map[string]vaultSlot
		held  []string
		valid func(string) bool
	}{{l.Secrets, l.QuarantinedSecrets, vault.ValidPath}, {l.Keys, l.QuarantinedKeys, vault.ValidKey}} {
		for _, name := range group.held {
			if _, slot := group.items[name]; slot || !group.valid(name) {
				return false
			}
		}
		for name, s := range group.items {
			if !group.valid(name) || !vaultObjectID.MatchString(s.ID) || ids[s.ID] {
				return false
			}
			ids[s.ID] = true
		}
	}
	return true
}

func vaultNames(slots map[string]vaultSlot) []string {
	names := make([]string, 0, len(slots))
	for name, s := range slots {
		if !s.Pending {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

type vaultQuota struct {
	vaultLedger
	secretLimit, keyLimit int
	growth                bool
	save                  func(context.Context, vaultLedger) error
}

func loadVaultQuota(ctx context.Context, db *pgdoc.DB, id string, site vaultSite) (*vaultQuota, error) {
	store := db.C("vault_inventory")
	var l vaultLedger
	ok, err := store.Get(ctx, id, &l)
	if err == nil && (!ok || !l.valid(site.binding)) {
		return nil, vault.ErrIdentity
	}
	if err != nil || site.secretLimit < 1 || site.secretLimit > 100 || site.keyLimit < 1 || site.keyLimit > 10 {
		return nil, vault.ErrUnavailable
	}
	return &vaultQuota{l, site.secretLimit, site.keyLimit, site.growth, func(ctx context.Context, l vaultLedger) error {
		l.InventoryRevision = pgdoc.NewID()
		if updated, err := store.Replace(ctx, id, l); err != nil || !updated {
			return vault.ErrUnavailable
		}
		return nil
	}}, nil
}

// Called only under the service/project session lock. Reserve before the first
// mutation. A failed dispatch or lost result leaves a durable pending slot:
// no retry, reallocation or charge until independent metadata reconciliation.
func (l *vaultQuota) admit(ctx context.Context, q vaultRequest, now time.Time) (vaultSlot, error) {
	if q.path == "" && q.key == "" {
		return vaultSlot{}, nil
	}
	slots, held, name, limit := l.Secrets, l.QuarantinedSecrets, q.path, l.secretLimit
	if q.key != "" {
		slots, held, name, limit = l.Keys, l.QuarantinedKeys, q.key, l.keyLimit
	}
	slot, exists := slots[name]
	if slot.Pending {
		return slot, vault.ErrConflict
	}
	create := q.action == vaultCreate || (q.action == vaultWrite && q.cas == 0)
	if !exists && !create {
		return slot, vault.ErrNotFound
	}
	if (create || q.action == vaultWrite || q.action == vaultRestore || q.action == vaultRotate) && !l.growth {
		return slot, noNewVaultData(ctx, vaultTarget{project: l.Binding.ProjectID, service: l.Binding.ServiceID}, q.action)
	}
	switch {
	case create:
		if exists || len(slots)+len(held) >= limit || slices.Contains(held, name) {
			return slot, vault.ErrConflict
		}
		slot = vaultSlot{ID: pgdoc.NewID(), Pending: true}
	case q.action == vaultRotate:
		// Keep at most 100 versions. There is no implicit trim or retry.
		if q.version >= 100 {
			return slot, vault.ErrConflict
		}
		if !slot.RotatedAt.IsZero() && now.Sub(slot.RotatedAt) < time.Hour {
			return slot, errVaultRotatedLately
		}
		slot.Pending = true
		slot.RotateVersion, slot.RotatedBefore, slot.RotatedAt = q.version, slot.RotatedAt, now
	case q.action == vaultKeyConfig || q.action == vaultKeyDelete:
		slot.Pending = true
		if q.action == vaultKeyDelete {
			slot.DeleteVersion = q.version
		}
	default:
		return slot, nil
	}
	slot.ReservedAt = now
	return slot, l.saveSlot(ctx, slots, name, slot)
}

func (l *vaultQuota) complete(ctx context.Context, q vaultRequest, slot vaultSlot) error {
	if !slot.Pending {
		return nil
	}
	slot.Pending = false
	slot.DeleteVersion, slot.RotateVersion = 0, 0
	slot.ReservedAt, slot.RotatedBefore = time.Time{}, time.Time{}
	if q.key != "" {
		return l.saveSlot(ctx, l.Keys, q.key, slot)
	}
	return l.saveSlot(ctx, l.Secrets, q.path, slot)
}

func (l *vaultQuota) saveSlot(ctx context.Context, slots map[string]vaultSlot, name string, slot vaultSlot) error {
	old, existed := slots[name]
	if slot.ID == "" {
		delete(slots, name)
	} else {
		slots[name] = slot
	}
	if err := l.save(ctx, l.vaultLedger); err != nil {
		if existed {
			slots[name] = old
		} else {
			delete(slots, name)
		}
		return err
	}
	return nil
}
