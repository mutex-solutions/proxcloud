//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/chargefanout"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

var (
	mbNov = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	mbDec = mbNov.AddDate(0, 1, 0)
	mbJan = mbDec.AddDate(0, 1, 0)
)

// month-boundary harness: the production path from a cron tick to the bill.
// Each tick goes through chargefanout.Publish (what chargeDispatch does with time.Now())
// and the durable queue; drain mirrors durablejobs.Worker.perform (Complete, else Retry)
// with a zero backoff so 8 attempts take milliseconds instead of ~4 minutes.
type mbSite struct {
	t       *testing.T
	db      *pgdoc.DB
	q       *durablejobs.Store
	svc     *billingjob.Service
	send    *billing.BillSendService
	profile string
	errs    []error
}

func newMBSite(t *testing.T) *mbSite {
	t.Helper()
	ctx := context.Background()
	db, q := queueFixture(t)
	billingRepo, cloudRepo, metricsRepo := billing.NewRepo(db), cloud.NewRepo(db), metrics.NewRepo(db)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	profile := mustInsertID(t, db, "billingProfile", pgdoc.M{"status": billing.StatusActive, "currency": "USD", "email": "a@example.com",
		"pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}})
	orgID := mustInsertID(t, db, "organization", pgdoc.M{"name": "acme", "billingProfileId": profile})
	projectID := mustInsertID(t, db, "project", pgdoc.M{"name": "default", "status": project.StatusEnabled, "organizationId": orgID,
		"memberships": []any{}, "services": []any{pgdoc.M{"serviceId": "svc-x"}}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-x", "type": externalservice.TypeCloud, "name": "dev", "config": pgdoc.M{}})
	created := time.Date(2026, 11, 10, 9, 20, 0, 0, time.UTC) // billable since earlier in the month
	if _, err := cloudRepo.Insert(ctx, &cloud.CloudResource{ExternalID: "vm-111", ServiceID: "svc-x", ProjectID: projectID, Type: cloud.TypeServer,
		Data:      map[string]any{"server": map[string]any{"name": "demo-srv1", "status": "ACTIVE", "flavor": map[string]any{"ram": int64(1024), "vcpus": int64(1), "disk": int64(10)}}},
		CreatedAt: &created, UpdatedAt: &created}); err != nil {
		t.Fatal(err)
	}
	// Like .105: hour rules only, no minute or month rule.
	mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "pp", Enabled: true, AccessMode: pricing.AccessPublic})
	mustInsert(t, db, "pricePlanRule", pricing.PricePlanRule{PricePlanID: "pp", TimeUnit: pricing.TimeUnitHour, ResourceType: "instance",
		Prices: []pricing.PricePlanRulePrice{{AttributeName: "vcpus", Tiers: []pricing.PriceTier{{From: dptr("0"), Value: dptr("1")}}}}})
	svc := billingjob.New(billingjob.Deps{DB: db, Billing: billingRepo, Pricing: pricing.NewRepo(db), Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: cloudRepo,
		Projects: project.NewRepo(db), Orgs: org.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")),
		Registry: map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(metricsRepo)}})
	if err := svc.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	send := billing.NewBillSendService(billingRepo, pricing.NewRepo(db))
	send.SetChargeBacklog(q.BillingBacklogTx) // as main.go:892
	return &mbSite{t: t, db: db, q: q, svc: svc, send: send, profile: profile}
}

// tick runs what the scheduler fires at `at`: unit is minute/hour/month, or "bill" for monthlyBill.
func (s *mbSite) tick(unit string, at time.Time) {
	s.t.Helper()
	ctx := context.Background()
	if unit == "bill" {
		if _, err := s.send.SendAllBills(ctx, at); err != nil {
			s.t.Fatal(err)
		}
		return
	}
	if _, err := chargefanout.Publish(ctx, s.q, s.svc, unit, at); err != nil {
		s.t.Fatal(err)
	}
	h := chargefanout.Handler(s.svc)
	for {
		j, err := s.q.Claim(ctx, time.Minute)
		if err != nil {
			s.t.Fatal(err)
		}
		if j == nil {
			return
		}
		if err := s.q.Complete(ctx, j, func(tc context.Context) error { return h(tc, j) }); err != nil {
			s.errs = append(s.errs, err)
			if err := s.q.Retry(ctx, j, 0, errors.Is(err, durablejobs.ErrPayload)); err != nil {
				s.t.Fatal(err)
			}
		}
	}
}

// minutes fires minutelyCharge (:30) for every minute in [from, to), plus hour/month at each :00 and
// monthlyBill at 00:30, in scheduler order — i.e. a scheduler that is up for that span.
func (s *mbSite) run(from, to time.Time) {
	s.t.Helper()
	for m := from.Truncate(time.Minute); m.Before(to); m = m.Add(time.Minute) {
		if m.Minute() == 0 && !m.Before(from) {
			s.tick(pricing.TimeUnitHour, m)
			s.tick(pricing.TimeUnitMonth, m)
		}
		if at := m.Add(30 * time.Second); !at.Before(from) && at.Before(to) {
			s.tick(pricing.TimeUnitMinute, at)
			if m.Hour() == 0 && m.Minute() == 30 {
				s.tick("bill", at)
			}
		}
	}
}

func (s *mbSite) dead() []string {
	s.t.Helper()
	rows, err := s.db.Pool.Query(context.Background(), `SELECT key FROM durable_job WHERE state='dead' ORDER BY key`)
	if err != nil {
		s.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		out = append(out, k)
	}
	return out
}

func (s *mbSite) bill(start time.Time) *pricing.Bill {
	s.t.Helper()
	var found *pricing.Bill
	for _, b := range billsOf(s.t, s.db, s.profile) {
		if b.BillingCycle.StartDate.Equal(start) {
			if found != nil {
				s.t.Fatalf("two bills for %s", start)
			}
			found = &b
		}
	}
	return found
}

func (s *mbSite) report(name string) (novH int64, novStatus string, decH int64) {
	nov, dec := s.bill(mbNov), s.bill(mbDec)
	novH, _ = serverHours(nov)
	decH, _ = serverHours(dec)
	novStatus = "none"
	if nov != nil {
		novStatus = string(nov.Status)
	}
	s.t.Logf("%s: Nov bill=%s hours=%d | Dec hours=%d | dead=%v | handler errors=%d", name, novStatus, novH, decH, s.dead(), len(s.errs))
	return
}

const novHoursFull = 495 // Nov 10 09:20 -> Dec 1 00:00 = 494h40m, rounded up

// TestBillingMonthBoundaryFirstStart switches the scheduler on around the end of November. A month is
// billed when a pass inside it opened its bill; the passes at Dec 1 00:00 only close it. So a scheduler
// whose first pass is one of those closing passes leaves November unbilled, like one started after
// them, and no job ends dead (they used to: 8 ErrChargeReconciliation attempts each).
func TestBillingMonthBoundaryFirstStart(t *testing.T) {
	t.Run("start 23:57 Nov 30", func(t *testing.T) {
		s := newMBSite(t)
		s.run(time.Date(2026, 11, 30, 23, 57, 0, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("23:57")
		if d := s.dead(); len(d) != 0 || novH != novHoursFull || st != "SENT" || decH != 1 {
			t.Fatalf("dead=%v nov=%d %s dec=%d", d, novH, st, decH)
		}
	})
	// The first pass is November's closing hour pass (00:00:00), then its closing minute pass (00:00:30).
	t.Run("start 23:59:45 Nov 30", func(t *testing.T) {
		s := newMBSite(t)
		s.run(time.Date(2026, 11, 30, 23, 59, 45, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("23:59:45")
		if d := s.dead(); len(d) != 0 || len(s.errs) != 0 || st != "none" || novH != 0 || decH != 1 {
			t.Fatalf("dead=%v errors=%v nov=%d %s dec=%d", d, s.errs, novH, st, decH)
		}
		// December goes on as usual and is issued on Jan 1.
		s.tick(pricing.TimeUnitHour, time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
		s.tick(pricing.TimeUnitHour, mbJan)
		s.tick("bill", mbJan.Add(30*time.Minute))
		if dec := s.bill(mbDec); dec == nil || dec.Status != pricing.BillStatusSent {
			t.Fatalf("December not issued: %+v", dec)
		}
		if d := s.dead(); len(d) != 0 || len(s.errs) != 0 {
			t.Fatalf("dead=%v errors=%v", d, s.errs)
		}
	})
	// The first pass is November's closing minute pass alone: the hour pass at 00:00:00 was before it.
	t.Run("start 00:00:15 Dec 1", func(t *testing.T) {
		s := newMBSite(t)
		s.run(time.Date(2026, 12, 1, 0, 0, 15, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("00:00:15")
		if d := s.dead(); len(d) != 0 || len(s.errs) != 0 || st != "none" || novH != 0 || decH != 1 {
			t.Fatalf("dead=%v errors=%v nov=%d %s dec=%d", d, s.errs, novH, st, decH)
		}
	})
	// The hour and month crons both fire at 00:00:00. December's month pass may commit first: its bill and
	// its receipt (cycleAt Dec 1) belong to December and must not count as a November charge.
	t.Run("start 23:59:45 Nov 30, month pass first", func(t *testing.T) {
		s := newMBSite(t)
		s.tick(pricing.TimeUnitMonth, mbDec)
		s.tick(pricing.TimeUnitHour, mbDec)
		s.run(mbDec.Add(time.Second), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("month first")
		if d := s.dead(); len(d) != 0 || len(s.errs) != 0 || st != "none" || novH != 0 || decH != 1 {
			t.Fatalf("dead=%v errors=%v nov=%d %s dec=%d", d, s.errs, novH, st, decH)
		}
	})
	// On for 30 s at the start of November: its only pass closed October (cycleAt Nov 1 00:00). That
	// receipt belongs to October, so November still never had a bill.
	t.Run("on Nov 1 00:00:15-00:00:45, start 23:59:45 Nov 30", func(t *testing.T) {
		s := newMBSite(t)
		s.run(mbNov.Add(15*time.Second), mbNov.Add(45*time.Second))
		s.run(time.Date(2026, 11, 30, 23, 59, 45, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("October's closing pass only")
		if d := s.dead(); len(d) != 0 || len(s.errs) != 0 || st != "none" || novH != 0 || decH != 1 {
			t.Fatalf("dead=%v errors=%v nov=%d %s dec=%d", d, s.errs, novH, st, decH)
		}
	})
	t.Run("start 00:00:31 Dec 1", func(t *testing.T) {
		s := newMBSite(t)
		s.run(time.Date(2026, 12, 1, 0, 0, 31, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("00:00:31")
		if d := s.dead(); len(d) != 0 || st != "none" || novH != 0 || decH != 1 {
			t.Fatalf("dead=%v nov=%d %s dec=%d", d, novH, st, decH)
		}
	})
	t.Run("start 00:02 Dec 1", func(t *testing.T) {
		s := newMBSite(t)
		s.run(time.Date(2026, 12, 1, 0, 2, 0, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("00:02")
		if d := s.dead(); len(d) != 0 || st != "none" || novH != 0 || decH != 1 {
			t.Fatalf("dead=%v nov=%d %s dec=%d", d, novH, st, decH)
		}
	})
	t.Run("start mid-month Nov 15 10:03", func(t *testing.T) {
		s := newMBSite(t)
		s.run(time.Date(2026, 11, 15, 10, 3, 0, 0, time.UTC), time.Date(2026, 11, 15, 11, 0, 1, 0, time.UTC))
		s.run(time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
		novH, st, decH := s.report("mid-month")
		if d := s.dead(); len(d) != 0 || novH != novHoursFull || st != "SENT" || decH != 1 {
			t.Fatalf("dead=%v nov=%d %s dec=%d", d, novH, st, decH)
		}
	})
}

// TestBillingMonthBoundaryGoneBillNeedsReconciliation: a month that was charged and whose bill is gone
// (deleted by hand before the closing passes) is not "nothing to close". The closing passes still refuse
// to acknowledge it, and do not open a fresh bill that would charge the month again.
func TestBillingMonthBoundaryGoneBillNeedsReconciliation(t *testing.T) {
	ctx := context.Background()
	s := newMBSite(t)
	s.run(time.Date(2026, 11, 30, 23, 57, 0, 0, time.UTC), time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC))
	nov := s.bill(mbNov)
	if nov == nil {
		t.Fatal("fixture: the passes inside November opened no bill")
	}
	if _, err := s.db.C("bill").DeleteByID(ctx, nov.ID); err != nil {
		t.Fatal(err)
	}
	s.run(mbDec, time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
	novH, st, decH := s.report("gone")
	if d := s.dead(); len(d) != 2 || st != "none" || novH != 0 || decH != 1 {
		t.Fatalf("dead=%v nov=%d %s dec=%d", d, novH, st, decH)
	}
	for _, err := range s.errs {
		if !errors.Is(err, pricing.ErrChargeReconciliation) {
			t.Fatalf("unexpected handler error %v", err)
		}
	}
}

func TestBillingMonthBoundaryRestartAcrossMidnight(t *testing.T) {
	on := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name     string
		down, up time.Time
		wantNovH int64
	}{
		// Down 23:58 -> 00:01: the 00:00 hour pass and the 00:00:30 closing minute pass are missed.
		{"down 23:58-00:01", time.Date(2026, 11, 30, 23, 58, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC), novHoursFull - 1},
		// Down 23:59:50 -> 00:00:20: only the 00:00 hour pass is missed; the closing minute pass finds the bill.
		{"down 23:59:50-00:00:20", time.Date(2026, 11, 30, 23, 59, 50, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 20, 0, time.UTC), novHoursFull - 1},
		// Down 00:00:10 -> 00:35: the bill send at 00:30 is missed (next one Dec 2 00:30).
		{"down 00:00:10-00:35", time.Date(2026, 12, 1, 0, 0, 10, 0, time.UTC), time.Date(2026, 12, 1, 0, 35, 0, 0, time.UTC), novHoursFull},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newMBSite(t)
			s.run(on, c.down)
			s.run(c.up, time.Date(2026, 12, 1, 1, 0, 1, 0, time.UTC))
			novH, st, decH := s.report(c.name)
			if c.down.Hour() == 0 && c.down.Minute() == 0 && st == "OPEN" { // missed send: next daily run issues it
				s.tick("bill", time.Date(2026, 12, 2, 0, 30, 0, 0, time.UTC))
				_, st, _ = s.report(c.name + " after Dec 2 send")
			}
			if d := s.dead(); len(d) != 0 || novH != c.wantNovH || st != "SENT" || decH != 1 {
				t.Fatalf("dead=%v nov=%d %s dec=%d", d, novH, st, decH)
			}
		})
	}
}

// A prepaid savings contract ends with November and is set to EXPIRED at midnight, before November's closing passes. What
// they charge is prepaid too, and December is not.
func TestBillingMonthBoundarySavingsContractEnds(t *testing.T) {
	s := newMBSite(t)
	mustInsert(t, s.db, "savingsContract", pgdoc.M{"billingProfileId": s.profile, "status": billing.SavingsStatusActive, "startDate": mbNov, "endDate": mbDec,
		"monthlyCommittedAmount": decimalOf(t, "1000"), "paidUpfront": true, "paymentTransactionId": "txn", "targets": []any{pgdoc.M{"resourceType": "instance"}}})
	discount := func(b *pricing.Bill) string {
		if b == nil || len(b.Adjustments) == 0 {
			return "none"
		}
		return b.Adjustments[0].Amount.String()
	}
	s.tick(pricing.TimeUnitHour, mbDec.Add(-time.Hour))
	if got := discount(s.bill(mbNov)); got != "-494" {
		t.Fatalf("discount before midnight %s, want -494", got)
	}
	if n, err := billing.NewSavingsService(billing.NewRepo(s.db)).ExpireContracts(context.Background()); err != nil || n != 1 {
		t.Fatalf("expired %d: %v", n, err)
	}
	s.run(mbDec, mbDec.Add(61*time.Minute))
	nov, dec := s.bill(mbNov), s.bill(mbDec)
	if h, _ := serverHours(nov); h != novHoursFull || discount(nov) != "-495" || nov.Status != pricing.BillStatusPaid {
		t.Fatalf("November: %d hours, discount %s, %+v", h, discount(nov), nov)
	}
	if h, _ := serverHours(dec); h != 1 || discount(dec) != "none" {
		t.Fatalf("December: %d hours, discount %s", h, discount(dec))
	}
}
