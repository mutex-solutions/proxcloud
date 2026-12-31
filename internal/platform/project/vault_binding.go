package project

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// The scope is derived from the two attachments, the project and the locked
// installation. No request can supply the organization, cluster, seal or path.
type vaultOwner struct {
	Organization string `json:"organizationId"`
	Installation string `json:"installationId"`
	Location     string `json:"location"`
	Region       string `json:"region"`
	Cluster      string `json:"clusterId"`
	Seal         string `json:"sealId"`
}

type vaultBindingRecord struct {
	ID        string        `json:"id"`
	Owner     vaultOwner    `json:"owner"`
	Namespace vault.Binding `json:"namespace"`
	Phase     string        `json:"phase"`
	// Generation is new with every cutover to a restored Vault, and RecoveryCase
	// is the case that made it. Logins and sessions name the whole row, so one
	// from before the restore never matches it again.
	Generation   string `json:"generation,omitempty"`
	RecoveryCase string `json:"recoveryCase,omitempty"`
}

const (
	vaultCreating    = "creating"
	vaultConfiguring = "configuring"
	vaultReady       = "ready"
	vaultPending     = "pending" // public overview state for either setup phase
	// After a restore, until the owner has reviewed who may read and what was lost.
	vaultReview = platformlife.VaultBindingReview
)

type vaultBindings interface {
	load(context.Context, string) (vaultBindingRecord, bool, error)
	insertIntent(context.Context, vaultBindingRecord) error
	advance(context.Context, vaultBindingRecord, vaultBindingRecord) error
}

type vaultBindingStore struct{ db *pgdoc.DB }

func (s vaultBindingStore) load(ctx context.Context, id string) (vaultBindingRecord, bool, error) {
	var row vaultBindingRecord
	ok, err := s.db.C("vault_bindings").Get(ctx, id, &row)
	return row, ok, err
}

// Both collections must be empty for this ID, not just the binding table.
// The lock-owning session commits intent before the first creation attempt.
func (s vaultBindingStore) insertIntent(ctx context.Context, row vaultBindingRecord) error {
	if row.Phase != vaultCreating || row.Namespace.ID != "" {
		return vault.ErrIdentity
	}
	var existing vaultLedger
	if ok, err := s.db.C("vault_inventory").Get(ctx, row.ID, &existing); err != nil || ok {
		return vault.ErrIdentity
	}
	_, err := s.db.C("vault_bindings").InsertOne(ctx, row)
	return err
}

func (s vaultBindingStore) advance(ctx context.Context, old, next vaultBindingRecord) error {
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		table := s.db.C("vault_bindings")
		var current vaultBindingRecord
		found, err := table.GetForUpdate(ctx, old.ID, &current)
		if err != nil || !found || old != current || old.ID != next.ID || old.Owner != next.Owner || old.Namespace.Intent != next.Namespace.Intent {
			return vault.ErrIdentity
		}
		switch {
		case old.Phase == vaultCreating && old.Namespace.ID == "" && next.Phase == vaultConfiguring && next.Namespace.ID != "":
		case old.Phase == vaultConfiguring && next.Phase == vaultReady && next.Namespace == old.Namespace && next.Namespace.ID != "":
			// Insert, never upsert. An unexpected row (even an empty one) is a
			// reconciliation issue. A crash cannot leave only one half published.
			initial := struct {
				ID string `json:"id"`
				vaultLedger
			}{next.ID, vaultLedger{Binding: next.Namespace, Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{}, InventoryRevision: pgdoc.NewID()}}
			if _, err := s.db.C("vault_inventory").InsertOne(ctx, initial); err != nil {
				return vault.ErrIdentity
			}
		default:
			return vault.ErrIdentity
		}
		if ok, err := table.Replace(ctx, next.ID, next); err != nil || !ok {
			return vault.ErrUnavailable
		}
		return nil
	})
}

// The setup implementation is bound to one already-verified installation and
// provisioner login. Verify must be read-only, even for a repeated enable.
type vaultNamespaceSetup interface {
	reconcile(context.Context, vault.Intent) (vault.Binding, error)
	prepare(context.Context, vault.Binding) error
	verify(context.Context, vault.Binding) error
}

func (r vaultBindingRecord) owned(t vaultTarget, owner vaultOwner) bool {
	if r.ID != t.project+":"+t.service || r.Owner != owner || owner.Cluster == "" || owner.Seal == "" ||
		owner.Installation != t.installation || owner.Region != t.region || owner.Location != t.location ||
		r.Namespace.ProjectID != t.project || r.Namespace.ServiceID != t.service {
		return false
	}
	switch r.Phase {
	case vaultCreating:
		return r.Namespace.ID == "" && r.Namespace.Intent.Valid()
	case vaultConfiguring, vaultReady, vaultReview, vaultDeleting:
		return r.Namespace.Valid()
	case vaultRemoving: // without an ID when the creation was never acknowledged
		return r.Namespace.Valid() || r.Namespace.ID == "" && r.Namespace.Intent.Valid()
	}
	return false
}

// Only an explicit enable may reconcile creation or resume engine setup, and
// only for the original intent saved before the first dispatch.
func resolveVaultBinding(ctx context.Context, store vaultBindings, setup vaultNamespaceSetup, t vaultTarget, owner vaultOwner, enable bool) (vault.Binding, error) {
	if t.project == "" || t.service == "" || t.installation == "" || t.location == "" || t.region == "" ||
		owner.Organization == "" || owner.Cluster == "" || owner.Seal == "" || owner.Installation != t.installation ||
		owner.Location != t.location || owner.Region != t.region {
		return vault.Binding{}, vault.ErrIdentity
	}
	id := t.project + ":" + t.service
	row, found, err := store.load(ctx, id)
	if err != nil {
		return vault.Binding{}, vault.ErrUnavailable
	}
	if !found {
		if !enable {
			return vault.Binding{}, vault.ErrNotFound
		}
		intent, err := vault.NewIntent(t.project, t.service)
		if err != nil {
			return vault.Binding{}, vault.ErrIdentity
		}
		row = vaultBindingRecord{ID: id, Owner: owner, Namespace: vault.Binding{Intent: intent}, Phase: vaultCreating}
		if store.insertIntent(ctx, row) != nil {
			return vault.Binding{}, vault.ErrUnavailable
		}
	}
	if !row.owned(t, owner) {
		return vault.Binding{}, vault.ErrIdentity
	}
	if row.Phase == vaultCreating {
		if !enable {
			return vault.Binding{}, vault.ErrConflict
		}
		b, err := setup.reconcile(ctx, row.Namespace.Intent)
		if b.Intent != row.Namespace.Intent || !b.Valid() {
			return vault.Binding{}, vault.ErrUnavailable
		}
		next := row
		next.Namespace = b
		next.Phase = vaultConfiguring
		if store.advance(ctx, row, next) != nil {
			return vault.Binding{}, vault.ErrUnavailable
		}
		if err != nil {
			return vault.Binding{}, vault.ErrUnavailable
		}
		row = next
	}
	switch row.Phase {
	case vaultReady:
		if err := setup.verify(ctx, row.Namespace); err != nil {
			return vault.Binding{}, vault.ErrUnavailable
		}
	case vaultConfiguring:
		if !enable {
			return vault.Binding{}, vault.ErrConflict
		}
		if setup.prepare(ctx, row.Namespace) != nil || setup.verify(ctx, row.Namespace) != nil {
			return vault.Binding{}, vault.ErrUnavailable
		}
		next := row
		next.Phase = vaultReady
		if store.advance(ctx, row, next) != nil {
			return vault.Binding{}, vault.ErrUnavailable
		}
	default:
		return vault.Binding{}, vault.ErrIdentity
	}
	return row.Namespace, nil
}
