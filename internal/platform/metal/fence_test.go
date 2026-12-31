package metal_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// tables are those that a backup of these tests holds.
func (b *bench) tables() []string {
	b.t.Helper()
	rows, err := b.db.Pool.Query(b.ctx, `SELECT tablename FROM pg_tables WHERE schemaname=current_schema() AND (tablename LIKE 'metal\_%' OR tablename IN ('durable_job','rental_rows','pvePublicIp'))`)
	if err != nil {
		b.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		b.t.Fatal(err)
	}
	return out
}

func (b *bench) backup() {
	b.t.Helper()
	for _, t := range b.tables() {
		b.exec(`CREATE TABLE "saved_` + t + `" AS TABLE "` + t + `"`)
	}
}

// restore puts the portal's database back to its backup, on the same server.
func (b *bench) restore() {
	b.t.Helper()
	sql := `BEGIN; SET LOCAL session_replication_role=replica;`
	for _, t := range b.tables() {
		sql += `DELETE FROM "` + t + `"; INSERT INTO "` + t + `" OVERRIDING SYSTEM VALUE SELECT * FROM "saved_` + t + `";`
	}
	b.exec(sql + `COMMIT`)
}

// minutes lets the mark move on, n times.
func (b *bench) minutes(n int) {
	b.t.Helper()
	for range n {
		b.exec(`UPDATE metal_fence SET marked_at=marked_at-interval '1 hour'`)
		if err := b.runner.CompareForTest(b.ctx); err != nil {
			b.t.Fatal(err)
		}
	}
}

func (b *bench) runs(n int) {
	b.t.Helper()
	for range n {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			b.t.Fatal(err)
		}
	}
}

func (b *bench) fenced(want bool) {
	b.t.Helper()
	if why, err := b.store.Held(b.ctx); err != nil || (why != "") != want {
		b.t.Fatalf("closed: %q %v, want %t", why, err, want)
	}
}

// stands checks that the job waits at step and that nothing left for the engine or a port.
func (b *bench) stands(step string) {
	b.t.Helper()
	before := len(b.engine.calls)
	b.runs(5)
	if _, h := b.read(); h.Step != step || !strings.Contains(h.Waiting, "/metal/fence") || len(b.engine.calls) != before {
		b.t.Fatalf("not held at %s: %+v, sent %v", step, h, b.engine.calls[before:])
	}
}

func (b *bench) open() {
	b.t.Helper()
	if opened, err := b.store.OpenFence(b.ctx, "OPS-9", "operator"); err != nil || !opened {
		b.t.Fatalf("not opened: %t %v", opened, err)
	}
	b.fenced(false)
}

// The engine's database goes back to an older backup while the portal works. Everything stops there, also the last
// look at the power and a request that is under way, and goes on to the same end.
func TestFenceClosesAfterAnOlderEngine(t *testing.T) {
	for _, step := range []string{"erase", "power_off"} {
		b := jobBench(t, 1)
		b.store.SetMaintainer(b.runner)
		b.begin("")
		b.minutes(1)
		old := b.engine.mark
		b.until(step)
		if step == "erase" {
			b.runs(1) // its request has left
		}
		b.minutes(3)
		b.fenced(false)
		b.engine.mark = old
		b.stands(step)
		b.fenced(true)

		r, err := b.store.Fence(b.ctx)
		if err != nil || !r.Closed || r.Reason == "" || len(r.Engine) != 0 || len(r.Work) != 1 || r.Work[0].MachineID != b.m.ID || r.Work[0].Step != step {
			t.Fatalf("report %+v %v", r, err)
		}
		if _, err := b.store.OpenFence(b.ctx, "", "operator"); !errors.Is(err, metal.ErrInvalid) {
			t.Fatalf("opened without evidence: %v", err)
		}
		b.open()
		if again, err := b.store.OpenFence(b.ctx, "OPS-9", "operator"); err != nil || again {
			t.Fatalf("a repeat: %t %v", again, err)
		}
		b.stock(b.drain())
		b.minutes(3)
		b.fenced(false)
	}
}

// The portal's database goes back to the middle of an installation whose machine has been delivered since. Its saved step
// would switch a customer's machine off.
func TestFenceClosesAfterAnOlderPortal(t *testing.T) {
	b := rentalBench(t)
	b.store.SetMaintainer(b.runner)
	l := b.order("order")
	b.until("install_power_off")
	b.backup()
	b.delivered(l)
	b.minutes(3)
	b.restore()

	// Without the engine nobody knows yet. The saved step is long over its time, and must not end in a power-off.
	b.exec(`UPDATE metal_maintenance SET progress=jsonb_set(progress,'{since}',to_jsonb(now()-interval '1 day')) WHERE ended_at IS NULL`)
	b.engine.away = true
	b.runs(3)
	if _, h := b.read(); h.Step != "install_power_off" {
		t.Fatalf("went on without the engine: %+v", h)
	}
	b.engine.away = false
	b.stands("install_power_off")
	if b.engine.power != "power on" || b.rental != pve.PortCustomer {
		t.Fatalf("the rental was touched: %s, port %s", b.engine.power, b.rental)
	}
	if _, err := b.try("new"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("ordered on old records: %v", err)
	}
	if _, err := b.store.OpenFence(b.ctx, "OPS-9", "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "installed and running") {
		t.Fatalf("opened over a running rental: %v", err)
	}
	b.fenced(true)
	b.engine.power, b.engine.node["power_state"] = "power off", "power off" // the operator has settled it with the customer
	b.open()
	if m, h := b.drain(); h.Step != "delivered" || m.StockState != metal.StockLeased {
		t.Fatalf("the installation did not go on: %+v %+v", m, h)
	}
	if running, _ := b.rows(l); running != 1 {
		t.Fatalf("%d charges", running)
	}
}

// A return that is under way waits, one that is authorized meanwhile is recorded at once, and both come to their end.
func TestFenceHoldsReturns(t *testing.T) {
	for _, before := range []bool{true, false} {
		b := rentalBench(t)
		b.store.SetMaintainer(b.runner)
		l := b.order("order")
		b.delivered(l)
		b.minutes(3)
		var r metal.Receipt
		if before {
			r = b.giveBack(l)
		}
		b.engine.mark = "older"
		if err := b.runner.CompareForTest(b.ctx); err != nil {
			t.Fatal(err)
		}
		if !before {
			r = b.giveBack(l)
		}
		b.stands("return_close")
		if _, ended := b.rows(l); ended != 1 || b.engine.power != "power on" {
			t.Fatalf("%d charges ended, power %s", ended, b.engine.power)
		}
		b.open()
		b.back(l, r, 1)
	}
}

// A power request that is under way waits. Behind the fence no new one is taken, of a customer or for a suspended project.
func TestFenceHoldsPower(t *testing.T) {
	b := rentalBench(t)
	b.store.SetMaintainer(b.runner)
	l := b.order("order")
	b.delivered(l)
	for _, action := range []metal.PowerAction{metal.PowerReboot, metal.PowerOff} {
		b.minutes(3)
		if _, err := b.runner.Power(b.ctx, l.ID, "p", action, "customer"); err != nil {
			t.Fatal(err)
		}
		b.engine.mark = "older"
		if err := b.runner.CompareForTest(b.ctx); err != nil {
			t.Fatal(err)
		}
		_, h := b.read()
		b.stands(h.Step)
		if b.engine.power != "power on" {
			t.Fatalf("%s went on behind the fence", action)
		}
		b.open()
		b.exec(`UPDATE metal_ports SET checked_at=now()`) // the port controller looks again after the opening
		b.switched(l, "switched")
	}

	b.minutes(3)
	b.engine.mark = "older"
	if err := b.runner.CompareForTest(b.ctx); err != nil {
		t.Fatal(err)
	}
	_, last := b.read()
	for _, action := range []metal.PowerAction{metal.PowerOn, metal.PowerOff, metal.PowerReboot} {
		if created, err := b.runner.Power(b.ctx, l.ID, "p", action, "customer"); !errors.Is(err, metal.ErrOnHold) || created {
			t.Fatalf("%s taken behind the fence: %t %v", action, created, err)
		}
	}
	b.project(project.StatusDisabled)
	b.sweep()
	if _, h := b.read(); h.Generation != last.Generation {
		t.Fatalf("the sweep queued %+v", h)
	}
	b.open()
	b.sweep()
	b.switched(l, "switched")
}

// The older ledger can have a machine in quarantine that a customer uses by now. So it is neither corrected nor written off
// before the comparison, and not by a new process that has not asked the engine yet.
func TestFenceHoldsCorrections(t *testing.T) {
	b, l, _ := brokenReturn(t)
	b.store.SetMaintainer(b.runner)
	check := func(why string) {
		t.Helper()
		b.refuse("corrected", b.correct(func(*metal.Correction) {}), why)
		_, _, err := b.store.RetireMachine(b.ctx, b.m.ID, "OPS-GONE", "operator")
		b.refuse("retired", err, why)
	}
	b.minutes(3)
	b.engine.mark = "older"
	b.store = metal.New(b.db)
	b.store.SetMaintainer(b.runner)
	b.engine.away = true
	check("does not answer")
	b.engine.away = false
	check("/metal/fence")
	if got, err := b.store.Lease(b.ctx, l.ID); err != nil || got.State == metal.Returned {
		t.Fatalf("%+v %v", got, err)
	}
	b.open()
	if err := b.correct(func(*metal.Correction) {}); err != nil {
		t.Fatal(err)
	}
	if _, applied, err := b.store.RetireMachine(b.ctx, b.m.ID, "OPS-GONE", "operator"); err != nil || !applied {
		t.Fatal(applied, err)
	}
}

// An order holds one connection, and the look at the fence takes no second one.
func TestFenceIsReadInTheOrder(t *testing.T) {
	b := rentalBench(t)
	for range b.db.Pool.Config().MaxConns - 1 {
		c, err := b.db.Pool.Acquire(b.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
	}
	b.order("order")
}

// A lost engine gets its record back behind the closed fence, and only then the fence opens.
func TestFenceLetsARentalBeAdopted(t *testing.T) {
	b := rentalBench(t)
	b.store.SetMaintainer(b.runner)
	l := b.order("order")
	b.delivered(l)
	b.minutes(2)
	b.engine.node, b.engine.ports, b.engine.creates, b.engine.mark = nil, map[string]map[string]any{}, 0, ""
	if err := b.runner.CompareForTest(b.ctx); err != nil {
		t.Fatal(err)
	}
	b.fenced(true)
	if _, err := b.store.OpenFence(b.ctx, "OPS-9", "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "Adopt it") {
		t.Fatalf("opened without the rental's record: %v", err)
	}
	b.engine.calls = nil
	if _, _, err := b.runner.Adopt(b.ctx, b.m.ID, "OPS-1", "operator"); err != nil {
		t.Fatal(err)
	}
	b.exec(`UPDATE metal_maintenance SET started_at=started_at-interval '1 hour' WHERE ended_at IS NULL`)
	b.stands("adopt_record") // one that was saved before the restore is as old as everything else
	b.exec(`UPDATE metal_maintenance SET started_at=started_at+interval '1 hour' WHERE ended_at IS NULL`)
	if _, h := b.drain(); h.Step != "adopted" || !slices.Equal(b.engine.calls, []string{"manage", "assign", "adopt"}) {
		t.Fatalf("%+v %v", h, b.engine.calls)
	}
	b.fenced(true)
	b.open()
	b.minutes(3)
	b.fenced(false)
}

// A failover changes the server but loses nothing. The engine has the mark and tells; without its answer nothing goes on.
func TestFenceStaysOpenAfterAFailover(t *testing.T) {
	b := jobBench(t, 1)
	b.store.SetMaintainer(b.runner)
	b.minutes(3)
	b.exec(`UPDATE metal_fence SET server='before'`)
	b.engine.away = true
	if why, err := b.store.Held(b.ctx); err == nil || why != "" {
		t.Fatalf("went on without the engine: %q %v", why, err)
	}
	b.engine.away = false
	b.fenced(false)
	b.engine.away = true // the new server is known now
	b.fenced(false)
}

// Without an engine another server closes the fence. No pass touches a port, and no VM is deleted.
func TestFenceHoldsPorts(t *testing.T) {
	f := newPortFixture(t)
	f.attach()
	f.exec(`UPDATE metal_fence SET server='before'`)
	f.pass("customer", "customer", false, metal.HandoverVerified)

	// The operator brings the ledger to what is true. The port follows only when the fence is open.
	if err := f.change("detach"); err != nil {
		t.Fatal(err)
	}
	f.pass("closed", "customer", false, metal.HandoverVerified)
	if f.pve.closed() {
		t.Fatal("a closed fence closed a port")
	}
	r, err := f.h.MetalFence(f.ctx)
	if err != nil || !r.Closed || len(r.Ports) != 0 {
		t.Fatalf("report %+v %v", r, err)
	}
	f.exec(`UPDATE metal_ports SET seen='closed'`)
	if r, err = f.h.MetalFence(f.ctx); err != nil || len(r.Ports) != 1 || !strings.Contains(r.Ports[0], "Proxmox has it customer") {
		t.Fatalf("report %+v %v", r, err)
	}
	if err := f.advance(metal.BeginReturn); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE metal_ports SET checked_at=now()`) // as if a pass had just seen it
	if err := f.advance(metal.Retire); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "/metal/fence") || f.pve.deletes != 0 {
		t.Fatalf("deleted behind a closed fence: %v", err)
	}
	f.exec(`UPDATE metal_ports SET checked_at=NULL`)
	if r, opened, err := f.h.OpenMetalFence(f.ctx, "OPS-9", "operator"); err != nil || !opened || r.Closed || r.OpenedBy != "operator" {
		t.Fatalf("%+v %t %v", r, opened, err)
	}
	f.pass("closed", "closed", true, metal.Returning)
	if err := f.advance(metal.Retire); err != nil || f.pve.deletes != 1 {
		t.Fatalf("retire: %v, %d", err, f.pve.deletes)
	}
}

// Port VMs that the ledger lost, and those that it has and Proxmox does not.
func TestFenceReportsStrangePortVMs(t *testing.T) {
	f := newPortFixture(t)
	f.attach()
	f.exec(`UPDATE metal_network_bindings SET port_identity=NULL`)
	if r, err := f.h.MetalFence(f.ctx); err != nil || len(r.Ports) != 1 || !strings.Contains(r.Ports[0], "port VM 210") {
		t.Fatalf("report %+v %v", r, err)
	}
}

// A data directory that was put back leaves the server and the table as they were. A port pass finds it before any job
// step or sweep has looked, in the process that ran on and in a new one. The older ledger has the port closed; a customer
// uses it.
func TestFenceHoldsPortsAfterARestoreOnTheSameServer(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		f := newPortFixture(t)
		b := newBench(t, f.ctx, f.db, f.s, 2)
		f.s.SetMaintainer(b.runner)
		f.attach()
		if err := f.change("detach"); err != nil {
			t.Fatal(err)
		}
		f.pass("closed", "closed", true, metal.HandoverVerified)
		b.backup()
		f.attach()
		b.minutes(3)
		b.restore()
		if restarted {
			f.s = metal.New(f.db)
			f.s.SetMaintainer(b.runner)
			f.h.SetMetalNetwork(f.s)
		}

		b.engine.away = true
		if err := f.h.ReconcileMetalPort(f.ctx, f.l.ID); err == nil || f.pve.closed() {
			t.Fatalf("restarted %t: went on without the engine: %v", restarted, err)
		}
		b.engine.away = false
		f.pass("closed", "closed", false, metal.HandoverVerified)
		if why, err := f.s.Held(f.ctx); err != nil || why == "" || f.pve.closed() {
			t.Fatalf("restarted %t: %q %v, port closed %t", restarted, why, err, f.pve.closed())
		}
	}
}
