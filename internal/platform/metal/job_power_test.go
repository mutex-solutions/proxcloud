package metal_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func (b *bench) project(status string) {
	b.t.Helper()
	if _, err := b.db.C("project").SetByID(b.ctx, "p", pgdoc.M{"status": status}, nil); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) sweep() {
	b.t.Helper()
	if err := b.runner.SweepRentalsForTest(b.ctx); err != nil {
		b.t.Fatal(err)
	}
}

// power asks for a change, runs it to its end and answers the requests that the engine got.
func (b *bench) power(l metal.Lease, action metal.PowerAction) []string {
	b.t.Helper()
	b.engine.calls = nil
	for i, want := range []bool{true, false} { // a repeat is the same work
		if created, err := b.runner.Power(b.ctx, l.ID, "p", action, "customer"); err != nil || created != want {
			b.t.Fatalf("%s, request %d: %t %v", action, i, created, err)
		}
	}
	return b.switched(l, "switched")
}

func (b *bench) switched(l metal.Lease, end string) []string {
	b.t.Helper()
	m, h := b.drain()
	got, err := b.store.Lease(b.ctx, l.ID)
	running, _ := b.rows(l)
	if err != nil || h.Step != end || h.EndedAt == nil || h.Address != "" || m.StockState != metal.StockLeased || got.State != metal.HandoverVerified || running != 1 {
		b.t.Fatalf("want %s: %+v\n%+v\n%+v %v, %d rows, calls %v", end, h, m, got, err, running, b.engine.calls)
	}
	return b.engine.calls
}

func TestRentalPower(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	if _, err := b.runner.Power(b.ctx, l.ID, "p", metal.PowerOff, "customer"); !errors.Is(err, metal.ErrNotRunning) {
		t.Fatalf("switched before its delivery: %v", err)
	}
	b.delivered(l)
	b.runner.Network.First = b.runner.Network.Last.Next() // a site that prepares as much as it can: power needs no agent address
	soft := []string{"soft power off", "power off"}
	for _, tc := range []struct {
		action metal.PowerAction
		calls  []string
		power  string
	}{
		{metal.PowerOff, soft, "power off"}, {metal.PowerOff, soft[1:], "power off"}, {metal.PowerOn, []string{"power on"}, "power on"},
		{metal.PowerOn, []string{"power on"}, "power on"}, {metal.PowerReboot, append(slices.Clone(soft), "power on"), "power on"},
	} {
		if calls := b.power(l, tc.action); !slices.Equal(calls, tc.calls) || b.engine.power != tc.power {
			t.Fatalf("%s: calls %v, want %v, power %s", tc.action, calls, tc.calls, b.engine.power)
		}
	}
	x, err := b.store.Rental(b.ctx, "p", l.ID)
	if err != nil || x.Switching != "" || x.PowerFailed {
		t.Fatalf("%+v %v", x, err)
	}
	if p, err := b.runner.PowerStates(b.ctx, x); err != nil || p[l.ID] != metal.PowerOn {
		t.Fatalf("shown as %v %v", p, err)
	}
	if _, err := b.runner.Power(b.ctx, l.ID, "other", metal.PowerOff, "customer"); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("another project's request: %v", err)
	}

	// The engine serves somebody else on this node: nothing leaves, and the rental stays as it is.
	was := b.engine.node["instance_uuid"]
	b.engine.node["instance_uuid"], b.engine.calls = "21259988-4acf-4321-84c3-d364c4ef8054", nil
	if _, err := b.runner.Power(b.ctx, l.ID, "p", metal.PowerOff, "customer"); err != nil {
		t.Fatal(err)
	}
	if calls := b.switched(l, "switching_failed"); len(calls) != 0 {
		t.Fatalf("switched a foreign installation: %v", calls)
	}
	b.engine.node["instance_uuid"] = was
	if x, err = b.store.Rental(b.ctx, "p", l.ID); err != nil || !x.PowerFailed {
		t.Fatalf("%+v %v", x, err)
	}
}

// A system that is shut down from inside stays off. One that goes down later than the engine waits for it stays off as
// well while its project is suspended, and starts again with it.
func TestRentalSwitchedOffFromInside(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	b.engine.power = "power off"
	b.engine.sync()
	x, err := b.store.Rental(b.ctx, "p", l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := b.runner.PowerStates(b.ctx, x); err != nil || p[l.ID] != metal.PowerOff || b.engine.power != "power off" {
		t.Fatalf("shown as %v %v, power %s", p, err, b.engine.power)
	}
	b.power(l, metal.PowerOn)
	b.project(project.StatusDisabled)
	b.exec(`UPDATE metal_ports SET seen='closed'`)
	b.sweep()
	b.switched(l, "switched")
	b.engine.node["power_state"] = "power on" // the minute of the request was over first
	b.engine.sync()
	if b.engine.power != "power off" {
		t.Fatal("started while its project is suspended")
	}
	b.project(project.StatusEnabled)
	b.exec(`UPDATE metal_ports SET seen='customer'`)
	b.engine.calls = nil
	b.sweep()
	if calls := b.switched(l, "switched"); !slices.Equal(calls, []string{"power on"}) {
		t.Fatalf("resumed with %v", calls)
	}
}

// The process stops at every place of a restart: the machine ends on, whatever was sent twice.
func TestRentalPowerStoppedAnywhere(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	for n := 1; ; n++ {
		at := 0
		b.engine.step = func() {
			if at++; at == n {
				b.exec(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
			}
		}
		b.power(l, metal.PowerReboot)
		if b.engine.power != "power on" {
			t.Fatalf("place %d: %s, calls %v", n, b.engine.power, b.engine.calls)
		}
		if at < n {
			if n < 6 {
				t.Fatalf("only %d places", n)
			}
			return
		}
	}
}

// A return wins over a power request at any moment, and nothing switches the machine on once the return isolates it.
func TestRentalReturnedWhileSwitching(t *testing.T) {
	b := rentalBench(t)
	for n := 0; ; n++ {
		b.engine.step = func() {}
		l := b.order(fmt.Sprintf("order-%d", n))
		b.delivered(l)
		at := 0
		var r metal.Receipt
		b.engine.step = func() {
			if at++; at == n {
				r = b.giveBack(l)
			}
		}
		b.engine.calls = nil
		if _, err := b.runner.Power(b.ctx, l.ID, "p", metal.PowerReboot, "customer"); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			r = b.giveBack(l)
		}
		b.drain()
		if r.Revision == 0 {
			if n < 6 {
				t.Fatalf("only %d places", n)
			}
			return
		}
		if err := b.runner.SweepForTest(b.ctx); err != nil {
			t.Fatal(err)
		}
		b.back(l, r, 1)
		if closed := slices.Index(b.engine.calls, "port closed"); closed < 0 || slices.Contains(b.engine.calls[closed:], "power on") {
			t.Fatalf("place %d: switched on while it was isolated: %v", n, b.engine.calls)
		}
	}
}

func TestRentalSuspended(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	on := func(state string) { // the port controller's part
		b.exec(`UPDATE metal_ports SET seen=$1`, state)
	}
	suspend := func() []string {
		b.project(project.StatusDisabled)
		on("closed")
		b.engine.calls = nil
		b.sweep()
		return b.switched(l, "switched")
	}

	// One graceful request, never a hard one. A system that ignores it goes on.
	if calls := suspend(); !slices.Equal(calls, []string{"soft power off"}) {
		t.Fatalf("suspended with %v", calls)
	}
	b.sweep()
	b.drain()
	if len(b.engine.calls) != 1 {
		t.Fatalf("asked twice: %v", b.engine.calls)
	}
	if _, err := b.runner.Power(b.ctx, l.ID, "p", metal.PowerOn, "customer"); !errors.Is(err, metal.ErrSuspended) {
		t.Fatalf("started for a suspended project: %v", err)
	}

	// It starts again, but not before its port was read back open.
	b.project(project.StatusEnabled)
	b.engine.calls = nil
	b.sweep()
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := b.read(); h.Step != "switch_on" || !strings.Contains(h.Waiting, "port") || len(b.engine.calls) != 0 {
		t.Fatalf("%+v %v", h, b.engine.calls)
	}
	// Suspended again before that: it still knows that the machine is to run.
	b.project(project.StatusDisabled)
	b.switched(l, "switching_failed")
	b.project(project.StatusEnabled)
	on("customer")
	b.sweep()
	if calls := b.switched(l, "switched"); !slices.Equal(calls, []string{"power on"}) || b.engine.power != "power on" {
		t.Fatalf("resumed with %v, %s", calls, b.engine.power)
	}
	b.sweep()
	b.drain()
	if len(b.engine.calls) != 1 {
		t.Fatalf("started twice: %v", b.engine.calls)
	}

	// The customer switched it off, before the suspension or during it: it stays off.
	for _, during := range []bool{false, true} {
		b.project(project.StatusEnabled)
		b.power(l, metal.PowerOn)
		if !during {
			b.power(l, metal.PowerOff)
		}
		suspend()
		if during {
			b.power(l, metal.PowerOff)
			b.sweep()
			b.drain()
		}
		b.project(project.StatusEnabled)
		on("customer")
		b.engine.calls = nil
		b.sweep()
		b.drain()
		if len(b.engine.calls) != 0 || b.engine.power != "power off" {
			t.Fatalf("started a machine that its customer had stopped (during=%t): %v", during, b.engine.calls)
		}
	}
}

// The agent addresses of the site file bound the work at a site: an order over that takes nothing.
func TestRentalOrdersAreBoundedBySite(t *testing.T) {
	b := rentalBench(t)
	other := newBench(t, b.ctx, b.db, b.store, 2)
	b.exec(`UPDATE metal_machines SET stock_state='available',node_uuid='21259988-4acf-4321-84c3-d364c4ef8054' WHERE id=$1`, other.m.ID)
	b.runner.Network.Last = b.runner.Network.First
	first := b.order("one")
	_, _, err := b.store.ReserveClass(b.ctx, "p", metal.RentalSelection{Site: "site", Class: "standard"}, "nowhere", "customer", "another-node")
	if !errors.Is(err, metal.ErrNoStock) {
		t.Fatalf("rented on a node that was not checked: %v", err)
	}
	b.exec(`UPDATE "pvePublicIp" SET id=id||'x'`) // the one address of these tests is not what is refused
	if _, err := b.try("two"); !errors.Is(err, metal.ErrSiteBusy) {
		t.Fatalf("more work than the site has addresses for: %v", err)
	}
	if m, err := b.store.Machine(b.ctx, other.m.ID); err != nil || m.StockState != metal.StockAvailable {
		// The first order may have taken this one.
		if m, err := b.store.Machine(b.ctx, b.m.ID); err != nil || m.StockState != metal.StockAvailable {
			t.Fatalf("the refused order keeps a machine: %+v %v", m, err)
		}
	}
	if l, err := b.store.BlockingLease(b.ctx, "p"); err != nil || l != first.ID {
		t.Fatalf("%s %v", l, err)
	}
	// A machine with cards waits for a quota that counts them.
	b.exec(`UPDATE metal_machines SET stock_state='available'`)
	b.exec(`INSERT INTO metal_gpu_inventories(machine_id,card_count,evidence_ref,receipt) SELECT id,1,id,'{"data":{"cards":[{}]}}' FROM metal_machines`)
	if _, _, err := b.store.ReserveClass(b.ctx, "p", metal.RentalSelection{Site: "site", Class: "standard"}, "gpu", "customer"); !errors.Is(err, metal.ErrNoStock) {
		t.Fatalf("rented a machine with GPUs: %v", err)
	}
}
