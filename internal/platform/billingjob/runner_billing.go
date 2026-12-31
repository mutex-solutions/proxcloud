package billingjob

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func (s *Service) runnerTotals(ctx context.Context, profile, service string, rules []pricing.PricePlanRule, from, until, at time.Time) ([]*billingapi.BillingResource, error) {
	if !hasRunnerRate(rules) {
		return nil, nil
	}
	rows, err := s.d.Cloud.FindRunnerJobArchives(ctx, profile, service, from, until)
	if err != nil {
		return nil, err
	}
	var out []*billingapi.BillingResource
	for _, h := range rows {
		if b := billingresource.RunnerJobTotal(h, profile, from, until, at); b != nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func hasRunnerRate(rules []pricing.PricePlanRule) bool {
	for _, r := range rules {
		if strings.EqualFold(r.ResourceType, billingresource.RunnerType) && strings.EqualFold(r.TimeUnit, pricing.TimeUnitMinute) && r.ApplyMethod == pricing.ApplyOverwriteTotal {
			return true
		}
	}
	return false
}

const runnerCorrectionPage = 32

// reconcileRunnerCorrections only reads a bounded page of newly proven late
// receipts. Completion, rejection and the bill write share the profile lock
// used by send. A successful batch removes its entries, so oldest-first pages
// make progress even when newer corrections keep arriving.
func (s *Service) reconcileRunnerCorrections(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, services []externalservice.ExternalService, observedBy time.Time) error {
	providers := map[string]bool{}
	for _, es := range services {
		if es.IsProxmox() {
			providers[es.ID] = true
		}
	}
	db := s.d.Cloud.DB()
	return db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pricing.ProfileLockKey(profile.ID)); err != nil {
			return err
		}
		endedBy, _ := monthBounds(observedBy)
		page, err := s.d.Cloud.PendingRunnerCorrections(tc, profile.ID, endedBy, observedBy, runnerCorrectionPage)
		if err != nil || len(page) == 0 {
			return err
		}
		fresh, err := s.d.Billing.FindByID(tc, profile.ID)
		if err != nil || fresh == nil || fresh.Status != billing.StatusActive {
			return err
		}
		type monthService struct {
			month   time.Time
			service string
		}
		type correctionBatch struct {
			from, until time.Time
			service     string
			rows        []*billingapi.BillingResource
		}
		openMonths := map[time.Time]bool{}
		checkedMonths := map[time.Time]bool{}
		batchIndex := map[monthService]int{}
		var batches []correctionBatch
		done, err := stageRunnerCorrectionPage(page, fresh.ID, observedBy, providers, func(c cloud.RunnerCorrection, from, until time.Time) error {
			// Recheck under the same lock in which send decides what goes out.
			if !checkedMonths[from] {
				open, err := s.d.Pricing.CanCorrectOpenBill(tc, fresh.ID, from, until)
				if err != nil {
					return err
				}
				checkedMonths[from], openMonths[from] = true, open
			}
			if !openMonths[from] {
				return nil
			}
			h, ok, err := s.d.Cloud.RunnerCorrectionHistory(tc, c)
			if err != nil || !ok {
				return err
			}
			b := runnerCorrectionTotal(c, h, from, until, observedBy)
			if b == nil {
				return nil
			}
			key := monthService{from, c.Service}
			at, seen := batchIndex[key]
			if !seen {
				at = len(batches)
				batchIndex[key] = at
				batches = append(batches, correctionBatch{from: from, until: until, service: c.Service})
			}
			batches[at].rows = append(batches[at].rows, b)
			return nil
		})
		if err != nil {
			return err
		}
		for _, b := range batches {
			plans, rules, err := s.chargeRules(tc, fresh, b.service, b.from, pricing.TimeUnitMinute)
			if err != nil {
				return err
			}
			if !hasRunnerRate(rules) {
				continue // no assigned rate: do not invent or hold a charge
			}
			adjust, err := s.billAdjuster(tc, fresh, plans, b.service, b.from, b.until)
			if err != nil {
				return err
			}
			rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: b.until}
			_, err = pricing.ChargeBillingResources(tc, s.d.Pricing, s.d.Engine, rc, bc, fresh.ID, rules, pricing.FromAPIResources(b.rows), b.from, b.until, b.until, fresh.Currency, adjust)
			if err != nil && !errors.Is(err, pricing.ErrChargeReconciliation) {
				return err
			}
		}
		for _, id := range done {
			if err := s.d.Cloud.FinishRunnerCorrection(tc, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func runnerCorrectionTotal(c cloud.RunnerCorrection, h cloud.History, from, until, observedBy time.Time) *billingapi.BillingResource {
	proof, _ := h.Data["evidenceRecordedAt"].(string)
	recordedAt, err := time.Parse(time.RFC3339Nano, proof)
	if h.ID != c.ID || h.ServiceID != c.Service || h.DeletedAt == nil || !h.DeletedAt.Equal(c.Archive) || err != nil || !recordedAt.Equal(c.Proof) {
		return nil
	}
	return billingresource.RunnerJobTotal(h, c.Profile, from, until, observedBy)
}

func stageRunnerCorrectionPage(page []cloud.RunnerCorrection, profile string, observedBy time.Time, providers map[string]bool,
	stage func(cloud.RunnerCorrection, time.Time, time.Time) error) ([]string, error) {
	var done []string
	for _, c := range page {
		if c.ID == "" || c.Profile != profile || c.Proof.After(observedBy) {
			continue // never remove a foreign or future receipt
		}
		from, until := monthBounds(c.Archive)
		if c.Archive.IsZero() || c.Proof.Before(c.Archive) || !providers[c.Service] {
			done = append(done, c.ID)
			continue
		}
		if until.After(observedBy) {
			continue // defer in-month entries until the original month ends
		}
		if err := stage(c, from, until); err != nil {
			return nil, err // no progress may be committed from this batch
		}
		done = append(done, c.ID)
	}
	return done, nil
}
