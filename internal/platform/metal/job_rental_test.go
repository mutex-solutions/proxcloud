package metal_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

const sshKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDDXTCoUgU9u0XtNMuHQ9zc2Jl1EqI/bLf1DJ2NxBeLI user@example"

// rentalRows is the billed row, in the transaction of the caller.
type rentalRows struct{ db *pgdoc.DB }

func (r rentalRows) WriteRow(ctx context.Context, l metal.Lease, m metal.Machine, b metal.NetworkBinding, at time.Time) error {
	tx, err := r.db.Tx(ctx)
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO rental_rows VALUES ($1,$2)`, l.ID, at)
	}
	return err
}

func (r rentalRows) ResumeRow(context.Context, metal.Lease, metal.Machine, metal.NetworkBinding, time.Time) error {
	return errors.New("not in these tests")
}

func (r rentalRows) EndRow(ctx context.Context, l metal.Lease, at time.Time) error {
	tx, err := r.db.Tx(ctx)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE rental_rows SET ended=$2 WHERE lease=$1 AND ended IS NULL`, l.ID, at)
	}
	return err
}

// rentalBench is a machine in stock and a project that may rent it.
func rentalBench(t *testing.T) *bench {
	t.Helper()
	b := jobBench(t, 1)
	b.rents()
	b.begin("")
	b.stock(b.drain())
	return b
}

func (b *bench) rents() {
	b.t.Helper()
	metalProject(b.t, b.ctx, b.db, "p")
	if err := b.store.SetProjectLimit(b.ctx, "p", 9); err != nil {
		b.t.Fatal(err)
	}
	if err := b.db.C("pvePublicIp").Ensure(b.ctx); err != nil {
		b.t.Fatal(err)
	}
	b.exec(`CREATE TABLE rental_rows (lease text PRIMARY KEY, started timestamptz NOT NULL, ended timestamptz)`)
	e, r := b.engine, b.runner
	r.Rows, r.DNS, r.Wiring.MTU = rentalRows{b.db}, []string{"192.0.2.53"}, 1450
	r.Images = map[string]ironic.Image{"debian": {Source: "file:///artifacts/os-images/debian.qcow2", SHA256: strings.Repeat("a", 64), Format: "qcow2"}}
	r.Customer = func(_ context.Context, m metal.Machine, n metal.NetworkBinding, off func(context.Context) error) (metal.CustomerPort, error) {
		return fakePort{engine: e, journal: b.store, stage: &b.rental, open: pve.PortCustomer, broken: &b.broken, off: off, spec: pve.MetalPortSpec{LeaseID: n.LeaseID, ProjectID: n.ProjectID, Generation: n.Generation,
			ServiceID: n.ServiceID, Node: m.Identity.ProxmoxNode, ClusterCA: "ca", MAC: m.Identity.DataMAC, WireVLAN: m.Identity.WireVLAN, VNet: n.VNet, CIDR: n.CIDR, IP: n.IP, Gateway: n.Gateway}}, nil
	}
}

func (b *bench) exec(sql string, args ...any) {
	b.t.Helper()
	if _, err := b.db.Pool.Exec(b.ctx, sql, args...); err != nil {
		b.t.Fatal(err)
	}
}

// try reserves the machine, binds the one address of these tests and queues the installation, all or nothing.
func (b *bench) try(request string) (l metal.Lease, err error) {
	in := metal.RentalSelection{Site: "site", Class: "standard", Name: "db-1", Image: "debian", SSHKey: sshKey}
	err = b.db.WithTx(b.ctx, func(ctx context.Context) error {
		if l, _, err = b.store.ReserveClass(ctx, "p", in, request, "customer"); err != nil {
			return err
		}
		if _, _, err := b.store.BindNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve", VNet: "v1", CIDR: "10.1.2.0/24", IP: "10.1.2.9"}, "10.1.2.1", "customer", func(context.Context) error { return nil }); err != nil {
			return err
		}
		m, created, err := b.runner.Install(ctx, l.ID, "customer")
		if err == nil && (!created || m.LeaseID != l.ID) {
			b.t.Errorf("installation %+v, created %t", m, created)
		}
		return err
	})
	return l, err
}

func (b *bench) order(request string) metal.Lease {
	b.t.Helper()
	l, err := b.try(request)
	if err != nil {
		b.t.Fatal(err)
	}
	return l
}

func (b *bench) giveBack(l metal.Lease) metal.Receipt {
	b.t.Helper()
	r, _, err := b.runner.Return(b.ctx, l.ID, "p", "", "customer")
	if err != nil {
		b.t.Fatal(err)
	}
	return r
}

// until runs the job up to a step.
func (b *bench) until(step string) {
	b.t.Helper()
	for range 200 {
		if _, h := b.read(); h.Step == step {
			return
		}
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			b.t.Fatal(err)
		}
	}
	_, h := b.read()
	b.t.Fatalf("the job does not come to %s: %+v %v", step, h, b.engine.calls)
}

func (b *bench) rows(l metal.Lease) (running, ended int) {
	b.t.Helper()
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT count(*) FILTER (WHERE ended IS NULL),count(*) FILTER (WHERE ended IS NOT NULL) FROM rental_rows WHERE lease=$1`, l.ID).Scan(&running, &ended); err != nil {
		b.t.Fatal(err)
	}
	return
}

func (b *bench) steps(l metal.Lease) (out []string) {
	b.t.Helper()
	rr, err := b.store.Receipts(b.ctx, l.ID, 0, 100)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, r := range rr {
		out = append(out, string(r.Delivery.Step)+":"+string(r.Delivery.Phase))
	}
	return
}

func (b *bench) delivered(l metal.Lease) {
	b.t.Helper()
	m, h := b.drain()
	got, err := b.store.Lease(b.ctx, l.ID)
	running, ended := b.rows(l)
	if err != nil || h.Step != "delivered" || h.EndedAt == nil || m.StockState != metal.StockLeased || got.State != metal.HandoverVerified || running != 1 || ended != 0 ||
		b.stage != pve.PortClosed || b.rental != pve.PortCustomer || b.engine.power != "power on" {
		b.t.Fatalf("not delivered: %+v\n%+v\n%+v %v\nrows %d %d, ports %s %s, power %s, calls %v", got, m, h, err, running, ended, b.stage, b.rental, b.engine.power, b.engine.calls)
	}
}

// back says that the rental left nothing: the machine is stock, its address is free and its charge ended at the return.
func (b *bench) back(l metal.Lease, returned metal.Receipt, rows int) {
	b.t.Helper()
	b.stock(b.drain())
	got, err := b.store.Lease(b.ctx, l.ID)
	if err != nil || got.State != metal.Returned || b.rental != pve.PortClosed || b.engine.deploy != nil {
		b.t.Fatalf("not back: %+v %v, port %s, calls %v", got, err, b.rental, b.engine.calls)
	}
	running, ended := b.rows(l)
	var at time.Time
	if rows == 1 {
		if err := b.db.Pool.QueryRow(b.ctx, `SELECT ended FROM rental_rows WHERE lease=$1`, l.ID).Scan(&at); err != nil || !at.Equal(returned.RecordedAt) {
			b.t.Fatalf("the charge ended at %s, the return was at %s: %v", at, returned.RecordedAt, err)
		}
	}
	var held int
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT (SELECT count(*) FROM "pvePublicIp")+(SELECT count(*) FROM metal_maintenance WHERE ended_at IS NULL)+(SELECT count(*) FROM metal_network_bindings WHERE port_identity IS NOT NULL)`).Scan(&held); err != nil || held != 0 || running != 0 || ended != rows {
		b.t.Fatalf("%d holds left, rows %d %d: %v", held, running, ended, err)
	}
}

func count(calls []string, what string) (n int) {
	for _, c := range calls {
		if c == what {
			n++
		}
	}
	return
}

func TestRentalInstalledAndReturned(t *testing.T) {
	b := rentalBench(t)
	b.engine.calls = nil
	l := b.order("order-1")
	if m, created, err := b.runner.Install(b.ctx, l.ID, "customer"); err != nil || created || m.LeaseID != l.ID {
		t.Fatalf("a repeat is new work: %+v %t %v", m, created, err)
	}
	b.delivered(l)
	want := []string{"patch", "port closed", "clone", "port service", "inspect", "provide", "assign", "active", "power off", "port closed", "port closed", "clone", "port customer", "power on"}
	if !slices.Equal(b.engine.calls, want) {
		t.Fatalf("calls %v\nwant  %v", b.engine.calls, want)
	}
	info := fmt.Sprint(b.engine.node["instance_info"])
	drive := fmt.Sprint(b.engine.deploy["configdrive"])
	if b.engine.node["instance_uuid"] != metal.DeliveryInstance(l.ID, l.Generation) || !strings.Contains(info, "serial:"+b.m.Identity.DiskSerials[0]) || !strings.Contains(info, "image_checksum:aaaa") ||
		!strings.Contains(drive, "hostname:db-1") || !strings.Contains(drive, "mtu:1450") || strings.Contains(drive, "192.0.2.2") {
		t.Fatalf("installed %s with %s", info, drive)
	}
	if _, _, err := b.runner.Return(b.ctx, l.ID, "other", "", "customer"); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("another project's return: %v", err)
	}
	b.engine.calls, b.engine.media = nil, true // by the customer, from the machine's own BMC interface
	r := b.giveBack(l)
	if again, created, err := b.runner.Return(b.ctx, l.ID, "p", "", "customer"); err != nil || created || again.Revision != r.Revision {
		t.Fatalf("a repeat is a second return: %+v %t %v", again, created, err)
	}
	b.back(l, r, 1)
	want = []string{"port closed", "soft power off", "power off", "port closed", "eject", "deleted", "patch", "manage", "port closed", "clone", "port service", "inspect", "clean", "inspect", "port closed"}
	if !slices.Equal(b.engine.calls, want) {
		t.Fatalf("calls %v\nwant  %v", b.engine.calls, want)
	}
	steps := []string{"prepare_handoff:awaiting_boot_proof", "confirm_delivery:delivered", "request_return:return_held", "confirm_isolation:isolated", "return_to_stock:returned"}
	if got := b.steps(l); !slices.Equal(got, steps) {
		t.Fatalf("receipts %v", got)
	}
	rr, err := b.store.Receipts(b.ctx, l.ID, 0, 100)
	if err != nil || rr[1].RecordedBy != "system:metal" || rr[1].Delivery.Proof.IP != "10.1.2.9" || len(rr[4].Delivery.Proof.SanitizationRefs) != 2 {
		t.Fatalf("receipts %+v %v", rr, err)
	}
}

// Order, delivery, return and clean, again and again. Each time the process stops at the next of all its places, before
// or after an effect. The rental is delivered once and the machine is cleaned once.
func TestRentalJobStoppedAnywhere(t *testing.T) {
	b := rentalBench(t)
	cycles := 0
	for stopped := true; stopped; cycles++ {
		b.engine.calls = nil
		at := 0
		stopped = false
		b.engine.step = func() {
			if b.engine.power == "power on" && b.rental == pve.PortCustomer && !slices.Contains(b.engine.calls, "power on") {
				t.Error("the machine is on in the project's network before the power-on")
			}
			if b.stage != pve.PortClosed && b.rental != pve.PortClosed {
				t.Error("two port VMs are open")
			}
			if at++; at == cycles+1 {
				stopped = true
				b.exec(`UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`)
			}
		}
		l := b.order(fmt.Sprintf("order-%d", cycles))
		b.delivered(l)
		b.back(l, b.giveBack(l), 1)
		if len(b.steps(l)) != 5 || count(b.engine.calls, "active") != 1 || count(b.engine.calls, "clean") != 1 || count(b.engine.calls, "power on") != 1 {
			t.Fatalf("cycle %d: %v %v", cycles, b.steps(l), b.engine.calls)
		}
	}
	if cycles < 21 {
		t.Fatalf("only %d cycles", cycles)
	}
}

// A return that is authorized at any moment of the installation cancels it, and nothing is charged.
func TestRentalCancelledAnywhere(t *testing.T) {
	b := rentalBench(t)
	for n := 1; ; n++ {
		b.engine.calls = nil
		at := 0
		var l metal.Lease
		var r metal.Receipt
		b.engine.step = func() {
			if at++; at == n {
				r = b.giveBack(l)
			}
		}
		l = b.order(fmt.Sprintf("order-%d", n))
		b.drain()
		if r.Revision == 0 {
			if n < 15 {
				t.Fatalf("only %d places", n)
			}
			return
		}
		b.back(l, r, 0)
	}
}

func TestRentalInstallFails(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*bench)
		reason  string
	}{
		// The engine stopped between the power-off and its record of it: it would switch the machine on again.
		"deploy failed": {func(b *bench) { b.engine.fail["active"] = "deploy failed" }, "the installation failed. Entry event-"},
		"other disk": {func(b *bench) {
			b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdc", Serial: "other"})
		}, `disk "other" is not enrolled`},
		"switched on early": {func(b *bench) {
			b.until("install_power_off")
			b.engine.power, b.engine.node["power_state"] = "power on", "power on"
		}, "on before its network was ready"},
		"switched on before the attach": {func(b *bench) {
			b.until("install_attach")
			b.engine.power, b.engine.node["power_state"] = "power on", "power on"
		}, "on before its network was ready"},
		"silent": {func(b *bench) {
			b.engine.silent = true
			b.until("install_first_boot")
			b.exec(`UPDATE metal_maintenance SET progress=progress||'{"since":"2026-01-01T00:00:00Z"}' WHERE ended_at IS NULL`)
		}, "install_first_boot took longer than 10m0s: the installed system to use its address"},
	} {
		t.Run(name, func(t *testing.T) {
			b := rentalBench(t)
			b.engine.calls = nil
			l := b.order("order")
			tc.prepare(b)
			was := len(b.engine.calls)
			m, h := b.drain()
			got, _ := b.store.Lease(b.ctx, l.ID)
			running, ended := b.rows(l)
			if m.StockState != metal.StockQuarantined || !strings.Contains(h.Reason, tc.reason) || got.State != metal.Quarantined || running+ended != 0 || b.engine.power != "power off" || b.stage != pve.PortClosed || b.rental != pve.PortClosed {
				t.Fatalf("%+v\n%+v\n%+v\nrows %d %d, power %s, ports %s %s, calls %v", got, m, h, running, ended, b.engine.power, b.stage, b.rental, b.engine.calls)
			}
			if i := slices.Index(b.engine.calls, "active"); i >= 0 {
				was = max(was, i+1)
			}
			if tc.reason[0] != 'd' && b.engine.calls[was] != "power off" {
				t.Fatalf("the power off is not the first act: %v", b.engine.calls[was:])
			}
			// Every hold stays until the return is authorized and the operator releases the machine.
			if id, err := b.store.BlockingLease(b.ctx, "p"); err != nil || id != l.ID {
				t.Fatalf("hold %q %v", id, err)
			}
			if _, _, err := b.runner.Begin(b.ctx, b.m.ID, "OPS-1", "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "Return lease "+l.ID) {
				t.Fatalf("released an assigned machine: %v", err)
			}
			r := b.giveBack(l)
			if err := b.runner.SweepForTest(b.ctx); err != nil {
				t.Fatal(err)
			}
			if m, _ := b.drain(); m.StockState != metal.StockQuarantined {
				t.Fatalf("a return released the quarantine: %+v", m)
			}
			b.engine.fail, b.engine.silent, b.engine.disks = map[string]string{}, false, b.engine.disks[:2]
			b.begin("OPS-1")
			b.begin("OPS-1")
			b.back(l, r, 0)
			if slices.Contains(b.engine.calls, "power on") != (name == "silent") {
				t.Fatalf("calls %v", b.engine.calls)
			}
		})
	}
}

// The engine's record can say off while the machine is on. Only its answer to a new request counts.
func TestRentalPowerRecordIsStale(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.until("install_power_off")
	b.engine.power = "power on" // and power_state still says off
	b.delivered(l)
}

// seenPort calls look before each sample of the wire.
type seenPort struct {
	metal.CustomerPort
	look func()
}

func (p seenPort) Seen(ctx context.Context) (bool, bool, error) {
	p.look()
	return p.CustomerPort.Seen(ctx)
}

func TestRentalWaitsForItsProject(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.until("install_disconnect")
	status := func(s string) {
		if _, err := b.db.C("project").SetByID(b.ctx, "p", pgdoc.M{"status": s}, nil); err != nil {
			t.Fatal(err)
		}
	}
	status(project.StatusDisabled)
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := b.read(); h.Step != "install_disconnect" || !strings.Contains(h.Waiting, "the project is not enabled") || b.engine.power != "power off" || b.rental != pve.PortClosed {
		t.Fatalf("%+v", h)
	}
	b.exec(`UPDATE metal_maintenance SET progress=progress||'{"since":"2026-01-01T00:00:00Z"}' WHERE ended_at IS NULL`) // a long time
	status(project.StatusEnabled)
	b.until("install_first_boot")

	// Disabled in the last moment of the first boot, and for longer than that may take: the good installation waits.
	late := func() {
		b.exec(`UPDATE metal_maintenance SET progress=progress||'{"since":"2026-01-01T00:00:00Z"}' WHERE ended_at IS NULL`)
	}
	late()
	customer := b.runner.Customer
	b.runner.Customer = func(ctx context.Context, m metal.Machine, n metal.NetworkBinding, off func(context.Context) error) (metal.CustomerPort, error) {
		p, err := customer(ctx, m, n, off)
		return seenPort{p, func() { status(project.StatusDisabled) }}, err
	}
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
		if _, h := b.read(); h.Step != "install_first_boot" || !strings.Contains(h.Waiting, "the project is not enabled") || b.engine.power != "power on" || b.rental != pve.PortCustomer {
			t.Fatalf("%+v, power %s, port %s", h, b.engine.power, b.rental)
		}
		if running, ended := b.rows(l); running+ended != 0 {
			t.Fatal("charged before the delivery")
		}
		late()
	}
	b.runner.Customer = customer
	status(project.StatusEnabled)
	b.delivered(l)
	status(project.StatusDisabled)
	b.back(l, b.giveBack(l), 1)
}

func TestRentalReturnGoesToQuarantine(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*bench)
		reason  string
	}{
		"power cut in the erase": {func(b *bench) { b.engine.fail["clean"] = "clean failed" }, "the erase failed"},
		"disk missing":           {func(b *bench) { b.engine.disks = b.engine.disks[1:] }, "is missing"},
		"other firmware":         {func(b *bench) { b.engine.firmware = "6.6" }, `the machine changed during the rental: firmware bios was "1.0" and is "6.6"`},
		"record lost":            {func(b *bench) { b.engine.node = nil }, "the engine lost its record"},
	} {
		t.Run(name, func(t *testing.T) {
			b := rentalBench(t)
			l := b.order("order")
			b.delivered(l)
			r := b.giveBack(l)
			disks := slices.Clone(b.engine.disks)
			tc.prepare(b)
			for range 200 {
				if m, _ := b.read(); m.StockState == metal.StockQuarantined {
					break
				}
				if _, h := b.read(); h.Step == "quarantine_power_off" && b.engine.node == nil {
					b.exec(`UPDATE metal_maintenance SET progress=progress||'{"since":"2026-01-01T00:00:00Z"}' WHERE ended_at IS NULL`)
				}
				if _, err := b.runner.RunOnce(b.ctx); err != nil {
					t.Fatal(err)
				}
			}
			m, h := b.drain()
			got, _ := b.store.Lease(b.ctx, l.ID)
			running, _ := b.rows(l)
			id, err := b.store.BlockingNetwork(b.ctx, "pve", "v1")
			if m.StockState != metal.StockQuarantined || !strings.Contains(h.Reason, tc.reason) || got.State != metal.Quarantined || running != 0 || err != nil || id != l.ID || b.stage != pve.PortClosed || b.rental != pve.PortClosed {
				t.Fatalf("%+v\n%+v\n%+v\nrunning %d, hold %q %v, calls %v", got, m, h, running, id, err, b.engine.calls)
			}
			b.engine.fail, b.engine.disks = map[string]string{}, disks
			if b.engine.node == nil {
				b.engine.power, b.engine.creates, b.engine.ports = "power off", 0, map[string]map[string]any{} // by the operator
			}
			b.begin("OPS-1")
			b.back(l, r, 1)
		})
	}
}

// A rental that never got an address has no customer port to close, and its return still ends in stock.
func TestRentalReturnedWithoutAnAddress(t *testing.T) {
	b := rentalBench(t)
	l, _, err := b.store.ReserveClass(b.ctx, "p", metal.RentalSelection{Site: "site", Class: "standard"}, "order", "customer")
	if err != nil {
		t.Fatal(err)
	}
	b.runner.Customer = nil // must not be asked
	b.back(l, b.giveBack(l), 0)
}

// The first authorized return ends the charge even when its job cannot start yet.
func TestRentalReturnIsRecordedBeforeItsJob(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	b.exec(`INSERT INTO metal_worker_intents (id,lease_id,generation,project_id,service_id,cluster_id,app_uid,receipt) VALUES ('w',$1,$2,'p','pve','c','u','{}')`, l.ID, l.Generation)
	r := b.giveBack(l)
	if running, ended := b.rows(l); running != 0 || ended != 1 {
		t.Fatalf("rows %d %d", running, ended)
	}
	if err := b.runner.SweepForTest(b.ctx); err != nil {
		t.Fatal(err)
	}
	b.engine.calls = nil
	if m, _ := b.drain(); m.StockState != metal.StockCleaning || len(b.engine.calls) != 0 {
		t.Fatalf("the return began before the worker was detached: %+v %v", m, b.engine.calls)
	}
	b.exec(`UPDATE metal_worker_intents SET cancelled='{}'`)
	b.runner.Network.Last = b.runner.Network.First
	b.exec(`UPDATE metal_maintenance SET address='192.0.2.20',ended_at=NULL WHERE lease_id=$1`, l.ID) // the only agent address
	b.exec(`UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE lease_id=$1`, l.ID)
	if err := b.runner.SweepForTest(b.ctx); err != nil {
		t.Fatal(err)
	}
	b.back(l, r, 1)
}

// A customer returns a rental that a port fault has cut off, before the sweep came to it: the charge ends at the fault.
func TestRentalReturnedAfterAPortFault(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	if _, err := b.store.SavePort(b.ctx, l.ID, metal.PortCheck{Seen: metal.PortClosed, Fault: "changed", Drift: true}); err != nil {
		t.Fatal(err)
	}
	r := b.giveBack(l)
	var ended, fault time.Time
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT (SELECT ended FROM rental_rows WHERE lease=$1),(SELECT min(recorded_at) FROM metal_receipts WHERE lease_id=$1 AND state='quarantined')`, l.ID).Scan(&ended, &fault); err != nil ||
		!ended.Equal(fault) || !fault.Before(r.RecordedAt) {
		t.Fatalf("the charge ended at %s, the fault was at %s, the return at %s: %v", ended, fault, r.RecordedAt, err)
	}
}

// The engine lost its database. The rental gets its record back while it runs, and nothing else goes on until then.
func TestRentalAdoptedAfterTheEngineLostIt(t *testing.T) {
	b := rentalBench(t)
	l := b.order("order")
	b.delivered(l)
	if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != 0 {
		t.Fatalf("%v %v", b.runner.Disagreements(), err)
	}
	b.engine.node, b.engine.ports, b.engine.creates = nil, map[string]map[string]any{}, 0

	other := newBench(t, b.ctx, b.db, b.store, 2)
	other.engine = b.engine // one engine for the site
	other.runner = b.runner
	other.begin("")
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := other.read(); h.Step != "enroll" || !strings.Contains(h.Waiting, "on hold") {
		t.Fatalf("%+v", h)
	}
	if d := b.runner.Disagreements(); len(d) != 1 || !strings.Contains(d[0], b.m.ID) || !strings.Contains(d[0], "Adopt it") {
		t.Fatalf("%v", d)
	}
	if _, err := b.try("held"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("ordered while the site is on hold: %v", err)
	}
	b.exec(`UPDATE durable_job SET next_at=clock_timestamp()+interval '1 hour' WHERE key LIKE $1`, other.m.ID+"/%")

	b.engine.calls = nil
	b.engine.fail["adopt"] = "adopt failed"
	if _, _, err := b.runner.Adopt(b.ctx, other.m.ID, "OPS-1", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("adopted a machine without a rental: %v", err)
	}
	for i, end := range []string{"adoption_failed", "adopted"} {
		if _, created, err := b.runner.Adopt(b.ctx, b.m.ID, fmt.Sprintf("OPS-%d", i), "operator"); err != nil || !created {
			t.Fatal(created, err)
		}
		if m, h := b.drain(); h.Step != end || h.EndedAt == nil || m.StockState != metal.StockLeased {
			t.Fatalf("%+v %+v %v", m, h, b.engine.calls)
		}
		b.engine.fail = map[string]string{}
	}
	if want := []string{"manage", "assign", "adopt", "manage", "assign", "adopt"}; !slices.Equal(b.engine.calls, want) || b.engine.power != "power on" || b.rental != pve.PortCustomer {
		t.Fatalf("calls %v, power %s, port %s", b.engine.calls, b.engine.power, b.rental)
	}
	if running, _ := b.rows(l); running != 1 || len(b.steps(l)) != 2 {
		t.Fatalf("the rental changed: %v", b.steps(l))
	}
	if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != 0 {
		t.Fatalf("%v %v", b.runner.Disagreements(), err)
	}
	b.exec(`DELETE FROM durable_job WHERE key LIKE $1`, other.m.ID+"/%")
	b.exec(`UPDATE metal_maintenance SET ended_at=clock_timestamp() WHERE machine_id=$1`, other.m.ID)
	b.back(l, b.giveBack(l), 1)
}

// The portal's database was restored: the engine serves an assignment, or has a machine, that is unknown here.
func TestRentalRecordsOfARestoredPortal(t *testing.T) {
	b := rentalBench(t)
	b.engine.node["instance_uuid"] = uuid.NewString()
	if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != 1 {
		t.Fatalf("%v %v", b.runner.Disagreements(), err)
	}
	if _, err := b.try("order"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("ordered: %v", err)
	}
	b.engine.node["instance_uuid"], b.engine.node["uuid"] = nil, uuid.NewString()
	if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != 2 {
		t.Fatalf("%v %v", b.runner.Disagreements(), err)
	}
	// The other way round, stock that the engine forgot is prepared again on the operator's word.
	b.engine.node, b.engine.ports, b.engine.creates = nil, map[string]map[string]any{}, 0
	b.begin("OPS-1")
	b.stock(b.drain())
	if d := b.runner.Disagreements(); len(d) != 0 {
		t.Fatal(d)
	}
}

// An operator's machine may have any name at the engine, during its lease and after its retirement.
func TestRentalRecordsOfAnOperatorsMachine(t *testing.T) {
	b := rentalBench(t)
	m := metalEnroll(t, b.ctx, b.store, 2)
	b.exec(`UPDATE metal_machines SET node_uuid=$2 WHERE id=$1`, m.ID, uuid.NewString())
	b.engine.named = "rack-7"
	differ := func(want int) {
		t.Helper()
		if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != want {
			t.Fatalf("%v %v, want %d", b.runner.Disagreements(), err, want)
		}
	}
	differ(1)
	metalProject(t, b.ctx, b.db, "stage-a")
	l, _, err := b.store.Reserve(b.ctx, metal.Reservation{ProjectID: "stage-a", MachineID: m.ID, RequestID: "req", ApprovalRef: "ok"}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	differ(0)
	b.exec(`UPDATE metal_leases SET assignment_state='retired' WHERE id=$1`, l.ID)
	differ(0)
}

func TestRentalOrderIsChecked(t *testing.T) {
	b := rentalBench(t)
	good := metal.RentalSelection{Site: "site", Class: "standard", Name: "db-1", Image: "debian", SSHKey: sshKey}
	for i, change := range []func(*metal.RentalSelection){func(o *metal.RentalSelection) { o.Name = "-x" }, func(o *metal.RentalSelection) { o.Image = "other" }, func(o *metal.RentalSelection) { o.SSHKey = "ssh-rsa" }} {
		o := good
		change(&o)
		err := b.db.WithTx(b.ctx, func(ctx context.Context) error {
			l, _, err := b.store.ReserveClass(ctx, "p", o, fmt.Sprint("bad-", i), "customer")
			if err != nil {
				return err
			}
			if _, _, err := b.runner.Install(ctx, l.ID, "customer"); !errors.Is(err, metal.ErrConflict) {
				t.Errorf("installed without an address: %v", err)
			}
			if _, _, err := b.store.BindNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve", VNet: "v1", CIDR: "10.1.2.0/24", IP: "10.1.2.9"}, "10.1.2.1", "customer", func(context.Context) error { return nil }); err != nil {
				return err
			}
			_, _, err = b.runner.Install(ctx, l.ID, "customer")
			return err
		})
		if !errors.Is(err, metal.ErrInvalid) {
			t.Errorf("order %d: %v", i, err)
		}
	}
	if m, _ := b.read(); m.StockState != metal.StockAvailable {
		t.Fatalf("a refused order keeps the machine: %+v", m)
	}
}

// An operator-run lease records its return, too, before the worker on it is detached. The worker's hold can then still
// be cancelled, and only after that, and with its port confirmed closed, the machine can be isolated.
func TestDedicatedReturnBeforeWorkerDetach(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	if err := durablejobs.New(db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	metalProject(t, ctx, db, "p")
	m := metalEnroll(t, ctx, s, 1)
	l, _, err := s.Reserve(ctx, metal.Reservation{ProjectID: "p", MachineID: m.ID, RequestID: "req", ApprovalRef: "ok"}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.BindNetwork(ctx, l.ID, metal.NetworkRequest{ProjectID: "p", Generation: l.Generation, Revision: l.Revision, ServiceID: "pve", VNet: "v1", CIDR: "10.1.2.0/24", IP: "10.1.2.9"}, "10.1.2.1", "operator", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	node := uuid.NewString()
	in := metal.WorkerIntentRequest{WorkerCheck: metal.WorkerCheck{ProjectID: "p", ClusterRowID: "row", Generation: l.Generation, Revision: 4}, ApplicationUID: "app", RequestID: "w"}
	intent := metal.WorkerIntent{WorkerIntentRequest: in, LeaseID: l.ID, MachineID: m.ID}
	for sql, args := range map[string][]any{
		`UPDATE metal_leases SET assignment_state='offline_handover_verified',revision=5 WHERE id=$1`:                                                          {l.ID},
		`UPDATE metal_machines SET node_uuid=$2 WHERE id=$1`:                                                                                                   {m.ID, node},
		`INSERT INTO metal_ports (lease_id,wanted,seen,checked_at) VALUES ($1,'customer','customer',now())`:                                                    {l.ID},
		`INSERT INTO metal_deliveries VALUES ($1,'site',$2,$3,'delivered')`:                                                                                    {l.ID, node, metal.DeliveryInstance(l.ID, l.Generation)},
		`INSERT INTO metal_worker_intents (id,lease_id,generation,project_id,service_id,cluster_id,app_uid,receipt) VALUES ('w',$1,$2,'p','pve','c','app',$3)`: {l.ID, l.Generation, intent},
	} {
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	c, err := metal.NewDeliveryController(s, "site", noEngine{})
	if err != nil {
		t.Fatal(err)
	}
	command := metal.DeliveryRequest{Step: metal.RequestReturn, IronicRequest: metal.IronicRequest{ProjectID: "p", MachineID: m.ID, Generation: l.Generation, Revision: 5, NodeUUID: node, EvidenceRef: "OPS-1"}}
	set := func(state metal.WorkerState) {
		if _, err := db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET state=$1`, state); err != nil {
			t.Fatal(err)
		}
	}
	set(metal.WorkerActive) // a node can be drained only while its port is open
	if _, _, err := c.Advance(ctx, l.ID, command, "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "worker-intents/w/detach") {
		t.Fatalf("the return of a node: %v", err)
	}
	set(metal.WorkerPlanned)
	r, applied, err := c.Advance(ctx, l.ID, command, "operator")
	if err != nil || !applied || r.State != metal.Returning || r.RecordedAt.IsZero() {
		t.Fatalf("return with a worker: %+v %t %v", r, applied, err)
	}
	if p, err := s.Port(ctx, l.ID); err != nil || p.Wanted != metal.PortClosed || p.Verified {
		t.Fatalf("the return leaves the port open: %+v %v", p, err)
	}
	command.Step, command.Revision, command.EvidenceRef = metal.ConfirmIsolation, 6, "OPS-2"
	command.Proof = &metal.DeliveryProof{Identity: m.Identity, PowerOffRef: "off", IsolationRef: "gone", WirePolicyRef: "wire"}
	if _, _, err := c.Advance(ctx, l.ID, command, "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("isolated with a worker: %v", err)
	}
	if _, applied, err := s.CancelWorkerIntent(ctx, l.ID, metal.CancelWorkerIntent{WorkerIntentRequest: in, NeverJoinedRef: "OPS-3", NoAccessRef: "OPS-4"}, "operator"); err != nil || !applied {
		t.Fatalf("the worker's hold stays for ever: %t %v", applied, err)
	}
	command.Revision = 7
	if _, _, err := c.Advance(ctx, l.ID, command, "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "the port is not confirmed closed") {
		t.Fatalf("isolated with an open port: %v", err)
	}
	if _, err := s.SavePort(ctx, l.ID, metal.PortCheck{Seen: metal.PortClosed}); err != nil {
		t.Fatal(err)
	}
	if _, applied, err := c.Advance(ctx, l.ID, command, "operator"); err != nil || !applied {
		t.Fatalf("not judged with a closed port: %t %v", applied, err)
	}
}

type noEngine struct{}

func (noEngine) AssignedNode(context.Context, string) (ironic.Node, string, error) {
	return ironic.Node{}, "", ironic.ErrRead
}
