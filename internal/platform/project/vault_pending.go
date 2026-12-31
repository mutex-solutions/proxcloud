package project

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

type vaultItemMetadata interface {
	History(context.Context, string, string) (vault.History, error)
	StampItem(context.Context, string, string, string) error
	Key(context.Context, string, string) (vault.Key, error)
	RecoverKeyDelete(context.Context, string, string, uint64) (bool, error)
}

// Settle only a new KV item under the project and site locks. The provider's
// item creation time is not a version timestamp and is independent of our clock.
func (l *vaultQuota) settleSecret(ctx context.Context, ns vaultItemMetadata, service string, q vaultRequest, slot vaultSlot, h vault.History) error {
	if h.Current != 1 || len(h.Versions) != 1 || h.Versions[0].Deleted || h.Versions[0].Destroyed || h.CreatedAt.IsZero() || h.HasOtherMetadata ||
		h.ItemID != "" && h.ItemID != slot.ID {
		return vault.ErrIdentity
	}
	if h.ItemID == "" {
		if err := ns.StampItem(ctx, service, q.path, slot.ID); err != nil {
			return err
		}
		stamped, err := ns.History(ctx, service, q.path)
		if err != nil {
			return err
		}
		if stamped.ItemID != slot.ID || !stamped.CreatedAt.Equal(h.CreatedAt) || stamped.Current != h.Current || stamped.HasOtherMetadata {
			return vault.ErrIdentity
		}
	}
	slot.CreatedAt, slot.Version = h.CreatedAt.UTC(), h.Current
	return l.complete(ctx, q, slot)
}

// Repair may finish an identity stamp or turn deletion back off. It never
// repeats a data write, key creation, rotation, floor change or deletion.
func (l *vaultQuota) repairSlot(ctx context.Context, ns vaultItemMetadata, service string, q vaultRequest, now time.Time) error {
	slots, name := l.Secrets, q.path
	if q.key != "" {
		slots, name = l.Keys, q.key
	}
	slot := slots[name]
	if !slot.Pending {
		return nil
	}
	var err error
	if q.key != "" {
		// Earlier versions reserved names that Vault cannot hold. It answers them
		// with an error, never with a verified absence.
		if !vault.RoutableKey(name) {
			return l.saveSlot(ctx, slots, name, vaultSlot{})
		}
		if slot.DeleteVersion != 0 {
			gone, err := ns.RecoverKeyDelete(ctx, service, name, slot.DeleteVersion)
			if err != nil {
				return err
			}
			if gone {
				return l.saveSlot(ctx, slots, name, vaultSlot{})
			}
			return l.complete(ctx, q, slot)
		}
		var key vault.Key
		key, err = ns.Key(ctx, service, name)
		if err == nil {
			if slot.RotateVersion != 0 && slot.RotateVersion == key.Latest {
				slot.RotatedAt = slot.RotatedBefore
			}
			slot.Version = key.Latest
			return l.complete(ctx, q, slot)
		}
	} else {
		var h vault.History
		h, err = ns.History(ctx, service, name)
		if err == nil {
			// Allow clock skew between Bao and the portal, but do not adopt a
			// much older unstamped item after a failed CAS-0 write.
			if h.ItemID == "" && slot.ReservedAt.Sub(h.CreatedAt) > 5*time.Minute {
				return vault.ErrIdentity
			}
			return l.settleSecret(ctx, ns, service, q, slot, h)
		}
	}
	if err != vault.ErrNotFound {
		return err
	}
	if slot.ReservedAt.IsZero() {
		// Legacy pending slots have no reservation time. Start their wait
		// at the first verified absence instead of assuming it elapsed.
		slot.ReservedAt = now
		return l.saveSlot(ctx, slots, name, slot)
	}
	if now.Sub(slot.ReservedAt) < time.Minute {
		return nil
	}
	return l.saveSlot(ctx, slots, name, vaultSlot{})
}

// ReconcilePendingVault runs even without metering. A binding with no pending
// slots needs no provider calls. Ownership and engine checks precede repair.
func (h *Handler) ReconcilePendingVault(ctx context.Context) {
	if h == nil || h.vaultProvider == nil || h.cloud == nil {
		return
	}
	h.forReadyVaultBindings(ctx, func(row vaultBindingRecord) {
		if err := h.reconcilePendingVaultBinding(ctx, row); err != nil {
			reason := "verification unavailable"
			if errors.Is(err, vault.ErrIdentity) || errors.Is(err, vault.ErrConfiguration) {
				reason = "identity or engine mismatch"
			}
			slog.Warn("vault: inventory repair incomplete", "project", row.Namespace.ProjectID, "service", row.Namespace.ServiceID, "reason", reason)
		}
	})
}

func (h *Handler) reconcilePendingVaultBinding(ctx context.Context, saved vaultBindingRecord) error {
	db, v := h.cloud.DB(), h.vaultProvider
	b, o := saved.Namespace, saved.Owner
	if !b.Valid() || saved.ID != b.ProjectID+":"+b.ServiceID {
		return vault.ErrIdentity
	}
	return db.WithAdvisoryLockWait(ctx, "vault:"+saved.ID, false, vaultProjectWait, func(locked context.Context) error {
		row, found, err := v.bindings.load(locked, saved.ID)
		if err != nil || !found || row != saved || row.Phase != vaultReady {
			return vault.ErrIdentity
		}
		l, err := v.quota(locked, row.ID, vaultSite{binding: b, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
		if err != nil || l == nil || !l.valid(b) {
			return vault.ErrUnavailable
		}
		if !l.hasPending() {
			return nil
		}
		if _, err := verifyVaultBindingOwner(locked, db, saved); err != nil {
			return err
		}
		operation, cancel := context.WithTimeout(locked, 45*time.Second)
		defer cancel()
		return v.access.WithVaultAccess(operation, o.Installation, b.ServiceID, o.Location, o.Region, func(guard context.Context, in *platformlife.Installation, _ bool) error {
			if in == nil || in.ID != o.Installation || in.ServiceID != o.Location || in.Status.Providers == nil || in.Status.Providers.Vault != b.ServiceID ||
				in.Status.Vault == nil || in.Status.Vault.SealID != o.Seal || in.Status.Vault.Workload.ClusterID != o.Cluster {
				return vault.ErrIdentity
			}
			return v.login.WithVaultProvisioner(guard, in, func(c *vault.Client, service string) error {
				n, err := c.VerifyNamespace(guard, service, b)
				if err != nil {
					return err
				}
				if err := n.VerifyEngines(guard, service); err != nil {
					return err
				}
				return l.repairPending(guard, n, service, time.Now().UTC())
			})
		})
	})
}

func (l *vaultQuota) repairPending(ctx context.Context, ns vaultItemMetadata, service string, now time.Time) error {
	var result error
	for path := range l.Secrets {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		result = errors.Join(result, l.repairSlot(ctx, ns, service, vaultRequest{path: path}, now))
	}
	for key := range l.Keys {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		result = errors.Join(result, l.repairSlot(ctx, ns, service, vaultRequest{key: key}, now))
	}
	return result
}

func (l *vaultQuota) hasPending() bool {
	for _, slots := range []map[string]vaultSlot{l.Secrets, l.Keys} {
		for _, slot := range slots {
			if slot.Pending {
				return true
			}
		}
	}
	return false
}
