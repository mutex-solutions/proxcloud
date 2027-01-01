package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A removal goes one way. "removing" closes the Vault for everybody. "deleting"
// says that the journal has the deletion, so the namespace may be deleted. At the
// end the binding and its inventory are gone and the tombstone stays: a restored
// backup can hold the namespace again, but no binding can name its path.
const (
	vaultRemoving       = "removing"
	vaultDeleting       = "deleting"
	vaultDetached       = "detached"    // only an answer
	vaultUnavailable    = "unavailable" // only an answer: a ready Vault where the operator has switched the provider off
	vaultTombstoneTable = "vault_removals"
)

var (
	errVaultRemoving = errors.New("vault: the namespace is still being deleted")
	errVaultBusy     = httpx.NewError(http.StatusConflict, http.StatusConflict, "Managed Vault is busy in this project. Try again")
	errVaultOwner    = httpx.NewError(http.StatusConflict, http.StatusConflict, "The owner of this project's Managed Vault could not be verified. The project was not moved")
)

type vaultCounts struct {
	Secrets int `json:"vaultSecretCount"`
	Keys    int `json:"vaultKeyCount"`
}

func (l vaultLedger) counts() vaultCounts {
	return vaultCounts{len(l.Secrets) + len(l.QuarantinedSecrets), len(l.Keys) + len(l.QuarantinedKeys)}
}

// The ID is the namespace path, which holds the random generation.
type vaultTombstone struct {
	ID          string             `json:"id"`
	Binding     vaultBindingRecord `json:"binding"`
	Inventory   vaultLedger        `json:"inventory"`
	RequestedAt time.Time          `json:"requestedAt"`
	RequestedBy string             `json:"requestedBy,omitempty"` // empty: the project's deletion
	RemovedAt   time.Time          `json:"removedAt,omitzero"`
}

func (r vaultBindingRecord) removing() bool {
	return r.Phase == vaultRemoving || r.Phase == vaultDeleting
}

// hasData: the setup is done, so there is an inventory.
func (r vaultBindingRecord) hasData() bool { return r.Phase == vaultReady || r.Phase == vaultReview }

func (r vaultBindingRecord) at(in *platformlife.Installation) bool {
	o := r.Owner
	return in != nil && in.ID == o.Installation && in.ServiceID == o.Location && in.Status.Providers != nil && in.Status.Providers.Vault == r.Namespace.ServiceID &&
		in.Status.Vault != nil && in.Status.Vault.SealID == o.Seal && in.Status.Vault.Workload.ClusterID == o.Cluster &&
		r.owned(vaultTarget{r.Namespace.ProjectID, r.Namespace.ServiceID, o.Location, o.Region, o.Installation}, o)
}

func projectVaults(ctx context.Context, db *pgdoc.DB, project string) ([]vaultBindingRecord, error) {
	table := db.C("vault_bindings")
	if err := table.Ensure(ctx); err != nil {
		return nil, err
	}
	var rows []vaultBindingRecord
	err := table.Find(ctx, pgdoc.M{"namespace.projectId": project}, &rows, pgdoc.Sort(pgdoc.Asc("_id")))
	return rows, err
}

// closeVaultGrants ends every session of a binding and updates its logins. The
// portal is the only way to OpenBao, and it refuses a token without a session.
func closeVaultGrants(tx context.Context, db *pgdoc.DB, id string, login pgdoc.M) error {
	sessions, logins := db.C(vaultSessionTable), db.C(vaultLoginTable)
	if err := errors.Join(sessions.Ensure(tx), logins.Ensure(tx)); err != nil {
		return err
	}
	if _, err := sessions.DeleteMany(tx, pgdoc.M{"scope.id": id}); err != nil {
		return err
	}
	_, err := logins.SetFields(tx, pgdoc.M{"scope.id": id, "state": pgdoc.M{"$ne": loginRevoked}}, login, nil)
	return err
}

func (v *vaultProvider) swapBinding(ctx context.Context, old, next vaultBindingRecord) error {
	return v.db.WithTx(ctx, func(tx context.Context) error {
		table := v.db.C("vault_bindings")
		var current vaultBindingRecord
		if ok, err := table.GetForUpdate(tx, old.ID, &current); err != nil || !ok || current != old {
			return vault.ErrIdentity
		}
		if ok, err := table.Replace(tx, next.ID, next); err != nil || !ok {
			return vault.ErrUnavailable
		}
		return nil
	})
}

// remove answers for a Vault that is being removed, and starts the removal when
// asked to. The project and site locks are held.
func (v *vaultProvider) remove(ctx context.Context, t vaultTarget, row vaultBindingRecord, found bool, q vaultRequest, a *vaultAudit) (vaultAnswer, error) {
	switch {
	case !found:
		return nil, vault.ErrNotFound
	case q.action != vaultRemove && q.action != vaultOverview:
		return nil, vault.ErrConflict
	case !row.removing():
		if q.removal == nil || a.event.Actor == nil {
			return nil, vault.ErrInvalid
		}
		if err := v.fenceRemoval(ctx, row, q.removal, a.event.Actor.ID); err != nil {
			return nil, err
		}
	}
	return func() any { return vaultSummary{State: vaultRemoving, Service: t.service, Location: t.location} }, nil
}

// fenceRemoval closes the binding for good. Call it only inside WithVaultAccess:
// an open site has no login change left in its journal that still needs this binding.
func (v *vaultProvider) fenceRemoval(ctx context.Context, row vaultBindingRecord, confirmed *vaultCounts, by string) error {
	return v.db.WithTx(ctx, func(tx context.Context) error {
		stone := vaultTombstone{ID: row.Namespace.Path, Binding: row, RequestedAt: time.Now().UTC(), RequestedBy: by}
		inventory, table := v.db.C("vault_inventory"), v.db.C(vaultTombstoneTable)
		if inventory.Ensure(tx) != nil || table.Ensure(tx) != nil {
			return vault.ErrUnavailable
		}
		found, err := inventory.Get(tx, row.ID, &stone.Inventory)
		if err != nil {
			return vault.ErrUnavailable
		}
		if found != row.hasData() || found && !stone.Inventory.valid(row.Namespace) {
			return vault.ErrIdentity
		}
		if confirmed != nil && *confirmed != stone.Inventory.counts() {
			return vault.ErrConflict
		}
		next := row
		next.Phase = vaultRemoving
		if err := v.swapBinding(tx, row, next); err != nil {
			return err
		}
		if _, err := table.InsertOne(tx, stone); err != nil {
			return vault.ErrUnavailable
		}
		// The roles and tokens in OpenBao end with the namespace.
		if closeVaultGrants(tx, v.db, row.ID, pgdoc.M{"state": loginRevoked}) != nil {
			return vault.ErrUnavailable
		}
		return nil
	})
}

type vaultRemovalSite interface {
	vaultAccess
	vaultGrantJournal
	vaultBackupClock
	RunSnapshot(context.Context, string, bool) error
}

// Without this line a method that VaultJobs loses stops every removal, and only on a real site.
var _ vaultRemovalSite = (*platformlife.VaultJobs)(nil)

func removalEntry(b vault.Binding) platformlife.VaultFenceEntry {
	return platformlife.VaultFenceEntry{Action: "delete_namespace", ProjectID: b.ProjectID, SubjectID: b.Path[strings.LastIndexByte(b.Path, '-')+1:]}
}

// finishRemoval goes on from whatever step the last run reached. The caller holds
// the project lock. nil means that the binding is gone.
func (v *vaultProvider) finishRemoval(ctx context.Context, id string) error {
	site, ok := v.access.(vaultRemovalSite)
	if !ok {
		return vault.ErrUnavailable
	}
	row, found, err := v.bindings.load(ctx, id)
	if err != nil || !found {
		return err
	}
	b, o := row.Namespace, row.Owner
	var stone vaultTombstone
	if !row.removing() {
		return vault.ErrIdentity
	}
	if ok, err := v.db.C(vaultTombstoneTable).Get(ctx, b.Path, &stone); err != nil || !ok || stone.Binding.Namespace.Intent != b.Intent {
		return vault.ErrIdentity
	}
	// Every step proves again that the site is the one the binding names.
	atSite := func(use func(context.Context, *vault.Client, string) error) error {
		return site.WithVaultAccess(ctx, o.Installation, b.ServiceID, o.Location, o.Region, func(c context.Context, in *platformlife.Installation, _ bool) error {
			if !row.at(in) {
				return vault.ErrIdentity
			}
			return v.login.WithVaultProvisioner(c, in, func(client *vault.Client, token string) error { return use(c, client, token) })
		})
	}
	if row.Phase == vaultRemoving {
		if n := stone.Inventory.counts(); n.Secrets+n.Keys > 0 {
			// Nothing has changed since the fence, so a copy from after it has all there was.
			lastGood, _, err := site.VaultBackupTaken(ctx, o.Installation)
			if err != nil {
				return err
			}
			if !lastGood.After(stone.RequestedAt) {
				if err := site.RunSnapshot(ctx, o.Installation, true); err != nil {
					return err
				}
			}
		}
		if b.ID == "" { // the creation was never acknowledged: look whether it happened
			next := row
			err := atSite(func(c context.Context, client *vault.Client, token string) (err error) {
				next.Namespace, err = client.FindNamespace(c, token, b.Intent)
				return err
			})
			if err == vault.ErrNotFound {
				return v.archiveRemoval(ctx, row)
			}
			if err != nil {
				return err
			}
			if err := v.swapBinding(ctx, row, next); err != nil {
				return err
			}
			row, b = next, next.Namespace
		}
		// A namespace that is missing or not ours before its deletion was recorded stops here.
		verify := func(c context.Context, in *platformlife.Installation, _ bool) error {
			if !row.at(in) {
				return vault.ErrIdentity
			}
			return v.login.WithVaultProvisioner(c, in, func(client *vault.Client, token string) error {
				_, err := client.VerifyNamespace(c, token, b)
				if err == vault.ErrNotFound && row.RecoveryCase != "" {
					return nil // the snapshot that was restored is older than the namespace
				}
				if err != nil {
					return fmt.Errorf("namespace not verified before its deletion: %w", err)
				}
				return nil
			})
		}
		next := row
		next.Phase = vaultDeleting
		if err := site.WithVaultGrantChange(ctx, o.Installation, b.ServiceID, o.Location, o.Region, removalEntry(b), verify,
			func(c context.Context, _ *platformlife.Installation, _ bool) error {
				return v.swapBinding(c, row, next)
			}); err != nil {
			return err
		}
		row = next
	}
	gone := false
	if err := atSite(func(c context.Context, client *vault.Client, token string) (err error) {
		gone, err = client.DeleteNamespace(c, token, b)
		return err
	}); err != nil {
		return err
	}
	if !gone {
		return errVaultRemoving
	}
	return v.archiveRemoval(ctx, row)
}

func (v *vaultProvider) archiveRemoval(ctx context.Context, row vaultBindingRecord) error {
	return v.db.WithTx(ctx, func(tx context.Context) error {
		var current vaultBindingRecord
		bindings := v.db.C("vault_bindings")
		if ok, err := bindings.GetForUpdate(tx, row.ID, &current); err != nil || !ok || current != row {
			return vault.ErrIdentity
		}
		if ok, err := v.db.C(vaultTombstoneTable).SetByID(tx, row.Namespace.Path, pgdoc.M{"removedAt": time.Now().UTC()}, nil); err != nil || !ok {
			return vault.ErrUnavailable
		}
		if _, err := v.db.C("vault_inventory").DeleteByID(tx, row.ID); err != nil {
			return vault.ErrUnavailable
		}
		if ok, err := bindings.DeleteByID(tx, row.ID); err != nil || !ok {
			return vault.ErrUnavailable
		}
		return nil
	})
}

// EndVaultService settles every project of a Vault that went with its platform,
// in the transaction that forgets it: each binding ends like a removal, with its
// tombstone, and the provider leaves the projects.
func EndVaultService(ctx context.Context, db *pgdoc.DB, installation, service, by string) error {
	return db.WithTx(ctx, func(tx context.Context) error {
		v, table := &vaultProvider{db: db}, db.C("vault_bindings")
		if err := errors.Join(table.Ensure(tx), db.C(vaultTombstoneTable).Ensure(tx), db.C("vault_inventory").Ensure(tx)); err != nil {
			return err
		}
		var rows []vaultBindingRecord
		if err := table.Find(tx, pgdoc.M{"namespace.serviceId": service}, &rows, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
			return err
		}
		for _, row := range rows {
			if row.Owner.Installation != installation {
				return vault.ErrIdentity
			}
			if !row.removing() {
				if err := v.fenceRemoval(tx, row, nil, by); err != nil {
					return err
				}
				row.Phase = vaultRemoving
			}
			if err := v.archiveRemoval(tx, row); err != nil {
				return err
			}
		}
		ref := pgdoc.M{"serviceId": service, "provider": "vault"}
		_, err := db.C("project").PullFromArray(tx, pgdoc.M{"services": pgdoc.M{"$elemMatch": ref}}, "services", ref)
		return err
	})
}

// resumeRemoval finishes the journal entry of a deletion that stopped before the
// binding had it. The entry was made for a confirmed removal, and only that one.
func (v *vaultProvider) resumeRemoval(ctx context.Context, in *platformlife.Installation, region string, e platformlife.VaultFenceEntry) error {
	id, resumed := e.ProjectID+":"+in.Status.Providers.Vault, false
	err := v.db.WithTryAdvisoryLock(ctx, "vault:"+id, func(c context.Context) error {
		row, found, err := v.bindings.load(c, id)
		if err != nil || !found || !row.removing() || !row.at(in) || row.Owner.Region != region || removalEntry(row.Namespace) != e {
			return vault.ErrIdentity
		}
		next := row
		next.Phase = vaultDeleting
		err = v.swapBinding(c, row, next)
		resumed = err == nil
		return err
	})
	if err != nil || !resumed {
		return vault.ErrUnavailable
	}
	return nil
}

// FinishVaultRemovals is maintenance: it ends the removals that were confirmed.
func (h *Handler) FinishVaultRemovals(ctx context.Context) {
	v := h.vaultProvider
	if v == nil {
		return
	}
	var rows []vaultBindingRecord
	if err := v.db.C("vault_bindings").Find(ctx, pgdoc.M{"phase": pgdoc.M{"$in": []string{vaultRemoving, vaultDeleting}}}, &rows, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
		slog.Warn("vault: removal scan failed")
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		err := v.db.WithTryAdvisoryLock(ctx, "vault:"+row.ID, func(c context.Context) error { return v.finishRemoval(c, row.ID) })
		switch {
		case errors.Is(err, errVaultRemoving):
			slog.Info("vault: removal goes on with the next pass", "project", row.Namespace.ProjectID, "service", row.Namespace.ServiceID)
		case err != nil:
			slog.Warn("vault: removal not finished, retrying", "project", row.Namespace.ProjectID, "service", row.Namespace.ServiceID, "err", err)
		}
	}
}

// vaultOff is the overview without a live provider. A Vault that the project has
// there can only be removed; one that it never had can be detached.
func (h *Handler) vaultOff(ctx context.Context, id, organization string, s vaultSummary) (vaultAnswer, error) {
	db := h.cloud.DB()
	var row vaultBindingRecord
	found, err := db.C("vault_bindings").Get(ctx, id, &row)
	if err != nil || found && row.Owner.Organization != organization {
		return nil, vault.ErrUnavailable
	}
	if found {
		s.CanRemove = s.CanRemove && h.vaultProvider != nil && !row.removing()
		switch {
		case row.removing():
			s.State = vaultRemoving
		case !row.hasData():
			s.State = vaultPending
		default:
			var l vaultLedger
			if ok, err := db.C("vault_inventory").Get(ctx, id, &l); err != nil || !ok || !l.valid(row.Namespace) {
				return nil, vault.ErrUnavailable
			}
			n := l.counts()
			s.State, s.SecretCount, s.KeyCount = vaultUnavailable, n.Secrets, n.Keys
			if row.Phase == vaultReview {
				s.State = vaultReview
			}
		}
	}
	return func() any { return s }, nil
}

// detachVault takes a Vault that this project does not use off the project. The
// caller holds the project lock, so no enable can start meanwhile.
func (h *Handler) detachVault(ctx context.Context, q vaultRequest) (vaultAnswer, error) {
	db, id := h.cloud.DB(), q.project+":"+q.service
	for _, table := range []string{"vault_bindings", "vault_inventory"} {
		if used, err := db.C(table).Exists(ctx, pgdoc.M{"_id": id}); err != nil {
			return nil, vault.ErrUnavailable
		} else if used {
			return nil, vault.ErrConflict
		}
	}
	n, err := h.svc.repo.col.PullFromArray(ctx, pgdoc.M{"_id": q.project}, "services", pgdoc.M{"serviceId": q.service, "provider": "vault"})
	if err != nil || n != 1 {
		return nil, vault.ErrUnavailable
	}
	return func() any { return vaultSummary{State: vaultDetached, Service: q.service, Location: q.location} }, nil
}

// removeProjectVaults is the Vault leg of a project's deletion, after its grace
// period and its final charge. It starts each removal, FinishVaultRemovals ends
// it, and the rest of the teardown waits until every binding is gone.
func (h *Handler) removeProjectVaults(ctx context.Context, p *Project) error {
	if len(vaultServices(p)) == 0 {
		return nil
	}
	db := h.cloud.DB()
	rows, err := projectVaults(ctx, db, p.ID)
	if err != nil || len(rows) == 0 {
		return err
	}
	v := h.vaultProvider
	if v == nil {
		return errVaultAttached
	}
	for _, row := range rows {
		if row.removing() {
			continue // for good, and FinishVaultRemovals may hold the lock for long
		}
		err = errors.Join(err, db.WithAdvisoryLockWait(ctx, "vault:"+row.ID, false, vaultProjectWait, func(c context.Context) error {
			current, found, err := v.bindings.load(c, row.ID)
			if err != nil || !found || current.removing() {
				return err
			}
			if now, err := h.svc.GetProjectByID(c, p.ID); err != nil || now.Status != StatusDeleteInProgress {
				return errors.Join(errVaultAttached, err)
			}
			o := current.Owner
			return v.access.WithVaultAccess(c, o.Installation, current.Namespace.ServiceID, o.Location, o.Region, func(g context.Context, in *platformlife.Installation, _ bool) error {
				if !current.at(in) {
					return vault.ErrIdentity
				}
				return v.fenceRemoval(g, current, nil, "")
			})
		}))
	}
	if err != nil {
		return err
	}
	return errVaultRemoving
}

type vaultConfirmationKey struct{}

// WithVaultConfirmation carries the counts that a project's delete request confirms.
func WithVaultConfirmation(r *http.Request) context.Context {
	return context.WithValue(r.Context(), vaultConfirmationKey{}, r.URL.Query())
}

// confirmVaultLoss refuses to put a project on its way out while it holds secrets
// or keys that the request did not count. It runs in the transaction of the status.
func confirmVaultLoss(ctx context.Context, db *pgdoc.DB, p *Project) error {
	if len(vaultServices(p)) == 0 {
		return nil
	}
	rows, err := projectVaults(ctx, db, p.ID)
	if err != nil {
		return err
	}
	var total vaultCounts
	for _, row := range rows {
		if !row.hasData() { // an unfinished setup holds nothing, and a removal was confirmed on its own
			continue
		}
		var l vaultLedger
		if ok, err := db.C("vault_inventory").Get(ctx, row.ID, &l); err != nil {
			return err
		} else if !ok || !l.valid(row.Namespace) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The contents of this project's Managed Vault could not be verified. Contact your platform operator")
		}
		n := l.counts()
		total.Secrets, total.Keys = total.Secrets+n.Secrets, total.Keys+n.Keys
	}
	if total == (vaultCounts{}) {
		return nil
	}
	query, _ := ctx.Value(vaultConfirmationKey{}).(url.Values)
	if query.Get("vaultSecretCount") == strconv.Itoa(total.Secrets) && query.Get("vaultKeyCount") == strconv.Itoa(total.Keys) {
		return nil
	}
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
		"This project's Managed Vault holds %d secret paths and %d Transit keys, which are deleted with it. Confirm both numbers to delete the project (vaultSecretCount=%d&vaultKeyCount=%d)",
		total.Secrets, total.Keys, total.Secrets, total.Keys)).WithDetails(total)
}

// MoveVaultOwner gives the project's Vaults to the organization it moves to, in
// the transaction of the move. Every session ends and every login is blocked. The
// data stays, and the new owner issues new logins.
func MoveVaultOwner(ctx context.Context, db *pgdoc.DB, projectID, from, to string) error {
	return db.WithTx(ctx, func(tx context.Context) error {
		var p Project
		if ok, err := db.C("project").Get(tx, projectID, &p); err != nil || !ok {
			return err
		}
		for _, service := range vaultServices(&p) {
			id := projectID + ":" + service
			// Every Vault request holds this lock from its first check to its end.
			if free, err := db.TryLockXact(tx, "vault:"+id); err != nil {
				return err
			} else if !free {
				return errVaultBusy
			}
			table := db.C("vault_bindings")
			if err := table.Ensure(tx); err != nil {
				return err
			}
			var row vaultBindingRecord
			found, err := table.GetForUpdate(tx, id, &row)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			o := row.Owner
			if o.Organization != from || !row.owned(vaultTarget{projectID, service, o.Location, o.Region, o.Installation}, o) {
				return errVaultOwner
			}
			row.Owner.Organization = to
			if ok, err := table.Replace(tx, id, row); err != nil || !ok {
				return errors.Join(errVaultOwner, err)
			}
			if err := closeVaultGrants(tx, db, id, pgdoc.M{"state": loginBlocked, "scope.owner.organizationId": to}); err != nil {
				return err
			}
		}
		return nil
	})
}
