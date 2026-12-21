//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func TestScannerContinuesPastBillChargeWithoutCurrencyOrRate(t *testing.T) {
	const missingCurrency = "The charge could not be settled: the charge currency is required."
	const invalidRate = "A positive exchange rate is required for a cross-currency charge."
	for _, tc := range []struct{ name, fields, diagnostic string }{
		{"both omitted", ``, missingCurrency},
		{"currency omitted", `,"exchangeRate":1.25`, missingCurrency},
		{"blank currency", `,"currency":"  ","exchangeRate":1.25`, missingCurrency},
		{"rate omitted", `,"currency":"EUR"`, invalidRate},
		{"zero rate", `,"currency":"EUR","exchangeRate":0`, invalidRate},
		{"negative rate", `,"currency":"EUR","exchangeRate":-1`, invalidRate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			db := creditAmountProfile(t)
			mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-card", "name": "Stripe", "thirdParty": "Stripe"})
			billID := mustInsertID(t, db, "bill", pgdoc.M{"status": "SENT", "billingProfileId": "bp-1", "invoiceCurrency": "EUR",
				"items": []any{pgdoc.M{"netAmount": decimalOf(t, "8")}}})
			ten := decimalOf(t, "10")
			charge := depositAmountCharge(t, db, &ten, "", billID)
			body := `{"billId":"` + billID + `","status":"PENDING","billingProfileId":"bp-1","paymentGatewayId":"gw-card","externalId":"pi_fake","amount":10`
			edit := func(fields string) {
				t.Helper()
				if code, out := depositAmountConsoleCall(t, db, http.MethodPut, "/admin/collect-transactions/"+charge, body+fields+`}`); code != http.StatusOK {
					t.Fatalf("edit charge: %d %s", code, out)
				}
			}
			edit(tc.fields)

			mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-2", "status": billing.StatusActive, "currency": "USD"})
			repo := billing.NewRepo(db)
			old := now.Add(-time.Hour)
			sibling, err := repo.SaveCollectTransaction(ctx, &pricing.CollectTransaction{
				Status: pricing.CollectTransactionStatusPending, BillingProfileID: "bp-2", PaymentGatewayID: "gw-card",
				ExternalID: "pi_sibling", Currency: "USD", Amount: &ten, GrossAmount: &ten, CreatedAt: &old,
			})
			if err != nil {
				t.Fatal(err)
			}
			scan := func() {
				t.Helper()
				if panicValue := depositAmountScan(t, db); panicValue != nil {
					t.Fatalf("scan panicked on an edited bill charge: %v", panicValue)
				}
			}
			assertSibling := func() {
				t.Helper()
				row, err := repo.CollectTransactionByID(ctx, sibling.ID)
				if err != nil || row == nil || row.Status != pricing.CollectTransactionStatusSuccess {
					t.Fatalf("sibling did not settle: %+v, %v", row, err)
				}
				credits, err := repo.AccountCreditsByProfile(ctx, "bp-2")
				if err != nil || len(credits) != 1 {
					t.Fatalf("sibling credits = %d, %v; want one", len(credits), err)
				}
				balance, err := billing.NewBalanceService(repo).CurrentBalance(ctx, "bp-2", now)
				if err != nil || !balance.Equal(ten) {
					t.Fatalf("sibling balance = %s, %v; want 10", balance, err)
				}
			}

			readCharge := func() pgdoc.M {
				t.Helper()
				var doc pgdoc.M
				if found, err := db.C("collectTransaction").Get(ctx, charge, &doc); err != nil || !found {
					t.Fatalf("read edited charge: found=%v, err=%v", found, err)
				}
				return doc
			}
			billBefore, err := repo.BillByID(ctx, billID)
			if err != nil || billBefore == nil {
				t.Fatalf("read sent bill: %v", err)
			}
			before := readCharge()
			scan()
			after := readCharge()
			if after["status"] != "PENDING" || after["errorMessage"] != tc.diagnostic {
				t.Fatalf("edited charge status=%v, diagnostic=%v; want PENDING with %q", after["status"], after["errorMessage"], tc.diagnostic)
			}
			code, out := depositAmountConsoleCall(t, db, http.MethodGet, "/admin/collect-transactions/"+charge+"/sync", "")
			var response struct {
				Data billing.CollectTransactionDto `json:"data"`
			}
			if err := json.Unmarshal([]byte(out), &response); err != nil || code != http.StatusOK ||
				response.Data.ID != charge || response.Data.Status != "PENDING" || response.Data.ErrorMessage != tc.diagnostic {
				t.Fatalf("operator re-check: HTTP %d, status %q, diagnostic %q, decode error %v; want 200, PENDING, %q",
					code, response.Data.Status, response.Data.ErrorMessage, err, tc.diagnostic)
			}
			after = readCharge()
			for _, doc := range []pgdoc.M{before, after} {
				delete(doc, "errorMessage")
				delete(doc, "updatedAt")
			}
			if !reflect.DeepEqual(before, after) {
				t.Error("the rejected charge changed outside the diagnostic and timestamp")
			}
			bill, err := repo.BillByID(ctx, billID)
			if err != nil || !reflect.DeepEqual(billBefore, bill) {
				t.Fatalf("bill changed before correction: %v", err)
			}
			if credits, err := repo.AccountCreditsByProfile(ctx, "bp-1"); err != nil || len(credits) != 0 {
				t.Fatalf("rejected charge created credits: %d, %v", len(credits), err)
			}
			assertSibling()

			// Keep the recorded diagnostic on the edit so the scan has to clear it.
			edit(`,"currency":"EUR","exchangeRate":1.25,"errorMessage":` + strconv.Quote(tc.diagnostic))
			if got := readCharge()["errorMessage"]; got != tc.diagnostic {
				t.Fatalf("repair fixture must retain the diagnostic before scanning: %v", got)
			}
			for pass := 1; pass <= 2; pass++ {
				scan()
				assertSibling()
				row, err := repo.CollectTransactionByID(ctx, charge)
				if err != nil || row == nil || row.Status != pricing.CollectTransactionStatusSuccess || row.ErrorMessage != "" {
					t.Fatalf("repaired charge, scan %d: want SUCCESS with no diagnostic, err=%v", pass, err)
				}
				if credits, err := repo.AccountCreditsByProfile(ctx, "bp-1"); err != nil || len(credits) != 0 {
					t.Fatalf("repair, scan %d: credits=%d, err=%v; want no credit", pass, len(credits), err)
				}
				bill, err = repo.BillByID(ctx, billID)
				if err != nil || bill == nil || bill.Status != pricing.BillStatusPaid || len(bill.CollectedAmounts) != 1 {
					t.Fatalf("corrected bill, scan %d: want PAID with one collection, err=%v", pass, err)
				}
				if got := bill.CollectedAmounts[0]; got.CollectTransactionID != charge || got.Amount == nil || !got.Amount.Equal(decimalOf(t, "8")) {
					t.Fatalf("collected amount, scan %d: want 8 from the corrected charge", pass)
				}
			}
		})
	}
}

func TestScannerSettlesLegacySameCurrencyBillChargeWithoutRate(t *testing.T) {
	ctx := t.Context()
	db := creditAmountProfile(t)
	mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-card", "name": "Stripe", "thirdParty": "Stripe"})
	ten := decimalOf(t, "10")
	billID := mustInsertID(t, db, "bill", pgdoc.M{"status": "SENT", "billingProfileId": "bp-1", "invoiceCurrency": "USD",
		"items": []any{pgdoc.M{"netAmount": ten}}})
	charge := depositAmountCharge(t, db, &ten, "", billID)
	update := func(set pgdoc.M, unset ...string) {
		t.Helper()
		if ok, err := db.C("collectTransaction").SetFieldsOne(ctx, pgdoc.M{"_id": charge}, set, unset); err != nil || !ok {
			t.Fatalf("update fixture: matched=%v, err=%v", ok, err)
		}
	}
	repo := billing.NewRepo(db)
	settle := func() *pricing.Bill {
		t.Helper()
		if p := depositAmountScan(t, db); p != nil {
			t.Fatalf("scan panicked: %v", p)
		}
		row, err := repo.CollectTransactionByID(ctx, charge)
		if err != nil || row == nil || row.Status != pricing.CollectTransactionStatusSuccess {
			t.Fatalf("charge was not settled: %+v, %v", row, err)
		}
		bill, err := repo.BillByID(ctx, billID)
		if err != nil || bill == nil || bill.Status != pricing.BillStatusPaid || len(bill.CollectedAmounts) != 1 {
			t.Fatalf("want PAID with one collection: %+v, %v", bill, err)
		}
		return bill
	}
	update(nil, "exchangeRate")
	before := settle()
	got := before.CollectedAmounts[0]
	if got.CollectTransactionID != charge || got.Amount == nil || !got.Amount.Equal(ten) || got.ExchangeRate != nil {
		t.Fatalf("want the same-currency amount of 10 without a rate: %+v", got)
	}

	// A previous pass wrote the bill but did not finish saving the transaction.
	update(pgdoc.M{"status": "PENDING"}, "currency")
	if after := settle(); !reflect.DeepEqual(before, after) {
		t.Error("reconciling an already-recorded charge rewrote the bill")
	}
	if credits, err := repo.AccountCreditsByProfile(ctx, "bp-1"); err != nil || len(credits) != 0 {
		t.Fatalf("retry created account credits: %d, %v", len(credits), err)
	}
}
