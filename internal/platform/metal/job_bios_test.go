package metal_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// fakeBIOS is the BIOS of the fake machine, as the engine shows it.
type fakeBIOS struct {
	values  map[string]string
	pci     []any
	asked   map[string]string   // by the last request
	written []map[string]string // by every request that wrote
	after   func()              // moves something by itself after a write
	stuck   bool                // forgets what is written
}

const biosVersion = "2.1.0"

func (b *fakeBIOS) vendor(serial string) map[string]any {
	return map[string]any{"serial_number": serial, "manufacturer": "Example Inc.", "product_name": "Rack (GPU)", "firmware": map[string]any{"version": biosVersion}}
}

func (b *fakeBIOS) list() []any {
	out := []any{}
	for _, name := range slices.Sorted(maps.Keys(b.values)) {
		a := map[string]any{"name": name, "value": b.values[name], "read_only": nil, "attribute_type": "Enumeration", "allowable_values": []string{"On", "Off", "Per Watt (OS)"}}
		switch name {
		case "Cores":
			a["attribute_type"], a["allowable_values"], a["lower_bound"], a["upper_bound"] = "Integer", nil, 0, 64
		case "MemorySpeed":
			a["read_only"] = true
		case "Unlisted":
			a["attribute_type"], a["allowable_values"] = nil, nil
		case "SetupPassword":
			a["attribute_type"], a["allowable_values"] = "Password", nil
		}
		out = append(out, a)
	}
	return out
}

// request names the work of a clean step on the BIOS, "" for any other step.
func (b *fakeBIOS) request(steps any) string {
	raw, _ := json.Marshal(steps)
	var in []struct {
		Interface, Step string
		Args            struct {
			Settings []struct{ Name, Value string }
		}
	}
	if json.Unmarshal(raw, &in) != nil || len(in) == 0 || in[0].Interface+"."+in[0].Step != "bios.apply_configuration" || in[0].Args.Settings == nil {
		return ""
	}
	b.asked = map[string]string{}
	for _, s := range in[0].Args.Settings {
		b.asked[s.Name] = s.Value
	}
	if len(b.asked) == 0 && len(in) == 1 {
		return "clean: read BIOS"
	}
	// The second step makes the engine start the agent after the change.
	if len(b.asked) == 0 || len(in) != 2 || in[1].Interface+"."+in[1].Step != "deploy.erase_pstore" {
		return ""
	}
	return "clean: write BIOS"
}

func (b *fakeBIOS) write() {
	b.written = append(b.written, b.asked)
	if b.stuck {
		return
	}
	maps.Copy(b.values, b.asked)
	if b.after != nil {
		b.after()
	}
}

func pciDevice(vendor, device, class, bus string) any {
	return map[string]any{"vendor_id": vendor, "product_id": device, "class": class, "bus": bus, "numa_node_id": "0"}
}

func asFound() map[string]string {
	return map[string]string{"Turbo": "Off", "Power": "Off", "Cores": "10", "Smt": "On", "MemorySpeed": "On", "Unlisted": "x", "SetupPassword": "hunter2"}
}

// gpuStock is a machine with two cards in stock, with its complete inventory and a profile for it.
func gpuStock(b *bench) metal.GPUProfile {
	b.t.Helper()
	b.engine.bios.values = asFound()
	b.engine.bios.pci = []any{pciDevice("1a03", "2000", "030000", "0000:03:00.0"), pciDevice("10DE", "2330", "030200", "0000:18:00.0"), pciDevice("10de", "2330", "030200", "0000:3b:00.0"), pciDevice("8086", "1572", "020000", "0000:04:00.0")}
	b.begin("")
	b.stock(b.drain())
	zero, no := 0, false
	card := func(serial, bus string) metal.GPUCard {
		return metal.GPUCard{Serial: serial, Model: "H100", PCIID: "10de:2330", Bus: bus, NUMA: &zero, Firmware: "fw1"}
	}
	id := b.m.ID
	inventory := metal.GPUInventory{Identity: b.m.Identity, BIOSInterface: "redfish", EvidenceRef: "INV-" + id,
		Platform: metal.GPUPlatform{Manufacturer: "Example-Inc.", Model: "Rack-GPU", BIOSVersion: biosVersion, BMCVersion: "7", CPUGeneration: "5th", Sockets: 2},
		Cards:    []metal.GPUCard{card(id+"-a", "0000:18:00.0"), card(id+"-b", "0000:3b:00.0")}}
	wrong := inventory
	wrong.Cards = inventory.Cards[:1]
	if _, _, err := b.store.RecordGPUInventory(b.ctx, id, wrong, "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "sees card 10de:2330 at 0000:3b:00.0") {
		b.t.Fatalf("recorded what the agent contradicts: %v", err)
	}
	if _, _, err := b.runner.ChangeBIOS(b.ctx, id, metal.BIOSRequest{Profile: "none", Version: 1}, "operator"); !errors.Is(err, metal.ErrNotFound) {
		b.t.Fatalf("an unknown profile: %v", err)
	}
	p := metal.GPUProfile{Name: "p-" + id, Version: 1, Role: "single_node_inference", Platform: inventory.Platform, CardModel: "H100", CardCount: 2, PCIID: "10de:2330", Firmware: "fw1", LinkGeneration: 5, LinkWidth: 16,
		FabricRequired: &no, Settings: map[string]string{"Turbo": "On", "Power": "Per Watt (OS)", "Cores": "10", "Smt": "On"}, BaselineRef: "BASE", RecoveryRef: "REC"}
	b.profile(p)
	if s := b.biosState(); s.Inventory != "needs_operator_data" || s.Hardware.Model != "Rack-GPU" || s.Hardware.CPUModel != "Test-CPU-2-GHz" || len(s.Hardware.Cards) != 2 || s.Hardware.Cards[0].PCIID != "10de:2330" || *s.Hardware.Cards[0].NUMA != 0 || s.Reading["Turbo"].Value == nil || s.AsFound != nil {
		b.t.Fatalf("draft %+v", s)
	}
	b.refused(p, "is not complete")
	if _, _, err := b.store.RecordGPUInventory(b.ctx, id, inventory, "operator"); err != nil {
		b.t.Fatal(err)
	}
	b.engine.calls = nil
	return p
}

func (b *bench) profile(p metal.GPUProfile) {
	b.t.Helper()
	if _, _, err := b.store.RecordGPUProfile(b.ctx, p, "operator"); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) biosState() metal.BIOSState {
	b.t.Helper()
	s, err := b.store.BIOS(b.ctx, b.m.ID)
	if err != nil {
		b.t.Fatal(err)
	}
	return s
}

func use(p metal.GPUProfile, evidence string) metal.BIOSRequest {
	return metal.BIOSRequest{Profile: p.Name, Version: p.Version, EvidenceRef: evidence, Confirm: evidence != ""}
}

func (b *bench) refused(p metal.GPUProfile, why string) {
	b.t.Helper()
	for _, evidence := range []string{"", "OPS-NO"} {
		if out, created, err := b.runner.ChangeBIOS(b.ctx, b.m.ID, use(p, evidence), "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), why) || created {
			b.t.Fatalf("want a refusal with %q: %+v %v", why, out, err)
		}
	}
}

func (b *bench) apply(p metal.GPUProfile, evidence string) {
	b.t.Helper()
	out, created, err := b.runner.ChangeBIOS(b.ctx, b.m.ID, use(p, evidence), "operator")
	if err != nil || !created || out.Maintenance == nil {
		b.t.Fatalf("%+v %v", out, err)
	}
}

func TestBIOSProfileAppliedAndReverted(t *testing.T) {
	b := jobBench(t, 1)
	p := gpuStock(b)
	want := map[string]metal.BIOSDifference{"Turbo": {Current: "Off", Wanted: "On"}, "Power": {Current: "Off", Wanted: "Per Watt (OS)"}}
	out, created, err := b.runner.ChangeBIOS(b.ctx, b.m.ID, use(p, ""), "operator")
	if err != nil || created || out.Maintenance != nil || !maps.Equal(out.Differences, want) || out.ReadAt == nil {
		t.Fatalf("difference %+v %v", out, err)
	}
	if m, _ := b.read(); m.StockState != metal.StockAvailable || len(b.engine.calls) != 0 {
		t.Fatalf("a comparison did something: %+v %v", m, b.engine.calls)
	}
	if _, _, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{}, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("reverted what was never changed: %v", err)
	}
	if _, _, err := b.runner.ChangeBIOS(b.ctx, b.m.ID, metal.BIOSRequest{Profile: p.Name, Version: 1, Confirm: true}, "operator"); !errors.Is(err, metal.ErrInvalid) {
		t.Fatalf("confirmed without evidence: %v", err)
	}

	b.apply(p, "OPS-1")
	if again, created, err := b.runner.ChangeBIOS(b.ctx, b.m.ID, use(p, "OPS-1"), "operator"); err != nil || created || again.Maintenance == nil {
		t.Fatalf("repeat %+v %v", again, err)
	}
	if _, _, err := b.runner.ChangeBIOS(b.ctx, b.m.ID, use(p, "OPS-2"), "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("a second change at the same time: %v", err)
	}
	b.stock(b.drain())
	if len(b.engine.bios.written) != 1 || !maps.Equal(b.engine.bios.written[0], map[string]string{"Turbo": "On", "Power": "Per Watt (OS)"}) || slices.Contains(b.engine.calls, "clean") {
		t.Fatalf("written %v, calls %v", b.engine.bios.written, b.engine.calls)
	}
	s := b.biosState()
	if s.Profile == nil || s.Profile.Name != p.Name || *s.AsFound["Turbo"].Value != "Off" || len(s.Changes) != 1 || s.Changes[0].Action != "apply" || s.Changes[0].EvidenceRef != "OPS-1" || s.Changes[0].VerifiedAt == nil ||
		*s.Changes[0].Before["Turbo"].Value != "Off" || *s.Changes[0].After["Turbo"].Value != "On" || *s.Changes[0].After["Smt"].Value != "On" {
		t.Fatalf("%+v", s)
	}
	var saved string
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT string_agg(h::text,' ')||(SELECT string_agg(c::text,' ') FROM metal_bios_changes c) FROM metal_bios h`).Scan(&saved); err != nil || strings.Contains(saved, "hunter2") || strings.Contains(saved, "SetupPassword") {
		t.Fatal("a BIOS password was saved", err)
	}

	// The second profile finds nothing to write, but is what the machine is kept at from now on.
	p2 := p
	p2.Version, p2.Settings = 2, map[string]string{"Turbo": "On"}
	b.profile(p2)
	b.apply(p2, "OPS-3")
	b.stock(b.drain())
	if s := b.biosState(); len(b.engine.bios.written) != 1 || s.Profile.Version != 2 || s.Changes[0].VerifiedAt == nil {
		t.Fatalf("written %v, %+v", b.engine.bios.written, s)
	}

	plan, _, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{}, "operator")
	if err != nil || len(plan.Differences) != 2 || plan.Differences["Power"].Wanted != "Off" {
		t.Fatalf("revert %+v %v", plan, err)
	}
	if _, created, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{EvidenceRef: "OPS-4", Confirm: true}, "operator"); err != nil || !created {
		t.Fatal(err)
	}
	b.stock(b.drain())
	if s := b.biosState(); !maps.Equal(b.engine.bios.values, asFound()) || s.Profile != nil || s.Changes[0].Action != "revert" || *s.AsFound["Turbo"].Value != "Off" {
		t.Fatalf("not as found: %v %+v", b.engine.bios.values, s)
	}
}

func TestBIOSProfileRefused(t *testing.T) {
	b := jobBench(t, 1)
	p := gpuStock(b)
	version := 1
	for why, alter := range map[string]func(*metal.GPUProfile){
		"another platform or BIOS version":     func(p *metal.GPUProfile) { p.Platform.BIOSVersion = "2.1.1" },
		"another set of cards":                 func(p *metal.GPUProfile) { p.CardCount = 8 },
		`"Gone" is not in the`:                 func(p *metal.GPUProfile) { p.Settings = map[string]string{"Gone": "On"} },
		`"Unlisted" is not in the`:             func(p *metal.GPUProfile) { p.Settings = map[string]string{"Unlisted": "y"} },
		`"SetupPassword" is not in the`:        func(p *metal.GPUProfile) { p.Settings = map[string]string{"SetupPassword": "y"} },
		`"Turbo" does not allow "Max"`:         func(p *metal.GPUProfile) { p.Settings = map[string]string{"Turbo": "Max"} },
		`"Cores" does not allow "65"`:          func(p *metal.GPUProfile) { p.Settings = map[string]string{"Cores": "65"} },
		`"MemorySpeed" is read-only`:           func(p *metal.GPUProfile) { p.Settings = map[string]string{"MemorySpeed": "Off"} },
		`"Smt" does not allow "0"; "Turbo" do`: func(p *metal.GPUProfile) { p.Settings = map[string]string{"Smt": "0", "Turbo": "1"} },
	} {
		q := p
		version++
		q.Version = version
		alter(&q)
		b.profile(q)
		b.refused(q, why)
	}
	// The lease alone is enough to refuse, whatever the stock state says.
	if _, err := b.db.Pool.Exec(b.ctx, `INSERT INTO metal_leases (id,project_id,machine_id,request_id,approval_ref,assignment_state,created_at,created_by,assignment_mode,rental_order)
VALUES ('lease','tenant',$1,'order','','reserved',clock_timestamp(),'customer','rental','{}')`, b.m.ID); err != nil {
		t.Fatal(err)
	}
	b.refused(p, "only the BIOS of a machine in stock")
	if _, _, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{}, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatal(err)
	}
	if len(b.engine.calls) != 0 {
		t.Fatalf("a refusal did something: %v", b.engine.calls)
	}
}

func TestBIOSChangeGoesToQuarantine(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*bench)
		reason  string
		written int
	}{
		"another attribute moved": {func(b *bench) { b.engine.bios.after = func() { b.engine.bios.values["Smt"] = "Off" } }, "not as expected: Smt", 1},
		"an attribute is gone":    {func(b *bench) { b.engine.bios.after = func() { delete(b.engine.bios.values, "Smt") } }, "not as expected: Smt", 1},
		"not written":             {func(b *bench) { b.engine.bios.stuck = true }, "not as expected: Power, Turbo", 1},
		"a card is gone":          {func(b *bench) { b.engine.bios.after = func() { b.engine.bios.pci = b.engine.bios.pci[:2] } }, "does not see card 10de:2330 at 0000:3b:00.0", 1},
		"the engine failed":       {func(b *bench) { b.engine.fail["clean: write BIOS"] = "clean failed" }, "the change of the BIOS failed. Entry event-", 0},
		"does not start again":    {func(b *bench) { b.engine.bios.after = func() { b.engine.fail["inspect"] = "inspect failed" } }, "the inspection failed", 1},
		"no reading":              {func(b *bench) { b.engine.fail["clean: read BIOS"] = "clean failed" }, "could not read the BIOS", 0},
		"changed by somebody":     {func(b *bench) { delete(b.engine.bios.values, "Turbo") }, "is not in the machine's registry", 0},
	} {
		t.Run(name, func(t *testing.T) {
			b := jobBench(t, 1)
			p := gpuStock(b)
			tc.prepare(b)
			b.apply(p, "OPS-1")
			m, h := b.drain()
			if m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, tc.reason) || h.EndedAt != nil || b.stage != "closed" || b.engine.power != "power off" || !slices.Contains(b.engine.calls, "power off") || len(b.engine.bios.written) != tc.written {
				t.Fatalf("%+v\n%+v\nport %s, calls %v", m, h, b.stage, b.engine.calls)
			}
			if s := b.biosState(); s.Profile != nil || tc.written > 0 && (*s.AsFound["Turbo"].Value != "Off" || s.Changes[0].VerifiedAt != nil) {
				t.Fatalf("%+v", s)
			}
		})
	}
}

// A dead machine does not hold the job: the step has an end of its own.
func TestBIOSChangeTakesTooLong(t *testing.T) {
	b := jobBench(t, 1)
	p := gpuStock(b)
	b.apply(p, "OPS-1")
	for {
		if _, h := b.read(); h.Step == "bios_apply" && slices.Contains(b.engine.calls, "clean: write BIOS") {
			break
		}
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	b.engine.soon = nil
	b.engine.state("clean wait", "manageable")
	if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_maintenance SET progress=progress||jsonb_build_object('since',clock_timestamp()-interval '46 minutes') WHERE ended_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	// The engine refuses the power-off and cannot stop the step, so the reason names the way out.
	b.until("quarantine_power_off")
	for range 3 {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, h := b.read(); h.Step != "quarantine_power_off" || count(b.engine.calls, "abort") != 1 || slices.Contains(b.engine.calls, "power off") {
		t.Fatalf("%+v, calls %v", h, b.engine.calls)
	}
	late := func(minutes int) {
		b.exec(`UPDATE metal_maintenance SET progress=progress||jsonb_build_object('since',clock_timestamp()-make_interval(mins => $1)) WHERE ended_at IS NULL`, minutes)
	}
	late(6)
	const wayOut = "delete the engine's node of this machine, then release the machine"
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, "bios_apply took longer than 45m") || !strings.Contains(m.StockReason, wayOut) {
		t.Fatalf("%+v", m)
	}
	// A release alone does not help, and says so.
	b.begin("OPS-2")
	if _, err := b.runner.RunOnce(b.ctx); err != nil {
		t.Fatal(err)
	}
	late(46)
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, "enroll took longer than 45m") || !strings.Contains(m.StockReason, wayOut) {
		t.Fatalf("%+v", m)
	}
	// The operator does what the reason says.
	b.engine.node, b.engine.ports, b.engine.power, b.engine.creates = nil, map[string]map[string]any{}, "power off", 0
	b.begin("OPS-3")
	b.stock(b.drain())
}

// A clean that the engine can stop ends with the abort, and then the machine is switched off.
func TestMachineOffAfterAStoppedClean(t *testing.T) {
	b := jobBench(t, 1)
	b.begin("")
	b.until("erase")
	for b.engine.node["provision_state"] != "clean wait" {
		if _, err := b.runner.RunOnce(b.ctx); err != nil {
			t.Fatal(err)
		}
	}
	b.engine.soon = nil
	b.exec(`UPDATE metal_maintenance SET progress=progress||'{"since":"2026-01-01T00:00:00Z"}' WHERE ended_at IS NULL`)
	m, _ := b.drain()
	if calls := b.engine.calls; m.StockState != metal.StockQuarantined || strings.Contains(m.StockReason, "by hand") || b.engine.power != "power off" || !slices.Equal(calls[len(calls)-3:], []string{"abort", "power off", "port closed"}) {
		t.Fatalf("%+v, power %s, calls %v", m, b.engine.power, calls)
	}
}

// Every preparation, also after a rental, brings an applied profile back once.
func TestBIOSProfileRestored(t *testing.T) {
	b := jobBench(t, 1)
	p := gpuStock(b)
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	again := func(evidence string) (metal.Machine, metal.Maintenance) {
		if _, err := b.db.Pool.Exec(b.ctx, `UPDATE metal_machines SET stock_state='quarantined'`); err != nil {
			t.Fatal(err)
		}
		b.engine.calls = nil
		b.begin(evidence)
		return b.drain()
	}
	b.stock(again("OPS-2"))
	if len(b.engine.bios.written) != 1 || slices.Contains(b.engine.calls, "clean: write BIOS") {
		t.Fatalf("wrote what was there: %v", b.engine.calls)
	}
	b.engine.bios.values["Turbo"] = "Off"
	b.stock(again("OPS-3"))
	if s := b.biosState(); len(b.engine.bios.written) != 2 || !maps.Equal(b.engine.bios.written[1], map[string]string{"Turbo": "On"}) || s.Changes[0].Action != "restore" || s.Changes[0].VerifiedAt == nil || s.Profile == nil {
		t.Fatalf("written %v, %+v", b.engine.bios.written, s)
	}
	b.engine.bios.values["Turbo"], b.engine.bios.stuck = "Off", true
	if m, _ := again("OPS-4"); m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, "not as expected: Turbo") || len(b.engine.bios.written) != 3 {
		t.Fatalf("%+v, written %v", m, b.engine.bios.written)
	}
	// A profile that the machine no longer takes does not hold it for ever: a revert releases it, with an erase.
	b.refused(p, "is quarantined")
	b.engine.calls = nil
	if _, created, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{EvidenceRef: "OPS-5", Confirm: true}, "operator"); err != nil || !created {
		t.Fatal(err)
	}
	b.engine.bios.stuck = false
	b.stock(b.drain())
	if s := b.biosState(); !slices.Contains(b.engine.calls, "clean") || s.Profile != nil || !maps.Equal(b.engine.bios.values, asFound()) {
		t.Fatalf("calls %v, %+v", b.engine.calls, s)
	}
}

func TestBIOSChangeStoppedAnywhere(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	if err := durablejobs.New(db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	for n := 1; ; n++ {
		b := newBench(t, ctx, db, s, n)
		p := gpuStock(b)
		at, stopped := 0, false
		b.engine.step = func() {
			if at++; at == n {
				stopped = true
				if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`); err != nil {
					t.Error(err)
				}
			}
		}
		b.apply(p, "OPS-"+fmt.Sprint(n))
		b.stock(b.drain())
		if s := b.biosState(); b.engine.bios.values["Turbo"] != "On" || s.Profile == nil || *s.AsFound["Turbo"].Value != "Off" || *s.Changes[0].Before["Turbo"].Value != "Off" || s.Changes[0].VerifiedAt == nil {
			t.Fatalf("stop %d: %+v", n, s)
		}
		if !stopped {
			if n < 20 {
				t.Fatalf("only %d places", n)
			}
			return
		}
	}
}

// A machine without cards gets its record from what the agent saw, and may have a profile too.
func TestBIOSMachineWithoutCards(t *testing.T) {
	b := jobBench(t, 1)
	b.engine.bios.values = asFound()
	b.engine.bios.pci = []any{pciDevice("1a03", "2000", "030000", "0000:03:00.0"), pciDevice("1af4", "1050", "038000", "0000:04:00.0")}
	b.begin("")
	b.stock(b.drain())
	r, err := b.store.GPUInventoryReceipt(b.ctx, b.m.ID)
	if err != nil || r.Data.Cards == nil || len(r.Data.Cards) != 0 || r.Data.Platform.Model != "Rack-GPU" || !strings.HasPrefix(r.Data.EvidenceRef, "job-") {
		t.Fatalf("%+v %v", r, err)
	}
	no := false
	p := metal.GPUProfile{Name: "cpu", Version: 1, Role: "cpu_only", Platform: r.Data.Platform, FabricRequired: &no, Settings: map[string]string{"Cores": "12"}, BaselineRef: "BASE", RecoveryRef: "REC"}
	b.profile(p)
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	if b.engine.bios.values["Cores"] != "12" || b.biosState().Inventory != "recorded" {
		t.Fatal(b.engine.bios.values)
	}
	// Graphics of an unknown maker may be a card. Only the operator says that it is not.
	b = jobBench(t, 1)
	b.engine.bios.pci = []any{pciDevice("8086", "4680", "030000", "0000:00:02.0")}
	b.begin("")
	b.stock(b.drain())
	if s := b.biosState(); s.Inventory != "needs_operator_data" || len(s.Hardware.Cards) != 1 || !s.Hardware.Cards[0].Display {
		t.Fatalf("%+v", s)
	}
	none := r.Data
	none.Identity, none.EvidenceRef = b.m.Identity, "INV"
	if _, _, err := b.store.RecordGPUInventory(b.ctx, b.m.ID, none, "operator"); err != nil {
		t.Fatal(err)
	}
	// Devices that nobody collected are not "no cards".
	b = jobBench(t, 1)
	b.begin("")
	b.stock(b.drain())
	if _, err := b.store.GPUInventoryReceipt(b.ctx, b.m.ID); !errors.Is(err, metal.ErrNotFound) {
		t.Fatalf("unknown cards were recorded as none: %v", err)
	}
	if s := b.biosState(); s.Hardware.Cards != nil || s.Inventory != "needs_operator_data" || len(s.Reading) != 0 {
		t.Fatalf("%+v", s)
	}
}
