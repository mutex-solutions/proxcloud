package project

import (
	"context"
	"net/url"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// The limits of every project in one location.
const vaultSecretLimit, vaultKeyLimit = 100, 10

// The meter samples at minute 5 and 50, so an older sample means a missed one.
const vaultMeterLate = time.Hour

// vaultDetails is what a customer should know before and after enabling. An
// absent member is not known or not for this caller, never a zero.
type vaultDetails struct {
	Price           *vaultPriceView      `json:"price,omitempty"`
	MeasuredAt      time.Time            `json:"measuredAt,omitzero"`
	MeasuredStale   bool                 `json:"measuredStale,omitempty"`
	BackupAt        time.Time            `json:"backupAt,omitzero"`
	BackupStale     bool                 `json:"backupStale,omitempty"`
	Voters          int                  `json:"voters,omitempty"`
	NextLoginExpiry time.Time            `json:"nextLoginExpiry,omitzero"`
	Connection      *vaultConnectionView `json:"connection,omitempty"`
}

// Amounts per hour as decimal strings, in the base currency of the bills.
type vaultPriceView struct {
	Secret   string `json:"secretHour"`
	Key      string `json:"keyHour"`
	Currency string `json:"currency,omitempty"`
}

type vaultConnectionView struct {
	Address      string `json:"address"`
	Namespace    string `json:"namespace"`
	Region       string `json:"region"`
	KVMount      string `json:"kvMount"`
	TransitMount string `json:"transitMount"`
	// ConsoleURL opens the browser console of OpenBao in this namespace. It
	// carries no credential: the person signs in there.
	ConsoleURL string `json:"consoleUrl,omitempty"`
}

type vaultBackupClock interface {
	VaultBackupTaken(ctx context.Context, id string) (at time.Time, late bool, err error)
}

var _ vaultBackupClock = (*platformlife.VaultJobs)(nil)

// describe runs inside the admission of the site. row is empty as long as the
// namespace is not ready.
func (v *vaultProvider) describe(ctx context.Context, s *vaultSummary, in *platformlife.Installation, t vaultTarget, row vaultBindingRecord, q vaultRequest, f rbac.Facts) error {
	if in.Spec.Vault != nil {
		s.Voters = max(in.Spec.Vault.Replicas, 1)
	}
	if clock, ok := v.access.(vaultBackupClock); ok {
		var err error
		if s.BackupAt, s.BackupStale, err = clock.VaultBackupTaken(ctx, in.ID); err != nil {
			return vault.ErrUnavailable
		}
	}
	if row.Phase != vaultReady {
		return nil
	}
	now := time.Now()
	var seen cloud.VaultUsageObservation
	if ok, err := v.db.C("vault_usage_observations").Get(ctx, row.ID, &seen); err != nil {
		return vault.ErrUnavailable
	} else if ok && seen.Scope.Generation == row.Namespace.ID && seen.Scope.Installation == t.installation {
		s.MeasuredAt, s.MeasuredStale = seen.Observed, now.Sub(seen.Observed) > vaultMeterLate
	}
	if vaultRights(f, vaultAppList) == nil {
		var logins []vaultLogin
		if err := v.db.C(vaultLoginTable).Find(ctx, pgdoc.M{"scope.id": row.ID, "state": loginActive}, &logins); err != nil {
			return vault.ErrUnavailable
		}
		for _, l := range logins { // a replaced login ends on purpose
			if l.Scope == row && l.Epoch == q.appEpoch && l.ReplacedBy == "" && l.active(now) && (s.NextLoginExpiry.IsZero() || l.Expires.Before(s.NextLoginExpiry)) {
				s.NextLoginExpiry = l.Expires
			}
		}
	}
	// Only the edge that has just been verified, and only for a caller who may
	// ask for a token there.
	if in.Spec.Vault != nil && vaultRights(f, vaultToken) == nil && v.nativeReady(ctx, in) {
		s.Connection = &vaultConnectionView{Address: "https://" + in.Spec.Vault.Host, Namespace: row.Namespace.Path, Region: t.region, KVMount: "secret", TransitMount: "transit"}
		if v.login.(vaultNativeGate).VaultUIReady(ctx, in) {
			s.Connection.ConsoleURL = s.Connection.Address + "/ui/vault/auth?" + url.Values{"namespace": {row.Namespace.Path}, "with": {"oidc/"}}.Encode()
		}
	}
	return nil
}

// vaultPrice is nil when no single rate applies: nothing is charged then. An
// explicit zero is a price.
func vaultPrice(ctx context.Context, db *pgdoc.DB, p *Project, service string) (*vaultPriceView, error) {
	_, _, profile, err := vaultPayer(ctx, db, p)
	if err == vault.ErrIdentity {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	rule, _, err := vaultRate(ctx, db, profile, service)
	if err != nil || rule == nil {
		return nil, err
	}
	var view vaultPriceView
	for _, price := range rule.Prices {
		amount := price.Tiers[0].Value.String() // one open tier each, see VaultTariff
		if price.AttributeName == pricing.VaultKeyAttr {
			view.Key = amount
		} else {
			view.Secret = amount
		}
	}
	if view.Currency, err = billing.NewRepo(db).BaseCurrency(ctx); err != nil {
		return nil, vault.ErrUnavailable
	}
	return &view, nil
}
