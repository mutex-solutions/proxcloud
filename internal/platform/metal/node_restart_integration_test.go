package metal_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func (f *portFixture) rows() metal.CloudRows {
	return metal.CloudRows{Cloud: cloud.NewRepo(f.db), Classes: []metal.Class{{Slug: "standard", Name: "Standard", VCPUs: 16, RAMMB: 65536, DiskGB: 960}}}
}

// deliver makes the attached lease a delivered rental, with its charge.
func (f *portFixture) deliver() {
	f.t.Helper()
	l := f.lease()
	f.exec(`UPDATE metal_leases SET assignment_mode='rental',rental_order='{"class":"standard","name":"db"}',revision=revision+1 WHERE id=$1`, l.ID)
	f.exec(`INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,delivery,recorded_at,recorded_by) VALUES ($1,$2,$3,'delivery_step',$4,$5,now(),'system:metal')`,
		l.ID, l.Revision+1, l.State, "delivered-"+l.ID, metal.DeliveryEvidence{DeliveryRequest: metal.DeliveryRequest{Step: metal.ConfirmDelivery}, Site: "site", Phase: metal.Delivered, Outcome: "verified"})
	f.exec(`INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,'site',$2,$3,'delivered')`, l.ID, uuid.NewString(), uuid.NewString())
	b, err := f.s.Network(f.ctx, l.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	l = f.lease()
	if err := f.db.WithTx(f.ctx, func(ctx context.Context) error { return f.rows().WriteRow(ctx, l, f.m, b, l.CreatedAt) }); err != nil {
		f.t.Fatal(err)
	}
}

// rentals are delivered rentals of project p, all on the one node.
func rentals(t *testing.T, n int) []*portFixture {
	t.Helper()
	first := newPortFixture(t)
	first.attach()
	first.deliver()
	out := []*portFixture{first}
	for i := 2; i <= n; i++ {
		f := *first
		f.ref = 100 * i
		f.m = metalEnroll(t, f.ctx, f.s, i)
		var err error
		if f.l, _, err = f.s.Reserve(f.ctx, metal.Reservation{ProjectID: "p", MachineID: f.m.ID, RequestID: fmt.Sprintf("req-%d", i), ApprovalRef: "OK"}, "operator"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.h.BindMetalNetwork(f.ctx, f.l.ID, metal.NetworkRequest{ProjectID: "p", Generation: f.l.Generation, Revision: 1, ServiceID: "pve-1", VNet: "v1", CIDR: "10.2.3.0/24", IP: fmt.Sprintf("10.2.3.%d", 50+i)}, "operator"); err != nil {
			t.Fatal(err)
		}
		if err := f.advance(metal.VerifyHandover); err != nil {
			t.Fatal(err)
		}
		f.attach()
		f.deliver()
		out = append(out, &f)
	}
	return out
}

// charged says that n rentals run on their first row, also after the sweep that ends the charge of a fault.
func (f *portFixture) charged(n int) {
	f.t.Helper()
	r := metal.Maintainer{Store: f.s, Wiring: metal.Wiring{Site: "site"}, Rows: f.rows(), Log: slog.New(slog.DiscardHandler)}
	if err := r.SweepRentalsForTest(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	var got int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "cloudResource" c JOIN metal_leases l ON l.id=c.doc->>'externalId' WHERE abs(extract(epoch FROM l.created_at-(c.doc->>'createdAt')::timestamptz))<0.001`).Scan(&got); err != nil || got != n {
		f.t.Fatalf("%d rentals are charged, want %d: %v", got, n, err)
	}
}

func (f *portFixture) down(want bool) metal.Port {
	f.t.Helper()
	p, err := f.s.Port(f.ctx, f.l.ID)
	if err != nil || p.NetworkDown != want {
		f.t.Fatalf("network down is not %t: %+v %v", want, p, err)
	}
	return p
}

const again = `UPDATE metal_ports SET checked_at=checked_at-interval '10 minutes'`

// A restart of the node stops every port VM at once. Each rental gets its network back, once, and nothing ends.
func TestMetalRentalsSurviveNodeRestart(t *testing.T) {
	all := rentals(t, 3)
	f := all[0]
	f.charged(3)
	for round := 1; round <= 2; round++ {
		// For hours: no answer, no judgement.
		f.pve.restart()
		f.pve.do(func() { f.pve.down = true })
		for range 2 {
			for _, r := range all {
				r.pass("customer", "customer", false, metal.HandoverVerified)
				r.down(true)
			}
		}
		f.charged(3)
		f.pve.do(func() { f.pve.down = false })
		var replicas sync.WaitGroup
		for range 4 {
			for _, r := range all {
				replicas.Go(func() {
					if err := r.h.ReconcileMetalPort(r.ctx, r.l.ID); err != nil {
						t.Error(err)
					}
				})
			}
		}
		replicas.Wait()
		for _, r := range all {
			if p := r.pass("customer", "customer", true, metal.HandoverVerified); p.Fault != "" {
				t.Fatalf("%+v", p)
			}
			r.down(false)
		}
		if f.pve.clones != 3 || f.pve.starts != 3+3*round || f.pve.opens != 3+3*round || f.pve.deletes != 0 {
			t.Fatalf("round %d: %d clones, %d starts, %d opens, %d deletes", round, f.pve.clones, f.pve.starts, f.pve.opens, f.pve.deletes)
		}
		f.charged(3)
		// Anything new on the node still needs a new test. That refusal ends the qualification, and must not hold the rentals.
		if err := f.h.CheckMetalMachine(f.ctx, f.m); err == nil || !strings.Contains(err.Error(), "restarted") {
			t.Fatalf("a new use of a restarted node: %v", err)
		}
	}
}

// What was recorded is compared first, also when the VM is stopped: a difference is a fault as before.
func TestMetalRentalChangedAtNodeRestart(t *testing.T) {
	for name, change := range map[string][3]string{
		"MAC":  {"net0", "02:00:00:00:00:01", "02:00:00:00:00:99"},
		"VNet": {"net0", "bridge=v1", "bridge=v2"},
		"VLAN": {"net1", "tag=2001", "tag=2002"},
		"wire": {"net1", "bridge=vmbr9", "bridge=vmbr8"},
	} {
		t.Run(name, func(t *testing.T) {
			f := rentals(t, 1)[0]
			f.pve.restart()
			f.pve.do(func() {
				was := f.pve.cfg[change[0]].(string)
				f.pve.cfg[change[0]] = strings.Replace(was, change[1], change[2], 1)
				if f.pve.cfg[change[0]] == was {
					t.Fatalf("nothing changed in %s", was)
				}
			})
			f.pass("closed", "closed", true, metal.Quarantined)
			f.down(false)
			f.charged(0)
			if f.pve.starts != 1 {
				t.Fatal("started a changed port VM")
			}
		})
	}
}

// What stands in the way of the port after a restart is told and tried again. A change in that time is still a fault.
func TestMetalRentalWaitsAfterNodeRestart(t *testing.T) {
	f := rentals(t, 1)[0]
	f.pve.restart()
	f.pve.do(func() { f.pve.noStorage = true })
	f.pass("customer", "closed", false, metal.HandoverVerified)
	if p := f.down(true); p.Fault == "" || p.CheckError == "" {
		t.Fatalf("no reason: %+v", p)
	}
	f.pve.do(func() { f.pve.noStorage = false })
	f.pass("customer", "customer", true, metal.HandoverVerified) // at the next pass

	// Somebody started the port VM by hand: its guest has no rules yet.
	f.pve.do(func() { f.pve.ruled = false })
	f.pass("customer", "customer", true, metal.HandoverVerified)
	if f.pve.starts != 2 || f.pve.opens != 3 {
		t.Fatalf("%d starts, %d opens", f.pve.starts, f.pve.opens)
	}

	// The process stopped after it had closed the links, before it could say so.
	f.pve.restart()
	f.pve.do(func() {
		for _, nic := range []string{"net0", "net1"} {
			f.pve.cfg[nic] = f.pve.cfg[nic].(string) + ",link_down=1"
		}
	})
	f.exec(`UPDATE metal_ports SET fault='The port VM was stopped or started again, as after a restart of its node. It opens again after new checks',check_error='x'`)
	f.pass("customer", "customer", true, metal.HandoverVerified)

	// New packages came with the restart: the node must be tested first.
	f.pve.restart()
	f.pve.do(func() { f.pve.version = "-2" })
	if p := f.pass("customer", "closed", false, metal.HandoverVerified); !strings.Contains(p.CheckError, "packages") {
		t.Fatalf("%+v", p)
	}
	f.charged(1)
	if _, err := f.h.QualifyMetalNode(f.ctx, metal.QualificationRequest{Node: "node", EvidenceRef: "OPS-Q"}, "operator"); err != nil {
		t.Fatal(err)
	}
	f.exec(again)
	f.pass("customer", "customer", true, metal.HandoverVerified)

	// The project is disabled at that moment: its port stays closed, and opens later.
	f.pve.restart()
	f.project(project.StatusDisabled)
	f.pass("customer", "closed", true, metal.HandoverVerified)
	f.project(project.StatusEnabled)
	f.pass("customer", "customer", true, metal.HandoverVerified)

	f.pve.restart()
	f.pve.do(func() { f.pve.noStorage = true })
	f.pass("customer", "closed", false, metal.HandoverVerified)
	f.pve.do(func() {
		f.pve.noStorage = false
		f.pve.cfg["net0"] = strings.Replace(f.pve.cfg["net0"].(string), "bridge=v1", "bridge=v2", 1)
	})
	f.pass("closed", "closed", true, metal.Quarantined)
	f.charged(0)
}

// A machine that is bound to a cluster gets its port back with the rules of its peers, though its lease is no rental.
func TestMetalWorkerSurvivesNodeRestart(t *testing.T) {
	f := newPortFixture(t)
	f.attach()
	l := f.lease()
	f.exec(`INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,delivery,recorded_at,recorded_by) VALUES ($1,$2,$3,'delivery_step','delivered',$4,now(),'operator')`,
		l.ID, l.Revision+1, l.State, metal.DeliveryEvidence{Site: "site", Phase: metal.Delivered, Outcome: "verified"})
	f.exec(`UPDATE metal_leases SET revision=revision+1 WHERE id=$1`, l.ID)
	f.exec(`INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,'site','n','i','delivered')`, l.ID)
	b, err := f.s.Network(f.ctx, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 16 addresses for workers and 8 for load balancers, as a cluster holds them.
	if _, err := project.NewPublicIPRepo(f.db).Reserve(f.ctx, b.ServiceID, "p", "k8s:c", externalservice.PVEPublicNetwork{ID: b.VNet, CIDR: b.CIDR, Gateway: b.Gateway}, 24); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO metal_worker_intents(id,lease_id,generation,project_id,service_id,cluster_id,app_uid,receipt,state,endpoint) VALUES('w',$1,$2,'p','k8s','c','app',$3,'joining','192.0.2.5')`, l.ID, l.Generation,
		metal.WorkerIntent{WorkerIntentRequest: metal.WorkerIntentRequest{WorkerCheck: metal.WorkerCheck{ProjectID: "p"}, RequestID: "w"}, LeaseID: l.ID, MachineID: f.m.ID, ServiceID: "k8s", ClusterID: "c", Binding: b})
	for _, state := range []metal.WorkerState{metal.WorkerJoining, metal.WorkerActive, metal.WorkerLeaving} {
		f.exec(`UPDATE metal_worker_intents SET state=$1,detach=CASE WHEN $1='leaving' THEN '{"step":"drain"}'::jsonb END`, state)
		f.pve.restart()
		if p := f.pass("customer", "customer", true, metal.HandoverVerified); p.Fault != "" {
			t.Fatalf("%s: %+v", state, p)
		}
		peers := 0
		for _, r := range f.pve.rules {
			if r.Comment == "pc-metal-worker:"+l.ID {
				peers++
			}
		}
		if len(f.pve.rules) != 9 || peers != 8 {
			t.Fatalf("%s: %d rules, %d of the binding: %+v", state, len(f.pve.rules), peers, f.pve.rules)
		}
	}
	if err := f.h.CheckMetalMachine(f.ctx, f.m); err == nil || !strings.Contains(err.Error(), "restarted") {
		t.Fatalf("a new use of a restarted node: %v", err)
	}

	// A rule of a peer that is gone when the node is back is a change.
	f.exec(`UPDATE metal_worker_intents SET state='active',detach=NULL`)
	f.pve.restart()
	f.pve.do(func() { f.pve.rules = f.pve.rules[1:] })
	f.pass("closed", "closed", true, metal.Quarantined)
}

// However many rentals of a site are cut off, one sweep ends the charge of each at its own fault.
func TestMetalSweepEndsEveryCutOffCharge(t *testing.T) {
	f := rentals(t, 1)[0] // goes on
	f.exec(`INSERT INTO metal_project_limits VALUES ('p',200) ON CONFLICT (project_id) DO UPDATE SET max_machines=200`)
	rows := f.rows()
	const faults = 101
	for i := 2; i < 2+faults; i++ {
		m := metalEnroll(t, f.ctx, f.s, i)
		l, _, err := f.s.Reserve(f.ctx, metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: fmt.Sprintf("req-%d", i), ApprovalRef: "OK"}, "operator")
		if err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE metal_leases SET assignment_mode='rental',rental_order='{"class":"standard","name":"db"}',assignment_state='quarantined',revision=3 WHERE id=$1`, l.ID)
		f.exec(`INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,recorded_at,recorded_by)
SELECT $1,2+n,CASE n WHEN 0 THEN 'offline_handover_verified' ELSE 'quarantined' END,'test',$1||'/'||n,now()-(60-30*n+$2) * interval '1 minute','system:metal' FROM generate_series(0,1) n`, l.ID, i)
		f.exec(`INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,'site',$2,$3,'quarantined')`, l.ID, uuid.NewString(), uuid.NewString())
		f.exec(`INSERT INTO metal_ports (lease_id,wanted,seen) VALUES ($1,'closed','deleted')`, l.ID)
		if _, err := rows.Cloud.Insert(f.ctx, &cloud.CloudResource{ExternalID: l.ID, Type: cloud.TypeBaremetalServer, ProjectID: "p", ServiceID: "pve-1", Region: "site", CreatedAt: &l.CreatedAt}); err != nil {
			t.Fatal(err)
		}
	}
	f.charged(1)
	var ended int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "cloudResourceHistory" c JOIN metal_receipts r ON r.lease_id=c.doc->>'externalId'
WHERE r.state='quarantined' AND abs(extract(epoch FROM r.recorded_at-(c.doc->>'deletedAt')::timestamptz))<0.001`).Scan(&ended); err != nil || ended != faults {
		t.Fatalf("%d charges ended at their fault, want %d: %v", ended, faults, err)
	}
}

// A month that begins after a port fault is not charged for the rental that was cut off: not when its pass runs before the
// fault is committed, and not at a portal without the rental configuration, which runs no rental job.
func TestMetalFaultEndsTheChargeBeforeTheNextMonth(t *testing.T) {
	all := rentals(t, 2)
	f, other := all[0], all[1].l.ID
	for _, row := range []struct {
		col string
		doc pgdoc.M
	}{
		{"billingConfiguration", pgdoc.M{"baseCurrency": "USD"}},
		{"billingProfile", pgdoc.M{"_id": "bp", "status": billing.StatusActive, "currency": "USD", "pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}}},
		{"pricePlan", pgdoc.M{"_id": "plan", "enabled": true, "accessMode": pricing.AccessPublic}},
		{"pricePlanRule", pgdoc.M{"_id": "rule", "pricePlanId": "plan", "timeUnit": pricing.TimeUnitMonth, "resourceType": "instance",
			"prices": []pgdoc.M{{"attributeName": "existence", "tiers": []pgdoc.M{{"value": "250"}}}}}},
	} {
		if err := f.db.C(row.col).Ensure(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.C(row.col).InsertOne(f.ctx, row.doc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.C("project").SetByID(f.ctx, "p", pgdoc.M{"billingProfileId": "bp"}, nil); err != nil {
		t.Fatal(err)
	}
	driver := billingjob.New(billingjob.Deps{DB: f.db, Billing: billing.NewRepo(f.db), ExternalServices: externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("")),
		Projects: project.NewRepo(f.db), Orgs: org.NewRepo(f.db), Pricing: pricing.NewRepo(f.db), Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: cloud.NewRepo(f.db),
		Registry: map[string]billingresource.Provider{cloud.TypeBaremetalServer: billingresource.BaremetalProvider{}}})
	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	charge := func() {
		t.Helper()
		if err := driver.Charge(f.ctx, pricing.TimeUnitMonth, month); err != nil {
			t.Fatal(err)
		}
		var bills []pricing.Bill
		if err := f.db.C("bill").Find(f.ctx, pgdoc.M{"billingProfileId": "bp"}, &bills); err != nil {
			t.Fatal(err)
		}
		if len(bills) != 1 || len(bills[0].Items) != 1 || bills[0].Items[0].NetAmount.IntPart() != 250 {
			t.Fatalf("want one line of 250 for the rental that goes on: %+v", bills)
		}
		r, err := cloud.NewRepo(f.db).FindByID(f.ctx, bills[0].Items[0].ResourceID)
		if err != nil || r == nil || r.ExternalID != other {
			t.Fatalf("the charged rental: %+v %v, want %s", r, err, other)
		}
	}

	if err := driver.Prepare(f.ctx); err != nil {
		t.Fatal(err)
	}
	passed := make(chan error, 1)
	if err := f.db.WithTx(f.ctx, func(ctx context.Context) error {
		if _, err := metal.New(f.db).SavePort(ctx, f.l.ID, metal.PortCheck{Seen: metal.PortClosed, Fault: "changed", Drift: true}); err != nil {
			return err
		}
		tx, err := f.db.Tx(ctx)
		if err != nil {
			return err
		}
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			return err
		}
		go func() { passed <- driver.ChargeProfileByID(f.ctx, "bp", pricing.TimeUnitMonth, month) }()
		for n, end := 0, time.Now().Add(20*time.Second); n == 0; time.Sleep(10 * time.Millisecond) {
			if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil || len(passed) > 0 || time.Now().After(end) {
				return fmt.Errorf("the month pass does not wait for the fault: %v", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-passed; err != nil {
		t.Fatal(err)
	}
	charge()
	f.charged(1)
	charge()

	// An older version cut the rental off and left its row. The port is closed already, so its checks report nothing new: the
	// next pass ends the charge at the fault, before it charges anything.
	for _, pass := range []struct {
		unit string
		at   time.Time
	}{{pricing.TimeUnitHour, month.Add(time.Hour)}, {pricing.TimeUnitMonth, month}} {
		f.exec(`INSERT INTO "cloudResource" (id,doc) SELECT doc->>'cloudResourceId', doc - 'cloudResourceId' - 'deletedAt' FROM "cloudResourceHistory" WHERE doc->>'externalId'=$1`, f.l.ID)
		f.exec(`DELETE FROM "cloudResourceHistory" WHERE doc->>'externalId'=$1`, f.l.ID)
		for range 2 {
			if _, err := metal.New(f.db).SavePort(f.ctx, f.l.ID, metal.PortCheck{Seen: metal.PortClosed}); err != nil {
				t.Fatal(err)
			}
		}
		if live, err := cloud.NewRepo(f.db).FindByProjectAndType(f.ctx, "p", cloud.TypeBaremetalServer); err != nil || len(live) != 2 {
			t.Fatalf("%d live rows before the %s pass, want 2: %v", len(live), pass.unit, err)
		}
		if err := driver.Charge(f.ctx, pass.unit, pass.at); err != nil {
			t.Fatal(err)
		}
		var ended int
		if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "cloudResourceHistory" c JOIN metal_receipts r ON r.lease_id=c.doc->>'externalId'
WHERE r.state='quarantined' AND abs(extract(epoch FROM r.recorded_at-(c.doc->>'deletedAt')::timestamptz))<0.001`).Scan(&ended); err != nil || ended != 1 {
			t.Fatalf("after the %s pass %d charges ended at the fault, want 1: %v", pass.unit, ended, err)
		}
		charge()
	}

	// The same rental goes with its project to another payer before any pass: the payer left is charged to the fault.
	f.exec(`INSERT INTO "cloudResource" (id,doc) SELECT doc->>'cloudResourceId', doc - 'cloudResourceId' - 'deletedAt' FROM "cloudResourceHistory" WHERE doc->>'externalId'=$1`, f.l.ID)
	f.exec(`DELETE FROM "cloudResourceHistory" WHERE doc->>'externalId'=$1`, f.l.ID)
	if err := driver.MoveProject(f.ctx, "p", func(ctx context.Context) error {
		_, err := f.db.C("project").SetByID(ctx, "p", pgdoc.M{"billingProfileId": "other"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var ended int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "cloudResourceHistory" c JOIN metal_receipts r ON r.lease_id=c.doc->>'externalId'
WHERE r.state='quarantined' AND abs(extract(epoch FROM r.recorded_at-(c.doc->>'deletedAt')::timestamptz))<0.001`).Scan(&ended); err != nil || ended != 1 {
		t.Fatalf("after the move %d charges ended at the fault, want 1: %v", ended, err)
	}
}
