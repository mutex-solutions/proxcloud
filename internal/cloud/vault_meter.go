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
	Transfer     string `json:"transferId,omitempty"`
	ProjectMove  string `json:"projectPayerRevision,omitempty"`
	OrgMove      string `json:"orgPayerRevision,omitempty"`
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
// just after its end agree on generation, payer and tariff. Missing or failed
// observations never extrapolate a count. When only the counts differ, the hour
// has the lower of the two for secrets and for keys, so that a count seen at only
// one end is never charged for the whole hour.
func qualifyVaultHour(before, after VaultUsageObservation) *VaultUsageHour {
	if !before.Scope.valid() || !sameVaultTerms(before, after) || !vaultCounts(before.Secrets, before.Keys) || !vaultCounts(after.Secrets, after.Keys) {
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
	h := VaultUsageHour{vaultHourID(after.Scope.Project, after.Scope.Service, start), after.Scope, start, end, after.Observed.UTC(), after.Tariff, min(before.Secrets, after.Secrets), min(before.Keys, after.Keys)}
	if !h.Valid() {
		return nil
	}
	return &h
}

// Adjacent openings are bounded: at :50 we retain the opening for the hour
// still in progress as well as the opening for the next hour. Missing an
// expected opening or closing is itself a conservative break in continuity.
type vaultHourWindow struct {
	Start time.Time             `json:"start"`
	Proof VaultUsageObservation `json:"proof"`
}

type vaultMeterCheckpoint struct {
	Attempted time.Time         `json:"attemptedAt"`
	Expires   time.Time         `json:"expiresAt"`
	InFlight  bool              `json:"inFlight"`
	Windows   []vaultHourWindow `json:"windows"`
}

// sameVaultTerms leaves out the inventory revision: a key rotation and every
// reservation change it without changing who pays for how many objects.
func sameVaultTerms(a, b VaultUsageObservation) bool {
	return a.Scope == b.Scope && a.Tariff == b.Tariff && a.StoppedAt.Equal(b.StoppedAt)
}

func (s *vaultMeterCheckpoint) begin(at time.Time) bool {
	if at.IsZero() || !at.After(s.Attempted) {
		return false
	}
	if s.InFlight || (!s.Expires.IsZero() && !at.Before(s.Expires)) {
		s.Windows = nil
	}
	s.Attempted, s.InFlight = at.UTC(), true
	return true
}

func (s *vaultMeterCheckpoint) finish(at time.Time, a *VaultUsageObservation) *VaultUsageHour {
	if !s.InFlight || !s.Attempted.Equal(at) {
		return nil
	}
	s.InFlight = false
	if a == nil || a.Observed.Before(at) {
		s.Windows, s.Expires = nil, time.Time{}
		return nil
	}
	hour := a.Observed.UTC().Truncate(time.Hour)
	// The entire inventory walk must be inside one sampling window. A late
	// :50 walk finishing at :00 is not a fresh closing observation. Keep
	// the verified count for display, but break both adjacent hour proofs.
	opening := !at.Before(hour.Add(40 * time.Minute))
	closing := !at.Before(hour) && a.Observed.Before(hour.Add(20*time.Minute))
	if !opening && !closing {
		s.Windows, s.Expires = nil, time.Time{}
		return nil
	}
	var receipt *VaultUsageHour
	var next []vaultHourWindow
	for _, window := range s.Windows {
		if !sameVaultTerms(window.Proof, *a) {
			continue
		}
		if window.Start.Equal(hour.Add(-time.Hour)) {
			receipt = qualifyVaultHour(window.Proof, *a)
		}
		if window.Start.Equal(hour) && len(next) == 0 {
			// A sample inside the hour only proves the terms: the opening counts stay.
			next = append(next, window)
		}
	}
	if opening {
		next = append(next, vaultHourWindow{hour.Add(time.Hour), *a})
		s.Expires = hour.Add(time.Hour + 20*time.Minute)
	} else {
		s.Expires = hour.Add(time.Hour)
	}
	s.Windows = next
	return receipt
}

type VaultUsageRepo struct{ db *pgdoc.DB }

func NewVaultUsageRepo(db *pgdoc.DB) VaultUsageRepo { return VaultUsageRepo{db: db} }

func (r VaultUsageRepo) Ensure(ctx context.Context) error {
	for _, table := range []string{"vault_usage_observations", "vault_usage_checkpoints", "vault_usage_hours"} {
		if err := r.db.C(table).Ensure(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Begin records intent before any live read. If a worker or lock session
// disappears mid-sample, the next attempt cannot bridge that missed evidence.
func (r VaultUsageRepo) Begin(ctx context.Context, project, service string, at time.Time) (bool, error) {
	id := project + ":" + service
	table := r.db.C("vault_usage_checkpoints")
	var s vaultMeterCheckpoint
	if _, err := table.Get(ctx, id, &s); err != nil || !s.begin(at) {
		return false, err
	}
	return true, table.Upsert(ctx, id, s)
}

// Finish runs under the same project/service lock as Begin. A nil observation
// acknowledges an uncertain sample without replacing the last-good display.
func (r VaultUsageRepo) Finish(ctx context.Context, project, service string, at time.Time, a *VaultUsageObservation) error {
	if a != nil && (!a.Scope.valid() || a.Scope.Project != project || a.Scope.Service != service || a.Observed.IsZero() || a.Observed.Before(at) || a.Revision == "" || !vaultCounts(a.Secrets, a.Keys)) {
		return errors.New("invalid Vault metering observation")
	}
	id := project + ":" + service
	return r.db.WithTx(ctx, func(tc context.Context) error {
		table := r.db.C("vault_usage_checkpoints")
		var s vaultMeterCheckpoint
		if found, err := table.GetForUpdate(tc, id, &s); err != nil || !found || !s.InFlight || !s.Attempted.Equal(at) {
			return err
		}
		if h := s.finish(at, a); h != nil {
			hours := r.db.C("vault_usage_hours")
			if exists, err := hours.Exists(tc, pgdoc.M{"_id": h.ID}); err != nil {
				return err
			} else if !exists {
				if _, err := hours.InsertOne(tc, h); err != nil {
					return err
				}
			}
		}
		if a != nil {
			if err := r.db.C("vault_usage_observations").Upsert(tc, id, a); err != nil {
				return err
			}
		}
		return table.Upsert(tc, id, s)
	})
}

func (r VaultUsageRepo) Hours(ctx context.Context, payer, service string, from, until time.Time) ([]VaultUsageHour, error) {
	// Partition by hour start: 23:00–00:00 belongs to the ending UTC month.
	var out []VaultUsageHour
	err := r.db.C("vault_usage_hours").Find(ctx, pgdoc.M{"scope.billingProfileId": payer, "scope.serviceId": service,
		"from": pgdoc.M{"$gte": from, "$lt": until}}, &out)
	return out, err
}
