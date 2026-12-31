package metal_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func (b *bench) correct(change func(*metal.Correction)) error {
	b.t.Helper()
	m, err := b.store.Machine(b.ctx, b.m.ID)
	if err != nil {
		b.t.Fatal(err)
	}
	in := metal.Correction{Enrollment: metal.Enrollment{Identity: m.Identity, QualificationRef: "OPS-FIX"}}
	in.Identity.DiskSerials = slices.Clone(m.Identity.DiskSerials)
	change(&in)
	before, after, err := b.store.CorrectIdentity(b.ctx, m.ID, in)
	if err == nil {
		if before.Identity.Serial != m.Identity.Serial || after.QualificationRef != "OPS-FIX" {
			b.t.Fatalf("corrected %+v to %+v", before, after)
		}
		b.m = after
	}
	return err
}

func (b *bench) refuse(what string, err error, why string) {
	b.t.Helper()
	if !errors.Is(err, metal.ErrConflict) && !errors.Is(err, metal.ErrInvalid) || !strings.Contains(err.Error(), why) {
		b.t.Fatalf("%s: %v, want %q", what, err, why)
	}
}

// A replaced system disk: only the corrected record lets the machine out of quarantine.
func TestMachineIdentityCorrected(t *testing.T) {
	b := jobBench(t, 1)
	other := metalEnroll(t, b.ctx, b.store, 2)
	if err := b.correct(func(c *metal.Correction) { c.Identity.WireVLAN = 2999 }); err != nil {
		t.Fatalf("never prepared: %v", err)
	}
	old := b.m.Identity.DiskSerials[0]
	b.engine.disks[0].Serial = "disk-new"
	b.begin("")
	b.refuse("preparing", b.correct(func(*metal.Correction) {}), "is preparing")
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined {
		t.Fatalf("%+v", m)
	}
	disk := func(c *metal.Correction) { c.Identity.DiskSerials[0] = "disk-new" }
	b.refuse("no system disk", b.correct(disk), "root_disk")
	b.refuse("another machine's disk", b.correct(func(c *metal.Correction) { c.Identity.DiskSerials[1] = other.Identity.DiskSerials[1] }), "")
	b.refuse("another site", b.correct(func(c *metal.Correction) { c.Identity.Site = "elsewhere" }), "site")
	if err := b.correct(func(c *metal.Correction) { disk(c); c.RootDisk = "disk-new" }); err != nil {
		t.Fatal(err)
	}
	b.begin("OPS-1")
	b.stock(b.drain())
	if m, _ := b.read(); m.RootDisk != "disk-new" {
		t.Fatalf("%+v", m)
	}
	b.refuse("in stock", b.correct(func(*metal.Correction) {}), "is available")
	in := metalEnrollment(3)
	in.Identity.DiskSerials[0] = old // free again
	if _, err := b.store.Enroll(b.ctx, in, "operator"); err != nil {
		t.Fatal(err)
	}
}

// brokenReturn is a rental whose return is held because a disk of the machine is gone.
func brokenReturn(t *testing.T) (*bench, metal.Lease, metal.Receipt) {
	t.Helper()
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	r, _, err := b.runner.Return(b.ctx, l.ID, "p", "OPS-RETURN", "operator")
	if err != nil {
		t.Fatal(err)
	}
	b.engine.disks = b.engine.disks[:1]
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined {
		t.Fatalf("%+v", m)
	}
	return b, l, r
}

// A return goes on with the disks that are left, and with a new network card once its old engine record is gone.
func TestRentalReturnedAfterACorrection(t *testing.T) {
	b, l, _ := brokenReturn(t)
	b.refuse("another system behind the BMC", b.correct(func(c *metal.Correction) { c.Identity.SystemID = "2" }), "system ID")
	if err := b.correct(func(c *metal.Correction) {
		c.Identity.DiskSerials, c.Identity.DataMAC, c.RootDisk = []string{b.engine.disks[0].Serial}, "02:00:00:00:00:99", b.engine.disks[0].Serial
	}); err != nil {
		t.Fatal(err)
	}
	b.engine.mac = "02:00:00:00:00:99"
	b.begin("OPS-1")
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, "Delete the engine's node") {
		t.Fatalf("%+v", m)
	}
	b.engine.node, b.engine.power, b.engine.ports, b.engine.deploy = nil, "power off", map[string]map[string]any{}, nil
	b.begin("OPS-2")
	m, h := b.drain()
	got, err := b.store.Lease(b.ctx, l.ID)
	if err != nil || got.State != metal.Returned || m.StockState != metal.StockAvailable || len(h.Disks) != 1 || h.Disks[b.engine.disks[0].Serial].EraseRef == "" {
		t.Fatalf("%+v %v\n%+v\n%+v", got, err, m, h)
	}
}

// Writing a machine off ends the rental that waits for it and leaves no hold, and its place can be used again.
func TestMachineRetired(t *testing.T) {
	b, l, _ := brokenReturn(t)
	retire := func(ref string) (metal.Machine, bool, error) {
		return b.store.RetireMachine(b.ctx, b.m.ID, ref, "operator")
	}
	_, _, err := retire("OPS-RETURN")
	b.refuse("a used reference", err, "OPS-RETURN")
	b.exec(`UPDATE metal_maintenance SET progress=progress||'{"step":"quarantine_isolate"}' WHERE ended_at IS NULL`)
	_, _, err = retire("OPS-GONE")
	b.refuse("not isolated", err, "still being isolated")
	b.exec(`UPDATE metal_maintenance SET progress=progress||'{"step":"quarantined"}' WHERE ended_at IS NULL`)

	m, applied, err := retire("OPS-GONE")
	if err != nil || !applied || m.StockState != metal.StockRetired {
		t.Fatalf("%+v %t %v", m, applied, err)
	}
	if again, applied, err := retire("OPS-GONE"); err != nil || applied || again.StockReason != m.StockReason {
		t.Fatalf("a repeat: %+v %t %v", again, applied, err)
	}
	got, err := b.store.Lease(b.ctx, l.ID)
	blocking, err2 := b.store.BlockingLease(b.ctx, "p")
	steps := b.steps(l)
	var held int
	err3 := b.db.Pool.QueryRow(b.ctx, `SELECT (SELECT count(*) FROM "pvePublicIp")+(SELECT count(*) FROM metal_maintenance WHERE ended_at IS NULL)+(SELECT count(*) FROM metal_machines WHERE bmc_secret<>'')`).Scan(&held)
	if err := errors.Join(err, err2, err3); err != nil || got.State != metal.Returned || blocking != "" || held != 0 || steps[len(steps)-1] != "write_off:returned" {
		t.Fatalf("%+v, blocked by %q, %d holds, %v, %v", got, blocking, held, steps, err)
	}
	if _, _, err := b.runner.Begin(b.ctx, b.m.ID, "OPS-2", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("released a retired machine: %v", err)
	}
	// The engine's old record, which can still name the rental, does not stop the site.
	b.engine.node["instance_uuid"] = metal.DeliveryInstance(l.ID, l.Generation)
	if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != 0 {
		t.Fatalf("%v %v", b.runner.Disagreements(), err)
	}
	if err := b.store.Ensure(b.ctx); err != nil {
		t.Fatal(err)
	}
	if m, err := b.store.Enroll(b.ctx, metalEnrollment(1), "operator"); err != nil || m.StockState != metal.StockEnrolled {
		t.Fatalf("the same place, switch port and disks: %+v %v", m, err)
	}
}

// A machine that a customer or a job has is neither corrected nor retired.
func TestMachineInUseIsNotRetired(t *testing.T) {
	b := rentalBench(t)
	check := func(why string) {
		t.Helper()
		b.refuse("corrected", b.correct(func(*metal.Correction) {}), why)
		_, _, err := b.store.RetireMachine(b.ctx, b.m.ID, "OPS-1", "operator")
		b.refuse("retired", err, why)
	}
	check("is available")
	l := b.order("order")
	b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdc", Serial: "other"})
	check("Return lease " + l.ID)
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || b.rental != pve.PortClosed {
		t.Fatalf("%+v", m)
	}
	check("Return lease " + l.ID) // quarantined, and the return is not authorized yet
	b.giveBack(l)
	if _, applied, err := b.store.RetireMachine(b.ctx, b.m.ID, "OPS-1", "operator"); err != nil || !applied {
		t.Fatal(applied, err)
	}

	m := metalEnroll(t, b.ctx, b.store, 2)
	metalProject(t, b.ctx, b.db, "stage-a")
	d, _, err := b.store.Reserve(b.ctx, metal.Reservation{ProjectID: "stage-a", MachineID: m.ID, RequestID: "req", ApprovalRef: "ok"}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	b.m = m
	check("Return lease " + d.ID)
}
