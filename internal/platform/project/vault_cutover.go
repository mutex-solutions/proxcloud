package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// cutoverProjects settles every binding of a restored installation once for
// this recovery case, and returns the journal entry of each. The caller holds the
// site alone. A project that is done stays done when the call is repeated.
func (v *vaultProvider) cutoverProjects(ctx context.Context, in *platformlife.Installation, q platformlife.VaultCutover) ([]platformlife.VaultFenceEntry, error) {
	table := v.db.C("vault_bindings")
	var rows []vaultBindingRecord
	if table.Ensure(ctx) != nil || table.Find(ctx, pgdoc.M{"owner.installationId": in.ID}, &rows, pgdoc.Sort(pgdoc.Asc("_id"))) != nil {
		return nil, vault.ErrUnavailable
	}
	entries := make([]platformlife.VaultFenceEntry, 0, len(rows))
	for _, row := range rows {
		if row.RecoveryCase != q.CaseID {
			if end, ok := ctx.Deadline(); ok && time.Until(end) < 30*time.Second {
				return nil, platformlife.ErrVaultBusy
			}
			done := false
			// Try, rather than wait: a request takes the two locks in the opposite order.
			err := v.db.WithTryAdvisoryLock(ctx, "vault:"+row.ID, func(c context.Context) (err error) {
				done = true
				row, err = v.cutoverProject(c, in, row, q)
				return err
			})
			if err != nil {
				return nil, err
			}
			if !done {
				return nil, platformlife.ErrVaultBusy
			}
		}
		switch {
		case row.RecoveryCase != q.CaseID: // of another Vault: nothing can open it here
		case row.Phase == vaultDeleting:
			entries = append(entries, removalEntry(row.Namespace))
		default:
			entries = append(entries, platformlife.VaultFenceEntry{Action: "cutover", ProjectID: row.Namespace.ProjectID, SubjectID: row.Generation})
		}
	}
	return entries, nil
}

// cutoverProject ends what a snapshot can bring back: every session is deleted
// and every login blocked, under a new generation that no earlier row names.
// Data opens again only where the restored namespace is what a proven portal
// knows. Everything else waits for the project's owner.
func (v *vaultProvider) cutoverProject(ctx context.Context, in *platformlife.Installation, row vaultBindingRecord, q platformlife.VaultCutover) (vaultBindingRecord, error) {
	row, found, err := v.bindings.load(ctx, row.ID)
	if err != nil || !found {
		return row, vault.ErrUnavailable
	}
	if !row.at(in) {
		return row, nil
	}
	next := row
	next.Generation, next.RecoveryCase = vaultRandomID(), q.CaseID
	removed := slices.Contains(q.Journal, removalEntry(row.Namespace))
	switch {
	case removed || row.removing():
		// Confirmed before the restore. The maintenance job deletes the namespace,
		// or finds that the snapshot does not have it.
		if next.Phase = vaultRemoving; row.Namespace.Valid() {
			next.Phase = vaultDeleting
		}
	case row.Phase == vaultCreating:
	default:
		var same bool
		same, err = v.restoredNamespace(ctx, in, row, q.Journal)
		switch {
		case err == vault.ErrNotFound && row.Phase == vaultConfiguring:
			// Never used, and the snapshot is older: the next enable makes it again.
			next.Phase, next.Namespace.ID = vaultCreating, ""
		case err != nil && err != vault.ErrNotFound:
			return row, err
		case row.Phase != vaultConfiguring && (!same || !q.Proven):
			next.Phase = vaultReview
		}
	}
	return next, v.db.WithTx(ctx, func(tx context.Context) error {
		if removed && !row.removing() {
			if err := v.fenceRemoval(tx, row, nil, ""); err != nil {
				return err
			}
			row.Phase = vaultRemoving
		}
		if err := v.swapBinding(tx, row, next); err != nil {
			return err
		}
		// The snapshot has other credentials for a login than the portal, or none.
		// Without its handles, the cleanup removes the role that has its name.
		return closeVaultGrants(tx, v.db, row.ID, pgdoc.M{"state": loginBlocked, "role": "", "accessor": "", "roleDeleting": false,
			"scope.generation": next.Generation, "scope.recoveryCase": next.RecoveryCase})
	})
}

// restoredNamespace says whether the namespace holds exactly what the portal
// recorded, after the recorded deletions were applied to it again. ErrNotFound:
// the snapshot does not have it. Any other error is of the site, not of this
// project: what is wrong with one project must not keep the others closed.
func (v *vaultProvider) restoredNamespace(ctx context.Context, in *platformlife.Installation, row vaultBindingRecord, journal []platformlife.VaultFenceEntry) (same bool, err error) {
	err = v.login.WithVaultProvisioner(ctx, in, func(c *vault.Client, service string) error {
		why := func() error {
			if row.Phase == vaultConfiguring {
				_, err := c.VerifyNamespace(ctx, service, row.Namespace)
				return err
			}
			setup := &vaultSetup{client: c, token: service}
			if err := setup.verify(ctx, row.Namespace); err != nil {
				return err
			}
			l, err := v.quota(ctx, row.ID, vaultSite{binding: row.Namespace, secretLimit: vaultSecretLimit, keyLimit: vaultKeyLimit})
			if err != nil {
				return err
			}
			same, err = l.settleRestored(ctx, setup.ns, service, journal)
			return err
		}()
		if why == nil || why == vault.ErrNotFound {
			return why
		}
		same = false
		if ctx.Err() != nil || c.VerifyActive(ctx, in.Status.Vault.Workload.ClusterID) != nil {
			return vault.ErrUnavailable
		}
		return nil
	})
	return same, err
}

type vaultRestored interface {
	Inventory(context.Context, string) ([]string, []string, error)
	History(context.Context, string, string) (vault.History, error)
	Key(context.Context, string, string) (vault.Key, error)
	ForgetItem(context.Context, string, string, string, time.Time) error
}

// settleRestored forgets again what was forgotten after the snapshot, and only
// that very item, then compares names, identities and versions with the ledger.
func (l *vaultQuota) settleRestored(ctx context.Context, ns vaultRestored, service string, journal []platformlife.VaultFenceEntry) (bool, error) {
	forgotten := map[string][]platformlife.VaultFenceEntry{}
	for _, e := range journal {
		if e.Action == "forget_item" && e.ProjectID == l.Binding.ProjectID {
			forgotten[e.PathSHA256] = append(forgotten[e.PathSHA256], e)
		}
	}
	names, keys, err := ns.Inventory(ctx, service)
	if err != nil {
		return false, err
	}
	paths := map[string]vault.History{}
	for _, path := range names {
		h, err := ns.History(ctx, service, path)
		if err != nil {
			return false, err
		}
		sum := sha256.Sum256([]byte(path))
		if slices.ContainsFunc(forgotten[hex.EncodeToString(sum[:])], func(e platformlife.VaultFenceEntry) bool {
			return e.MatchesDeletion(l.Binding.ProjectID, path, h.ItemID, h.CreatedAt.UTC().Format(time.RFC3339Nano))
		}) {
			if err := ns.ForgetItem(ctx, service, path, h.ItemID, h.CreatedAt); err != nil {
				return false, err
			}
			continue
		}
		paths[path] = h
	}
	// A deletion that was cut off before the case still has its slot.
	for _, entries := range forgotten {
		for _, e := range entries {
			if err := l.applyForget(ctx, ns.ForgetItem, service, e); err != nil {
				return false, err
			}
		}
	}
	if len(paths) != len(l.Secrets) || !slices.Equal(keys, vaultNames(l.Keys)) || l.hasPending() {
		return false, nil
	}
	for path, slot := range l.Secrets {
		if h := paths[path]; !h.MatchesItem(slot.ID, slot.CreatedAt) || h.Current != slot.Version {
			return false, nil
		}
	}
	for name, slot := range l.Keys {
		if k, err := ns.Key(ctx, service, name); err != nil || k.Latest != slot.Version {
			return false, err
		}
	}
	return true, nil
}
