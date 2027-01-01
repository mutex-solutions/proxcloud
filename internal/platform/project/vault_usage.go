package project

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// ReconcileVaultUsage is maintenance-only: never creates, edits, or removes a
// Vault namespace. Call only on an explicitly opted-in native billing site.
// The data-plane's existing project+service and regional gates are reused.
func (h *Handler) ReconcileVaultUsage(ctx context.Context) {
	if h == nil || h.vaultProvider == nil || h.cloud == nil {
		return
	}
	db := h.cloud.DB()
	store := cloud.NewVaultUsageRepo(db)
	if err := store.Ensure(ctx); err != nil {
		slog.Warn("vault meter: receipt store unavailable")
		return
	}
	// Keep keyset order within each installation, not across installations.
	var groups [][]vaultBindingRecord
	index := map[string]int{}
	h.forReadyVaultBindings(ctx, func(row vaultBindingRecord) {
		i, ok := index[row.Owner.Installation]
		if !ok {
			i = len(groups)
			index[row.Owner.Installation] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], row)
	})
	sampleVaultInstallations(ctx, groups, func(ctx context.Context, row vaultBindingRecord) (bool, error) {
		return h.reconcileVaultBinding(ctx, row, store)
	})
}

func sampleVaultInstallations(ctx context.Context, groups [][]vaultBindingRecord, visit func(context.Context, vaultBindingRecord) (bool, error)) {
	slots := make(chan struct{}, 4) // Leave room for other users of the advisory lock pool.
	var wg sync.WaitGroup
enqueue:
	for _, rows := range groups {
		select {
		case <-ctx.Done():
			break enqueue
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() {
				<-slots
				if recover() != nil {
					slog.Error("vault meter: installation worker panicked", "installation", rows[0].Owner.Installation)
				}
			}()
			for _, row := range rows {
				if ctx.Err() != nil {
					return
				}
				timedOut, err := visit(ctx, row)
				if err != nil {
					slog.Warn("vault meter: observation unverified", "project", row.Namespace.ProjectID, "service", row.Namespace.ServiceID)
				}
				if timedOut {
					return // Do not spend another visit waiting on this site.
				}
			}
		})
	}
	wg.Wait()
}

func (h *Handler) forReadyVaultBindings(ctx context.Context, visit func(vaultBindingRecord)) {
	db := h.cloud.DB()
	// One pass is bounded by the maintenance job timeout. Stable keyset order
	// avoids loading user documents and all namespace records at once.
	for after := ""; ctx.Err() == nil; {
		var rows []vaultBindingRecord
		if err := db.C("vault_bindings").Find(ctx, pgdoc.M{"_id": pgdoc.M{"$gt": after}, "phase": vaultReady}, &rows, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.Limit(64)); err != nil {
			slog.Warn("vault: binding inventory unavailable")
			return
		}
		if len(rows) == 0 {
			return
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			visit(row)
		}
		after = rows[len(rows)-1].ID
	}
}

func (h *Handler) reconcileVaultBinding(ctx context.Context, saved vaultBindingRecord, store cloud.VaultUsageRepo) (timedOut bool, err error) {
	b := saved.Namespace
	if !b.Valid() || saved.ID != b.ProjectID+":"+b.ServiceID {
		return false, vault.ErrIdentity
	}
	db, v := h.cloud.DB(), h.vaultProvider
	fence, ok := v.access.(interface {
		VaultUsageContinuity(context.Context, *platformlife.Installation, string, string) (string, error)
	})
	if !ok {
		return false, vault.ErrUnavailable
	}
	err = db.WithAdvisoryLockWait(ctx, "vault:"+saved.ID, false, vaultProjectWait, func(locked context.Context) error {
		attempt := time.Now().UTC()
		started, err := store.Begin(locked, b.ProjectID, b.ServiceID, attempt)
		if err != nil || !started {
			return err
		}
		failed := func(ctx context.Context) error { return store.Finish(ctx, b.ProjectID, b.ServiceID, attempt, nil) }
		var evidence cloud.VaultUsageObservation
		row, found, err := v.bindings.load(locked, saved.ID)
		if err != nil || !found || row != saved || row.Phase != vaultReady {
			return failed(locked)
		}
		before, err := vaultUsageOwner(locked, db, saved)
		if err != nil {
			return failed(locked)
		}
		observation, cancel := context.WithTimeout(locked, 45*time.Second)
		defer cancel()
		err = v.access.WithVaultAccess(observation, row.Owner.Installation, b.ServiceID, row.Owner.Location, row.Owner.Region, func(guard context.Context, in *platformlife.Installation, _ bool) error {
			if in == nil || in.ID != row.Owner.Installation || in.ServiceID != row.Owner.Location || in.Status.Providers == nil || in.Status.Providers.Vault != b.ServiceID ||
				in.Status.Vault == nil || in.Status.Vault.SealID != row.Owner.Seal || in.Status.Vault.Workload.ClusterID != row.Owner.Cluster {
				return vault.ErrIdentity
			}
			continuity, err := fence.VaultUsageContinuity(guard, in, row.Owner.Location, row.Owner.Region)
			if err != nil || continuity == "" {
				return vault.ErrIdentity
			}
			var l vaultLedger
			if ok, err := db.C("vault_inventory").Get(guard, row.ID, &l); err != nil || !ok || !l.valid(b) || !vaultObjectID.MatchString(l.InventoryRevision) {
				return vault.ErrUnavailable
			}
			paths, keys := vaultNames(l.Secrets), vaultNames(l.Keys)
			if len(paths) != len(l.Secrets) || len(keys) != len(l.Keys) {
				return vault.ErrConflict // an unpublished mutation is not evidence
			}
			if err := v.login.WithVaultProvisioner(guard, in, func(c *vault.Client, provisioner string) error {
				n, err := c.VerifyNamespace(guard, provisioner, b)
				if err != nil || n.VerifyEngines(guard, provisioner) != nil ||
					n.MatchInventory(guard, provisioner, slices.Concat(paths, l.QuarantinedSecrets), slices.Concat(keys, l.QuarantinedKeys)) != nil {
					return vault.ErrUnavailable
				}
				_, err = c.VerifyNamespace(guard, provisioner, b)
				return err
			}); err != nil {
				return err
			}
			evidence = before
			evidence.Scope.Continuity = continuity
			evidence.Secrets, evidence.Keys, evidence.Revision = len(paths), len(keys), l.InventoryRevision
			return nil
		})
		if err != nil || evidence.Revision == "" {
			timedOut = observation.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
			if e := failed(locked); e != nil {
				return e
			}
			return vault.ErrUnavailable
		}
		evidence.Observed = time.Now().UTC()
		// Fence billing-profile reassignment and in-flight native charges.
		// No provider I/O is made inside this transaction.
		return db.WithTx(locked, func(tc context.Context) error {
			if err := db.LockXact(tc, pricing.ProfileLockKey(before.Scope.Payer)); err != nil {
				return err
			}
			after, err := vaultUsageOwner(tc, db, saved)
			if err != nil || before.Scope != after.Scope || before.Tariff != after.Tariff || !before.StoppedAt.Equal(after.StoppedAt) {
				return failed(tc)
			}
			return store.Finish(tc, b.ProjectID, b.ServiceID, attempt, &evidence)
		})
	})
	return timedOut, err
}

type vaultBoundProject struct {
	Project
	VaultTransferID          string `json:"vaultTransferId"`
	VaultBillingMoveRevision string `json:"vaultBillingMoveRevision"`
}

func verifyVaultBindingOwner(ctx context.Context, db *pgdoc.DB, row vaultBindingRecord) (vaultBoundProject, error) {
	var p vaultBoundProject
	b, o := row.Namespace, row.Owner
	if ok, err := db.C("project").Get(ctx, b.ProjectID, &p); err != nil || !ok || p.ID != b.ProjectID || !p.IsEnabled() || p.Deleting() || p.DisabledByOperator || p.OrganizationID != o.Organization || p.OrganizationID == "" {
		return p, vault.ErrIdentity
	}
	var service, location externalservice.ExternalService
	if ok, err := db.C("externalService").Get(ctx, b.ServiceID, &service); err != nil || !ok {
		return p, vault.ErrIdentity
	}
	if ok, err := db.C("externalService").Get(ctx, o.Location, &location); err != nil || !ok {
		return p, vault.ErrIdentity
	}
	q := vaultRequest{project: b.ProjectID, service: b.ServiceID, location: o.Location}
	t, on, err := vaultAttachment(&p.Project, []projectProvider{{&service, o.Location}, {&location, o.Location}}, q)
	if err != nil || !on || !row.owned(t, o) || service.Status != externalservice.StatusPrivate || location.PVERegion() != o.Region {
		return p, vault.ErrIdentity
	}
	return p, nil
}

func vaultUsageOwner(ctx context.Context, db *pgdoc.DB, row vaultBindingRecord) (cloud.VaultUsageObservation, error) {
	var out cloud.VaultUsageObservation
	b, o := row.Namespace, row.Owner
	p, err := verifyVaultBindingOwner(ctx, db, row)
	if err != nil {
		return out, err
	}
	payer, orgMove, profile, err := vaultPayer(ctx, db, &p.Project)
	if err != nil {
		return out, err
	}
	// Display still records proven observations without a rate. Only two
	// matching nonempty tariff witnesses can produce a financial receipt.
	if _, out.Tariff, err = vaultRate(ctx, db, profile, b.ServiceID); err != nil {
		return out, err
	}
	out.Scope = cloud.VaultUsageScope{Project: p.ID, Service: b.ServiceID, Region: o.Region, Payer: payer, Organization: p.OrganizationID,
		Installation: o.Installation, Generation: b.ID, Cluster: o.Cluster, Seal: o.Seal,
		Transfer: p.VaultTransferID, ProjectMove: p.VaultBillingMoveRevision, OrgMove: orgMove}
	if p.BillingStoppedAt != nil {
		out.StoppedAt = *p.BillingStoppedAt
	}
	return out, nil
}

// vaultPayer is the active billing profile that pays for a project. ErrIdentity
// says that there is none.
func vaultPayer(ctx context.Context, db *pgdoc.DB, p *Project) (payer, orgMove string, profile *billing.BillingProfile, err error) {
	var org struct {
		Payer                    string `json:"billingProfileId"`
		VaultBillingMoveRevision string `json:"vaultBillingMoveRevision"`
	}
	if ok, err := db.C("organization").Get(ctx, p.OrganizationID, &org); err != nil {
		return "", "", nil, vault.ErrUnavailable
	} else if !ok {
		return "", "", nil, vault.ErrIdentity
	}
	if payer = p.BillingProfileID; payer == "" {
		payer = org.Payer
	}
	if payer == "" {
		return "", "", nil, vault.ErrIdentity
	}
	profile = new(billing.BillingProfile)
	if ok, err := db.C("billingProfile").Get(ctx, payer, profile); err != nil {
		return "", "", nil, vault.ErrUnavailable
	} else if !ok || profile.Status != billing.StatusActive {
		return "", "", nil, vault.ErrIdentity
	}
	return payer, org.VaultBillingMoveRevision, profile, nil
}

// vaultRate is the hourly rule that the profile pays by now, nil without one.
func vaultRate(ctx context.Context, db *pgdoc.DB, profile *billing.BillingProfile, service string) (*pricing.PricePlanRule, string, error) {
	cfg := profile.PricePlanConfig
	if cfg == nil {
		return nil, "", nil
	}
	plans, rules, err := pricing.NewRepo(db).ChargeRules(ctx, cfg.PricePlanIDs, cfg.IncludePublicPricePlans, service, pricing.TimeUnitHour)
	if err != nil {
		return nil, "", vault.ErrUnavailable
	}
	rule, tariff := profile.VaultPrice(plans, rules, time.Now().UTC())
	return rule, tariff, nil
}
