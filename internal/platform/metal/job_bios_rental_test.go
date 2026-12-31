package metal_test

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// A tenant changed the BIOS: the return brings the applied profile back before the machine is stock again.
func TestBIOSProfileRestoredAfterARental(t *testing.T) {
	b := jobBench(t, 1)
	b.rents()
	b.gpuImage()
	p := gpuStock(b)
	b.store.SetClasses([]metal.Class{{Slug: "standard", GPUModel: "h100", GPUCount: 2}})
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	l := b.order("order-1")
	b.until("install_gpu_check")
	b.check(p, "CHK-1", nil)
	b.delivered(l)
	b.refused(p, "only the BIOS of a machine in stock")
	b.engine.bios.values["Turbo"] = "Off"
	b.back(l, b.giveBack(l), 1)
	if s := b.biosState(); len(b.engine.bios.written) != 2 || !maps.Equal(b.engine.bios.written[1], map[string]string{"Turbo": "On"}) || s.Changes[0].Action != "restore" || s.Changes[0].VerifiedAt == nil {
		t.Fatalf("written %v, %+v", b.engine.bios.written, s)
	}
}

// The profile cannot be restored in a return: the rental keeps the machine, so there is no revert. The operator sets the
// values at the BMC and the release ends the return.
func TestBIOSProfileNotRestoredInAReturn(t *testing.T) {
	b := jobBench(t, 1)
	b.rents()
	b.gpuImage()
	p := gpuStock(b)
	b.store.SetClasses([]metal.Class{{Slug: "standard", GPUModel: "h100", GPUCount: 2}})
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	l := b.order("order-1")
	b.until("install_gpu_check")
	b.check(p, "CHK-1", nil)
	b.delivered(l)
	b.engine.bios.values["Turbo"], b.engine.bios.stuck = "Off", true
	returned := b.giveBack(l)
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined || !strings.Contains(m.StockReason, "not as expected: Turbo") {
		t.Fatalf("%+v", m)
	}
	if _, _, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{EvidenceRef: "OPS-2", Confirm: true}, "operator"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "still assigned") {
		t.Fatalf("reverted the machine of a rental: %v", err)
	}
	b.engine.bios.values["Turbo"] = "On"
	b.begin("OPS-3")
	b.back(l, returned, 1)
}

// A profile whose first change failed is not kept: a plain release leaves the BIOS as it is, a revert brings it back.
func TestBIOSReleaseAfterAFailedFirstChange(t *testing.T) {
	b := jobBench(t, 1)
	p := gpuStock(b)
	b.engine.bios.after = func() { b.engine.bios.values["Smt"] = "Off" }
	b.apply(p, "OPS-1")
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined {
		t.Fatalf("%+v", m)
	}
	b.engine.bios.after = nil
	b.begin("OPS-2")
	b.stock(b.drain())
	if v := b.engine.bios.values; len(b.engine.bios.written) != 1 || v["Turbo"] != "On" || v["Smt"] != "Off" {
		t.Fatalf("written %v, now %v", b.engine.bios.written, v)
	}
	if _, _, err := b.runner.RevertBIOS(b.ctx, b.m.ID, metal.BIOSRequest{EvidenceRef: "OPS-3", Confirm: true}, "operator"); err != nil {
		t.Fatal(err)
	}
	b.stock(b.drain())
	if !maps.Equal(b.engine.bios.values, asFound()) {
		t.Fatal(b.engine.bios.values)
	}
}

// gpuImage approves the image of these tests for machines with cards.
func (b *bench) gpuImage() {
	i := b.runner.Images["debian"]
	i.GPU = true
	b.runner.Images = map[string]ironic.Image{"debian": i}
}

// check records a comparison of both cards of gpuStock. alter spoils it.
func (b *bench) check(p metal.GPUProfile, ref string, alter func(*metal.ProfileCheck)) metal.ProfileResult {
	b.t.Helper()
	id := b.m.ID
	card := func(serial, bus string) metal.CardCheck {
		return metal.CardCheck{Serial: serial, Bus: bus, LoadedGeneration: 5, LoadedWidth: 16, Diagnostics: "passed", Throttling: "none", Fabric: "not_applicable", EvidenceRef: ref + serial}
	}
	q := metal.ProfileCheck{Name: p.Name, Version: p.Version, Role: p.Role, InventoryRef: "INV-" + id, EvidenceRef: ref, Cards: []metal.CardCheck{card(id+"-a", "0000:18:00.0"), card(id+"-b", "0000:3b:00.0")}}
	if alter != nil {
		alter(&q)
	}
	r, _, err := b.store.CompareGPUProfile(b.ctx, id, q, "operator")
	if err != nil {
		b.t.Fatal(err)
	}
	return r.Data.Result
}

// A machine with cards is delivered, and charged, only after a comparison of all its cards that was recorded once the
// installed system had started. An older one does not count, and neither does its repeat.
func TestGPURentalWaitsForItsCards(t *testing.T) {
	b := jobBench(t, 1)
	b.rents()
	p := gpuStock(b)
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	b.store.SetClasses([]metal.Class{{Slug: "standard", GPUModel: "h100", GPUCount: 2}})
	if _, err := b.try("order-1"); !errors.Is(err, metal.ErrInvalid) || !strings.Contains(err.Error(), "not approved for machines with GPU cards") {
		t.Fatalf("an image that is not for cards: %v", err)
	}
	if m, _ := b.read(); m.StockState != metal.StockAvailable {
		t.Fatalf("a refused order holds the machine: %+v", m)
	}
	b.gpuImage()
	l := b.order("order-1")
	b.until("install_first_boot")
	b.check(p, "EARLY", nil)
	b.until("install_gpu_check")
	waits := func(why string) {
		t.Helper()
		for range 3 {
			if _, err := b.runner.RunOnce(b.ctx); err != nil {
				t.Fatal(err)
			}
		}
		running, ended := b.rows(l)
		if _, h := b.read(); h.Step != "install_gpu_check" || !strings.Contains(h.Waiting, why) || running+ended != 0 {
			t.Fatalf("want %q: %+v, rows %d %d", why, h, running, ended)
		}
	}
	b.check(p, "EARLY", nil)
	waits("recorded since this step began")
	other := p
	other.Version = 2
	b.profile(other)
	b.check(other, "OTHER", nil)
	waits("with profile " + p.Name + " version 1")
	b.check(p, "GOOD", nil)
	b.check(p, "WEAK", func(q *metal.ProfileCheck) { q.Cards[1].LoadedWidth = 8 })
	waits("WEAK, says " + b.m.ID + "-b: link_mismatch")
	b.check(p, "AGAIN", nil)
	b.delivered(l)
	b.back(l, b.giveBack(l), 1)

	iso, err := metal.NewISO("http://bmc-side.example", "https://api.example", "platform-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	b.runner.ISO = iso
	if created, err := b.runner.InstallISO(b.ctx, b.waits("order-2").ID, "media-1", "customer"); created || !errors.Is(err, metal.ErrInvalid) || !strings.Contains(err.Error(), "not approved for machines with GPU cards") {
		t.Fatalf("an ISO on a machine with cards: %t %v", created, err)
	}
}

func TestGPURentalNotDelivered(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*bench)
		reason  string
	}{
		"a card dropped out in stock": {func(b *bench) { b.engine.bios.pci = b.engine.bios.pci[:2] }, "the agent does not see card 10de:2330 at 0000:3b:00.0"},
		"switched off": {func(b *bench) {
			b.until("install_gpu_check")
			b.engine.power, b.engine.node["power_state"] = "power off", "power off"
		}, "switched off before its cards were checked"},
		"nobody checks": {func(b *bench) {
			b.until("install_gpu_check")
			b.exec(`UPDATE metal_maintenance SET progress=progress||jsonb_build_object('since',$1::text) WHERE ended_at IS NULL`, time.Now().Add(-25*time.Hour).UTC().Format(time.RFC3339))
		}, "install_gpu_check took longer than 24h0m0s"},
	} {
		t.Run(name, func(t *testing.T) {
			b := jobBench(t, 1)
			b.rents()
			b.gpuImage()
			gpuStock(b)
			b.store.SetClasses([]metal.Class{{Slug: "standard", GPUModel: "h100", GPUCount: 2}})
			l := b.order("order-1")
			tc.prepare(b)
			m, h := b.drain()
			running, ended := b.rows(l)
			if m.StockState != metal.StockQuarantined || !strings.Contains(h.Reason, tc.reason) || running+ended != 0 || b.engine.power != "power off" {
				t.Fatalf("%+v\n%+v\nrows %d %d, power %s", m, h, running, ended, b.engine.power)
			}
		})
	}
}

// A comparison uses the BIOS version of the last reading, not the one the inventory was recorded with.
func TestGPUComparisonAfterABIOSUpgrade(t *testing.T) {
	b := jobBench(t, 1)
	p := gpuStock(b)
	b.exec(`UPDATE metal_bios SET hardware=hardware||'{"bios_version":"9.9.9"}'`)
	if r := b.check(p, "OLD", nil); r.Outcome != "platform_mismatch" {
		t.Fatalf("a profile for the old BIOS version: %+v", r)
	}
	p.Version, p.Platform.BIOSVersion = 2, "9.9.9"
	b.profile(p)
	if r := b.check(p, "NEW", nil); len(r.Cards) != 2 {
		t.Fatalf("a profile for the BIOS version of today: %+v", r)
	}
}

// The agent saw cards that nobody recorded: the machine must not pass for one without cards, and an order gets the next
// machine of the class.
func TestRentalOfUnrecordedCards(t *testing.T) {
	b := jobBench(t, 1)
	b.rents()
	b.engine.bios.pci = []any{pciDevice("10de", "2330", "030200", "0000:18:00.0")}
	b.begin("")
	b.stock(b.drain())
	if _, err := b.try("order-1"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "no available Metal stock") {
		t.Fatalf("%v", err)
	}
	other := metalEnroll(t, b.ctx, b.store, 2)
	if other.ID <= b.m.ID {
		t.Fatal("the machine with cards must be the first of its class")
	}
	b.exec(`UPDATE metal_machines SET class='standard',stock_state='available',node_uuid='node-2' WHERE id=$1`, other.ID)
	if l := b.order("order-1"); l.MachineID != other.ID {
		t.Fatalf("the order got %+v", l)
	}
	if m, _ := b.read(); m.StockState != metal.StockAvailable {
		t.Fatalf("%+v", m)
	}
}
