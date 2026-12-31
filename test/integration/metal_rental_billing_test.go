//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A rented physical server is one bill line from its delivery to its return, less the time its project was disabled. A
// Proxmox provider that nobody can read, the machine's power and a repeated checkpoint change nothing.
func TestMetalRentalIsBilledFromDeliveryToReturn(t *testing.T) {
	r := newQuotaRig(t, pgdoc.M{"servers": 1})
	ctx, db := context.Background(), r.db
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp1", "status": billing.StatusActive, "currency": "USD",
		"pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}})
	mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "plan", Enabled: true, AccessMode: pricing.AccessPublic})
	eq := func(name string, value any) pgdoc.M {
		return pgdoc.M{"attributeName": name, "operator": "eq", "value": value}
	}
	for id, rule := range map[string]struct {
		attribute string
		filters   []pgdoc.M
	}{
		"class":   {"existence", []pgdoc.M{eq("is_bareMetal", true), eq("instance_type", "standard"), eq("region", "site"), eq("service_id", "pve")}},
		"cards":   {"gpu_count", []pgdoc.M{eq("is_bareMetal", true), eq("instance_type", "eight"), eq("gpu_model", "test-h100")}},
		"virtual": {"vcpus", []pgdoc.M{eq("is_bareMetal", false)}},
	} {
		mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": id, "pricePlanId": "plan", "timeUnit": "hour", "resourceType": "instance",
			"filters": rule.filters, "prices": []pgdoc.M{{"attributeName": rule.attribute, "tiers": []pgdoc.M{{"value": "1"}}}}})
	}
	// Proxmox was read for the last time long before the delivery.
	mustInsert(t, db, "meterState", pgdoc.M{"_id": "pve", "lastOkAt": oct(9, 0, 0)})

	store, resources := metal.New(db), cloud.NewRepo(db)
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProjectLimit(ctx, "p1", 2); err != nil {
		t.Fatal(err)
	}
	classes := []metal.Class{{Slug: "standard", Name: "Standard", VCPUs: 64, RAMMB: 262144, DiskGB: 960}, {Slug: "large", Name: "Large", VCPUs: 128, RAMMB: 524288, DiskGB: 960}}
	rows := metal.CloudRows{Cloud: resources, Classes: classes}
	reserve := func(n string) (metal.Lease, metal.Machine, metal.NetworkBinding) {
		t.Helper()
		m, err := store.Enroll(ctx, metal.Enrollment{QualificationRef: "q", Identity: metal.Identity{Site: "site", Serial: "chassis-" + n, SystemID: "s",
			DataMAC: "02:00:00:00:00:0" + n, DiskSerials: []string{"disk-" + n}, Switch: "sw", SwitchPort: "port-" + n, WireVLAN: 2000 + int(n[0]-'0'), ProxmoxNode: "pve1"}}, "operator")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Pool.Exec(ctx, `UPDATE metal_machines SET class='standard',stock_state='available',node_uuid=$2 WHERE id=$1`, m.ID, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		l, _, err := store.ReserveClass(ctx, "p1", metal.RentalSelection{Site: "site", Class: "standard", Name: "db-" + n, Image: "debian"}, "order-"+n, "customer")
		if err != nil || l.MachineID != m.ID {
			t.Fatalf("reserve: %+v, %v", l, err)
		}
		return l, m, metal.NetworkBinding{LeaseID: l.ID, NetworkRequest: metal.NetworkRequest{ProjectID: "p1", ServiceID: "pve", IP: "10.1.2." + n}}
	}
	tx := func(f func(context.Context) error) {
		t.Helper()
		if err := db.WithTx(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	list := func() []cloud.CloudResource {
		t.Helper()
		out, err := resources.FindByProjectAndType(ctx, "p1", cloud.TypeBaremetalServer)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	set := func(table, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := db.C(table).SetByID(ctx, id, fields, nil); err != nil || !ok {
			t.Fatalf("set %s %s: %t, %v", table, id, ok, err)
		}
	}
	l, m, b := reserve("1")
	deliver := func(at time.Time) func(context.Context) error {
		return func(ctx context.Context) error { return rows.WriteRow(ctx, l, m, b, at) }
	}
	giveBack := func(l metal.Lease, at time.Time) func(context.Context) error {
		return func(ctx context.Context) error { return rows.EndRow(ctx, l, at) }
	}
	held := false // after a restored database
	driver := billingjob.New(billingjob.Deps{
		DB: db, Billing: billing.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")),
		Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Pricing: pricing.NewRepo(db), Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: resources,
		Registry: map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(metrics.NewRepo(db)), cloud.TypeBaremetalServer: billingresource.BaremetalProvider{Held: func(context.Context) bool { return held }}},
	})
	lines := 1
	billed := func(what string, want int64, passes ...int) {
		t.Helper()
		for _, hour := range passes {
			if err := driver.Charge(ctx, pricing.TimeUnitHour, oct(10, hour, 0)); err != nil {
				t.Fatal(err)
			}
		}
		bills := billsOf(t, db, "bp1")
		if len(bills) != 1 || len(bills[0].Items) != lines {
			t.Fatalf("%s: want one bill with %d lines, got %+v", what, lines, bills)
		}
		var hours, net int64
		for _, it := range bills[0].Items {
			hours, net = hours+*it.TimeUnits.Hour, net+it.NetAmount.IntPart()
		}
		if hours != want || net != want {
			t.Fatalf("%s: %d hours, %d, want %d", what, hours, net, want)
		}
	}

	// The row is part of the delivery's own commit, or it is not there.
	if err := deliver(oct(10, 8, 0))(ctx); err == nil {
		t.Fatal("a delivery without a transaction wrote its row")
	}
	broken := errors.New("the checkpoint failed")
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		return errors.Join(rows.WriteRow(ctx, l, m, b, oct(10, 7, 0)), broken)
	}); err == nil || err.Error() != broken.Error() || len(list()) != 0 {
		t.Fatalf("rolled back delivery: %v, %+v", err, list())
	}
	gone := rows
	gone.Classes = classes[1:]
	if err := db.WithTx(ctx, func(ctx context.Context) error { return gone.WriteRow(ctx, l, m, b, oct(10, 8, 0)) }); !errors.Is(err, metal.ErrInvalid) {
		t.Fatalf("a class without hardware was delivered: %v", err)
	}

	tx(deliver(oct(10, 8, 0)))
	tx(deliver(oct(10, 8, 30)))
	got := list()
	if len(got) != 1 || got[0].ExternalID != l.ID || got[0].ServiceID != "pve" || got[0].Region != "site" || !got[0].CreatedAt.Equal(oct(10, 8, 0)) {
		t.Fatalf("the rental's row: %+v", got)
	}
	if usage, err := resources.GPUUsageByProject(ctx, "p1"); err != nil || len(usage) != 0 {
		t.Fatalf("GPU usage with a rental: %v, %v", usage, err)
	}
	billed("delivered at 8", 2, 9, 10)

	path := "/project/p1/cloud/" + got[0].ID
	if code, body := r.callOn("pve", http.MethodPost, path+"/action", `{"action":"STOP"}`); code != http.StatusConflict {
		t.Errorf("a virtual server's action on a rental: %d %s", code, body)
	}
	if code, body := r.callOn("pve", http.MethodDelete, path, ""); code != http.StatusConflict || len(list()) != 1 {
		t.Errorf("a virtual server's delete of a rental: %d %s", code, body)
	}
	preview := func(what, body, want string) {
		t.Helper()
		if code, got := r.callOn("pve", http.MethodPost, "/pricing/p1/service/pve", body); code != 200 || !strings.Contains(got, `"value":`+want+`}`) {
			t.Errorf("preview of %s: %d %s, want %s", what, code, got, want)
		}
	}
	preview("the rental", `{"resourceType":"instance","resourceId":"`+got[0].ID+`"}`, "720")
	preview("a virtual server", `{"resourceType":"instance","values":{"instance_type":"standard","vcpus":2}}`, "1440")
	if code, body := r.callOn("pve", http.MethodGet, path, ""); code != 200 || !strings.Contains(body, `"value":720}`) {
		t.Errorf("the rental's page: %d %s", code, body)
	}

	server := got[0].Data["server"].(map[string]any)
	server["status"] = "ERROR"
	set("cloudResource", got[0].ID, pgdoc.M{"data": got[0].Data})
	set("project", "p1", pgdoc.M{"status": project.StatusDisabled, "billingStoppedAt": oct(10, 10, 0)})
	billed("disabled from 10 to 12", 2, 11, 12)
	set("project", "p1", pgdoc.M{"status": project.StatusEnabled})
	billed("enabled at 12", 3, 13)
	held = true
	billed("held from 13", 3, 14)
	held = false

	tx(giveBack(l, oct(10, 14, 0)))
	tx(giveBack(l, oct(10, 15, 0)))
	tx(deliver(oct(10, 16, 0)))
	if left := list(); len(left) != 0 {
		t.Fatalf("a repeated delivery brought the returned rental back: %+v", left)
	}
	billed("returned at 14", 4, 15, 16, 17)

	// An installation that failed is returned without a delivery, and costs nothing.
	failed, _, _ := reserve("2")
	tx(giveBack(failed, oct(10, 17, 0)))
	billed("a failed installation", 4, 18)

	// A rental that an operator gives back after a port fault is charged again from then on, and once.
	resume := func(ctx context.Context) error { return rows.ResumeRow(ctx, l, m, b, oct(10, 19, 0)) }
	tx(resume)
	tx(resume)
	lines = 2
	billed("restored at 19", 6, 19, 20, 21)
	tx(giveBack(l, oct(10, 22, 0)))
	billed("returned at 22", 7, 22, 23)

	// Eight cards are one line that is rated by them, as the class is in a preview.
	eight := metal.Class{Slug: "eight", Name: "Eight cards", VCPUs: 64, RAMMB: 262144, DiskGB: 960, GPUModel: "Test_H100", GPUCount: 8}
	rows.Classes, classes = append(classes, eight), append(classes, eight)
	store.SetClasses(classes)
	if err := store.SetProjectLimit(ctx, "p1", 9); err != nil {
		t.Fatal(err)
	}
	gpu, err := store.Enroll(ctx, metal.Enrollment{QualificationRef: "q", Identity: metal.Identity{Site: "site", Serial: "chassis-3", SystemID: "s",
		DataMAC: "02:00:00:00:00:03", DiskSerials: []string{"disk-3"}, Switch: "sw", SwitchPort: "port-3", WireVLAN: 2003, ProxmoxNode: "pve1"}}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	zero, cards := 0, []metal.GPUCard{}
	for n := range 8 {
		cards = append(cards, metal.GPUCard{Serial: fmt.Sprint("card-", n), Model: "Test_H100", PCIID: "10de:2330", Bus: fmt.Sprintf("0000:0%d:00.0", n), NUMA: &zero, Firmware: "fw"})
	}
	if _, _, err := store.RecordGPUInventory(ctx, gpu.ID, metal.GPUInventory{Identity: gpu.Identity, Cards: cards, BIOSInterface: "none", EvidenceRef: "inventory",
		Platform: metal.GPUPlatform{Manufacturer: "Example", Model: "Rack", BIOSVersion: "1", BMCVersion: "1", CPUGeneration: "1", Sockets: 2}}, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE metal_machines SET class='eight',stock_state='available',node_uuid=$2 WHERE id=$1`, gpu.ID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	l, _, err = store.ReserveClass(ctx, "p1", metal.RentalSelection{Site: "site", Class: "eight", Name: "gpu", Image: "debian"}, "order-3", "customer")
	if err != nil {
		t.Fatal(err)
	}
	m, b = gpu, metal.NetworkBinding{LeaseID: l.ID, NetworkRequest: metal.NetworkRequest{ProjectID: "p1", ServiceID: "pve", IP: "10.1.2.3"}}
	tx(deliver(oct(11, 1, 0)))
	if usage, err := resources.GPUUsageByProject(ctx, "p1"); err != nil || len(usage) != 1 || usage["test-h100"] != 8 {
		t.Fatalf("GPU usage: %v, %v", usage, err)
	}
	row := list()
	if len(row) != 1 {
		t.Fatalf("%+v", row)
	}
	if err := driver.Charge(ctx, pricing.TimeUnitHour, oct(11, 2, 0)); err != nil {
		t.Fatal(err)
	}
	lines = 0
	for _, bill := range billsOf(t, db, "bp1") {
		for _, it := range bill.Items {
			if it.ResourceID != row[0].ID {
				continue
			}
			lines++
			if a := it.AppliedPricePlanRules; len(a) != 1 || len(a[0].AppliedAmounts) != 1 || fmt.Sprint(a[0].AppliedAmounts[0].AttributeName, a[0].AppliedAmounts[0].LastAttributeValue) != "gpu_count8" || it.NetAmount.IntPart() != 8**it.TimeUnits.Hour {
				t.Fatalf("the line of eight cards: %+v", it)
			}
		}
	}
	if lines != 1 {
		t.Fatalf("%d lines for one machine", lines)
	}
	preview("eight cards", `{"resourceType":"instance","resourceId":"`+row[0].ID+`"}`, "5760")

	// Held over the end of a month: only the hours of the new month are charged afterwards.
	tx(giveBack(l, oct(10, 20, 0)))
	l, m, b = reserve("4")
	tx(deliver(oct(31, 20, 0)))
	for _, hour := range []int{22, 24, 25, 27} {
		held = hour < 27
		if err := driver.Charge(ctx, pricing.TimeUnitHour, oct(31, hour, 0)); err != nil {
			t.Fatal(err)
		}
	}
	hours := []int64{}
	for _, bill := range billsOf(t, db, "bp1") {
		for _, it := range bill.Items {
			if it.NetAmount.IsPositive() {
				hours = append(hours, *it.TimeUnits.Hour)
			}
		}
	}
	slices.Sort(hours)
	if !slices.Equal(hours, []int64{1, 3, 3, 4}) {
		t.Fatalf("held over the end of October: %v hours, want 4, 3 after the restore and the 1 of the eight cards in October, and 3 in November", hours)
	}

	// Only the class without a price is reported.
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, pricing.NewRepo(db), billing.NewRepo(db), nil, nil, nil,
		externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), "", "iss", "cid")
	h.SetMetalClasses("pve", "site", classes)
	router := chi.NewRouter()
	h.Routes(router)
	for service, want := range map[string]string{"pve": `[{"region":"site","id":"large","name":"Large","reason":"no rule"}]`, "k8s": `[]`} {
		req := httptest.NewRequest(http.MethodGet, "/admin/service/"+service+"/unpriced-flavors", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin", Issuer: "iss", Azp: "cid"})))
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("classes without a price on %s: %d %s, want %s", service, w.Code, w.Body, want)
		}
	}
}
