//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// TestBillListTypedEndToEnd verifies the bill-DTO wiring against real Postgres: a seeded bill
// (decimal-string money) decodes through billing.Repo.BillsByBillingProfile (encoding/json →
// decimal.Decimal) and maps via billing.ToBillDto to a populated BillDto with money as JSON
// numbers — and the empty case returns an empty slice ({data:[]}, never null).
func TestBillListTypedEndToEnd(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo := billing.NewRepo(db)
	cs := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// empty → empty slice (not nil)
	empty, err := repo.BillsByBillingProfile(ctx, "bp-none")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty bills: want non-nil empty slice, got %v err=%v", empty, err)
	}

	// seed a bill with one charged item (decimal money, like the live pipeline output)
	netD := decimalOf(t, "6.9454374396006267")
	mustInsert(t, db, "bill", pgdoc.M{
		"billingProfileId": "bp-1", "status": "OPEN", "invoiceCurrency": "USD",
		"billingCycle": pgdoc.M{"startDate": cs, "endDate": cs.AddDate(0, 1, 0)},
		"items": []any{pgdoc.M{
			"name": "instance_traffic", "resourceId": "instance_traffic-x", "resourceType": "instance_traffic",
			"currency": "USD", "netAmount": netD,
		}},
	})

	bills, err := repo.BillsByBillingProfile(ctx, "bp-1")
	if err != nil || len(bills) != 1 {
		t.Fatalf("typed bills: got %d err=%v", len(bills), err)
	}
	if bills[0].Items[0].NetAmount.String() != "6.9454374396006267" {
		t.Fatalf("decimal decode wrong: %s", bills[0].Items[0].NetAmount)
	}

	profile := &billing.BillingProfile{Currency: "USD"}
	dto, err := billing.ToBillDto(profile, &bills[0], nil, "USD", pricing.NewExchanger(nil), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if dto.NetAmount != "6.9454374396006267" {
		t.Fatalf("BillDto.netAmount = %s, want 6.9454374396006267", dto.NetAmount)
	}
	if dto.Status != "OPEN" || dto.InvoiceCurrency != "USD" || len(dto.Items) != 1 {
		t.Fatalf("BillDto passthrough wrong: %+v", dto)
	}
	t.Logf("bill-list typed e2e: net=%s gross=%s", dto.NetAmount, dto.GrossAmount)
}

// TestBillSentAtOverHTTP: the customer's bill list and detail carry the instant a bill was sent, and
// no sentAt while the bill is open. A bill is created at the start of its cycle and sent after its
// end, so the creation date is never the issue date.
func TestBillSentAtOverHTTP(t *testing.T) {
	f := newAuthzFixture(t)
	const bpID = "bp-sent-at"
	payer := f.org("payer", map[string]string{"owner": rbac.RoleOwner})
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": bpID, "organizationId": payer, "status": billing.StatusActive, "currency": "USD"})

	want := map[string]string{"bill-open": "", "bill-sent": "2026-06-01T00:30:00Z", "bill-paid": "2026-05-01T00:30:00Z"}
	for id, status := range map[string]pricing.BillStatus{
		"bill-open": pricing.BillStatusOpen, "bill-sent": pricing.BillStatusSent, "bill-paid": pricing.BillStatusPaid,
	} {
		doc := pgdoc.M{
			"_id": id, "billingProfileId": bpID, "status": string(status), "invoiceCurrency": "USD", "items": []any{},
			"createdAt": time.Date(2026, 4, 1, 1, 0, 0, 0, time.UTC),
		}
		if want[id] != "" {
			sentAt, err := time.Parse(time.RFC3339, want[id])
			if err != nil {
				t.Fatal(err)
			}
			doc["sentAt"] = sentAt
		}
		mustInsert(t, f.db, "bill", doc)
	}

	r := chi.NewRouter()
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", user.NewRepo(f.db), nil).Routes(r)
	get := func(path string, data any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &struct {
			Data any `json:"data"`
		}{data}); err != nil {
			t.Fatalf("GET %s: %v in %s", path, err, w.Body)
		}
	}
	check := func(where string, bill map[string]any) {
		t.Helper()
		id, _ := bill["id"].(string)
		got, present := bill["sentAt"]
		if want[id] == "" {
			if present {
				t.Errorf("%s: %s has sentAt %v, want none on an open bill", where, id, got)
			}
			return
		}
		if got != want[id] {
			t.Errorf("%s: %s has sentAt %v (createdAt %v), want %s", where, id, got, bill["createdAt"], want[id])
		}
	}

	var list []map[string]any
	get("/bill/"+bpID, &list)
	if len(list) != len(want) {
		t.Fatalf("list has %d bills, want %d", len(list), len(want))
	}
	for _, bill := range list {
		check("list", bill)
	}
	for id := range want {
		var bill map[string]any
		get("/bill/"+bpID+"/"+id, &bill)
		if bill["id"] != id {
			t.Fatalf("detail of %s answers %v", id, bill["id"])
		}
		check("detail", bill)
	}
}
