package metal_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func gpuInventory(m metal.Machine, models ...string) metal.GPUInventory {
	zero, yes := 0, true
	i := metal.GPUInventory{Identity: m.Identity, BIOSInterface: "redfish", RegistryRef: "REG", NoPendingChanges: &yes, EvidenceRef: "INV-" + m.ID,
		Platform:   metal.GPUPlatform{Manufacturer: "Example", Model: "Rack", BIOSVersion: "1", BMCVersion: "7", CPUGeneration: "5th", Sockets: 2},
		Cards:      []metal.GPUCard{},
		Attributes: map[string]metal.BIOSAttribute{"Turbo": {Current: "Off", Allowed: []string{"Off", "On"}}}}
	for n, model := range models {
		i.Cards = append(i.Cards, metal.GPUCard{Serial: fmt.Sprintf("%s-%d", m.ID, n), Model: model, PCIID: "10de:2330", Bus: fmt.Sprintf("0000:%02x:00.0", n+1), NUMA: &zero, Firmware: "fw1"})
	}
	return i
}

// Which machine an order of a class may take, by the evidence of its cards.
func TestClassTakesOnlyItsCards(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	metalProject(t, ctx, db, "p")
	if err := s.SetProjectLimit(ctx, "p", 9); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	undo := errors.New("undo")
	offered := func(when string, want bool, c metal.Class) {
		t.Helper()
		c.Slug = "c"
		s.SetClasses([]metal.Class{c})
		err := db.WithTx(ctx, func(ctx context.Context) error {
			if _, _, err := s.ReserveClass(ctx, "p", metal.RentalSelection{Site: "site", Class: "c"}, "r", "customer"); err != nil {
				return err
			}
			return undo
		})
		if want && !errors.Is(err, undo) || !want && !errors.Is(err, metal.ErrNoStock) {
			t.Fatalf("%s: %v, want a machine: %t", when, err, want)
		}
	}
	cpu, two := metal.Class{}, metal.Class{GPUModel: "Test_H100", GPUCount: 2}
	stock := func(n int) metal.Machine {
		m := metalEnroll(t, ctx, s, n)
		exec(`UPDATE metal_machines SET class='c',stock_state='available',node_uuid=$2 WHERE id=$1`, m.ID, uuid.NewString())
		return m
	}
	m := stock(1)
	offered("nothing recorded", true, cpu)
	offered("nothing recorded", false, two)
	seen := func(hardware string) {
		t.Helper()
		exec(`INSERT INTO metal_bios(machine_id,hardware) VALUES ($1,$2) ON CONFLICT (machine_id) DO UPDATE SET hardware=EXCLUDED.hardware`, m.ID, hardware)
	}
	seen(`{"cards":null}`)
	offered("the agent did not look for cards", true, cpu)
	seen(`{"cards":[{"pci_id":"1a03:2000","bus":"0000:09:00.0","display":true}]}`)
	offered("perhaps the graphics of the board", false, cpu)
	const first, second = `{"pci_id":"10de:2330","bus":"0000:01:00.0"}`, `{"pci_id":"10de:2330","bus":"0000:02:00.0"}`
	seen(`{"cards":[` + first + `,` + second + `]}`)
	offered("cards that nobody recorded", false, cpu)
	offered("cards that nobody recorded", false, two)

	record := func(m metal.Machine, i metal.GPUInventory) {
		t.Helper()
		if _, _, err := s.RecordGPUInventory(ctx, m.ID, i, "operator"); err != nil {
			t.Fatal(err)
		}
	}
	inventory := gpuInventory(m, "test-h100", "TEST_H100")
	exec(`DELETE FROM metal_bios`)
	record(m, inventory)
	offered("recorded cards", false, cpu)
	offered("recorded cards", true, two)
	offered("another count", false, metal.Class{GPUModel: "test-h100", GPUCount: 1})
	offered("another model", false, metal.Class{GPUModel: "test-a100", GPUCount: 2})
	seen(`{"cards":[` + first + `]}`)
	offered("a card is gone", false, two)
	seen(`{"cards":[` + second + `,` + first + `]}`)
	offered("both seen", true, two)

	// The class names a profile.
	no := false
	profile := func(name, turbo string) metal.Class {
		t.Helper()
		if _, _, err := s.RecordGPUProfile(ctx, metal.GPUProfile{Name: name, Version: 2, Role: "single_node_inference", Platform: inventory.Platform, CardModel: "test-h100", CardCount: 2, PCIID: "10de:2330", Firmware: "fw1",
			LinkGeneration: 5, LinkWidth: 16, FabricRequired: &no, Settings: map[string]string{"Turbo": turbo}, BaselineRef: "BASE", RecoveryRef: "REC"}, "operator"); err != nil {
			t.Fatal(err)
		}
		return metal.Class{GPUModel: "test-h100", GPUCount: 2, GPUProfile: name, GPUProfileVersion: 2}
	}
	// The compared cards must have the profile's exact model name.
	exec(`UPDATE metal_gpu_inventories SET receipt=replace(receipt::text,'TEST_H100','test-h100')::jsonb`)
	check := func(name, ref string, width int, want string) {
		t.Helper()
		q := metal.ProfileCheck{Name: name, Version: 2, Role: "single_node_inference", InventoryRef: inventory.EvidenceRef, EvidenceRef: ref}
		for _, c := range inventory.Cards {
			q.Cards = append(q.Cards, metal.CardCheck{Serial: c.Serial, Bus: c.Bus, LoadedGeneration: 5, LoadedWidth: width, Diagnostics: "passed", Throttling: "none", Fabric: "not_applicable", EvidenceRef: ref + c.Serial})
		}
		if r, _, err := s.CompareGPUProfile(ctx, m.ID, q, "operator"); err != nil || r.Data.Result.Outcome != want {
			t.Fatalf("%+v %v, want %s", r.Data.Result, err, want)
		}
	}
	found := profile("found", "Off")
	offered("never compared", false, found)
	check("found", "C1", 8, "card_evidence_incomplete")
	offered("a slow link", false, found)
	check("found", "C2", 16, "profile_evidence_matches")
	offered("matches", true, found)
	other := found
	other.GPUProfileVersion = 3
	offered("another version", false, other)
	exec(`UPDATE metal_bios SET profile='{"name":"tuned","version":2}'`)
	offered("kept at another profile", false, found)
	exec(`UPDATE metal_bios SET profile=NULL`)
	check("found", "C3", 8, "card_evidence_incomplete")
	offered("the newest comparison failed", false, found)
	tuned := profile("tuned", "On")
	check("tuned", "C4", 16, "settings_differ")
	offered("settings differ", false, tuned)
	exec(`UPDATE metal_bios SET profile='{"name":"tuned","version":2}'`)
	offered("the portal has applied the profile since", true, tuned)

	exec(`UPDATE metal_machines SET stock_state='retired'`)
	mixed := stock(2)
	record(mixed, gpuInventory(mixed, "test-h100", "test-a100"))
	offered("two models", false, two)
	exec(`UPDATE metal_machines SET stock_state='retired'`)
	m = stock(3)
	seen(`{"cards":[{"pci_id":"1a03:2000","bus":"0000:09:00.0","display":true}]}`)
	record(m, gpuInventory(m))
	offered("the operator says that it has no cards", true, cpu)
}

// The cards of a rented machine count once in the project's quota, from the order until the machine is erased.
func TestBareMetalGPUQuota(t *testing.T) {
	f := newOrderFixture(t)
	if err := f.s.SetProjectLimit(f.ctx, "p", 3); err != nil {
		t.Fatal(err)
	}
	classes := []metal.Class{{Slug: "standard", Name: "Eight cards", VCPUs: 16, RAMMB: 65536, DiskGB: 960, GPUModel: "Test_H100", GPUCount: 8}}
	f.s.SetClasses(classes)
	f.b.runner.Rows = metal.CloudRows{Cloud: cloud.NewRepo(f.db), Classes: classes}
	rentals := project.MetalRentals{Runner: f.b.runner, Classes: classes, Images: []project.MetalImage{{ID: "debian", Name: "Debian"}}, Orders: true}
	f.h.SetMetalRentals(rentals)
	f.refused(400, "not approved for servers with GPUs", "owner", "POST", "p/baremetal", orderBody, "k")
	rentals.Images = []project.MetalImage{{ID: "debian", Name: "Debian", GPU: true}}
	f.h.SetMetalRentals(rentals)
	f.b.gpuImage()
	quota := func(n int) {
		t.Helper()
		if _, err := f.db.C("project").SetByID(f.ctx, "p", pgdoc.M{"quota": pgdoc.M{"gpu": pgdoc.M{"test-h100": n}}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	quota(7)
	f.refused(409, "GPU quota exceeded for test-h100: 0 in use, 8 requested, limit 7", "owner", "POST", "p/baremetal", orderBody, "k")
	quota(8)
	f.refused(409, "No server of this class is free", "owner", "POST", "p/baremetal", orderBody, "k") // nobody has recorded its cards
	i := gpuInventory(f.b.m, "test-h100", "test-h100", "test-h100", "test-h100", "test-h100", "test-h100", "test-h100", "test-h100")
	b, err := f.b.store.BIOS(f.ctx, f.b.m.ID)
	if err != nil {
		t.Fatal(err)
	}
	i.Platform.Manufacturer, i.Platform.Model, i.Platform.Sockets = b.Hardware.Manufacturer, b.Hardware.Model, b.Hardware.Sockets
	i.Platform.BIOSVersion = cmp.Or(b.Hardware.BIOSVersion, i.Platform.BIOSVersion)
	if _, _, err := f.s.RecordGPUInventory(f.ctx, f.b.m.ID, i, "operator"); err != nil {
		t.Fatal(err)
	}
	offer, _ := f.call(200, "viewer", "GET", "p/baremetal/offers", "", "")
	if c := offer["classes"].([]any)[0].(map[string]any); c["gpuModel"] != "test-h100" || c["gpuCount"] != 8.0 || c["available"] != true || offer["images"].([]any)[0].(map[string]any)["gpu"] != true {
		t.Fatalf("offer %v", offer)
	}
	gpus := func(when string, usage, reserved int) {
		t.Helper()
		x, _ := f.call(200, "owner", "GET", "p/quota-usage", "", "")
		got := func(field string) int {
			models, _ := x["gpu"].(map[string]any)[field].(map[string]any)
			n, _ := models["test-h100"].(float64)
			return int(n)
		}
		held, err := f.h.ProjectGPUsHeld(f.ctx, "p")
		if err != nil || got("usage") != usage || got("reserved") != reserved || held["test-h100"] != reserved {
			t.Fatalf("%s: %v, held %v %v, want %d + %d", when, x["gpu"], held, err, usage, reserved)
		}
	}

	// Another request for GPUs has the quota: the order waits for it, and counts what it wrote.
	_, release, ok, err := lock.New(f.db).HoldWork(f.ctx, "gpu-quota:p", time.Minute, 0)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	answered := make(chan string, 1)
	go func() {
		r := httptest.NewRequest("POST", "/project/p/baremetal", strings.NewReader(orderBody))
		r.Header.Set("Idempotency-Key", "k")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r.WithContext(httpx.WithRC(f.ctx, &httpx.RequestContext{Sub: "owner", Email: "owner@example.org"})))
		answered <- fmt.Sprint(w.Code, w.Body)
	}()
	select {
	case got := <-answered:
		t.Fatalf("the order did not wait for the quota: %s", got)
	case <-time.After(500 * time.Millisecond):
	}
	server, err := json.Marshal(pgdoc.M{"projectId": "p", "serviceId": "pve-1", "externalId": "77", "type": cloud.TypeServer, "data": pgdoc.M{"server": pgdoc.M{"flavor": pgdoc.M{"extra_specs": pgdoc.M{"pci_passthrough:alias": "test-h100:1"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO "cloudResource"(id,doc) VALUES ('vm',$1)`, string(server))
	release()
	if got := <-answered; !strings.HasPrefix(got, "409") || !strings.Contains(got, "1 in use, 8 requested, limit 8") {
		t.Fatalf("beside a server with one card: %s", got)
	}
	f.exec(`DELETE FROM "cloudResource" WHERE id='vm'`)
	f.nothingTaken("refused")
	gpus("refused", 0, 0)

	id := f.order("k")
	gpus("installing", 0, 8)
	if again := f.order("k"); again != id {
		t.Fatal("a repeat is another server")
	}
	f.refused(409, "8 in use, 8 requested, limit 8", "owner", "POST", "p/baremetal", orderBody, "k2")
	// A change of the site file does not move the count of a machine that is rented.
	f.b.runner.Rows = metal.CloudRows{Cloud: cloud.NewRepo(f.db), Classes: []metal.Class{{Slug: "standard", Name: "Four", VCPUs: 16, RAMMB: 65536, DiskGB: 960, GPUModel: "other", GPUCount: 4}}}
	// Nothing is delivered until the operator's comparison of all eight cards; they stay reserved meanwhile.
	f.b.until("install_gpu_check")
	gpus("waiting for the card check", 0, 8)
	no := false
	if _, _, err := f.s.RecordGPUProfile(f.ctx, metal.GPUProfile{Name: "eight", Version: 1, Role: "single_node_inference", Platform: i.Platform, CardModel: "test-h100", CardCount: 8, PCIID: "10de:2330", Firmware: "fw1",
		LinkGeneration: 5, LinkWidth: 16, FabricRequired: &no, Settings: map[string]string{"Turbo": "Off"}, BaselineRef: "BASE", RecoveryRef: "REC"}, "operator"); err != nil {
		t.Fatal(err)
	}
	check := metal.ProfileCheck{Name: "eight", Version: 1, Role: "single_node_inference", InventoryRef: i.EvidenceRef, EvidenceRef: "BOOT"}
	for _, c := range i.Cards {
		check.Cards = append(check.Cards, metal.CardCheck{Serial: c.Serial, Bus: c.Bus, LoadedGeneration: 5, LoadedWidth: 16, Diagnostics: "passed", Throttling: "none", Fabric: "not_applicable", EvidenceRef: "BOOT" + c.Serial})
	}
	if _, _, err := f.s.CompareGPUProfile(f.ctx, f.b.m.ID, check, "operator"); err != nil {
		t.Fatal(err)
	}
	f.b.drain()
	f.shows(id, map[string]any{"state": "delivered"})
	gpus("delivered", 8, 0)
	f.refused(409, "8 in use, 8 requested, limit 8", "owner", "POST", "p/baremetal", orderBody, "k2")
	f.call(202, "owner", "DELETE", "p/baremetal/"+id+"?name=db-1", "", "")
	gpus("being erased", 0, 8)
	f.b.stock(f.b.drain())
	gpus("returned", 0, 0)
	if next := f.order("k2"); next == id {
		t.Fatal("the same rental again")
	}
}
