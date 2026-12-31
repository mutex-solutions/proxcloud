package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func (v *vaultProvider) forgetItem(ctx context.Context, t vaultTarget, q vaultRequest, a *vaultAudit) (vaultAnswer, error) {
	journal, ok := v.access.(vaultGrantJournal)
	if !ok {
		return nil, vault.ErrUnavailable
	}
	id := t.project + ":" + t.service
	row, found, err := v.bindings.load(ctx, id)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	if found && row.Phase == vaultReview {
		return nil, vault.ErrConflict
	}
	if !found || row.Phase != vaultReady || !row.Namespace.Valid() || row.Namespace.ProjectID != t.project || row.Namespace.ServiceID != t.service ||
		row.Owner.Organization != a.event.OrganizationID || row.Owner.Installation != t.installation || row.Owner.Location != t.location || row.Owner.Region != t.region {
		return nil, vault.ErrNotFound
	}
	quota, err := v.quota(ctx, id, vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
	if err != nil || quota == nil || !quota.valid(row.Namespace) {
		return nil, vault.ErrUnavailable
	}
	slot, found := quota.Secrets[q.path]
	if !found {
		return nil, vault.ErrNotFound
	}
	if slot.Pending || slot.ID != q.itemID || slot.CreatedAt.IsZero() {
		return nil, vault.ErrConflict
	}
	entry, err := platformlife.ForgetReceipt(t.project, q.path, slot.ID, slot.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, vault.ErrIdentity
	}
	a.item = slot.ID
	return a.dispatch(ctx, func() (vaultAnswer, error) {
		prepare := func(ctx context.Context, in *platformlife.Installation, _ bool) error {
			scope, l, err := v.appScope(ctx, t, a.event.OrganizationID, in)
			if err != nil || scope != row || l.Secrets[q.path] != slot {
				return vault.ErrIdentity
			}
			return v.withAppNamespace(ctx, in, scope, func(n vault.Namespace, service string) error {
				h, err := n.History(ctx, service, q.path)
				if err != nil {
					return err
				}
				if !h.MatchesItem(slot.ID, slot.CreatedAt) {
					return vault.ErrIdentity
				}
				return nil
			})
		}
		apply := func(ctx context.Context, in *platformlife.Installation, _ bool) error {
			scope, l, err := v.appScope(ctx, t, a.event.OrganizationID, in)
			if err != nil || scope != row {
				return vault.ErrIdentity
			}
			return v.withAppNamespace(ctx, in, scope, func(n vault.Namespace, service string) error {
				return l.applyForget(ctx, n.ForgetItem, service, entry)
			})
		}
		if err := journal.WithVaultGrantChange(ctx, t.installation, t.service, t.location, t.region, entry, prepare, apply); err != nil {
			return nil, err
		}
		return func() any { return map[string]bool{"forgotten": true} }, nil
	})
}

// The regional lock is held. Try, rather than wait for, the project lock:
// interactive requests take the same locks in the opposite order.
func (v *vaultProvider) finishPendingForget(ctx context.Context, in *platformlife.Installation, region string, entry platformlife.VaultFenceEntry) error {
	t := vaultTarget{entry.ProjectID, in.Status.Providers.Vault, in.ServiceID, region, in.ID}
	applied := false
	err := v.db.WithTryAdvisoryLock(ctx, "vault:"+t.project+":"+t.service, func(locked context.Context) error {
		row, found, err := v.bindings.load(locked, t.project+":"+t.service)
		if err != nil || !found {
			return vault.ErrUnavailable
		}
		scope, quota, err := v.appScope(locked, t, row.Owner.Organization, in)
		if err != nil {
			return err
		}
		err = v.withAppNamespace(locked, in, scope, func(n vault.Namespace, service string) error {
			return quota.applyForget(locked, n.ForgetItem, service, entry)
		})
		applied = err == nil
		return err
	})
	if err != nil || !applied {
		return vault.ErrUnavailable
	}
	return nil
}

// Apply only a verified receipt under the project and regional locks. The
// journal does not store a path: find it in the inventory by opaque item ID.
func (l *vaultQuota) applyForget(ctx context.Context, remove func(context.Context, string, string, string, time.Time) error, service string, entry platformlife.VaultFenceEntry) error {
	if entry.Action != "forget_item" || entry.ProjectID != l.Binding.ProjectID {
		return vault.ErrIdentity
	}
	for path, slot := range l.Secrets {
		if slot.ID != entry.SubjectID {
			continue
		}
		if slot.Pending || !entry.MatchesDeletion(l.Binding.ProjectID, path, slot.ID, slot.CreatedAt.UTC().Format(time.RFC3339Nano)) {
			return vault.ErrIdentity
		}
		if err := remove(ctx, service, path, slot.ID, slot.CreatedAt); err != nil {
			return err
		}
		// Removing the slot also invalidates workload logins bound to its ID.
		return l.saveSlot(ctx, l.Secrets, path, vaultSlot{})
	}
	// A committed quota removal already proved absence. The final journal save
	// may have failed; never dispatch a delete for a replacement slot.
	return nil
}
