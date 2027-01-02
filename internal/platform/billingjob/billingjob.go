// Package billingjob is the charge cron driver: {minutely,hourly,
// monthly}Charge (load ACTIVE profiles + all externalServices + billingConfig, fan out per
// profile) folded together with the consumer + BillingJobService
// .charge{Minutely,Hourly,Monthly}BillingResource → chargeBillingResource. It runs
// in-process under a ShedLock (scheduler.RunLocked) instead of fanning a RabbitMQ message
// per profile — the per-profile unit of work is identical.
//
// The charge step reads the PostgreSQL CACHE (cloudResource + usageMetrics + pricePlan), NOT
// live cloud — so the whole driver is testcontainer-verifiable. Populating that cache is
// the SYNC providers + metrics job (live cloud, separate).
package billingjob

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// Deps are the collaborators the charge driver needs. Registry maps a CloudResourceType to
// its cloud→billing Provider (SERVER → billingresource.ServerProvider, etc.).
type Deps struct {
	Billing          *billing.Repo
	ExternalServices *externalservice.Service
	Projects         *project.Repo
	Orgs             *org.Repo
	Pricing          *pricing.Repo
	Engine           *pricing.Engine
	Cloud            *cloud.Repo
	Registry         map[string]billingresource.Provider
	// DB is the primary store. The durable worker requires it for preflight DDL;
	// tests/legacy direct callers may omit it and retain lazy table creation.
	DB  *pgdoc.DB
	Now func() time.Time
	// VaultMetering opts into native, evidence-only Vault receipt settlement.
	VaultMetering bool
}

type Service struct {
	d        Deps
	prepare  sync.Mutex
	prepared bool
}

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Service{d: d}
}

// Charge is the cron entry point (one of minutely/hourly/monthly). It gates on
// isBillingEnabled, loads the ACTIVE and SUSPENDED profiles + every external service + the billing
// context, then charges each profile. Errors per profile are logged-and-skipped (the
// per-profile consumer isolates failures) so one bad profile can't stall the rest.
//
// A SUSPENDED profile is passed over too, and rated nothing: the pass moves its items' watermarks
// (chargedProject), so the time it was suspended is not billed when it resumes.
func (s *Service) Charge(ctx context.Context, timeUnit string, now time.Time) error {
	enabled, err := s.billingEnabled(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	if err := s.Prepare(ctx); err != nil {
		return err
	}
	profiles, err := s.passedProfiles(ctx)
	if err != nil {
		return err
	}
	externalServices, err := s.d.ExternalServices.List(ctx)
	if err != nil {
		return err
	}
	bc, err := s.billingContext(ctx)
	if err != nil {
		return err
	}
	cycleStart, cycleEnd, cycleTimestamp := chargeCycle(now, timeUnit)
	var firstErr error
	for i := range profiles {
		if err := s.settleRentalEnds(ctx, profiles[i].ID, timeUnit); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := s.chargeBillingResource(ctx, &profiles[i], bc, externalServices, timeUnit, cycleTimestamp, cycleStart, cycleEnd); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// ActiveProfileIDs returns the ids of every profile a charge passes over, ACTIVE and SUSPENDED: the
// work-list the durable producer enqueues (one job per id), gated on isBillingEnabled like Charge.
// The name is the producer's interface; a SUSPENDED profile is in it so its watermarks keep moving.
func (s *Service) ActiveProfileIDs(ctx context.Context) ([]string, error) {
	enabled, err := s.billingEnabled(ctx)
	if err != nil || !enabled {
		return nil, err
	}
	profiles, err := s.passedProfiles(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(profiles))
	for i := range profiles {
		ids = append(ids, profiles[i].ID)
	}
	return ids, nil
}

// passedProfiles are the profiles a charge passes over: ACTIVE ones are rated, SUSPENDED ones only
// have their watermarks moved. NEW and SKIP profiles are not charged at all.
func (s *Service) passedProfiles(ctx context.Context) ([]billing.BillingProfile, error) {
	profiles, err := s.d.Billing.FindByStatus(ctx, billing.StatusActive)
	if err != nil {
		return nil, err
	}
	suspended, err := s.d.Billing.FindByStatus(ctx, billing.StatusSuspended)
	if err != nil {
		return nil, err
	}
	return append(profiles, suspended...), nil
}

// passed reports a profile a charge passes over (passedProfiles).
func passed(p *billing.BillingProfile) bool {
	return p != nil && (p.Status == billing.StatusActive || p.Status == billing.StatusSuspended)
}

// ChargeProfileByID charges ONE profile — the fan-out consumer's unit of work, identical to
// the in-process Charge loop body (the per-profile consumer). A vanished profile, or one that is
// neither ACTIVE nor SUSPENDED, is a no-op (it may have changed since the job was published).
func (s *Service) ChargeProfileByID(ctx context.Context, profileID, timeUnit string, now time.Time) error {
	cycle, err := NewCycle(profileID, timeUnit, now)
	if err != nil {
		return err
	}
	if err := s.settleRentalEnds(ctx, profileID, timeUnit); err != nil {
		return err
	}
	if s.d.DB == nil {
		return s.chargeProfile(ctx, profileID, timeUnit, cycle.CycleAt)
	}
	if err := s.Prepare(ctx); err != nil {
		return err
	}
	return s.d.Pricing.WithChargeReceipt(ctx, profileID, timeUnit, cycle.CycleAt, func(ctx context.Context) error {
		return s.chargeProfile(ctx, profileID, timeUnit, cycle.CycleAt)
	})
}

// settleRentalEnds ends, before a pass, the charge of each rented server that a port fault has cut off and an older version
// left on the bill: a portal without the rental configuration has no other job that does it. A month pass first waits for a
// port fault or a return that is being written: both take their time under the lock of the project's row, so one from before
// the month is committed when that lock is free, and the pass no longer reads its rental as live. One that comes after the
// wait is in the month, which is owed. The lock is not held: a project move takes it before the profile's money lock, which
// the pass takes next.
func (s *Service) settleRentalEnds(ctx context.Context, profileID, timeUnit string) error {
	projects, err := s.profileProjects(ctx, profileID)
	if err != nil {
		return err
	}
	for i := range projects {
		if err := s.settleProjectRentals(ctx, projects[i].ID, timeUnit); err != nil {
			return err
		}
	}
	return nil
}

// settleProjectRentals is settleRentalEnds for one project. A move runs it before it charges the profile left.
func (s *Service) settleProjectRentals(ctx context.Context, projectID, timeUnit string) error {
	rentals, err := s.d.Cloud.FindByProjectAndType(ctx, projectID, cloud.TypeBaremetalServer)
	if err != nil || len(rentals) == 0 {
		return err
	}
	if timeUnit == pricing.TimeUnitMonth {
		if _, err := s.d.Cloud.DB().C("project").GetForUpdate(ctx, projectID, &pgdoc.M{}); err != nil {
			return err
		}
	}
	for i := range rentals {
		if err := metal.New(s.d.Cloud.DB()).EndCutOffCharge(ctx, rentals[i].ExternalID); err != nil {
			return err
		}
	}
	return nil
}

// Prepare creates the finite set of native cache/config tables BEFORE the worker
// enters its billing transaction. Missing-table auto-create cannot run in an
// aborted PostgreSQL transaction. There are no cloud or payment calls here.
func (s *Service) Prepare(ctx context.Context) error {
	if s.d.DB == nil {
		return nil
	}
	s.prepare.Lock()
	defer s.prepare.Unlock()
	if s.prepared {
		return nil
	}
	for _, table := range []string{"billingConfiguration", "billingProfile", "externalService", "organization", "project", "pricePlan", "pricePlanRule", "priceAdjustmentRule", "savingsContract", "cloudResource", "cloudResourceHistory", "pveCustomerMedia", "usageMetrics", "meterState"} {
		if err := s.d.DB.C(table).Ensure(ctx); err != nil {
			return err
		}
	}
	if s.d.VaultMetering {
		if err := cloud.NewVaultUsageRepo(s.d.DB).Ensure(ctx); err != nil {
			return err
		}
	}
	if err := s.d.Pricing.PrepareCharges(ctx); err != nil {
		return err
	}
	if err := cloud.EnsureRunnerCorrections(ctx, s.d.DB); err != nil {
		return err
	}
	if err := project.EnsureStopPayer(ctx, s.d.DB); err != nil {
		return err
	}
	if err := metrics.NewRepo(s.d.DB).EnsurePayers(ctx); err != nil {
		return err
	}
	s.prepared = true
	return nil
}

func (s *Service) chargeProfile(ctx context.Context, profileID, timeUnit string, now time.Time) error {
	enabled, err := s.billingEnabled(ctx)
	if err != nil || !enabled {
		return err
	}
	profile, err := s.d.Billing.FindByID(ctx, profileID)
	if err != nil {
		return err
	}
	if !passed(profile) {
		return nil
	}
	externalServices, err := s.d.ExternalServices.List(ctx)
	if err != nil {
		return err
	}
	bc, err := s.billingContext(ctx)
	if err != nil {
		return err
	}
	cycleStart, cycleEnd, cycleTimestamp := chargeCycle(now, timeUnit)
	return s.chargeBillingResource(ctx, profile, bc, externalServices, timeUnit, cycleTimestamp, cycleStart, cycleEnd)
}

// chargeBillingResource charges the billing resources for one profile: for
// each external service, gather the project-scoped billing resources, select the applicable
// price-plan rules, and apply them onto the locked current bill.
func (s *Service) chargeBillingResource(
	ctx context.Context,
	profile *billing.BillingProfile,
	bc pricing.BillingContext,
	externalServices []externalservice.ExternalService,
	timeUnit string,
	cycleTimestamp, cycleStart, cycleEnd time.Time,
) error {
	active := profile.Status == billing.StatusActive
	// A month rule is paid up front by a profile that is being rated; a suspended one has nothing to pay
	// and no watermark of that cadence to move.
	if !active && timeUnit == pricing.TimeUnitMonth {
		return nil
	}
	projects, err := s.chargedProjects(ctx, profile)
	if err != nil {
		return err
	}
	// A free flavor may use a different interval unit than the paid flavor.
	units := intervalUnits
	if timeUnit == pricing.TimeUnitMonth {
		units = []string{timeUnit}
	}
	var runnerRatesConfigured bool
	for i := range externalServices {
		es := &externalServices[i]
		rc := pricing.RatingContext{TimeUnit: timeUnit, CycleTimestamp: cycleTimestamp}
		resources, _, err := s.billingResources(ctx, bc, profile.ID, projects, es, timeUnit, cycleStart, cycleTimestamp)
		if err != nil {
			return err
		}
		// An ACTIVE profile gets its bill opened even with nothing on it, as before. A suspended one
		// with nothing to move needs none.
		if !active && len(resources) == 0 {
			if timeUnit == pricing.TimeUnitMinute && cycleTimestamp.Before(cycleEnd) && s.d.VaultMetering {
				if err := s.vaultCharges(ctx, profile, bc, es, cycleStart, cycleEnd, cycleTimestamp); err != nil {
					return err
				}
			}
			continue
		}
		plans, rules, err := s.chargeRules(ctx, profile, es.ID, cycleStart, units...)
		if err != nil {
			return err
		}
		if active && timeUnit == pricing.TimeUnitMinute && es.IsProxmox() {
			runnerRatesConfigured = runnerRatesConfigured || hasRunnerRate(rules)
			totals, err := s.runnerTotals(ctx, profile.ID, es.ID, rules, cycleStart, cycleEnd, cycleTimestamp)
			if err != nil {
				return err
			}
			resources = append(resources, totals...)
		}
		adjust, err := s.billAdjuster(ctx, profile, plans, es.ID, cycleStart, cycleEnd)
		if err != nil {
			return err
		}
		// THE CHARGE SEAM: everything above is resolution (cloud cache → billable units, in the
		// billingapi wire contract); everything below is rating (price them onto the bill). When
		// billing moves out, resolution stays here and the wire resources are POSTed to the billing
		// service, which performs exactly this FromAPIResources + ChargeBillingResources step.
		if _, err := pricing.ChargeBillingResources(ctx, s.d.Pricing, s.d.Engine, rc, bc, profile.ID, rules, pricing.FromAPIResources(resources), cycleStart, cycleEnd, cycleTimestamp, profile.Currency, adjust); err != nil {
			return err
		}
		if timeUnit == pricing.TimeUnitMinute && cycleTimestamp.Before(cycleEnd) && s.d.VaultMetering {
			if err := s.vaultCharges(ctx, profile, bc, es, cycleStart, cycleEnd, cycleTimestamp); err != nil {
				return err
			}
		}
	}
	if active && timeUnit == pricing.TimeUnitMinute {
		if runnerRatesConfigured && cycleTimestamp.Before(cycleEnd) {
			if err := s.correctPreviousRunnerMonth(ctx, profile, bc, externalServices, cycleStart, cycleTimestamp); err != nil {
				return err
			}
		}
		if s.d.DB != nil && s.d.Cloud != nil {
			return s.reconcileRunnerCorrections(ctx, profile, bc, externalServices, cycleTimestamp)
		}
	}
	return nil
}

// billAdjuster builds the after-rating bill adjustment closure (the applyPricePlans tail):
// savings-contract discounts for contracts covering the billing cycle + the price-adjustment rules
// of the profile's plans. Recompute them after each service: a discount clamped
// on a partial bill may fit once the other services have been charged.
func (s *Service) billAdjuster(ctx context.Context, profile *billing.BillingProfile, plans []pricing.PricePlan, service string, cycleStart, cycleEnd time.Time) (func(*pricing.Bill), error) {
	contracts, err := s.d.Billing.SavingsContractsByBillingProfile(ctx, profile.ID)
	if err != nil {
		return nil, err
	}
	savings := savingsAdjOf(contracts, cycleStart, cycleEnd)
	planIDs := make([]string, 0, len(plans))
	byID := make(map[string]pricing.PricePlan, len(plans))
	for i := range plans {
		planIDs = append(planIDs, plans[i].ID)
		byID[plans[i].ID] = plans[i]
	}
	rules, err := s.d.Billing.PriceAdjustmentRulesByPricePlanIDs(ctx, planIDs)
	if err != nil {
		return nil, err
	}
	if len(savings) == 0 && len(rules) == 0 {
		return nil, nil
	}
	// The catalog is produced by the resolution side in the billingapi wire contract; the engine
	// (rating side) takes its own types.
	catalog := pricing.FromAPIResourceTypes(billingresource.Catalog())
	return func(bill *pricing.Bill) {
		s.d.Engine.ApplySavingsContractDiscounts(bill, savings, catalog)
		s.d.Engine.ApplyPriceAdjustmentRules(bill, rules, byID, service, catalog)
	}, nil
}

// availableSavingsAdj adapts the profile's savings contracts that cover the whole billing cycle
// (listAvailableContractsByBillingProfileId: startDate ≤ cycleStart AND endDate ≥ cycleEnd) into
// the pricing-native discount inputs. A cancelled or unpaid contract discounts nothing, nor does one that was set to
// EXPIRED before its end.
func (s *Service) availableSavingsAdj(ctx context.Context, bpID string, cycleStart, cycleEnd time.Time) []pricing.SavingsContractAdj {
	contracts, err := s.d.Billing.SavingsContractsByBillingProfile(ctx, bpID)
	if err != nil {
		return nil
	}
	return savingsAdjOf(contracts, cycleStart, cycleEnd)
}

// ranItsTerm reports whether the contract is ACTIVE, or EXPIRED because its term ended. The term ends at midnight, and the
// last passes of its last month run after that: they are still to be discounted.
func ranItsTerm(c *billing.SavingsContract) bool {
	return c.Status == billing.SavingsStatusActive ||
		c.Status == billing.SavingsStatusExpired && c.EndDate != nil && c.UpdatedAt != nil && !c.UpdatedAt.Before(*c.EndDate)
}

func savingsAdjOf(contracts []billing.SavingsContract, cycleStart, cycleEnd time.Time) []pricing.SavingsContractAdj {
	out := make([]pricing.SavingsContractAdj, 0, len(contracts))
	for i := range contracts {
		c := &contracts[i]
		if !ranItsTerm(c) || c.UpfrontUnpaid() || c.StartDate == nil || c.EndDate == nil || c.StartDate.After(cycleStart) || c.EndDate.Before(cycleEnd) {
			continue
		}
		committed, rate := decimal.Zero, decimal.Zero
		if c.MonthlyCommittedAmount != nil {
			committed = *c.MonthlyCommittedAmount
		}
		if c.DiscountRate != nil {
			rate = *c.DiscountRate
		}
		targets := make([]pricing.AdjustmentTarget, 0, len(c.Targets))
		for _, t := range c.Targets {
			targets = append(targets, pricing.AdjustmentTarget{ResourceType: t.ResourceType, Filters: t.Filters})
		}
		out = append(out, pricing.SavingsContractAdj{
			ID: c.ID, SavingsPlanName: c.SavingsPlanName, MonthlyCommittedAmount: committed, DiscountRate: rate,
			PaidUpfront: c.PaidUpfront, StartDate: c.StartDate, EndDate: c.EndDate, Targets: targets,
		})
	}
	return out
}

// activeProjectsWithServices returns the profile's active projects with services: the profile's projects
// (direct + via its orgs) filtered to ENABLED ones that have at least one service. It is the rated
// set and nothing else: the forecast and the external provider's resolution use it. Neither bounds a resource by the payer's
// start: who is billed for the time before a move is that service's rule, and it gets no resource with a ChargeFrom.
func (s *Service) activeProjectsWithServices(ctx context.Context, billingProfileID string) ([]chargedProject, error) {
	all, err := s.profileProjects(ctx, billingProfileID)
	if err != nil {
		return nil, err
	}
	out := make([]chargedProject, 0, len(all))
	for i := range all {
		if all[i].IsEnabled() && all[i].HasServices() {
			all[i].BillingPayerSince = nil
			out = append(out, chargedProject{Project: all[i], rated: true})
		}
	}
	return out, nil
}

// profileProjects are the projects the profile pays for, whatever their status (direct + via its orgs).
func (s *Service) profileProjects(ctx context.Context, billingProfileID string) ([]project.Project, error) {
	orgs, err := s.d.Orgs.FindAllByBillingProfileID(ctx, billingProfileID)
	if err != nil {
		return nil, err
	}
	orgIDs := make([]string, 0, len(orgs))
	for i := range orgs {
		orgIDs = append(orgIDs, orgs[i].ID)
	}
	return s.d.Projects.AllByBillingProfile(ctx, billingProfileID, orgIDs)
}

// billingResources builds the billing resources (project-scoped): for each project attached to the
// external service, dispatch its cloud resources through the type→Provider registry into priced
// BillingResources, plus the rows archived this cycle (their final interval). A month rule is paid
// up front when first rated, so an archived row owes it nothing.
//
// A project that is not rated (chargedProject) is fed too on a minute or hour pass, as held resources:
// what it ran up to the moment it stopped is billed, and the time since is written off.
//
// While the provider's state is stale nothing it reports is billed and the elapsed time is written
// off: the resources behind that time could not be observed (plan decision 12). The same holds for one project
// whose own state is (cloud.MeterState.ProjectStale), and for no other project of the provider. For a sandbox
// provider that is its function rows only. A project that is not rated is judged at its stop, as its deletion judges it
// (chargeProjectAt): it is not sampled after that. stale reports that such a write-off was made.
func (s *Service) billingResources(ctx context.Context, bc pricing.BillingContext, payerID string, projects []chargedProject, es *externalservice.ExternalService, timeUnit string, cycleStart, cycleTimestamp time.Time) (out []*billingapi.BillingResource, stale bool, err error) {
	out = []*billingapi.BillingResource{}
	pbc := pricing.ToAPIBillingContext(bc)
	pbc.CycleStart, pbc.At, pbc.PayerID = cycleStart, cycleTimestamp, payerID
	serviceID := es.ID
	// A pass that closes the month, or is late and runs after it, charges no stop whose payer is not known (chargeProjectAt).
	cycleEnd := cycleStart.AddDate(0, 1, 0)
	over := !cycleTimestamp.Before(cycleEnd) || !s.d.Now().Before(cycleEnd)
	for i := range projects {
		p := &projects[i]
		if !p.HasService(serviceID) || (!p.rated && timeUnit == pricing.TimeUnitMonth) {
			continue
		}
		brs, err := s.projectResources(ctx, pbc, &p.Project, serviceID, timeUnit, cycleStart)
		if err != nil {
			return nil, false, err
		}
		at := &cycleTimestamp
		if !p.rated {
			stop := p.BillingStoppedAt
			if over && p.BillingStoppedPayer == "" {
				stop = nil
			}
			brs = held(brs, stop, timeUnit, cycleStart, cycleTimestamp)
			at = earlier(stop, at)
		}
		wrote, err := s.writeOffStale(ctx, es, brs, *at)
		if err != nil {
			return nil, false, err
		}
		stale = stale || wrote
		out = append(out, brs...)
	}
	return out, stale, nil
}

// projectResources are one project's billing resources on one service: its live rows, and on a minute
// or hour pass the rows archived this cycle (their final interval). A month rule is paid up front
// when first rated, so an archived row owes it nothing. On a minute or hour pass a resource from before the project's payer
// began to pay (BillingPayerSince) is charged from the end of the unit of that time: the unit is the payer's before it, and
// an item opened later, by a profile that was NEW at the move, must not reach back over their time. Not its CreatedAt: an
// item takes both watermarks from it, and the units of a minute and of an hour end at different times. A pass that closes at or
// before that time owes nothing at all, a usage total included: it has no unit that could bound it.
func (s *Service) projectResources(ctx context.Context, pbc billingapi.BillingContext, p *project.Project, serviceID, timeUnit string, cycleStart time.Time) ([]*billingapi.BillingResource, error) {
	if p.BillingPayerSince != nil && timeUnit != pricing.TimeUnitMonth && !p.BillingPayerSince.Before(pbc.At) {
		return nil, nil
	}
	brs, err := billingresource.GetBillingResources(ctx, s.d.Cloud, s.d.Registry, p.ID, serviceID, pbc)
	if err != nil {
		return brs, err
	}
	if timeUnit == pricing.TimeUnitMonth {
		// Accepted managed-service deletes are retained for cleanup, not for a new
		// prepaid charge. Already-paid months are not refunded here.
		return slices.DeleteFunc(brs, func(b *billingapi.BillingResource) bool {
			return b != nil && (b.ResourceType == "database_cluster" || b.ResourceType == "kubernetes_cluster") && b.DeletedAt != nil
		}), nil
	}
	archived, err := billingresource.GetArchivedBillingResources(ctx, s.d.Cloud, s.d.Registry, p.ID, serviceID, cycleStart, pbc)
	if err != nil {
		return nil, err
	}
	brs = mergeEndedResources(brs, archived)
	if p.BillingPayerSince != nil {
		from := ceilForTimeUnit(*p.BillingPayerSince, timeUnit)
		for _, b := range brs {
			if b != nil && b.CreatedAt != nil && b.CreatedAt.Before(*p.BillingPayerSince) && (b.ChargeFrom == nil || b.ChargeFrom.Before(from)) {
				b.ChargeFrom = &from
			}
		}
	}
	return brs, nil
}

// Archive can commit between the two reads. Prefer its final snapshot without
// collapsing multi-line resources (e.g. a server and its add-ons).
func mergeEndedResources(live, archived []*billingapi.BillingResource) []*billingapi.BillingResource {
	type key struct{ kind, id string }
	ended := map[key]bool{}
	for _, b := range archived {
		if b != nil && (b.ResourceType == "database_cluster" || b.ResourceType == "kubernetes_cluster" || b.ResourceType == "volume" || b.ResourceType == "media" || billingresource.IsMetalRental(b)) {
			ended[key{b.ResourceType, b.ResourceID}] = true
		}
	}
	if len(ended) != 0 {
		live = slices.DeleteFunc(live, func(b *billingapi.BillingResource) bool {
			return b != nil && ended[key{b.ResourceType, b.ResourceID}]
		})
	}
	return append(live, archived...)
}

// writeOffStale marks what a provider with stale state reports as not billed, the time written off,
// and reports whether it marked anything. `at` is the moment the staleness is judged at. A rented physical server is never
// marked: its delivery and its return are the portal's own records, not something Proxmox reports.
func (s *Service) writeOffStale(ctx context.Context, es *externalservice.ExternalService, out []*billingapi.BillingResource, at time.Time) (bool, error) {
	serviceID := es.ID
	stale := false
	if es.IsProxmox() {
		state, err := s.d.Cloud.MeterState(ctx, serviceID)
		if err != nil {
			return false, err
		}
		for _, b := range out {
			if billingresource.IsMetalRental(b) {
				continue
			}
			// A time that began after `at` says nothing of what is judged at `at`: a project that stopped before it is
			// owed the unit it stopped in, also when that unit's pass runs after the time.
			b.Unobserved = slices.DeleteFunc(state.UnobservedOf(b.ProjectID), func(i billingapi.Interval) bool { return !i.From.Before(at) })
			if !es.IsDisabled() && state.ProjectStale(b.ProjectID, at) {
				b.NotEligibleForBilling, b.SkipInterval = true, true
				stale = true
			}
		}
	}
	// A sandbox provider's heartbeat is the function sync's: it is stamped after each good list of the provider's
	// function Deployments. Only its function rows rest on that list, so only they are written off while it is stale
	// (a function recorded running on a cluster nobody can see is billed for up to 30 minutes at its last count, then
	// not any more). Its status is not asked: a disabled provider's functions are at zero, and one that is not would
	// otherwise bill without end.
	if es.IsSandbox() {
		state, err := s.d.Cloud.MeterState(ctx, serviceID)
		if err != nil {
			return false, err
		}
		if state.Stale(at) {
			for _, b := range out {
				if b.ResourceType == "function" {
					b.NotEligibleForBilling, b.SkipInterval = true, true
					stale = true
				}
			}
		}
	}
	return stale, nil
}

// billingEnabled reports whether billing is enabled. Open-source build (no
// gate: reduces to whether a billingConfiguration document exists.
func (s *Service) billingEnabled(ctx context.Context) (bool, error) {
	_, _, found, err := s.d.Billing.Configuration(ctx)
	if err != nil {
		return false, err
	}
	return found, nil
}

// billingContext builds the per-charge BillingContext from billingConfiguration.settings.timeUnitLimits,
// the setting the price display reads (project.timeUnitSizeInMonth): a unit the operator did not set,
// or set to nothing, keeps pricing's default (minute 43200, hour 720, month 1). The charge used to
// ignore the setting, so a site showing a 744-hour month still stopped billing at 720 hours.
// A failed read fails the pass: rating with the defaults in its place would cap at the wrong month.
func (s *Service) billingContext(ctx context.Context) (pricing.BillingContext, error) {
	configured, err := s.d.Billing.TimeUnitLimits(ctx)
	if err != nil {
		return pricing.BillingContext{}, err
	}
	var limits map[string]int
	for unit, n := range configured {
		if n <= 0 {
			continue
		}
		if limits == nil {
			limits = map[string]int{}
		}
		limits[unit] = n
	}
	return pricing.BillingContext{TimeUnitLimits: limits}, nil
}

func pricePlanConfig(p *billing.BillingProfile) (ids []string, includePublic bool) {
	if p.PricePlanConfig == nil {
		return nil, false
	}
	return p.PricePlanConfig.PricePlanIDs, p.PricePlanConfig.IncludePublicPricePlans
}

// Attach only server-recorded starts. A rule added to a continuously selected plan may still
// catch up missed units; a newly selected plan cannot. Bill-wide adjustments keep their own policy.
func (s *Service) chargeRules(ctx context.Context, profile *billing.BillingProfile, service string, cycleStart time.Time, units ...string) ([]pricing.PricePlan, []pricing.PricePlanRule, error) {
	ids, public := pricePlanConfig(profile)
	plans, rules, err := s.d.Pricing.ChargeRules(ctx, ids, public, service, units...)
	if err != nil {
		return nil, nil, err
	}
	setAssignmentStarts(profile.PricePlanConfig, plans, rules, cycleStart)
	return plans, rules, nil
}

func setAssignmentStarts(cfg *billing.PricePlanConfiguration, plans []pricing.PricePlan, rules []pricing.PricePlanRule, cycleStart time.Time) {
	starts := map[string]time.Time{}
	for _, plan := range plans {
		from := plan.ActiveSince
		if cfg != nil {
			var start time.Time
			if plan.AccessMode == pricing.AccessScoped {
				start = cfg.AssignedSince[plan.ID]
			} else if cfg.PublicSince != nil {
				start = *cfg.PublicSince
			}
			if start.After(from) {
				from = start
			}
		}
		if from.After(cycleStart) {
			starts[plan.ID] = from
		}
	}
	for i := range rules {
		rules[i].AssignedSince = starts[rules[i].PricePlanID]
	}
}

// monthBounds returns [first-of-month 00:00, first-of-next-month 00:00) in UTC — the billing
// cycle window (cycleStart matches ServerProvider.firstDayOfCurrentMonth so the usage-metrics
// lookup lines up).
func monthBounds(now time.Time) (time.Time, time.Time) {
	y, m, _ := now.UTC().Date()
	start := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

// chargeCycle returns the billing cycle a charge belongs to and its timestamp. A minute or hour pass
// bills the interval ending at its timestamp, so the pass landing on the 1st at 00:00 closes the month
// before it: the bill of the month the time was used in. A month rule is paid up front, so its pass
// belongs to the month it starts.
func chargeCycle(now time.Time, timeUnit string) (cycleStart, cycleEnd, cycleTimestamp time.Time) {
	cycleTimestamp = truncateForTimeUnit(now, timeUnit)
	if timeUnit == pricing.TimeUnitMonth {
		cycleStart, cycleEnd = monthBounds(now)
		return cycleStart, cycleEnd, cycleTimestamp
	}
	cycleStart, cycleEnd = monthBounds(cycleTimestamp.Add(-time.Nanosecond))
	return cycleStart, cycleEnd, cycleTimestamp
}

// truncateForTimeUnit mirrors Instant.truncatedTo: MINUTE→minute, HOUR→hour, MONTH→day.
func truncateForTimeUnit(now time.Time, timeUnit string) time.Time {
	now = now.UTC()
	switch timeUnit {
	case pricing.TimeUnitMinute:
		return now.Truncate(time.Minute)
	case pricing.TimeUnitHour:
		return now.Truncate(time.Hour)
	case pricing.TimeUnitMonth:
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	default:
		return now
	}
}
