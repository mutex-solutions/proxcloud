//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// Who pays for a project that was stopped: the profile that had it until the stop, once, wherever the project goes after it.

// stoppedProject ran from 08:00 on the 10th under a new ACTIVE profile and was disabled at 10:20: three started hours. The
// passes up to 10:00 ran.
func (f *unratedFixture) stoppedProject() (payer, id string) {
	f.t.Helper()
	payer = f.profile(billing.StatusActive)
	id = f.project(payer, project.StatusEnabled, oct(10, 8, 0))
	f.hourly(oct(10, 9, 0), oct(10, 10, 0))
	f.wantBilled("two hours up", payer, oct(10, 0, 0), "2")
	f.stop(id, oct(10, 10, 20))
	return payer, id
}

func (f *unratedFixture) stop(id string, at time.Time) {
	f.t.Helper()
	f.set("project", id, pgdoc.M{"status": project.StatusDisabled, "billingStoppedAt": at})
}

func (f *unratedFixture) moveTo(id, profileID string, at time.Time) {
	f.t.Helper()
	f.now = at
	if err := f.driver.MoveProject(context.Background(), id, func(ctx context.Context) error {
		_, err := f.db.C("project").SetByID(ctx, id, pgdoc.M{"billingProfileId": profileID}, nil)
		return err
	}); err != nil {
		f.t.Fatalf("move: %v", err)
	}
}

// olderMove is what a stop and a move on an older version left: no time of the move, and no word of who paid at the stop.
func (f *unratedFixture) olderMove(id string) {
	f.t.Helper()
	if _, err := f.db.C("project").SetByID(context.Background(), id, nil, []string{"billingPayerSince", "billingStoppedPayer"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *unratedFixture) finalCharge(id string, at time.Time) {
	f.t.Helper()
	f.now = at
	p, err := project.NewRepo(f.db).FindByID(context.Background(), id)
	if err != nil || p == nil {
		f.t.Fatalf("project: %v %v", p, err)
	}
	if err := f.driver.ChargeStoppedProject(context.Background(), p); err != nil {
		f.t.Fatalf("final charge: %v", err)
	}
}

// A disabled project moves to a NEW profile that becomes ACTIVE in the same month. That profile was charged for the hours
// before the stop again, and for the time the project was down when the activation enabled it.
func TestStoppedProjectMovedToANewProfileIsBilledOnce(t *testing.T) {
	for _, c := range []struct {
		name   string
		older  bool
		status string
		want   string // at 15:00
	}{
		{"still disabled", false, project.StatusDisabled, "0"},
		{"enabled by the activation", false, project.StatusEnabled, "2"},
		{"moved by an older version, still disabled", true, project.StatusDisabled, "0"},
		{"moved by an older version, enabled by the activation", true, project.StatusEnabled, "2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newUnratedFixture(t, nil)
			a, id := f.stoppedProject()
			b := f.profile(billing.StatusNew)
			f.hourly(oct(10, 11, 0), oct(10, 12, 0))
			f.moveTo(id, b, oct(10, 12, 10))
			if c.older {
				f.olderMove(id)
			}
			f.set("billingProfile", b, pgdoc.M{"status": billing.StatusActive, "activatedAt": oct(10, 12, 30)})
			f.set("project", id, pgdoc.M{"status": c.status})
			if err := f.driver.Charge(t.Context(), pricing.TimeUnitMinute, oct(10, 12, 31)); err != nil { // opens the item
				t.Fatal(err)
			}
			f.hourly(oct(10, 13, 0))
			f.wantBilled("the profile joined, the hour of the move", b, oct(10, 0, 0), "0")
			f.hourly(oct(10, 14, 0), oct(10, 15, 0))
			f.wantBilled("the profile joined", b, oct(10, 0, 0), c.want)
			f.wantBilled("the profile left", a, oct(10, 0, 0), "3")
		})
	}
}

// A project is disabled in October, moves to another ACTIVE profile in November and is deleted there. The final charge opened
// an October bill for that profile. Its October bill may also still be open, with other projects on it.
func TestDeletedProjectIsNotBilledToAPayerWhoJoinedAfterItsStop(t *testing.T) {
	for _, c := range []struct {
		name            string
		older, openBill bool
	}{
		{"no October bill", false, false},
		{"an open October bill", false, true},
		{"moved by an older version, no October bill", true, false},
		{"moved by an older version, an open October bill", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newUnratedFixture(t, nil)
			a, id := f.stoppedProject()
			b, october := f.profile(billing.StatusActive), "0"
			if c.openBill {
				f.project(b, project.StatusEnabled, oct(31, 22, 0))
				october = "2"
			}
			f.hourly(oct(10, 11, 0), oct(31, 23, 0), nov(0, 0, 0))
			f.moveTo(id, b, nov(0, 10, 0))
			if c.older {
				f.olderMove(id)
			}
			f.finalCharge(id, nov(0, 20, 0))
			f.wantBilled("the profile joined, October", b, oct(10, 0, 0), october)
			f.wantBilled("the profile left, October", a, oct(10, 0, 0), "3")
			if bills := billsOf(t, f.db, b); !c.openBill {
				for _, bill := range bills {
					if bill.BillingCycle.StartDate.Month() == time.October && len(bill.Items) > 0 {
						t.Fatalf("an October bill for the profile joined in November: %+v", bill)
					}
				}
			}
		})
	}
}

// A project that is disabled and moves before the pass that closes the hour: the hour was charged to nobody. The same for a
// project whose deletion is scheduled and cancelled after the move.
func TestProjectMovedBeforeAPassSawItsStopIsCharged(t *testing.T) {
	for _, status := range []string{project.StatusDisabled, project.StatusScheduledForDeletion} {
		for _, to := range []string{billing.StatusActive, billing.StatusNew, billing.StatusSuspended} {
			t.Run(status+" to "+to, func(t *testing.T) {
				f := newUnratedFixture(t, nil)
				a, id := f.stoppedProject()
				f.set("project", id, pgdoc.M{"status": status})
				b := f.profile(to)
				f.moveTo(id, b, oct(10, 10, 40))
				f.wantBilled("the profile left, at the move", a, oct(10, 0, 0), "3")
				f.hourly(oct(10, 11, 0), oct(10, 12, 0))
				f.finalCharge(id, oct(10, 12, 5))

				// Up again at 12:05 for the profile between, which has it until 12:10: the hour 12, and not the hours 10 and 11.
				active := pgdoc.M{"status": billing.StatusActive}
				if to == billing.StatusNew {
					active["activatedAt"] = oct(10, 12, 2)
				}
				f.set("billingProfile", b, active)
				f.set("project", id, pgdoc.M{"status": project.StatusEnabled})
				c := f.profile(billing.StatusActive)
				f.moveTo(id, c, oct(10, 12, 10))
				f.hourly(oct(10, 13, 0), oct(10, 14, 0))
				f.wantBilled("the profile left", a, oct(10, 0, 0), "3")
				f.wantBilled("the third profile, its first whole hour", c, oct(10, 0, 0), "1")
				want := "1"
				if to == billing.StatusNew {
					want = "0" // the unit of its activation is free
				}
				f.wantBilled("the profile between", b, oct(10, 0, 0), want)
			})
		}
	}
}

// The profile of an organization changes to B, and on a second connection to C while the first change is at work. The stopped
// project is charged once, to A, and its deletion in the next month charges nobody.
func TestTwoMovesOfAStoppedProjectChargeItsPayerOnce(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, id := f.stoppedProject()
	b, c := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	p, err := project.NewRepo(f.db).FindByID(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	f.set("project", id, pgdoc.M{"billingProfileId": ""})
	move := func(to string, then func() error) error {
		return f.driver.MoveOrganization(t.Context(), p.OrganizationID, func(ctx context.Context) error {
			if _, err := f.db.C("organization").SetByID(ctx, p.OrganizationID, pgdoc.M{"billingProfileId": to}, nil); err != nil {
				return err
			}
			return then()
		})
	}
	f.now = oct(10, 10, 40)
	second := make(chan error, 1)
	if err := move(b, func() error {
		go func() { second <- move(c, func() error { return nil }) }()
		return untilOneWaits(f.db, func() bool { return len(second) > 0 })
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	f.hourly(oct(10, 11, 0))
	f.finalCharge(id, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))
	for profile, want := range map[string]string{a: "3", b: "0", c: "0"} {
		f.wantBilled("after both changes", profile, oct(10, 0, 0), want)
	}
}

// With a price per minute the time before the stop is charged to the minute.
func TestStoppedProjectMovedIsBilledToTheMinute(t *testing.T) {
	f := newUnratedFixture(t, nil)
	f.set("pricePlanRule", "flat-hour", pgdoc.M{"timeUnit": pricing.TimeUnitMinute})
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusNew)
	id := f.project(a, project.StatusEnabled, oct(10, 8, 0))
	minute := func(at time.Time) {
		t.Helper()
		f.now = at
		if err := f.driver.Charge(t.Context(), pricing.TimeUnitMinute, at); err != nil {
			t.Fatal(err)
		}
	}
	minute(oct(10, 8, 5))
	f.stop(id, oct(10, 8, 7).Add(20*time.Second))
	f.moveTo(id, b, oct(10, 8, 9).Add(10*time.Second))
	f.wantBilled("the profile left", a, oct(10, 0, 0), "8")
	f.set("billingProfile", b, pgdoc.M{"status": billing.StatusActive})
	f.set("project", id, pgdoc.M{"status": project.StatusEnabled})
	minute(oct(10, 8, 12))
	f.wantBilled("the profile joined, from the minute after the move", b, oct(10, 0, 0), "2")
	f.wantBilled("the profile left, nothing more", a, oct(10, 0, 0), "8")
}

func nov(h, m, s int) time.Time { return time.Date(2026, 11, 1, h, m, s, 0, time.UTC) }

// trafficServer puts a server into the project whose traffic costs 1.00 per MB, and answers what sets the month's total.
func (f *unratedFixture) trafficServer(projectID string, cycle time.Time) (total func(mb string)) {
	f.t.Helper()
	if ok, err := f.db.C("pricePlanRule").Exists(f.t.Context(), pgdoc.M{"_id": "traffic"}); err != nil {
		f.t.Fatal(err)
	} else if !ok {
		mustInsert(f.t, f.db, "pricePlanRule", pricing.PricePlanRule{
			ID: "traffic", PricePlanID: "pp", TimeUnit: pricing.TimeUnitHour, ResourceType: "instance_traffic", ApplyMethod: pricing.ApplyOverwriteTotal,
			Prices: []pricing.PricePlanRulePrice{{AttributeName: "total_traffic_mb", Tiers: []pricing.PriceTier{{Value: dptr("1")}}}},
		})
	}
	created := oct(10, 8, 0)
	srv, err := f.cloud.Insert(f.t.Context(), &cloud.CloudResource{ExternalID: "vm-" + projectID, ServiceID: "svc-x", ProjectID: projectID, Type: cloud.TypeServer,
		Data: map[string]any{"server": map[string]any{"name": "vm", "status": "ACTIVE", "flavor": map[string]any{"ram": 0, "vcpus": 0, "disk": 0}}}, CreatedAt: &created, UpdatedAt: &created})
	if err != nil {
		f.t.Fatal(err)
	}
	usage := metrics.NewRepo(f.db)
	m, err := usage.GetMetric(f.t.Context(), srv, cycle, cycle.AddDate(0, 1, 0))
	if err != nil {
		f.t.Fatal(err)
	}
	// The sampler writes the document it read before a move: the move must stay in it.
	return func(mb string) {
		f.t.Helper()
		m.Details.TotalTrafficMb = decimal.RequireFromString(mb)
		if _, err := usage.Save(f.t.Context(), m); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *unratedFixture) wantTraffic(what string, want map[string]string) {
	f.t.Helper()
	for profile, mb := range want {
		got := decimal.Zero
		for _, b := range billsOf(f.t, f.db, profile) {
			for _, it := range b.Items {
				if it.ResourceType == "instance_traffic" {
					got = got.Add(it.NetAmount)
				}
			}
		}
		if !got.Equal(decimal.RequireFromString(mb)) {
			f.t.Fatalf("%s: traffic of profile %s billed %s, want %s", what, profile, got, mb)
		}
	}
}

// Traffic is billed as the total of the month, which no watermark bounds. Each profile pays for what was used while it paid.
func TestTrafficOfAMovedProjectIsBilledOnce(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project("", project.StatusEnabled, oct(10, 8, 0))
	p, err := project.NewRepo(f.db).FindByID(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	total := f.trafficServer(id, oct(1, 0, 0))
	total("1")
	move := func(to string, at time.Time) {
		t.Helper()
		f.now = at
		if code, body := f.repointOrganization("admin", p.OrganizationID, to); code != http.StatusOK {
			t.Fatalf("re-point the organization: %d %s", code, body)
		}
	}
	f.hourly(oct(10, 10, 0))
	f.stop(id, oct(10, 10, 20))
	move(b, oct(10, 10, 40))
	f.hourly(oct(10, 11, 0))
	f.wantTraffic("stopped, then moved", map[string]string{a: "1", b: "0"})

	f.set("project", id, pgdoc.M{"status": project.StatusEnabled})
	f.hourly(oct(10, 12, 0))
	f.wantTraffic("up again", map[string]string{a: "1", b: "0"})
	total("3")
	f.hourly(oct(10, 13, 0))
	f.wantTraffic("used by the profile joined", map[string]string{a: "1", b: "2"})

	// Back to the first profile while it is up.
	total("7")
	move(a, oct(10, 13, 20))
	total("12")
	f.hourly(oct(10, 14, 0))
	f.wantTraffic("back on the first profile", map[string]string{a: "6", b: "6"})
}

// A project moves after midnight, before the pass that closes the month. The profile joined has an open bill of that month.
func TestTrafficOfTheEndedMonthIsNotBilledToTheProfileJoined(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project(a, project.StatusEnabled, oct(31, 22, 0))
	f.project(b, project.StatusEnabled, oct(31, 22, 0))
	total := f.trafficServer(id, oct(1, 0, 0))
	total("1")
	f.hourly(oct(31, 23, 0))
	total("4")
	f.moveTo(id, b, nov(0, 0, 3))
	f.hourly(nov(0, 0, 0))
	f.wantTraffic("October", map[string]string{a: "4", b: "0"})
	f.wantBilled("the profile joined, October", b, oct(31, 0, 0), "2")
}

// The sweep reads a project, and its organization moves back to A before the final charge. B had it from 09:10 to the stop.
func TestFinalChargeReadsTheProjectAgain(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project("", project.StatusEnabled, oct(10, 8, 0))
	projects := project.NewRepo(f.db)
	p, err := projects.FindByID(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	move := func(to string, at time.Time) {
		t.Helper()
		f.now = at
		if code, body := f.repointOrganization("admin", p.OrganizationID, to); code != http.StatusOK {
			t.Fatalf("re-point the organization: %d %s", code, body)
		}
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	f.hourly(oct(10, 9, 0))
	move(b, oct(10, 9, 0))
	f.hourly(oct(10, 10, 0))
	f.stop(id, oct(10, 10, 20))
	f.hourly(oct(10, 11, 0))
	f.set("project", id, pgdoc.M{"status": project.StatusDeleteInProgress})
	read, err := projects.FindByID(t.Context(), id)
	if err != nil || read == nil {
		t.Fatalf("project: %v %v", read, err)
	}
	move(a, nov(2, 0, 0))
	// While the charge is at work no move may pass: it waits for one that holds the project, and a move then is refused.
	if err := project.WithPayerKept(t.Context(), f.db, id, func(context.Context) error {
		if code, body := f.repointOrganization("admin", p.OrganizationID, b); code != http.StatusConflict {
			t.Errorf("a move during a final charge: %d %s", code, body)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	if err := project.WithBillingMove(t.Context(), f.db, id, func(context.Context) error {
		go func() { done <- f.driver.ChargeStoppedProject(context.Background(), read) }()
		return untilOneWaits(f.db, func() bool { return len(done) > 0 })
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("final charge: %v", err)
	}
	f.wantBilled("A, October", a, oct(10, 0, 0), "1")
	f.wantBilled("B, October", b, oct(10, 0, 0), "2")
}

// An older version moved the project from A to B and back and left no time of it. A's open October bill lists the project,
// which does not say that A had it at the stop.
func TestFinalChargeOfAnUnknownPayerAddsNothing(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project(a, project.StatusEnabled, oct(10, 8, 0))
	f.hourly(oct(10, 9, 0))
	f.moveTo(id, b, oct(10, 9, 0))
	f.hourly(oct(10, 10, 0))
	f.stop(id, oct(10, 10, 20))
	f.hourly(oct(10, 11, 0))
	f.moveTo(id, a, nov(2, 0, 0))
	f.olderMove(id)
	f.finalCharge(id, nov(3, 0, 0))
	f.wantBilled("A, October", a, oct(10, 0, 0), "1")
	f.wantBilled("B, October", b, oct(10, 0, 0), "2")
}

// A project that moves, or is deleted, after midnight and before the pass that closes October is on no later pass of the
// profile it had. Its last hour goes on the October bill of that profile, if that is open, also when the project is new there.
func TestLastUnitOfAMonthIsChargedAtAMoveAfterMidnight(t *testing.T) {
	late := oct(31, 23, 59)
	for _, c := range []struct {
		name     string
		stop     time.Time // zero: still up
		openBill bool
		issued   bool
		want     string // A, October
	}{
		{"stopped before midnight", late.Add(15 * time.Second), true, false, "3"},
		{"stopped after midnight", nov(0, 0, 1), true, false, "3"},
		{"up", time.Time{}, true, false, "3"},
		{"no October bill", late.Add(15 * time.Second), false, false, "0"},
		{"an issued October bill", late.Add(15 * time.Second), true, true, "2"},
	} {
		for _, deleted := range []bool{false, true} {
			if deleted && c.stop.IsZero() {
				continue
			}
			name := c.name + ", moved"
			if deleted {
				name = c.name + ", deleted"
			}
			t.Run(name, func(t *testing.T) {
				f := newUnratedFixture(t, nil)
				a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
				if c.openBill { // another project of A, whose own last hour the closing pass charges
					other := f.project(a, project.StatusEnabled, oct(31, 21, 0))
					f.hourly(oct(31, 22, 0), oct(31, 23, 0))
					f.set("project", other, pgdoc.M{"status": project.StatusDisabled})
				}
				if c.issued {
					bill := billsOf(t, f.db, a)[0]
					f.set("bill", bill.ID, pgdoc.M{"status": string(pricing.BillStatusSent)})
				}
				id := f.project(a, project.StatusEnabled, late.Add(5*time.Second))
				if !c.stop.IsZero() {
					f.stop(id, c.stop)
				}
				if deleted {
					f.now = nov(0, 0, 3)
					p, err := project.NewRepo(f.db).FindByID(t.Context(), id)
					if err != nil || p == nil {
						t.Fatalf("project: %v %v", p, err)
					}
					if err := f.driver.ChargeStoppedProject(t.Context(), p); (err != nil) != c.issued {
						t.Fatalf("final charge: %v", err)
					}
				} else {
					f.moveTo(id, b, nov(0, 0, 3))
				}
				f.wantBilled("A, October", a, late, c.want)
				if c.issued {
					return
				}
				f.hourly(nov(0, 0, 0))
				f.wantBilled("A, October, after the closing pass", a, late, c.want)
				f.wantBilled("B, October", b, late, "0")
				november := "1"
				if c.stop.Before(nov(0, 0, 0)) && !c.stop.IsZero() {
					november = "0"
				}
				f.wantBilled("A, November", a, nov(0, 0, 0), november)
			})
		}
	}
}

// A project moves five minutes into November, after the first sample of November, and has no October traffic. A's open October
// bill was charged the traffic of November too.
func TestTrafficOfTheNewMonthIsNotBilledToTheEndedOne(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project("", project.StatusEnabled, oct(31, 22, 0))
	p, err := project.NewRepo(f.db).FindByID(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	f.hourly(oct(31, 23, 0))
	total := f.trafficServer(id, nov(0, 0, 0))
	total("5")
	f.now = nov(0, 5, 0)
	if code, body := f.repointOrganization("admin", p.OrganizationID, b); code != http.StatusOK {
		t.Fatalf("re-point the organization: %d %s", code, body)
	}
	f.hourly(nov(0, 0, 0))
	f.wantTraffic("at the move", map[string]string{a: "5", b: "0"})
	total("7")
	f.hourly(nov(1, 0, 0))
	f.wantTraffic("an hour later", map[string]string{a: "5", b: "2"})
}

// A sample arrives while a move charges the profile left. Whatever that charge did not hold is the profile joined's: nothing is
// billed twice and nothing is lost, also when it is the first sample of the month.
func TestTrafficSampledDuringAMoveIsBilledOnce(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run(map[bool]string{false: "a later sample", true: "the first sample"}[first], func(t *testing.T) {
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
			id := f.project(a, project.StatusEnabled, oct(10, 8, 0))
			total, left := f.trafficServer(id, oct(1, 0, 0)), "2"
			total("2")
			if first {
				left = "0"
				if _, err := f.db.Pool.Exec(t.Context(), `DELETE FROM "usageMetrics"`); err != nil {
					t.Fatal(err)
				}
			}
			f.hourly(oct(10, 10, 0))
			f.wantTraffic("before the move", map[string]string{a: left, b: "0"})

			// The move has read A's traffic and waits to write A's bill.
			hold, err := f.db.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback(context.Background()) }()
			if _, err := hold.Exec(t.Context(), `SELECT 1 FROM bill WHERE doc->>'billingProfileId' = $1 FOR UPDATE`, a); err != nil {
				t.Fatal(err)
			}
			f.now = oct(10, 10, 20)
			moved, sampled := make(chan error, 1), make(chan error, 1)
			go func() {
				moved <- f.driver.MoveProject(context.Background(), id, func(ctx context.Context) error {
					_, err := f.db.C("project").SetByID(ctx, id, pgdoc.M{"billingProfileId": b}, nil)
					return err
				})
			}()
			if err := untilOneWaits(f.db, func() bool { return len(moved) > 0 }); err != nil {
				t.Fatal(err)
			}
			var server cloud.CloudResource
			if ok, err := f.db.C("cloudResource").FindOne(t.Context(), pgdoc.M{"externalId": "vm-" + id}, &server); err != nil || !ok {
				t.Fatalf("server: %v %v", ok, err)
			}
			sample := func(mb string) error {
				usage := metrics.NewRepo(f.db)
				m, err := usage.GetMetric(context.Background(), &server, oct(1, 0, 0), nov(0, 0, 0))
				if err == nil {
					m.Details.TotalTrafficMb = decimal.RequireFromString(mb)
					_, err = usage.Save(context.Background(), m)
				}
				return err
			}
			go func() { sampled <- sample("5") }()
			for waiting := 0; waiting < 2 && len(sampled) == 0; time.Sleep(5 * time.Millisecond) {
				if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			if err := hold.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, done := range []chan error{moved, sampled} {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if err := sample("7"); err != nil {
				t.Fatal(err)
			}
			f.hourly(oct(10, 11, 0))
			f.wantTraffic("after the move", map[string]string{a: left, b: map[bool]string{false: "5", true: "7"}[first]})
		})
	}
}

// The pass that closes October for B is late: before it ran, a portal of an older version moved a stopped project to B and left
// no time of it. A paid the hours of October.
func TestLateClosingPassDoesNotBillAStopOfAnotherPayer(t *testing.T) {
	for _, c := range []struct {
		name      string
		olderStop bool
	}{{"the payer at the stop is known", false}, {"stopped by an older version", true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
			id := f.project(a, project.StatusEnabled, oct(31, 21, 0))
			f.project(b, project.StatusEnabled, oct(31, 22, 0))
			f.hourly(oct(31, 22, 0), oct(31, 23, 0))
			f.stop(id, oct(31, 23, 20))
			f.now = nov(0, 0, 0)
			if err := f.driver.ChargeProfileByID(t.Context(), a, pricing.TimeUnitHour, f.now); err != nil {
				t.Fatal(err)
			}
			f.set("project", id, pgdoc.M{"billingProfileId": b})
			if c.olderStop {
				f.olderMove(id)
			}
			f.now = nov(0, 0, 5)
			for _, at := range []time.Time{oct(31, 23, 0), nov(0, 0, 0)} {
				if err := f.driver.ChargeProfileByID(t.Context(), b, pricing.TimeUnitHour, at); err != nil {
					t.Fatal(err)
				}
			}
			f.finalCharge(id, nov(0, 20, 0))
			f.wantBilled("A, October", a, oct(31, 0, 0), "3")
			f.wantBilled("B, October, its own project", b, oct(31, 0, 0), "2")
		})
	}
}

// This version recorded the stop under A, and a portal of an older one then moved the project to B without a word.
func TestStopKeepsItsPayerWhenAnOlderVersionMovesTheProject(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, id := f.stoppedProject()
	b := f.profile(billing.StatusActive)
	f.project(b, project.StatusEnabled, oct(31, 22, 0))
	f.hourly(oct(10, 11, 0), oct(31, 23, 0), nov(0, 0, 0))
	f.set("project", id, pgdoc.M{"billingProfileId": b})
	f.finalCharge(id, nov(2, 0, 0))
	c := f.profile(billing.StatusActive)
	f.moveTo(id, c, nov(3, 0, 0))
	for profile, want := range map[string]string{a: "3", b: "2", c: "0"} {
		f.wantBilled("October", profile, oct(10, 0, 0), want)
	}
}

// Traffic that A was billed for is not billed to B, whichever version moved the project or wrote the totals.
func TestTrafficMovedByAnOlderVersionIsBilledOnce(t *testing.T) {
	type site struct {
		*unratedFixture
		a, b, id string
		total    func(string)
	}
	for name, move := range map[string]func(t *testing.T, f site){
		"moved while disabled, before the upgrade": func(t *testing.T, f site) {
			f.stop(f.id, oct(10, 10, 20))
			f.set("project", f.id, pgdoc.M{"billingProfileId": f.b})
			f.olderMove(f.id)
			for _, sql := range []string{`DROP TRIGGER usage_metrics_payer ON "usageMetrics"`, `UPDATE "usageMetrics" SET doc = doc - 'payerId' - 'payers'`} {
				if _, err := f.db.Pool.Exec(t.Context(), sql); err != nil {
					t.Fatal(err)
				}
			}
			if err := metrics.NewRepo(f.db).EnsurePayers(t.Context()); err != nil { // the upgrade
				t.Fatal(err)
			}
		},
		"moved while disabled, during the upgrade": func(t *testing.T, f site) {
			f.stop(f.id, oct(10, 10, 20))
			f.set("project", f.id, pgdoc.M{"billingProfileId": f.b})
			f.olderMove(f.id)
		},
		"moved while up, during the upgrade": func(t *testing.T, f site) {
			f.set("project", f.id, pgdoc.M{"billingProfileId": f.b})
		},
		"an older version writes the totals after the move": func(t *testing.T, f site) {
			f.moveTo(f.id, f.b, oct(10, 10, 20))
			f.total("5") // the document as read before the move, whole
			if _, err := f.db.Pool.Exec(t.Context(), `UPDATE "usageMetrics" SET doc = doc - 'payerId' - 'payers'`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
			id := f.project(a, project.StatusEnabled, oct(10, 8, 0))
			total := f.trafficServer(id, oct(1, 0, 0))
			total("5")
			f.hourly(oct(10, 10, 0))
			move(t, site{f, a, b, id, total})
			f.hourly(oct(10, 11, 0))
			f.wantTraffic("no new traffic", map[string]string{a: "5", b: "0"})
			f.set("project", id, pgdoc.M{"status": project.StatusEnabled})
			total("7")
			f.hourly(oct(10, 12, 0))
			f.wantTraffic("used by the profile joined", map[string]string{a: "5", b: "2"})
		})
	}
}

// A pass that was due before a move runs after it. The traffic of the month is a total that no hour bounds, so the profile
// joined must get nothing from a pass of that time.
func TestPassFromBeforeAMoveChargesTheProfileJoinedNothing(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project(a, project.StatusEnabled, oct(10, 8, 0))
	total := f.trafficServer(id, oct(1, 0, 0))
	total("1")
	f.hourly(oct(10, 9, 0))
	f.moveTo(id, b, oct(10, 10, 20))
	total("3")
	f.hourly(oct(10, 10, 0))
	f.wantTraffic("the late pass", map[string]string{a: "1", b: "0"})
	f.hourly(oct(10, 11, 0))
	f.wantTraffic("the next pass", map[string]string{a: "1", b: "2"})
}

// A move takes the locks of both profiles in one order whoever pays before it: a move there and a move back at the same time
// then wait for each other and never both hold one. While the first lock is taken, the move holds nothing else.
func TestMoveTakesTheLocksOfItsProfilesInOrder(t *testing.T) {
	f := newUnratedFixture(t, nil)
	first, second := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	if first > second {
		first, second = second, first
	}
	id := f.project(second, project.StatusEnabled, oct(10, 8, 0))
	f.hourly(oct(10, 9, 0))
	f.now = oct(10, 9, 20)
	moved := make(chan error, 1)
	if err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		if err := f.db.LockXact(ctx, pricing.ProfileLockKey(first)); err != nil {
			return err
		}
		go func() {
			moved <- f.driver.MoveProject(context.Background(), id, func(ctx context.Context) error {
				_, err := f.db.C("project").SetByID(ctx, id, pgdoc.M{"billingProfileId": first}, nil)
				return err
			})
		}()
		if err := untilOneWaits(f.db, func() bool { return len(moved) > 0 }); err != nil {
			return err
		}
		if free, err := f.db.TryLockXact(ctx, pricing.ProfileLockKey(second)); err != nil || !free {
			t.Errorf("the move waits for one profile and holds the other: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
	f.wantBilled("the profile left", second, oct(10, 0, 0), "2")
	f.wantBilled("the profile joined", first, oct(10, 0, 0), "0")
}
