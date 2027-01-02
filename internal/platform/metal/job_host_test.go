package metal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type testFleet []metal.Member

func (f testFleet) Read(context.Context) ([]metal.Member, error) { return f, nil }

const hostLogin = "host-login-write-only"

func hostBench(t *testing.T) (*bench, metal.NewHost, *bytes.Buffer) {
	t.Helper()
	b := jobBench(t, 1)
	b.runner.Hosts = &metal.HostSite{CIDR: "198.51.100.0/24", Gateway: "198.51.100.1"}
	b.runner.Fleet = testFleet{{ServiceID: "pve", Node: "member", Address: "198.51.100.2"}}
	b.runner.Port, b.runner.Qualified = nil, nil
	b.runner.Network = metal.ServiceNetwork{}
	log := new(bytes.Buffer)
	b.runner.Log = slog.New(slog.NewTextHandler(log, nil))
	b.store.SetMaintainer(b.runner)
	providers := b.db.C("externalService")
	if err := providers.Ensure(b.ctx); err != nil {
		t.Fatal(err)
	}
	network := pgdoc.M{"isolation": pve.IsolationEVPN, "cidrPool": "192.0.2.0/24", "zones": pgdoc.M{"tenant": pgdoc.M{"kind": "evpn"}}}
	if _, err := providers.InsertOne(b.ctx, pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "proxmox", "apiUrl": "https://198.51.100.2:8006", "network": network}}); err != nil {
		t.Fatal(err)
	}
	in := metal.NewHost{Node: "new-node", Serial: "new-chassis", DataMAC: "02:00:00:00:01:02", Address: "198.51.100.8",
		SystemID: "System.Embedded.1", BMCAddress: "https://198.51.100.9", BMCUsername: hostLogin, BMCPassword: bmcPassword}
	b.engine.serial, b.engine.mac = in.Serial, in.DataMAC
	b.engine.disks = []ironic.Disk{{Name: "/dev/sda", Serial: "new-disk", Size: 1 << 40}}
	return b, in, log
}

func submitHost(t *testing.T, b *bench, in metal.NewHost) metal.Host {
	t.Helper()
	h, err := b.runner.EnrollHost(b.ctx, in, "operator", b.es)
	if err != nil || h.State != metal.HostChecking || h.Step != "host_enroll" || h.CreatedBy != "operator" {
		t.Fatalf("enroll: %+v, %v", h, err)
	}
	b.m.ID = h.ID
	return h
}

// Each run gets a new process-local runner, including an empty engine comparison cache.
func restartHostRunner(b *bench) {
	r := b.runner
	b.runner = &metal.Maintainer{Store: r.Store, Jobs: r.Jobs, Engine: r.Engine, Wiring: r.Wiring, Hosts: r.Hosts,
		HostMedia: r.HostMedia, Fleet: r.Fleet, Decrypt: r.Decrypt, Lease: r.Lease, Log: r.Log}
	b.store.SetMaintainer(b.runner)
}

func readHost(t *testing.T, b *bench) metal.Host {
	t.Helper()
	h, err := b.store.Host(b.ctx, b.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHostCheckAndRecheck(t *testing.T) {
	b, in, log := hostBench(t)
	h := submitHost(t, b, in)
	for range 30 {
		restartHostRunner(b)
		did, err := b.runner.RunOnce(b.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	first := readHost(t, b)
	if first.State != metal.HostChecked || first.Found == nil || first.Found.Check == 0 || first.Found.Hardware.CPU == "" ||
		!slices.Equal(first.Found.MACs, []string{in.DataMAC}) || !slices.Equal(first.Found.Disks, []metal.HostDisk{{Name: "/dev/sda", Serial: "new-disk", SizeBytes: 1 << 40}}) {
		t.Fatalf("check: %+v", first)
	}
	m, work := b.read()
	if m.StockState != metal.StockPreparing || m.Class != "" || m.RootDisk != "" || work.Step != "host_checked" || work.EndedAt == nil || work.Generation != first.Found.Check || m.NodeUUID == "" || work.Address != in.Address {
		t.Fatalf("stock and job: %+v, %+v", m, work)
	}
	if len(b.engine.ports) != 1 || b.engine.creates != 1 || !slices.Equal(b.engine.calls, []string{"manage", "inspect"}) || b.engine.deploy != nil {
		t.Fatalf("unexpected work: %v", b.engine.calls)
	}
	data := b.engine.node["network_data"].(map[string]any)["networks"].([]any)[0].(map[string]any)
	if data["ip_address"] != in.Address || data["netmask"] != "255.255.255.0" ||
		data["routes"].([]any)[0].(map[string]any)["gateway"] != b.runner.Hosts.Gateway {
		t.Fatalf("inspection network: %v", data)
	}
	var ciphertext string
	var wireKeys bool
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT bmc_secret,identity ?| ARRAY['switch','switch_port','wire_vlan','proxmox_node'] FROM metal_machines WHERE id=$1`, h.ID).Scan(&ciphertext, &wireKeys); err != nil || wireKeys || ciphertext == bmcPassword || b.runner.Decrypt(ciphertext) != bmcPassword {
		t.Fatalf("login or identity not stored as expected: %v", err)
	}
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_hosts SET approval='{"by":"operator","at":"2026-12-01T00:00:00Z"}' WHERE machine_id=$1`, h.ID); err != nil {
		t.Fatal(err)
	}
	next, err := b.runner.RecheckHost(b.ctx, h.ID, "operator")
	if err != nil || next.State != metal.HostChecking || next.Found != nil || next.ApprovedBy != "" || next.ApprovedAt != nil || next.Step != "host_enroll" {
		t.Fatalf("recheck: %+v, %v", next, err)
	}
	var disks int
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT count(*) FROM metal_machine_disks WHERE machine_id=$1`, h.ID).Scan(&disks); err != nil || disks != 0 {
		t.Fatalf("old disks still held: %d, %v", disks, err)
	}
	b.drain()
	last := readHost(t, b)
	if last.State != metal.HostChecked || last.Found == nil || last.Found.Check <= first.Found.Check || b.engine.creates != 2 {
		t.Fatalf("fresh check: %+v", last)
	}
	out, err := json.Marshal(last)
	if err != nil || strings.Contains(string(out)+log.String(), bmcPassword) || strings.Contains(string(out)+log.String(), hostLogin) || strings.Contains(string(out), ciphertext) {
		t.Fatal("host response or log contains a login")
	}
	for _, table := range []string{"metal_machines", "metal_maintenance", "metal_hosts", "durable_job"} {
		var leak bool
		if err := b.db.Pool.QueryRow(b.ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` r WHERE to_jsonb(r)::text LIKE '%'||$1::text||'%')`, bmcPassword).Scan(&leak); err != nil || leak {
			t.Fatalf("password check on %s: leak=%v, err=%v", table, leak, err)
		}
	}
}

func TestHostChecksStopWithoutPowerRequests(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*bench)
	}{
		{"serial", "chassis serial does not match", func(b *bench) { b.engine.serial = "wrong" }},
		{"mac", "data MAC is missing", func(b *bench) { b.engine.mac = "02:00:00:00:00:03" }},
		{"no disks", "found no disks", func(b *bench) { b.engine.disks = nil }},
		{"no serial", "shows no serial", func(b *bench) { b.engine.disks[0].Serial = " " }},
		{"duplicate disk", "shows twice", func(b *bench) {
			b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdb", Serial: " NEW-DISK "})
		}},
		{"login", "could not log in to the BMC", func(b *bench) { b.engine.fail["manage"] = "enroll" }},
		{"inspection", "the inspection failed", func(b *bench) { b.engine.fail["inspect"] = "inspect failed" }},
		{"inspection never starts", "does not start an inspection", func(b *bench) { b.engine.drop = 99 }},
		{"already on", "machine is not off", func(b *bench) { b.engine.power = "power on" }},
		{"member disk", `belongs to Proxmox member "member"`, func(b *bench) {
			b.runner.Fleet.(testFleet)[0].Disks = []pve.NodeDisk{{Serial: " NEW-DISK "}}
		}},
		{"rental disk", "already enrolled to another machine", func(b *bench) {
			b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdb", Serial: b.m.Identity.DiskSerials[0]})
		}},
		{"rental disk in other letters", "already enrolled to another machine", func(b *bench) {
			b.engine.disks = append(b.engine.disks, ironic.Disk{Name: "/dev/sdb", Serial: "\u00a0 " + strings.ToUpper(b.m.Identity.DiskSerials[0]) + "\t"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, in, log := hostBench(t)
			tc.change(b)
			submitHost(t, b, in)
			if tc.name == "already on" {
				for range 10 {
					if _, err := b.runner.RunOnce(b.ctx); err != nil {
						t.Fatal(err)
					}
					if h := readHost(t, b); strings.Contains(h.WaitingFor, tc.reason) {
						break
					}
				}
				if h := readHost(t, b); !strings.Contains(h.WaitingFor, tc.reason) || h.State != metal.HostChecking {
					t.Fatalf("on machine not waiting: %+v", h)
				}
				if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_maintenance SET progress=jsonb_set(progress,'{since}',to_jsonb(now()-interval '2 hours'))`); err != nil {
					t.Fatal(err)
				}
			}
			b.drain()
			h := readHost(t, b)
			if h.State != metal.HostStopped || h.Found != nil || !strings.Contains(h.Reason, tc.reason) || strings.Contains(h.Reason+log.String(), bmcPassword) {
				t.Fatalf("stop: %+v", h)
			}
			if tc.name == "inspection" && !strings.Contains(h.Reason, "may still be running the inspection system") {
				t.Fatalf("missing power warning: %s", h.Reason)
			}
			for _, c := range b.engine.calls {
				if c != "manage" && c != "inspect" && c != "delete" {
					t.Fatalf("unexpected call: %s", c)
				}
			}
			if tc.name == "already on" && slices.Contains(b.engine.calls, "inspect") {
				t.Fatal("inspected a powered on machine")
			}
			var disks int
			if err := b.db.Pool.QueryRow(b.ctx, `SELECT count(*) FROM metal_machine_disks WHERE machine_id=$1`, h.ID).Scan(&disks); err != nil || disks != 0 {
				t.Fatalf("failed inspection claimed disks: %d, %v", disks, err)
			}
		})
	}
}

// The record of the engine says off while the machine runs: only a new login check may decide.
func TestHostInspectionReadsPowerFromBMC(t *testing.T) {
	b, in, _ := hostBench(t)
	h := submitHost(t, b, in)
	b.drain()
	inspections := func() (n int) {
		for _, c := range b.engine.calls {
			if c == "inspect" {
				n++
			}
		}
		return n
	}
	stays := func(when string) {
		t.Helper()
		b.engine.power = "power on"
		if b.engine.node["power_state"] != "power off" {
			t.Fatalf("%s: the record is not stale", when)
		}
		for range 10 {
			if _, err := b.runner.RunOnce(b.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if h := readHost(t, b); h.State != metal.HostChecking || !strings.Contains(h.WaitingFor, "machine is not off") || b.engine.power != "power on" || inspections() != 1 {
			t.Fatalf("%s: %+v, power %s, calls %v", when, h, b.engine.power, b.engine.calls)
		}
	}
	if _, err := b.runner.RecheckHost(b.ctx, h.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	stays("started after the first check")
	b.engine.power = "power off"
	b.engine.sync()
	stays("started again after the engine saw it off")
	b.engine.power = "power off"
	b.engine.sync()
	for readHost(t, b).Step != "host_inspect" || readHost(t, b).WaitingFor != "" {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_maintenance SET work=jsonb_set(work,'{powerAsked}',to_jsonb(now()-interval '1 hour')) WHERE ended_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	stays("started while the portal was away")
	b.engine.power = "power off"
	b.engine.sync()
	b.drain()
	if h := readHost(t, b); h.State != metal.HostChecked || inspections() != 2 {
		t.Fatalf("machine off: %+v, calls %v", h, b.engine.calls)
	}
}

// The login check saw the server off, and somebody starts it before the inspection begins.
func TestHostInspectionLeavesStartedServerOn(t *testing.T) {
	b, in, _ := hostBench(t)
	submitHost(t, b, in)
	toInspection := func() {
		t.Helper()
		for readHost(t, b).Step != "host_inspect" {
			if _, err := b.runner.RunOnce(b.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if b.engine.node["power_state"] != "power off" || slices.Contains(b.engine.calls, "inspect") {
			t.Fatalf("not between login check and inspection: %v, %v", b.engine.node["power_state"], b.engine.calls)
		}
	}
	toInspection()
	b.engine.power = "power on"
	b.drain()
	if h := readHost(t, b); h.State != metal.HostStopped || !strings.Contains(h.Reason, "does not start it while the server is on") || b.engine.power != "power on" ||
		!slices.Equal(b.engine.calls, []string{"manage", "inspect"}) {
		t.Fatalf("%+v, power %s, calls %v", h, b.engine.power, b.engine.calls)
	}
	// Another inspect interface would switch the server off: nothing is asked of such a record.
	b.engine.power, b.engine.calls = "power off", nil
	if _, err := b.runner.RecheckHost(b.ctx, b.m.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	toInspection()
	b.engine.node["inspect_interface"], b.engine.calls = "agent", nil
	b.drain()
	if h := readHost(t, b); h.State != metal.HostStopped || !strings.Contains(h.Reason, "would let an inspection switch off") || len(b.engine.calls) > 0 {
		t.Fatalf("changed record: %+v, calls %v", h, b.engine.calls)
	}
}

func TestHostNeedsEngineThatLeavesServersOn(t *testing.T) {
	b, in, _ := hostBench(t)
	b.engine.old = true
	submitHost(t, b, in)
	b.drain()
	if h := readHost(t, b); h.State != metal.HostStopped || !strings.Contains(h.Reason, ironic.OffOnly) || len(b.engine.calls) > 0 {
		t.Fatalf("old engine package: %+v, calls %v", h, b.engine.calls)
	}
}

func TestDiskSerialHasOneOwner(t *testing.T) {
	b, in, _ := hostBench(t)
	b.engine.disks[0].Serial = "\u00a0new-disk"
	submitHost(t, b, in)
	b.drain()
	if h := readHost(t, b); h.State != metal.HostChecked || h.Found.Disks[0].Serial != "\u00a0new-disk" {
		t.Fatalf("check: %+v", h)
	}
	rental := metalEnrollment(2)
	rental.Identity.DiskSerials[0] = "NEW-Disk"
	if _, err := b.store.Enroll(b.ctx, rental, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("rental took the disk of a host: %v", err)
	}
	// Two at once, each with the same disk in other letters.
	out := make(chan error, 2)
	for n, serial := range []string{"shared-disk", "SHARED-DISK"} {
		go func() {
			e := metalEnrollment(n + 3)
			e.Identity.DiskSerials[0] = serial
			_, err := b.store.Enroll(b.ctx, e, "operator")
			out <- err
		}()
	}
	if one, two := <-out, <-out; (one == nil) == (two == nil) || !errors.Is(errors.Join(one, two), metal.ErrConflict) {
		t.Fatalf("same disk twice: %v, %v", one, two)
	}
}

type fleetFunc func() []metal.Member

func (f fleetFunc) Read(context.Context) ([]metal.Member, error) { return f(), nil }

func TestHostEnrollmentRejectsReservedInventoryNames(t *testing.T) {
	b, in, _ := hostBench(t)
	for _, name := range []string{"all", "ungrouped", "localhost", "pve", "mgmt"} {
		reserved := in
		reserved.Node = name
		if _, err := b.runner.EnrollHost(b.ctx, reserved, "operator", b.es); !errors.Is(err, metal.ErrInvalid) || !strings.Contains(err.Error(), "reserved by the installer inventory") {
			t.Fatalf("enrolled with reserved name %q: %v", name, err)
		}
	}
	submitHost(t, b, in)
}

func TestHostEnrollmentRequiresProbeNetwork(t *testing.T) {
	b, in, _ := hostBench(t)
	// A shared EVPN zone cannot run the per-project probe. Once a host is enrolled, the provider's network is held.
	if _, err := b.db.C("externalService").SetByID(b.ctx, "pve", pgdoc.M{"config.network.isolation": pve.IsolationShared}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.runner.EnrollHost(b.ctx, in, "operator", b.es); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), pve.IsolationEVPN) {
		t.Fatalf("enrolled on an untestable network: %v", err)
	}
	if id, err := b.store.BlockingProvider(b.ctx, "pve"); err != nil || id != "" {
		t.Fatalf("provider cannot be corrected: %q, %v", id, err)
	}
}

func TestHostEnrollmentHoldsProviders(t *testing.T) {
	b, in, _ := hostBench(t)
	members := b.runner.Fleet.(testFleet)
	providers := b.db.C("externalService")
	refused := func(what string, err error) {
		t.Helper()
		var rows int
		if !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "provider was added, changed or deleted") {
			t.Fatalf("%s: %v", what, err)
		}
		if err := b.db.Pool.QueryRow(b.ctx, `SELECT (SELECT count(*) FROM metal_hosts)+(SELECT count(*) FROM durable_job)`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("%s left %d rows, %v", what, rows, err)
		}
	}
	b.runner.Fleet = fleetFunc(func() []metal.Member {
		if _, err := providers.InsertOne(b.ctx, pgdoc.M{"_id": "late", "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "proxmox"}}); err != nil {
			t.Error(err)
		}
		return members
	})
	_, err := b.runner.EnrollHost(b.ctx, in, "operator", b.es)
	refused("added provider", err)

	// A deletion that has the lock: the enrollment waits for it and then sees it.
	read, done := make(chan struct{}), make(chan error, 1)
	b.runner.Fleet = fleetFunc(func() []metal.Member { close(read); return members })
	if err := b.db.WithTx(b.ctx, func(ctx context.Context) error {
		if err := b.db.LockXact(ctx, externalservice.PVEProvidersLock); err != nil {
			return err
		}
		go func() {
			_, err := b.runner.EnrollHost(b.ctx, in, "operator", b.es)
			done <- err
		}()
		<-read
		for waits := false; !waits; time.Sleep(10 * time.Millisecond) {
			select {
			case err := <-done:
				return fmt.Errorf("enrolled past the lock: %v", err)
			default:
			}
			if err := b.db.Pool.QueryRow(b.ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objid::bigint=hashtext($1)::bigint & 4294967295)`, externalservice.PVEProvidersLock).Scan(&waits); err != nil {
				return err
			}
		}
		_, err := providers.DeleteOne(ctx, pgdoc.M{"_id": "pve"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refused("deleted provider", <-done)
}

func TestHostEnrollmentRefusals(t *testing.T) {
	b, in, _ := hostBench(t)
	refused := func(in metal.NewHost, es *externalservice.Service, want string) {
		t.Helper()
		if _, err := b.runner.EnrollHost(b.ctx, in, "operator", es); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), bmcPassword) {
			t.Fatalf("enroll: %v, want %q", err, want)
		}
	}
	for _, address := range []string{"198.51.100.0", "198.51.100.1", "198.51.100.255", "192.0.2.8"} {
		bad := in
		bad.Address = address
		refused(bad, b.es, "usable host address")
	}
	bad := in
	bad.BMCAddress = "https://[::ffff:" + in.Address + "]:443"
	refused(bad, b.es, "BMC address must differ")
	refused(in, externalservice.NewService(nil, textcrypt.New("")), "encryption is unavailable")
	bad = in
	bad.Serial = b.m.Identity.Serial
	refused(bad, b.es, "uses this chassis serial")
	bad = in
	bad.DataMAC = b.m.Identity.DataMAC
	refused(bad, b.es, "uses this data MAC")
	bad = in
	bad.Node = "member"
	refused(bad, b.es, `belongs to Proxmox member "member"`)
	bad = in
	bad.Address = "198.51.100.2"
	b.runner.Fleet = append(b.runner.Fleet.(testFleet), metal.Member{ServiceID: "other", Node: "other-member", Address: bad.Address})
	refused(bad, b.es, "cluster is registered twice")
	b.runner.Fleet.(testFleet)[0].Address = "198.51.100.3"
	refused(bad, b.es, `belongs to Proxmox member "other-member"`)
	b.runner.Fleet.(testFleet)[0].Address = "192.0.2.2"
	refused(in, b.es, `no member of Proxmox provider "pve" has an address in hosts.cidr`)
	b.runner.Fleet.(testFleet)[0].Address = "198.51.100.3"
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_fence SET closed_at=clock_timestamp(), reason='test fence'`); err != nil {
		t.Fatal(err)
	}
	refused(in, b.es, "a database was restored")
	var hosts int
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT count(*) FROM metal_hosts`).Scan(&hosts); err != nil || hosts != 0 {
		t.Fatalf("refused enrollment wrote rows: %d, %v", hosts, err)
	}
}

func TestOneHostEnrollmentWins(t *testing.T) {
	b, first, _ := hostBench(t)
	second := first
	second.Node, second.Serial, second.DataMAC, second.Address = "other-node", "other-chassis", "02:00:00:00:01:03", "198.51.100.10"
	if why, err := b.store.Held(b.ctx); err != nil || why != "" {
		t.Fatalf("initial fence: %q, %v", why, err)
	}
	goNow := make(chan struct{})
	out := make(chan error, 2)
	var workers sync.WaitGroup
	for _, in := range []metal.NewHost{first, second} {
		workers.Go(func() {
			<-goNow
			_, err := b.runner.EnrollHost(b.ctx, in, "operator", b.es)
			out <- err
		})
	}
	close(goNow)
	workers.Wait()
	close(out)
	wins := 0
	for err := range out {
		if err == nil {
			wins++
		} else if !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "another new node is still on its way") {
			t.Errorf("enroll: %v", err)
		}
	}
	var machines, hosts, jobs int
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT (SELECT count(*) FROM metal_machines),(SELECT count(*) FROM metal_hosts),(SELECT count(*) FROM durable_job)`).Scan(&machines, &hosts, &jobs); err != nil || wins != 1 || machines != 2 || hosts != 1 || jobs != 1 {
		t.Fatalf("wins, machines, hosts, jobs: %d, %d, %d, %d; %v", wins, machines, hosts, jobs, err)
	}
}

func TestHostJobsAndRentalIsolation(t *testing.T) {
	b, in, _ := hostBench(t)
	h := submitHost(t, b, in)
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_maintenance SET progress=jsonb_set(progress,'{step}','"future_host_step"')`); err != nil {
		t.Fatal(err)
	}
	if did, err := b.runner.RunOnce(b.ctx); !did || err != nil || len(b.engine.calls) > 0 || b.engine.creates != 0 {
		t.Fatalf("unknown step ran: %t, %v, %v", did, err, b.engine.calls)
	}
	var code string
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT last_error FROM durable_job`).Scan(&code); err != nil || code != "unknown_step" {
		t.Fatalf("unrecognized step: %q, %v", code, err)
	}
	metalProject(t, b.ctx, b.db, "project")
	if err := b.store.SetProjectLimit(b.ctx, "project", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.store.Reserve(b.ctx, metal.Reservation{MachineID: h.ID, ProjectID: "project", ApprovalRef: "approved", RequestID: "request"}, "operator"); err == nil {
		t.Fatal("reserved a host")
	}
	if _, _, err := b.runner.Begin(b.ctx, h.ID, "", "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "see New nodes") {
		t.Fatalf("started rental job: %v", err)
	}
	if _, _, err := b.runner.Adopt(b.ctx, h.ID, "approved", "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("adopted host: %v", err)
	}
	if _, err := b.store.ConfigureEngine(b.ctx, "site", h.ID, metal.EngineSettings{Class: "standard", RootDisk: "new-disk", BMCAddress: in.BMCAddress, BMCUsername: in.BMCUsername, BMCPassword: in.BMCPassword}, b.es); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "see New nodes") {
		t.Fatalf("configured host as stock: %v", err)
	}
	// A host row still excludes the machine even if a later operation changes stock fields.
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_machines SET class='standard',stock_state='available',identity=identity||'{"proxmox_node":"node"}' WHERE id=$1`, h.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Pool.Exec(b.ctx, `INSERT INTO metal_qualifications (site,node,record) VALUES ('site','node','{}')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.store.ReserveClass(b.ctx, "project", metal.RentalSelection{Site: "site", Class: "standard"}, "request", "operator"); !errors.Is(err, metal.ErrNoStock) {
		t.Fatalf("selected host as stock: %v", err)
	}
	if nodes, err := b.store.StockNodes(b.ctx, "site", "standard"); err != nil || len(nodes) != 0 {
		t.Fatalf("listed host as stock node: %v, %v", nodes, err)
	}
	for _, list := range []func() ([]metal.Machine, error){
		func() ([]metal.Machine, error) { return b.store.Machines(b.ctx, "", 10) },
		func() ([]metal.Machine, error) { return b.store.Stock(b.ctx, "site", "", 10) },
	} {
		machines, err := list()
		if err != nil || slices.ContainsFunc(machines, func(m metal.Machine) bool { return m.ID == h.ID }) {
			t.Fatalf("listed host as machine: %v, %v", machines, err)
		}
	}
	m, _ := b.read()
	for _, state := range []metal.HostState{metal.HostChecking, metal.HostChecked, metal.HostInstalling, metal.HostInstalled,
		metal.HostJoining, metal.HostTesting, metal.HostTested, metal.HostOpen, metal.HostStopped, metal.HostCancelled} {
		if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_hosts SET state=$2 WHERE machine_id=$1`, h.ID, state); err != nil {
			t.Fatal(err)
		}
		for _, withRecord := range []bool{true, false} {
			b.engine.node = nil
			if withRecord {
				// Even a record that would be wrong for rental stock must not block the rental controller.
				b.engine.node = map[string]any{"uuid": m.NodeUUID, "name": "metal-" + h.ID, "provision_state": "active", "instance_uuid": "55555555-5555-4555-8555-555555555555"}
			}
			if err := b.runner.CompareForTest(b.ctx); err != nil || len(b.runner.Disagreements()) != 0 {
				t.Fatalf("%s record=%t: %v, %v", state, withRecord, b.runner.Disagreements(), err)
			}
		}
	}
}
