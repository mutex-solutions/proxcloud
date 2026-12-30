package cloud

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// VaultUsageScope is immutable evidence of who was liable for a Vault hour.
// Generation, cluster and seal are opaque provider IDs, never secret labels.
// An hour key does not include generation or payer: a replacement/transfer
// cannot create a second receipt for the same project/service/hour.
type VaultUsageScope struct {
	Project      string `json:"projectId"`
	Service      string `json:"serviceId"`
	Region       string `json:"region"`
	Payer        string `json:"billingProfileId"`
	Organization string `json:"organizationId"`
	Installation string `json:"installationId"`
	Generation   string `json:"generation"`
	Cluster      string `json:"clusterId"`
	Seal         string `json:"sealId"`
	Continuity   string `json:"continuityDigest"`
}

func (s VaultUsageScope) valid() bool {
	return s.Project != "" && s.Service != "" && s.Region != "" && s.Payer != "" && s.Organization != "" &&
		s.Installation != "" && s.Generation != "" && s.Cluster != "" && s.Seal != "" && len(s.Continuity) == 64
}

type VaultUsageObservation struct {
	ID       string          `json:"id,omitempty"`
	Scope    VaultUsageScope `json:"scope"`
	Observed time.Time       `json:"observedAt"`
	// Revision is a portal-generated opaque receipt, not a hash of secret names.
	Revision string `json:"inventoryRevision"`
	Tariff   string `json:"tariffDigest"`
	// A changed retained stop timestamp cannot be hidden by re-enabling the project.
	StoppedAt time.Time `json:"billingStoppedAt,omitempty"`
	Secrets   int       `json:"secretCount"`
	Keys      int       `json:"keyCount"`
}

type VaultUsageHour struct {
	ID         string          `json:"id"`
	Scope      VaultUsageScope `json:"scope"`
	From       time.Time       `json:"from"`
	Until      time.Time       `json:"until"`
	ObservedAt time.Time       `json:"observedAt"`
	Tariff     string          `json:"tariffDigest"`
	Secrets    int             `json:"secretCount"`
	Keys       int             `json:"keyCount"`
}

func vaultHourID(project, service string, start time.Time) string {
	return fmt.Sprintf("vault-hour:%s:%s:%d", project, service, start.Unix())
}

func (h VaultUsageHour) Valid() bool {
	return h.Scope.valid() && len(h.Tariff) == 64 && h.ID == vaultHourID(h.Scope.Project, h.Scope.Service, h.From) &&
		!h.From.IsZero() && h.From.Equal(h.From.UTC().Truncate(time.Hour)) && h.Until.Equal(h.From.Add(time.Hour)) &&
		!h.ObservedAt.Before(h.Until) && h.ObservedAt.Sub(h.Until) < 20*time.Minute && vaultCounts(h.Secrets, h.Keys)
}

func vaultCounts(secrets, keys int) bool {
	return secrets >= 0 && secrets <= 100 && keys >= 0 && keys <= 10
}

// Qualify an hour only when an observation from just before its start and one
// just after its end agree on generation, payer, and the immutable ledger
// revision. Missing, failed or changed observations never extrapolate a count.
func qualifyVaultHour(before, after VaultUsageObservation) *VaultUsageHour {
	if !before.Scope.valid() || before.Scope != after.Scope || before.Revision == "" || before.Revision != after.Revision ||
		before.Tariff != after.Tariff || !before.StoppedAt.Equal(after.StoppedAt) ||
		before.Secrets != after.Secrets || before.Keys != after.Keys || !vaultCounts(after.Secrets, after.Keys) {
		return nil
	}
	end := after.Observed.UTC().Truncate(time.Hour)
	start := end.Add(-time.Hour)
	if !before.Observed.Before(start) || start.Sub(before.Observed) > 20*time.Minute || after.Observed.Sub(end) >= 20*time.Minute {
		return nil
	}
	if after.StoppedAt.After(start) {
		return nil
	}
	h := VaultUsageHour{vaultHourID(after.Scope.Project, after.Scope.Service, start), after.Scope, start, end, after.Observed.UTC(), after.Tariff, after.Secrets, after.Keys}
	if !h.Valid() {
		return nil
	}
	return &h
}

type VaultUsageRepo struct{ db *pgdoc.DB }

func NewVaultUsageRepo(db *pgdoc.DB) VaultUsageRepo { return VaultUsageRepo{db: db} }

func (r VaultUsageRepo) Ensure(ctx context.Context) error {
	for _, table := range []string{"vault_usage_observations", "vault_usage_pre_hour", "vault_usage_hours"} {
		if err := r.db.C(table).Ensure(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Observe is called with the existing project/service session lock, after a
// successful live generation fence and exact metadata comparison. The last
// successful display remains even when a later observation is uncertain.
func (r VaultUsageRepo) Observe(ctx context.Context, a VaultUsageObservation) error {
	if !a.Scope.valid() || a.Observed.IsZero() || a.Revision == "" || !vaultCounts(a.Secrets, a.Keys) {
		return errors.New("invalid Vault metering observation")
	}
	a.ID = a.Scope.Project + ":" + a.Scope.Service
	a.Observed = a.Observed.UTC()
	return r.db.WithTx(ctx, func(tc context.Context) error {
		last := r.db.C("vault_usage_observations")
		pre := r.db.C("vault_usage_pre_hour")
		var previous VaultUsageObservation
		if found, err := last.GetForUpdate(tc, a.ID, &previous); err != nil || found && !a.Observed.After(previous.Observed) {
			return err
		}
		if found, err := pre.GetForUpdate(tc, a.ID, &previous); err != nil {
			return err
		} else if found {
			if h := qualifyVaultHour(previous, a); h != nil {
				hours := r.db.C("vault_usage_hours")
				// Project lock also fences generation creation and all data mutations.
				if exists, err := hours.Exists(tc, pgdoc.M{"_id": h.ID}); err != nil {
					return err
				} else if !exists {
					if _, err := hours.InsertOne(tc, h); err != nil {
						return err
					}
				}
			}
			// A successful intervening observation that disagrees is a fence,
			// even if the original counts return before the hour closes.
			if previous.Scope != a.Scope || previous.Revision != a.Revision || previous.Tariff != a.Tariff || !previous.StoppedAt.Equal(a.StoppedAt) {
				if _, err := pre.DeleteByID(tc, a.ID); err != nil {
					return err
				}
			}
		}
		if a.Observed.Sub(a.Observed.Truncate(time.Hour)) >= 40*time.Minute {
			if err := pre.Upsert(tc, a.ID, a); err != nil {
				return err
			}
		}
		return last.Upsert(tc, a.ID, a)
	})
}

// Invalidate retains the last good display but breaks any open proof window.
// It uses the same project/service lock as Observe.
func (r VaultUsageRepo) Invalidate(ctx context.Context, project, service string) error {
	_, err := r.db.C("vault_usage_pre_hour").DeleteByID(ctx, project+":"+service)
	return err
}

func (r VaultUsageRepo) Hours(ctx context.Context, payer, service string, from, until time.Time) ([]VaultUsageHour, error) {
	// Partition by hour start: 23:00–00:00 belongs to the ending UTC month.
	var out []VaultUsageHour
	err := r.db.C("vault_usage_hours").Find(ctx, pgdoc.M{"scope.billingProfileId": payer, "scope.serviceId": service,
		"from": pgdoc.M{"$gte": from, "$lt": until}}, &out)
	return out, err
}
