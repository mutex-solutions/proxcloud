package metal_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// A tenant changed the BIOS: the return brings the applied profile back before the machine is stock again.
func TestBIOSProfileRestoredAfterARental(t *testing.T) {
	b := jobBench(t, 1)
	b.rents()
	p := gpuStock(b)
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	l := b.order("order-1")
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
	p := gpuStock(b)
	b.apply(p, "OPS-1")
	b.stock(b.drain())
	l := b.order("order-1")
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
