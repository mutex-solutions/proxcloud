package billingjob

import (
	"context"
	"errors"
	"slices"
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

const (
	runnerCorrectionPage  = 32
	runnerCorrectionRetry = time.Hour
)

// correctPreviousRunnerMonth preserves the old rolling-worker behavior for
// archive rows written before the queue existed or by a mixed-version writer.
// Only the just-ended month is scanned. Both paths use the same immutable
// runner item ID, so a queued receipt already settled here is a no-op.
func (s *Service) correctPreviousRunnerMonth(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, services []externalservice.ExternalService, currentStart, observedBy time.Time) error {
	from := currentStart.AddDate(0, -1, 0)
	db := s.d.Cloud.DB()
	return db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pricing.ProfileLockKey(profile.ID)); err != nil {
			return err
		}
		open, err := s.d.Pricing.CanCorrectOpenBill(tc, profile.ID, from, currentStart)
		if err != nil || !open {
			return err
		}
		fresh, err := s.d.Billing.FindByID(tc, profile.ID)
		if err != nil || fresh == nil || fresh.Status != billing.StatusActive {
			return err
		}
		for _, es := range services {
			if !es.IsProxmox() {
				continue
			}
			plans, rules, err := s.chargeRules(tc, fresh, es.ID, from, pricing.TimeUnitMinute)
			if err != nil {
				return err
			}
			rows, err := s.runnerTotals(tc, fresh.ID, es.ID, rules, from, currentStart, observedBy)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				continue
			}
			if _, err := s.rateRunnerCorrections(tc, fresh, bc, es.ID, from, currentStart, plans, rules, rows); err != nil && !errors.Is(err, pricing.ErrChargeReconciliation) {
				return err
			}
		}
		return nil
	})
}

func (s *Service) rateRunnerCorrections(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, service string, from, until time.Time, plans []pricing.PricePlan, rules []pricing.PricePlanRule, rows []*billingapi.BillingResource) (*pricing.Bill, error) {
	adjust, err := s.billAdjuster(ctx, profile, plans, service, from, until)
	if err != nil {
		return nil, err
	}
	// This prices only new IDs but computes adjustments on the entire bill;
	// ChargeBillingResources loads the whole aggregate under ProfileLockKey.
	rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: until}
	return pricing.ChargeBillingResources(ctx, s.d.Pricing, s.d.Engine, rc, bc, profile.ID, rules, pricing.FromAPIResources(rows), from, until, until, profile.Currency, adjust)
}

// reconcileRunnerCorrections only reads a bounded page of newly proven late
// receipts. Completion, deferral and the bill write share the profile lock
// used by send. A successful batch removes finished entries and backs off
// unavailable dependencies, so unrelated old/new receipts can make progress.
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
		var deferred []string
		done, err := stageRunnerCorrectionPage(page, fresh.ID, observedBy, func(c cloud.RunnerCorrection, from, until time.Time) (bool, error) {
			// Recheck under the same lock in which send decides what goes out.
			if !checkedMonths[from] {
				open, err := s.d.Pricing.CanCorrectOpenBill(tc, fresh.ID, from, until)
				if err != nil {
					return false, err
				}
				checkedMonths[from], openMonths[from] = true, open
			}
			if !openMonths[from] {
				return true, nil // issued or absent, never reopen
			}
			if !providers[c.Service] {
				deferred = append(deferred, c.ID)
				return false, nil // a provider may be temporarily absent
			}
			h, ok, err := s.d.Cloud.RunnerCorrectionHistory(tc, c)
			if err != nil || !ok {
				return !ok, err
			}
			b := runnerCorrectionTotal(c, h, from, until, observedBy)
			if b == nil {
				return true, nil // durable history does not authenticate this receipt
			}
			key := monthService{from, c.Service}
			at, seen := batchIndex[key]
			if !seen {
				at = len(batches)
				batchIndex[key] = at
				batches = append(batches, correctionBatch{from: from, until: until, service: c.Service})
			}
			batches[at].rows = append(batches[at].rows, b)
			return false, nil // retire only after the corresponding line exists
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
				for _, r := range b.rows {
					deferred = append(deferred, r.ResourceID)
				}
				continue // the operator may restore the assigned rate
			}
			bill, err := s.rateRunnerCorrections(tc, fresh, bc, b.service, b.from, b.until, plans, rules, b.rows)
			if err != nil && !errors.Is(err, pricing.ErrChargeReconciliation) {
				return err
			}
			for _, r := range b.rows {
				if errors.Is(err, pricing.ErrChargeReconciliation) || runnerCorrectionBilled(bill, r.ResourceID) {
					done = append(done, r.ResourceID)
				} else {
					deferred = append(deferred, r.ResourceID) // no applicable or unambiguous rate yet
				}
			}
		}
		for _, id := range done {
			if err := s.d.Cloud.FinishRunnerCorrection(tc, id); err != nil {
				return err
			}
		}
		for _, id := range deferred {
			if err := s.d.Cloud.DeferRunnerCorrection(tc, id, observedBy.Add(runnerCorrectionRetry)); err != nil {
				return err
			}
		}
		return nil
	})
}

func runnerCorrectionBilled(bill *pricing.Bill, id string) bool {
	return bill != nil && slices.ContainsFunc(bill.Items, func(item pricing.BillItem) bool {
		return item.ResourceID == id && item.ResourceType == billingresource.RunnerType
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

func stageRunnerCorrectionPage(page []cloud.RunnerCorrection, profile string, observedBy time.Time,
	stage func(cloud.RunnerCorrection, time.Time, time.Time) (bool, error)) ([]string, error) {
	var done []string
	for _, c := range page {
		if c.ID == "" || c.Profile != profile || c.Proof.After(observedBy) || (c.RetryAt != nil && c.RetryAt.After(observedBy)) {
			continue // never remove a foreign or future receipt
		}
		from, until := monthBounds(c.Archive)
		if c.Archive.IsZero() || c.Proof.Before(c.Archive) {
			done = append(done, c.ID)
			continue
		}
		if until.After(observedBy) {
			continue // defer in-month entries until the original month ends
		}
		finished, err := stage(c, from, until)
		if err != nil {
			return nil, err // no progress may be committed from this batch
		}
		if finished {
			done = append(done, c.ID)
		}
	}
	return done, nil
}
