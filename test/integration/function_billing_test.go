//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/deploy/seed"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// fnCharge is one billing profile whose project uses a sandbox provider, charged by the charge job on PostgreSQL with
// the real function and sandbox providers and the seed's own per-minute rules (function: vcpus 0.00142, ram_gb
// 0.00018; the sandbox CPU + RAM rule at the same rates). Its FUNCTION rows are written as the platform writes them
// (internal/platform/project, functionRowData and writeInstances).
type fnCharge struct {
	t         *testing.T
	ctx       context.Context
	db        *pgdoc.DB
	rows      *cloud.Repo
	driver    *billingjob.Service
	profileID string
	projectID string
	// okAt is the provider's meter heartbeat for a pass at now (the function sync's last good list).
	okAt func(now time.Time) time.Time
}

const fnService = "svc-sbx"

func newFnCharge(t *testing.T, withRules bool) *fnCharge {
	ctx := context.Background()
	db := freshPG(t)
	f := &fnCharge{t: t, ctx: ctx, db: db, rows: cloud.NewRepo(db), okAt: func(now time.Time) time.Time { return now.Add(-time.Minute) }}
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true})
	f.profileID = mustInsertID(t, db, "billingProfile", pgdoc.M{
		"status": billing.StatusActive, "currency": "USD", "pricePlanConfig": pgdoc.M{"includePublicPricePlans": true},
	})
	orgID := mustInsertID(t, db, "organization", pgdoc.M{"name": "acme", "billingProfileId": f.profileID})
	f.projectID = mustInsertID(t, db, "project", pgdoc.M{
		"name": "p1", "status": project.StatusEnabled, "organizationId": orgID,
		"memberships": []any{}, "services": []any{pgdoc.M{"serviceId": fnService}},
	})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": fnService, "type": externalservice.TypeCloud, "name": "sbx",
		"config": pgdoc.M{"provider": "sandbox", "sandbox": pgdoc.M{"functions": pgdoc.M{"enabled": true, "maxMinInstances": 1}}}})
	mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "pp", Enabled: true, AccessMode: pricing.AccessPublic})
	if withRules {
		f.seedRules("function", "sandbox")
	}
	f.driver = billingjob.New(billingjob.Deps{
		DB: db, Billing: billing.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")),
		Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Pricing: pricing.NewRepo(db),
		Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: f.rows,
		Registry: map[string]billingresource.Provider{ // as cmd/api/main.go
			cloud.TypeFunction: billingresource.NewFunctionProvider(),
			cloud.TypeSandbox:  billingresource.NewSandboxProvider(),
		},
	})
	return f
}

// seedRules puts the seed file's per-minute CPU + RAM rule of each type into the public plan, as it is written there.
func (f *fnCharge) seedRules(types ...string) {
	f.t.Helper()
	var file struct {
		Rules []pricing.PricePlanRule `json:"rules"`
	}
	if err := json.Unmarshal(seed.PricePlan, &file); err != nil {
		f.t.Fatal(err)
	}
	for _, typ := range types {
		n := 0
		for _, r := range file.Rules {
			if r.ResourceType != typ || r.TimeUnit != pricing.TimeUnitMinute || r.Prices[0].AttributeName != "vcpus" {
				continue
			}
			r.ID, r.PricePlanID = "seed-"+typ, "pp"
			mustInsert(f.t, f.db, "pricePlanRule", r)
			n++
		}
		if n != 1 {
			f.t.Fatalf("%d %s CPU + RAM rules in the seed, want 1", n, typ)
		}
	}
}

// charge runs one pass of the charge job, the provider's heartbeat stamped as okAt says.
func (f *fnCharge) charge(unit string, now time.Time) {
	f.t.Helper()
	if err := f.rows.SetMeterFields(f.ctx, fnService, pgdoc.M{"lastOkAt": f.okAt(now)}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.driver.Charge(f.ctx, unit, now); err != nil {
		f.t.Fatalf("%s pass at %s: %v", unit, now.Format(time.RFC3339), err)
	}
}

// minutes runs a minute pass at every whole minute in (from, to].
func (f *fnCharge) minutes(from, to time.Time) {
	f.t.Helper()
	for ts := from.Truncate(time.Minute).Add(time.Minute); !ts.After(to); ts = ts.Add(time.Minute) {
		f.charge(pricing.TimeUnitMinute, ts)
	}
}

// bill is the profile's bill of the cycle starting at cycle (nil when there is none).
func (f *fnCharge) bill(cycle time.Time) *pricing.Bill {
	f.t.Helper()
	var bills []pricing.Bill
	if err := f.db.C("bill").Find(f.ctx, pgdoc.M{"billingProfileId": f.profileID}, &bills); err != nil {
		f.t.Fatal(err)
	}
	for i := range bills {
		if c := bills[i].BillingCycle; c != nil && c.StartDate != nil && c.StartDate.Equal(cycle) {
			return &bills[i]
		}
	}
	return nil
}

// items are the function items of the cycle's bill, by resource id.
func (f *fnCharge) items(cycle time.Time) map[string]*pricing.BillItem {
	out := map[string]*pricing.BillItem{}
	if b := f.bill(cycle); b != nil {
		for i := range b.Items {
			if b.Items[i].ResourceType == "function" {
				out[b.Items[i].ResourceID] = &b.Items[i]
			}
		}
	}
	return out
}

// want checks the row's one function item on the cycle's bill: its minutes and its net, exact.
func (f *fnCharge) want(when string, cycle time.Time, r *fnRow, minutes int64, net string) {
	f.t.Helper()
	it := f.items(cycle)[r.id]
	if it == nil {
		f.t.Fatalf("%s: no function item for %s", when, r.data["name"])
	}
	if *it.TimeUnits.Minute != minutes || !it.NetAmount.Equal(decimalOf(f.t, net)) {
		f.t.Fatalf("%s: %d minutes, net %s; want %d, %s", when, *it.TimeUnits.Minute, it.NetAmount, minutes, net)
	}
}

// fnRow is a FUNCTION row of the provider, changed the way the platform changes it.
type fnRow struct {
	f       *fnCharge
	id      string
	ext     string
	created time.Time
	data    map[string]any
}

func (f *fnCharge) function(name string, created time.Time, cpuMillis, memoryMi int) *fnRow {
	r := &fnRow{f: f, ext: "fn-" + name, created: created, data: map[string]any{
		"name": name, "cpuMillis": cpuMillis, "memoryMi": memoryMi, "instances": 0, "billedInstances": 1, "status": "IDLE"}}
	r.save()
	return r
}

func (r *fnRow) save() {
	r.f.t.Helper()
	res, err := r.f.rows.Insert(r.f.ctx, &cloud.CloudResource{ExternalID: r.ext, ServiceID: fnService, ProjectID: r.f.projectID,
		Type: cloud.TypeFunction, Region: "r1", Data: maps.Clone(r.data), CreatedAt: &r.created, UpdatedAt: &r.created})
	if err != nil {
		r.f.t.Fatal(err)
	}
	r.id = res.ID
}

func rfc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// start starts n instances at `at`; ready stamps readyAt then (the rollout poller saw one serve).
func (r *fnRow) start(at time.Time, n int, ready bool) {
	d := r.data
	d["instances"], d["billedInstances"], d["status"], d["runningSince"] = n, n, "RUNNING", rfc(at)
	delete(d, "stoppedAt")
	delete(d, "readyAt")
	if ready {
		d["readyAt"] = rfc(at)
	}
	r.save()
}

func (r *fnRow) ready(at time.Time) { r.data["readyAt"] = rfc(at); r.save() }

func (r *fnRow) scale(n int) { r.data["instances"], r.data["billedInstances"] = n, n; r.save() }

func (r *fnRow) kept(now time.Time) []any {
	var out []any
	ended, _ := r.data["endedIntervals"].([]any)
	for _, e := range ended {
		if to, _ := time.Parse(time.RFC3339, e.(map[string]any)["to"].(string)); now.Sub(to) <= 10*time.Minute {
			out = append(out, e)
		}
	}
	return out
}

// stop ends the running interval at `at` (the reaper, a suspend, an off): it joins the ended intervals.
func (r *fnRow) stop(at time.Time, status string) {
	d := r.data
	iv := map[string]any{"from": d["runningSince"], "to": rfc(at), "instances": d["billedInstances"], "cpuMillis": d["cpuMillis"], "memoryMi": d["memoryMi"]}
	d["endedIntervals"] = append(r.kept(at), iv)
	d["instances"], d["status"], d["stoppedAt"] = 0, status, rfc(at)
	r.save()
}

// voidStop ends a start that never served: no interval, no bound of it on the row.
func (r *fnRow) voidStop(at time.Time) {
	d := r.data
	d["endedIntervals"] = r.kept(at)
	d["instances"], d["status"] = 0, "IDLE"
	for _, k := range []string{"runningSince", "stoppedAt", "readyAt"} {
		delete(d, k)
	}
	r.save()
}

// delete is the function's delete: the row is marked DELETED, stoppedAt set if it was running, and archived at once.
func (r *fnRow) delete(at time.Time) {
	r.f.t.Helper()
	if r.data["instances"].(int) > 0 {
		r.data["stoppedAt"] = rfc(at)
	}
	r.data["instances"], r.data["status"] = 0, "DELETED"
	r.save()
	row, err := r.f.rows.FindByServiceIDAndExternalID(r.f.ctx, fnService, r.ext)
	if err != nil || row == nil {
		r.f.t.Fatalf("row of %s: %v", r.ext, err)
	}
	if err := r.f.rows.DeleteAndArchive(r.f.ctx, row, at); err != nil {
		r.f.t.Fatal(err)
	}
}

// TestFunctionBilling charges FUNCTION rows through the charge job, the running-intervals engine and the stored bill,
// at the seed's decided price, case by case as the function meter's plan lists them. An instance of 1 vCPU and
// 1024 MiB is 0.00142 + 0.00018 = 0.0016 a minute.
func TestFunctionBilling(t *testing.T) {
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	oct := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	at := func(h, m, s int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}
	minute, hour, month := pricing.TimeUnitMinute, pricing.TimeUnitHour, pricing.TimeUnitMonth

	t.Run("3 minutes, idle, 2 minutes: one item of 5 minutes, to the cent", func(t *testing.T) {
		f := newFnCharge(t, true)
		// Two instances of 2 vCPU and 4096 MiB: 2 × (2 × 0.00142 + 4 × 0.00018) = 0.00712 a minute.
		fn := f.function("api", at(9, 59, 0), 2000, 4096)
		fn.start(at(10, 0, 20), 2, true)
		f.minutes(at(10, 0, 0), at(10, 3, 0))
		fn.stop(at(10, 3, 10), "IDLE") // 2m50s: 3 minutes
		f.minutes(at(10, 3, 0), at(10, 10, 0))
		fn.start(at(10, 30, 40), 2, true)
		f.minutes(at(10, 30, 0), at(10, 32, 0))
		fn.stop(at(10, 32, 30), "IDLE") // 1m50s: 2 minutes
		f.minutes(at(10, 32, 0), at(10, 40, 0))
		f.charge(hour, at(11, 0, 4))
		f.want("3 + 2", nov, fn, 5, "0.0356")
		if items := f.items(nov); len(items) != 1 || items[fn.id].NetAmount.Round(2).StringFixed(2) != "0.04" {
			t.Fatalf("items %v: want one, invoiced 0.04", items)
		}
	})

	t.Run("suspended for a cycle: no item", func(t *testing.T) {
		f := newFnCharge(t, true)
		d := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
		fn := f.function("api", d.Add(9*time.Hour), 1000, 1024)
		fn.start(d.Add(10*time.Hour), 1, true)
		f.charge(minute, d.Add(10*time.Hour+30*time.Minute))
		fn.stop(d.Add(10*time.Hour+59*time.Minute+30*time.Second), "SUSPENDED") // 59m30s: 60 minutes
		f.charge(minute, d.Add(11*time.Hour+5*time.Minute))
		f.want("October", oct, fn, 60, "0.096")
		f.charge(month, at(0, 0, 9))
		f.charge(hour, at(10, 0, 4))
		f.minutes(at(10, 0, 0), at(10, 5, 0))
		if f.bill(nov) == nil {
			t.Fatal("no November bill")
		}
		if items := f.items(nov); len(items) != 0 {
			t.Fatalf("November: %d function items, want none for a function that did not run", len(items))
		}
	})

	t.Run("1 to 3 instances inside a minute: each pass's count", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 5, 0)) // 5 × 1
		fn.scale(3)                           // 10:05:30
		f.charge(minute, at(10, 6, 0))        // the minute at three
		fn.scale(1)                           // 10:06:10, then 3 at 10:06:30, then 1 at 10:06:50
		fn.scale(3)
		fn.scale(1)
		f.charge(minute, at(10, 7, 0)) // the minute at one
		fn.stop(at(10, 7, 20), "IDLE") // 7m00s: billed to 10:07
		f.minutes(at(10, 7, 0), at(10, 9, 0))
		f.want("5 × 1 + 3 + 1 instance-minutes", nov, fn, 7, "0.0144")
	})

	t.Run("a minute two intervals share is charged once", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 5, 0))
		fn.stop(at(10, 5, 40), "IDLE")   // 5m20s: 10:00 to 10:06
		fn.start(at(10, 5, 50), 2, true) // in the minute the first ended in: 10:05 to 10:07
		f.minutes(at(10, 5, 0), at(10, 7, 0))
		fn.stop(at(10, 7, 30), "IDLE") // 1m40s: billed to 10:07
		f.minutes(at(10, 7, 0), at(10, 9, 0))
		// 6 minutes at one, then 10:06 at two: 8 instance-minutes, not 6 + 2 × 2.
		f.want("shared minute", nov, fn, 7, "0.0128")
	})

	t.Run("an interval between two passes is charged as an earlier interval", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(10, 0, 0), 1000, 1024)
		fn.start(at(10, 10, 5), 2, true)
		fn.stop(at(10, 10, 35), "IDLE") // 30 s at two: 10:10 to 10:11
		// The 10:11 pass is missed; the function is running again when the 10:12 pass comes.
		fn.start(at(10, 11, 40), 1, true)
		f.charge(minute, at(10, 12, 0))
		fn.stop(at(10, 12, 30), "IDLE") // 50 s at one: 10:11 to 10:12
		f.minutes(at(10, 12, 0), at(10, 14, 0))
		f.want("1 × 2 + 1 × 1", nov, fn, 2, "0.0048")
	})

	t.Run("delete: the last interval from the archived row, fed every pass, charged once", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 2, true)
		f.minutes(at(10, 0, 0), at(10, 5, 0))
		fn.delete(at(10, 5, 40))
		f.charge(minute, at(10, 6, 0))
		f.want("archived", nov, fn, 6, "0.0192")
		for _, again := range []time.Time{at(10, 7, 0), at(10, 3, 0), at(10, 30, 0), at(10, 31, 0)} {
			f.charge(minute, again)
		}
		f.charge(hour, at(11, 0, 4))
		f.want("fed again", nov, fn, 6, "0.0192")
		if live, _ := f.rows.FindByServiceIDAndExternalID(f.ctx, fnService, fn.ext); live != nil {
			t.Fatal("the deleted function's row is still live")
		}
	})

	t.Run("project delete: nothing after the project left ENABLED", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 5, 0))
		if _, err := f.db.C("project").SetByID(f.ctx, f.projectID, pgdoc.M{"status": project.StatusScheduledForDeletion}, nil); err != nil {
			t.Fatal(err)
		}
		f.charge(minute, at(10, 6, 0))
		fn.delete(at(10, 6, 30)) // the teardown archives the row
		f.minutes(at(10, 6, 0), at(10, 10, 0))
		f.charge(hour, at(11, 0, 4))
		f.want("after deletion was scheduled", nov, fn, 5, "0.008")
	})

	t.Run("an interval across 00:00 on the 1st", func(t *testing.T) {
		f := newFnCharge(t, true)
		eve := time.Date(2026, 10, 31, 23, 0, 0, 0, time.UTC)
		fn := f.function("api", eve.Add(50*time.Minute), 1000, 1024)
		fn.start(eve.Add(57*time.Minute+30*time.Second), 1, true)
		f.minutes(eve.Add(57*time.Minute), nov.Add(2*time.Minute)) // 23:58 … 00:00 (closes October), 00:01, 00:02
		fn.stop(nov.Add(2*time.Minute+10*time.Second), "IDLE")     // 4m40s: 23:57 to 00:02
		f.minutes(nov.Add(2*time.Minute), nov.Add(4*time.Minute))
		f.want("October", oct, fn, 3, "0.0048")
		f.want("November", nov, fn, 2, "0.0032")
	})

	t.Run("a billing profile suspended for an hour, minInstances 1", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 5, 0))
		setStatus := func(s string) {
			if _, err := f.db.C("billingProfile").SetByID(f.ctx, f.profileID, pgdoc.M{"status": s}, nil); err != nil {
				t.Fatal(err)
			}
		}
		setStatus(billing.StatusSuspended) // 10:05:10; the reaper stops what cannot be billed, floor or not
		fn.stop(at(10, 5, 20), "IDLE")     // 5m00s: billed to 10:05
		f.minutes(at(10, 5, 0), at(11, 5, 0))
		setStatus(billing.StatusActive)   // 11:05:30
		fn.start(at(11, 5, 45), 1, false) // the reaper raises it to its floor
		fn.ready(at(11, 5, 50))
		f.minutes(at(11, 5, 0), at(11, 8, 0))
		f.want("5 before, 3 after, not the hour", nov, fn, 8, "0.0128")
	})

	t.Run("stoppedAt earlier than runningSince: one minute", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.data["runningSince"], fn.data["readyAt"], fn.data["stoppedAt"] = rfc(at(10, 0, 20)), rfc(at(10, 0, 22)), rfc(at(10, 0, 5))
		fn.save()
		f.minutes(at(10, 0, 0), at(10, 3, 0))
		f.want("one minute", nov, fn, 1, "0.0016")
	})

	t.Run("a rule added mid-month bills back to the cycle start or the function's start", func(t *testing.T) {
		f := newFnCharge(t, false)
		old := f.function("old", time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC), 250, 256)
		old.start(time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC), 1, true)
		f.charge(minute, nov.Add(time.Minute))
		young := f.function("young", time.Date(2026, 11, 5, 9, 59, 0, 0, time.UTC), 250, 256)
		young.start(time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC), 1, true)
		f.charge(minute, time.Date(2026, 11, 5, 10, 1, 0, 0, time.UTC))
		f.charge(minute, at(11, 59, 0))
		f.seedRules("function")
		f.charge(minute, at(12, 0, 0))
		// 250m and 256 MiB: 0.0004 a minute. From 1 November 00:00, and from 5 November 10:00, to 10 November 12:00.
		f.want("running since October", nov, old, 13680, "5.472")
		f.want("running since 5 November", nov, young, 7320, "2.928")
	})

	t.Run("a void start bills nothing", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 3, 0))
		fn.stop(at(10, 3, 10), "IDLE") // 3 minutes
		f.minutes(at(10, 3, 0), at(10, 4, 0))
		fn.start(at(10, 30, 15), 3, false)
		f.minutes(at(10, 30, 0), at(10, 32, 0))
		fn.voidStop(at(10, 32, 20)) // never seen serving
		f.minutes(at(10, 32, 0), at(10, 34, 0))
		f.want("the served interval only", nov, fn, 3, "0.0048")
	})

	t.Run("a start not yet ready holds, then bills from runningSince", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 3, 0))
		fn.stop(at(10, 3, 10), "IDLE")
		f.minutes(at(10, 3, 0), at(10, 4, 0))
		fn.start(at(10, 30, 15), 3, false)
		f.minutes(at(10, 30, 0), at(10, 32, 0))
		f.want("held", nov, fn, 3, "0.0048")
		fn.ready(at(10, 32, 40))
		f.charge(minute, at(10, 33, 0))
		// 3 minutes at three from 10:30, not 30 from the end of the interval before.
		f.want("billed back", nov, fn, 6, "0.0192")
	})

	t.Run("a stale heartbeat is written off, for functions only", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		created := at(10, 0, 0)
		sbx, err := f.rows.Insert(f.ctx, &cloud.CloudResource{ExternalID: "sbx-1", ServiceID: fnService, ProjectID: f.projectID, Type: cloud.TypeSandbox,
			Data: map[string]any{"name": "sbx-1", "status": "RUNNING", "runningSince": rfc(at(10, 0, 7)), "cpu": 1, "memoryGiB": 1}, CreatedAt: &created, UpdatedAt: &created})
		if err != nil {
			t.Fatal(err)
		}
		// The function sync lists the cluster last at 10:05, and again from 10:46.
		f.okAt = func(now time.Time) time.Time {
			if now.After(at(10, 5, 0)) && now.Before(at(10, 46, 0)) {
				return at(10, 5, 0)
			}
			return now.Add(-time.Minute)
		}
		f.minutes(at(10, 0, 0), at(10, 46, 0))
		// Billed at the last known count to 10:35, 30 minutes after the last list; 10:35 to 10:45 written off; then the
		// minute to 10:46.
		f.want("written off", nov, fn, 36, "0.0576")
		var sbxItem *pricing.BillItem
		for i, it := range f.bill(nov).Items {
			if it.ResourceID == sbx.ID {
				sbxItem = &f.bill(nov).Items[i]
			}
		}
		if sbxItem == nil || *sbxItem.TimeUnits.Minute != 46 || !sbxItem.NetAmount.Equal(decimalOf(t, "0.0736")) {
			t.Fatalf("the sandbox of the same provider: %+v, want 46 minutes, 0.0736 (its rows do not rest on the function sync)", sbxItem)
		}
	})

	t.Run("no function resource in an external charge request", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		fn.stop(at(10, 1, 0), "IDLE")
		fn.start(at(10, 2, 0), 2, true) // the row now has an earlier interval and its own
		brs, err := billingresource.GetBillingResources(f.ctx, f.rows, map[string]billingresource.Provider{cloud.TypeFunction: billingresource.NewFunctionProvider()},
			f.projectID, fnService, billingapi.BillingContext{CycleStart: nov})
		if err != nil || len(brs) != 2 {
			t.Fatalf("the provider gives %d resources (%v), want 2", len(brs), err)
		}
		req, err := f.driver.ResolveByProfileID(f.ctx, f.profileID, minute, at(10, 3, 4))
		if err != nil {
			t.Fatal(err)
		}
		for _, svc := range req.Services {
			for _, r := range svc.Resources {
				if r.ResourceType == "function" {
					t.Fatalf("posted to the external billing service: %+v", r)
				}
			}
		}
	})

	t.Run("a function item below 0.005 stays its own line", func(t *testing.T) {
		f := newFnCharge(t, true)
		d := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
		hm := func(h, m, s int) time.Time {
			return d.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
		}
		// 250m and 256 MiB: 0.0004 a minute. 3 minutes, 12 minutes (0.0048, invoiced 0.00) and 13 (0.0052, 0.01).
		short, twelve, thirteen := f.function("short", hm(9, 0, 0), 250, 256), f.function("twelve", hm(9, 0, 0), 250, 256), f.function("thirteen", hm(9, 0, 0), 250, 256)
		events := []struct {
			at time.Time
			do func(at time.Time)
		}{
			{hm(10, 0, 20), func(at time.Time) { short.start(at, 1, true) }},
			{hm(10, 3, 10), func(at time.Time) { short.stop(at, "IDLE") }}, // 2m50s: 3 minutes
			{hm(11, 0, 20), func(at time.Time) { twelve.start(at, 1, true) }},
			{hm(11, 12, 0), func(at time.Time) { twelve.stop(at, "IDLE") }}, // 11m40s: 12 minutes
			{hm(12, 0, 20), func(at time.Time) { thirteen.start(at, 1, true) }},
			{hm(12, 13, 0), func(at time.Time) { thirteen.stop(at, "IDLE") }}, // 12m40s: 13 minutes
		}
		// Two sandboxes of 1 vCPU and 1 GiB that ran 2 minutes each (0.0032): summed into one line at the send.
		for i, h := range []int{10, 11} {
			created := hm(h, 0, 0)
			if _, err := f.rows.Insert(f.ctx, &cloud.CloudResource{ExternalID: "sbx-" + string(rune('a'+i)), ServiceID: fnService, ProjectID: f.projectID, Type: cloud.TypeSandbox,
				Data:      map[string]any{"name": "sbx", "status": "DELETED", "runningSince": rfc(hm(h, 0, 7)), "endedAt": rfc(hm(h, 1, 50)), "cpu": 1, "memoryGiB": 1},
				CreatedAt: &created, UpdatedAt: &created}); err != nil {
				t.Fatal(err)
			}
		}
		for ts := hm(10, 1, 0); !ts.After(hm(12, 20, 0)); ts = ts.Add(time.Minute) {
			for len(events) > 0 && !events[0].at.After(ts) {
				events[0].do(events[0].at)
				events = events[1:]
			}
			f.charge(minute, ts)
		}
		f.want("short", oct, short, 3, "0.0012")
		f.want("twelve", oct, twelve, 12, "0.0048")
		f.want("thirteen", oct, thirteen, 13, "0.0052")

		send := billing.NewBillSendService(billing.NewRepo(f.db), pricing.NewRepo(f.db))
		send.SetNotifier(&billMailCapture{})
		profile := &billing.BillingProfile{ID: f.profileID, Currency: "USD", Email: "ann@acme.example", Status: billing.StatusActive}
		if ok, err := send.SendBillForProfile(f.ctx, profile, nov.Add(30*time.Second)); err != nil || !ok {
			t.Fatalf("send: ok=%v err=%v", ok, err)
		}
		b := f.bill(oct)
		nets := map[string]string{}
		lines := 0
		for _, it := range b.Items {
			switch {
			case it.ResourceType == "function":
				nets[it.Name] = it.NetAmount.StringFixed(2)
			case it.Name == "Sandbox runs below 0.005 each (2)":
				lines++
				if !it.NetAmount.Equal(decimalOf(t, "0.01")) {
					t.Errorf("sandbox line %s, want 0.01", it.NetAmount)
				}
			}
		}
		if want := map[string]string{"short": "0.00", "twelve": "0.00", "thirteen": "0.01"}; !maps.Equal(nets, want) || lines != 1 {
			t.Fatalf("sent: function items %v (want %v, each its own line), %d sandbox lines (want 1 of two runs)", nets, want, lines)
		}
	})

	t.Run("forecast: a function without a floor stops at its idle end", func(t *testing.T) {
		f := newFnCharge(t, true)
		idle, floor := f.function("idle", at(9, 59, 0), 1000, 1024), f.function("floor", at(9, 59, 0), 1000, 1024)
		floor.start(at(10, 0, 20), 1, true)
		f.minutes(at(10, 0, 0), at(10, 3, 0))
		floor.stop(at(10, 3, 10), "IDLE") // billed to 10:03
		idle.start(at(10, 18, 20), 1, true)
		f.minutes(at(10, 3, 0), at(10, 20, 0))
		idle.stop(at(10, 20, 40), "IDLE") // 2m20s: billed to 10:21, the minute 10:20 not charged yet
		idle.start(at(10, 20, 50), 1, true)
		floor.start(at(10, 20, 30), 1, true) // its last charge was at 10:03
		mustInsert(t, f.db, "functions", pgdoc.M{"_id": idle.ext, "minInstances": 0, "idleSeconds": 300, "lastActiveAt": at(10, 20, 50)})
		mustInsert(t, f.db, "functions", pgdoc.M{"_id": floor.ext, "minInstances": 1, "idleSeconds": 300, "lastActiveAt": at(10, 20, 30)})
		now := at(10, 20, 55)
		in, err := f.driver.ForecastInput(f.ctx, f.profileID, now)
		if err != nil {
			t.Fatal(err)
		}
		var bills []pricing.Bill
		if err := f.db.C("bill").Find(f.ctx, pgdoc.M{"billingProfileId": f.profileID}, &bills); err != nil {
			t.Fatal(err)
		}
		fc := billing.ProjectMonthEnd(bills, in, now)
		// idle: its idle time runs out at 10:25:50, billed to 10:25 (5 minutes from its start at 10:20:50); the next
		// pass charges 10:20 as the end of the interval before and 10:21 to 10:25 of this one: 5 minutes from 10:20.
		if got := fc.ByResource[idle.id]; !got.Equal(decimalOf(t, "0.008")) {
			t.Errorf("idle function projected %s, want 0.008", got)
		}
		// floor (minInstances 1, the provider allows 1): to the end of November from its start at 10:20, not from
		// its last charge at 10:03: 29,620 minutes.
		if got := fc.ByResource[floor.id]; !got.Equal(decimalOf(t, "47.392")) {
			t.Errorf("function with a floor projected %s, want 47.392", got)
		}
	})

	t.Run("forecast: no cap at a month of the current rate", func(t *testing.T) {
		f := newFnCharge(t, true)
		fn := f.function("api", at(9, 59, 0), 1000, 1024)
		fn.start(at(10, 0, 20), 1, true)
		mustInsert(t, f.db, "functions", pgdoc.M{"_id": fn.ext, "minInstances": 0, "idleSeconds": 300, "lastActiveAt": at(10, 0, 20)})
		// Its item holds more than a month at one instance (43,200 × 0.0016 = 69.12): it ran at five for a week.
		mark := at(10, 0, 0)
		mustInsert(t, f.db, "bill", pgdoc.M{"billingProfileId": f.profileID, "status": "OPEN", "invoiceCurrency": "USD",
			"billingCycle": pgdoc.M{"startDate": nov, "endDate": nov.AddDate(0, 1, 0)},
			"items": []any{pgdoc.M{"name": "api", "resourceId": fn.id, "resourceType": "function", "projectId": f.projectID, "currency": "USD",
				"netAmount": decimalOf(t, "80.64"), "timeUnits": pgdoc.M{"minute": 10080, "hour": 0, "month": 0, "minuteLastRateTime": mark, "hourLastRateTime": mark}}}})
		now := at(10, 0, 30)
		in, err := f.driver.ForecastInput(f.ctx, f.profileID, now)
		if err != nil {
			t.Fatal(err)
		}
		var bills []pricing.Bill
		if err := f.db.C("bill").Find(f.ctx, pgdoc.M{"billingProfileId": f.profileID}, &bills); err != nil {
			t.Fatal(err)
		}
		// From 10:00 to its idle end at 10:05:20, billed to 10:05: 5 minutes, which a cap of a month at one would drop.
		if got := billing.ProjectMonthEnd(bills, in, now).ByResource[fn.id]; !got.Equal(decimalOf(t, "0.008")) {
			t.Errorf("projected %s, want 0.008", got)
		}
	})
}
