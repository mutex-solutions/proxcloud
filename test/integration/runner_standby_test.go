//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/deploy/seed"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A runner pool's standby is billed for exactly the windows in which it was active and the site could serve it, each at
// the size it had, and a job once. The pool goes through its real store; the windows are then moved to a fixed day and
// charged with the seed's own rules.
func TestRunnerStandbyWindowsAndBill(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	rows, s := cloud.NewRepo(db), runners.NewStore(db)
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true})
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp", "status": billing.StatusActive, "currency": "USD", "pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}})
	mustInsert(t, db, "project", pgdoc.M{"_id": "pa", "name": "pa", "status": project.StatusEnabled, "billingProfileId": "bp",
		"memberships": []any{}, "services": []any{pgdoc.M{"serviceId": "pve"}}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "name": "pve",
		"config": pgdoc.M{"provider": "proxmox", "region": "az1"}})
	mustInsert(t, db, "cloudResource", pgdoc.M{"projectId": "pa", "serviceId": "pve", "type": cloud.TypeRunnerPool, "externalId": "runner-pool-pool",
		"data": pgdoc.M{"servers": 4, "vcpus": 8, "ramMb": 32768, "diskGb": 160}})

	c := runners.DefaultConfig()
	c.Name, c.Organization, c.ServiceID, c.FlavorID, c.MinIdle, c.Max = "linux", "acme", "pve", "m", 2, 4
	b := runners.Binding{ProjectID: "pa", Organization: "acme", Group: c.Group, InstallationID: 1, GroupID: 2, AdminVerified: true, PrivateOnly: true,
		CheckedAt: time.Now().UTC().Add(-time.Second), GrantRevision: "g"}
	image := pve.ClusterResource{Type: "qemu", Node: "n1", VMID: 9010, Template: 1, Pool: pve.TemplatePool, Tags: "pc-runner-image;pc-img-ubuntu-2404-runner;pc-v-202612301200", MaxDisk: 10 << 30}
	a := runners.Admission{Binding: b, PoolLimit: 4, SiteLimit: 10, Effective: 4, ScaleSetID: 42, VMQualified: true,
		Candidate: runners.Candidate{Node: "n1", MaxCreating: 4, Images: []pve.ClusterResource{image}, RootStore: pve.StorageCapability{Storage: "local", LinkedClone: true, Type: "lvmthin",
			Content: []string{"images"}, Nodes: map[string]pve.StorageNodeState{"n1": {Active: true, Avail: 500 << 30}}}}}
	p, err := runners.NewPool("pool", "pa", c, runners.Size{VCPUs: 2, RAMMiB: 8192, DiskGiB: 40}, b, 4, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, p); err != nil {
		t.Fatal(err)
	}

	change := func(mutate func(*runners.Pool, int) error) {
		t.Helper()
		if _, err := s.Change(ctx, "pa", "pool", mutate); err != nil {
			t.Fatal(err)
		}
	}
	resume := func() {
		t.Helper()
		change(func(p *runners.Pool, live int) error {
			p.Control, p.ScaleSetID = runners.ResumePool, 42
			return p.FinishResume(live, a, time.Now().UTC())
		})
	}
	drain := func() {
		t.Helper()
		change(func(p *runners.Pool, live int) error { p.Drain(live); return nil })
	}
	gone := func() {
		t.Helper()
		if _, err := db.C("runner_vm").SetFields(ctx, pgdoc.M{"poolId": "pool"}, pgdoc.M{"state": runners.Gone}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// paused ends the drain with its VMs gone and stores the edit.
	paused := func(edit func(*runners.Pool)) {
		t.Helper()
		gone()
		change(func(p *runners.Pool, _ int) error { p.State = runners.Paused; edit(p); return nil })
	}
	reserve := func() {
		t.Helper()
		if _, err := s.ReserveOne(ctx, "pa", "pool", a); err != nil {
			t.Fatal(err)
		}
	}
	window := func() *cloud.CloudResource {
		t.Helper()
		open, err := rows.FindByProjectAndType(ctx, "pa", cloud.TypeRunnerStandby)
		if err != nil || len(open) > 1 {
			t.Fatalf("windows %+v, %v", open, err)
		}
		if len(open) == 0 {
			return nil
		}
		return &open[0]
	}
	ended := func(id string) time.Time {
		t.Helper()
		var h cloud.History
		if ok, err := db.C("cloudResourceHistory").FindOne(ctx, pgdoc.M{"cloudResourceId": id}, &h); err != nil || !ok || h.DeletedAt == nil {
			t.Fatalf("window %s is not archived: %+v, %v", id, h, err)
		}
		return *h.DeletedAt
	}

	if window() != nil {
		t.Fatal("a paused pool has standby")
	}
	resume()
	first := window()
	if first == nil || first.Region != "az1" || first.CreatedAt == nil {
		t.Fatalf("activation opened %+v", first)
	}
	change(func(p *runners.Pool, _ int) error { p.Assigned = 2; return nil })
	for range 4 { // two for the target, two more for jobs: the pool is full
		reserve()
	}
	if n, err := s.Counts(ctx, runners.Pool{ID: "pool"}, runners.Pool{ID: "empty"}); err != nil || n["pool"] != (runners.VMCounts{Starting: 4}) || n["empty"] != (runners.VMCounts{}) {
		t.Fatalf("counts %+v, %v", n, err)
	}
	full := a
	full.SiteLimit = 4
	_, err = s.ReserveOne(ctx, "pa", "pool", full)
	if runners.ShortageOf(err) != runners.ShortSite {
		t.Fatalf("a full site: %v", err)
	}
	for _, why := range []runners.Shortage{runners.ShortSite, ""} {
		p, err := s.Get(ctx, "pa", "pool")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.NoteShortage(ctx, p, why); err != nil {
			t.Fatal(err)
		}
		if p, err = s.Get(ctx, "pa", "pool"); err != nil || p.Shortage != why {
			t.Fatalf("stored shortage %q, want %q, %v", p.Shortage, why, err)
		}
	}
	if err := s.NoteUnplaced(ctx, "pa", "pool", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if w := window(); w == nil || w.ID != first.ID {
		t.Fatalf("a full pool changed its window to %+v", w)
	}
	drain()
	if window() != nil {
		t.Fatal("a draining pool has standby")
	}
	ended(first.ID)

	paused(func(p *runners.Pool) { p.MinIdle, p.Size = 3, runners.Size{VCPUs: 4, RAMMiB: 16384, DiskGiB: 40} })
	resume()
	second := window()
	if second == nil || second.ID == first.ID {
		t.Fatalf("the edited pool opened %+v", second)
	}
	// The site has no room. One such pass is no end; five minutes of them end the window where they began.
	since := time.Now().UTC().Truncate(time.Millisecond)
	for _, after := range []time.Duration{0, time.Minute} {
		if err := s.NoteUnplaced(ctx, "pa", "pool", since.Add(after)); err != nil {
			t.Fatal(err)
		}
		if window() == nil {
			t.Fatalf("a shortage of %s ended the window", after)
		}
	}
	if err := s.NoteUnplaced(ctx, "pa", "pool", since.Add(runners.StandbyWait)); err != nil {
		t.Fatal(err)
	}
	if window() != nil || !ended(second.ID).Equal(since) {
		t.Fatalf("no room since %s: window %+v, ended %s", since, window(), ended(second.ID))
	}
	reserve()
	third := window()
	if third == nil || third.ID == second.ID {
		t.Fatalf("a new VM opened %+v", third)
	}
	// Three failed boots stop standby, and only a good one starts it again.
	change(func(p *runners.Pool, _ int) error { p.BootFailures = 3; return nil })
	reserve()
	if window() != nil {
		t.Fatal("a pool that cannot boot a VM has standby")
	}
	change(func(p *runners.Pool, _ int) error { p.BootFailures = 0; return nil })
	fourth := window()
	if fourth == nil {
		t.Fatal("no standby after a good boot")
	}
	drain()
	paused(func(p *runners.Pool) { p.MinIdle = 0 })
	resume()
	reserve()
	if window() != nil {
		t.Fatal("a pool with no idle target has standby")
	}

	// The pass itself: a site that refuses the pool starts the wait, whatever the reason.
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))
	h := project.NewHandler(project.NewService(project.NewRepo(db), nil, nil, nil, nil), nil, nil, nil, nil, nil, rows, esSvc, nil, nil, "az1")
	gone()
	change(func(p *runners.Pool, _ int) error { p.MinIdle = 1; return nil })
	if err := h.ReconcileRunnerListener(ctx, "pa", "pool", 0); err == nil {
		t.Fatal("a pool without a site was served")
	}
	if p, err := s.Get(ctx, "pa", "pool"); err != nil || p.UnplacedSince.IsZero() {
		t.Fatalf("the refused pass left %+v, %v", p, err)
	}
	drain()

	// One day of it: 10:20 to 12:50 at the first size, 14:00 to 16:00 at the second, nothing else.
	day := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	for id, w := range map[string][2]time.Time{first.ID: {at(10, 20), at(12, 50)}, second.ID: {at(14, 0), at(16, 0)}} {
		if _, err := db.C("cloudResourceHistory").SetFields(ctx, pgdoc.M{"cloudResourceId": id}, pgdoc.M{"createdAt": w[0], "deletedAt": w[1]}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.C("cloudResourceHistory").DeleteMany(ctx, pgdoc.M{"cloudResourceId": pgdoc.M{"$nin": []string{first.ID, second.ID}}}); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, db, "cloudResourceHistory", pgdoc.M{"_id": "runner-job-slot", "cloudResourceId": "runner-job-slot", "externalId": "runner-job-slot", "projectId": "pa", "serviceId": "pve",
		"type": cloud.TypeRunnerJob, "deletedAt": at(11, 30), "data": pgdoc.M{"billingProfileId": "bp", "lost": false, "verifiedMinutes": 10, "vcpus": 2, "ramMiB": 8192,
			"start": at(11, 20).Format(time.RFC3339Nano), "finish": at(11, 30).Format(time.RFC3339Nano), "evidenceRecordedAt": at(11, 30).Format(time.RFC3339Nano),
			"clockId": strings.Repeat("a", 64), "conclusion": "succeeded", "startDelivery": "2", "endDelivery": "3", "runnerId": "4", "scaleSetId": "5", "repositoryId": "6"}})
	mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "pp", Enabled: true, AccessMode: pricing.AccessPublic})
	var file struct {
		Rules []pricing.PricePlanRule `json:"rules"`
	}
	if err := json.Unmarshal(seed.PricePlan, &file); err != nil {
		t.Fatal(err)
	}
	for i, r := range file.Rules {
		r.ID, r.PricePlanID = "seed-"+string(rune('A'+i)), "pp"
		mustInsert(t, db, "pricePlanRule", r)
	}
	driver := billingjob.New(billingjob.Deps{DB: db, Billing: billing.NewRepo(db), ExternalServices: esSvc, Projects: project.NewRepo(db), Orgs: org.NewRepo(db),
		Pricing: pricing.NewRepo(db), Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: rows,
		Registry: map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(nil), cloud.TypeVolume: billingresource.NewVolumeProvider(), cloud.TypeRunnerStandby: billingresource.RunnerStandbyProvider{}}})
	for hour := 11; hour <= 20; hour++ {
		if err := rows.SetMeterFields(ctx, "pve", pgdoc.M{"lastOkAt": at(hour, 0).Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			for _, unit := range []string{pricing.TimeUnitHour, pricing.TimeUnitMinute} {
				if err := driver.Charge(ctx, unit, at(hour, 0)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	var bills []pricing.Bill
	if err := db.C("bill").Find(ctx, pgdoc.M{"billingProfileId": "bp"}, &bills); err != nil || len(bills) != 1 {
		t.Fatalf("%d bills, %v", len(bills), err)
	}
	want := map[string]string{
		first.ID:          "0.288",  // 3 started hours of 2 machines with 2 vCPU and 8 GiB
		second.ID:         "0.576",  // 2 hours of 3 machines with 4 vCPU and 16 GiB
		"runner-job-slot": "0.0428", // 20 vCPU-minutes and 80 GiB-minutes
	}
	for _, item := range bills[0].Items {
		if !slices.Contains([]string{billingresource.RunnerType, billingresource.RunnerStandbyType}, item.ResourceType) || want[item.ResourceID] == "" ||
			!item.NetAmount.Equal(decimal.RequireFromString(want[item.ResourceID])) {
			t.Errorf("%s %s: %s, want %q", item.ResourceType, item.ResourceID, item.NetAmount, want[item.ResourceID])
		}
		delete(want, item.ResourceID)
	}
	if len(want) != 0 {
		t.Errorf("not billed: %v", want)
	}
	if pool, err := rows.FindByServiceIDAndExternalID(ctx, "pve", "runner-pool-pool"); err != nil || pool == nil || pool.Data["servers"] != 4. && pool.Data["servers"] != 4 {
		t.Errorf("the quota row is %+v, %v", pool, err)
	}
}
