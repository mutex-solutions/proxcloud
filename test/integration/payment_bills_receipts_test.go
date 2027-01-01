//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// stoppingGW is the process ending between the stored card and the close of its registration.
type stoppingGW struct{ *followGW }

func (stoppingGW) ReleaseSetupIntent(context.Context, string) error { panic("stopped") }

// The payment is saved and the activation behind it cannot be written: the customer paid and stays locked out, and nobody
// repeats the callback. The scan activates the profile, once, and settles nothing again.
func TestScanActivatesAPayerLeftNew(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		method, deposit string // the constraint that waits
		credits         int64
		pay             func(f *followFixture) error
		want            string
	}{
		"deposit": {"paymentMethodDeposit", "20", 1, func(f *followFixture) error {
			_, err := f.funds.ProcessAddFunds(ctx, f.deposit("", "gw-awx", "PENDING", 0))
			return err
		}, billing.StatusActive},
		"deposit with a saved card": {"paymentMethodDeposit", "20", 1, func(f *followFixture) error {
			twenty := decimalOf(f.t, "20")
			_, err := f.collect.CollectByCard(ctx, f.profile, payment.CollectRequest{CardID: f.card, Amount: &twenty})
			return err
		}, billing.StatusActive},
		"card": {"paymentMethodCard", "", 0, func(f *followFixture) error {
			if _, err := f.db.C("creditCard").DeleteByID(ctx, f.card); err != nil {
				return err
			}
			cards := payment.NewRegisterCardService(f.repo, func(*billing.Gateway) payment.Gateway { return f.gw })
			resp, err := cards.RegisterCard(ctx, f.profile, payment.RegisterCardRequest{PaymentGatewayID: "gw-awx"})
			if err != nil {
				return err
			}
			_, err = cards.ProcessRegisterCard(ctx, resp.TransactionID)
			return err
		}, billing.StatusActive},
		"card whose registration was not closed": {"paymentMethodCard", "", 0, func(f *followFixture) error {
			if _, err := f.db.C("creditCard").DeleteByID(ctx, f.card); err != nil {
				return err
			}
			cards := payment.NewRegisterCardService(f.repo, func(*billing.Gateway) payment.Gateway { return stoppingGW{f.gw} })
			resp, err := cards.RegisterCard(ctx, f.profile, payment.RegisterCardRequest{PaymentGatewayID: "gw-awx"})
			if err != nil {
				return err
			}
			func() {
				defer func() { _ = recover() }()
				_, _ = cards.ProcessRegisterCard(ctx, resp.TransactionID)
			}()
			if n, m := f.count("creditCard", pgdoc.M{}), f.count("creditCardTransaction", pgdoc.M{"status": "PENDING"}); n != 1 || m != 1 {
				return fmt.Errorf("%d cards and %d open registrations, want one of each", n, m)
			}
			return nil
		}, billing.StatusActive},
		"deposit below the minimum": {"paymentMethodDeposit", "50", 1, func(f *followFixture) error {
			_, err := f.funds.ProcessAddFunds(ctx, f.deposit("", "gw-awx", "PENDING", 0))
			return err
		}, billing.StatusNew},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			flow := pgdoc.M{"autoActivationEnabled": true, "paymentMethod": "REQUIRED", "paymentMethodCard": "DISABLED", "paymentMethodDeposit": "DISABLED",
				"kyc": "DISABLED", "billingProfileValidation": "DISABLED", "minimumDepositAmount": c.deposit}
			flow[c.method] = "REQUIRED"
			if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"autoActivationFlow": flow,
				"provisioningSettings": pgdoc.M{"promotionals": []any{pgdoc.M{"amount": 25, "daysValidity": 30}}}}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.C("billingProfile").SetByID(ctx, f.profile.ID, pgdoc.M{"status": billing.StatusNew,
				"address": "1 Main St", "city": "Austin", "phone": "4155552671"}, nil); err != nil {
				t.Fatal(err)
			}
			exec := func(sql string) {
				t.Helper()
				if _, err := f.db.Pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
CREATE TRIGGER refuse BEFORE UPDATE ON "billingProfile" FOR EACH ROW EXECUTE FUNCTION refuse()`)
			if err := c.pay(f); err != nil {
				t.Fatal(err)
			}
			f.wantProfile("paid", billing.StatusNew)
			exec(`DROP TRIGGER refuse ON "billingProfile"`)

			f.scanIn(0)
			f.wantProfile("the live flow may still run", billing.StatusNew)
			for range 2 {
				f.scanIn(time.Hour)
				f.wantProfile("scanned", c.want)
			}
			signUp := int64(0)
			if c.want == billing.StatusActive {
				signUp = 1
			}
			if n, m := f.count("accountCredit", pgdoc.M{}), f.count("promotionalCredit", pgdoc.M{}); n != c.credits || m != signUp {
				t.Fatalf("%d credits and %d sign-up credits, want %d and %d", n, m, c.credits, signUp)
			}
		})
	}
}

// Two transfers that make up the invoice total close the bill: the tax on the rounded rest asked for a cent more.
func TestInstallmentsOfTheInvoiceTotalCloseTheBill(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo, prices := billing.NewRepo(db), pricing.NewRepo(db)
	profile, _ := seedPostpaid(t, db, billing.PaymentModePostpaid)
	rates := []any{pgdoc.M{"name": "VAT", "level": "ALL", "rateLevels": []any{pgdoc.M{"level": 1, "percentage": 10}}}}
	sent := func(collected ...any) string {
		return mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": profile.ID, "status": "SENT", "invoiceCurrency": "USD", "taxRates": rates,
			"dueAt": time.Now().UTC().AddDate(0, 0, -20), "collectedAmounts": collected,
			"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "100")}}})
	}
	due := func(id string) string {
		t.Helper()
		b, err := repo.BillByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		dto, err := billing.ToBillDto(profile, b, b.TaxRates, "USD", pricing.NewExchanger(nil), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return dto.UnpaidGrossAmount.String()
	}
	pay := billing.NewPayService(repo, prices)
	record := func(id, amount string) pricing.BillStatus {
		t.Helper()
		d := decimalOf(t, amount)
		b, _, err := pay.RecordManualPayment(ctx, id, billing.ManualPayment{Amount: &d, Method: "BANK_TRANSFER"})
		if err != nil {
			t.Fatal(err)
		}
		return b.Status
	}

	byTransfer, byCard := sent(), sent()
	for _, id := range []string{byTransfer, byCard} {
		if st := record(id, "50"); st != pricing.BillStatusSent || due(id) != "60" {
			t.Fatalf("after 50 of 110: %s, %s due, want SENT and 60", st, due(id))
		}
	}
	if st := record(byTransfer, "60"); st != pricing.BillStatusPaid || due(byTransfer) != "0" {
		t.Fatalf("after 50 and 60: %s, %s due", st, due(byTransfer))
	}
	gw := &fakeGW{}
	collect := payment.NewCollectService(repo, prices, func(*billing.Gateway) payment.Gateway { return gw })
	if txn, err := collect.CollectBill(ctx, profile, byCard, payment.CollectBillRequest{}); err != nil || gw.lastAmountCents != 6000 || txn.Status != pricing.CollectTransactionStatusSuccess {
		t.Fatalf("the card is charged %d cents, %+v %v; want 6000", gw.lastAmountCents, txn, err)
	}
	if due(byCard) != "0" {
		t.Fatalf("%s due after the card", due(byCard))
	}

	// What an older version left: both transfers recorded, a cent of net open.
	part := func(net, gross string) any {
		return pgdoc.M{"amount": decimalOf(t, net), "grossAmount": decimalOf(t, gross), "currency": "USD", "invoiceCurrency": "USD", "exchangeRate": decimalOf(t, "1")}
	}
	left := sent(part("45.45", "50"), part("54.54", "60"))
	if due(left) != "0" {
		t.Fatalf("%s due on a bill paid in full", due(left))
	}
	if at, err := billing.NewBalanceService(repo).DueBills(ctx, profile.ID, time.Now().UTC()); err != nil || len(at) != 0 {
		t.Fatalf("%d bills overdue, %v; want none", len(at), err)
	}
	// A bill reopened after an overpayment: the part that became credit does not pay it a second time.
	if over := sent(part("50", "500")); due(over) != "55" {
		t.Fatalf("%s due beside an overpayment, want 55", due(over))
	}
}

// An older version left a cent of net open on a bill whose transfers make up its total. It is no debt: it suspends nobody at
// a balance limit of a cent, and paying the bill from credit closes it and takes nothing. A cent nobody paid is one.
func TestPaidBillWithACentOpenIsNoDebt(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ last, due, left, want string }{
		{"60", "0", "5", billing.StatusActive},
		{"59.99", "0.01", "4.99", billing.StatusSuspended},
	} {
		t.Run(c.last, func(t *testing.T) {
			f := newFollowFixture(t)
			if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"suspensionConfiguration": pgdoc.M{
				"enabled": true, "type": "BALANCE", "suspendedAt": pgdoc.M{"balance": decimalOf(t, "-0.01")}}}, nil); err != nil {
				t.Fatal(err)
			}
			bill := f.bill("100", 20)
			part := func(net, gross string) any {
				return pgdoc.M{"amount": decimalOf(t, net), "grossAmount": decimalOf(t, gross), "currency": "USD", "invoiceCurrency": "USD", "exchangeRate": decimalOf(t, "1")}
			}
			if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"collectedAmounts": []any{part("45.45", "50"), part("54.54", c.last)},
				"taxRates": []any{pgdoc.M{"name": "VAT", "level": "ALL", "rateLevels": []any{pgdoc.M{"level": 1, "percentage": 10}}}}}, nil); err != nil {
				t.Fatal(err)
			}
			balances := billing.NewBalanceService(f.repo)
			due, err := balances.CurrentDue(ctx, f.profile.ID)
			if err != nil {
				t.Fatal(err)
			}
			balance, err := balances.CurrentBalance(ctx, f.profile.ID, time.Now().UTC())
			if err != nil || due.String() != c.due || !balance.Equal(due.Neg()) {
				t.Fatalf("due %s, balance %s, %v; want %s due", due, balance, err, c.due)
			}
			f.pass()
			f.wantProfile("at the balance limit", c.want)
			credit := mustInsertID(t, f.db, "accountCredit", pgdoc.M{"billingProfileId": f.profile.ID, "currency": "USD", "invoiceCurrency": "USD",
				"initialAmount": decimalOf(t, "5"), "amount": decimalOf(t, "5")})
			if _, err := f.pay.PayBillWithCredits(ctx, f.profile, bill, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			f.wantBill("paid from credit", bill, pricing.BillStatusPaid)
			if ac, err := f.repo.AccountCreditByID(ctx, credit); err != nil || ac.Amount.String() != c.left {
				t.Fatalf("credit %+v %v, want %s left", ac, err, c.left)
			}
		})
	}
}

// The rest of a part payment carries the rounding to whole yen. A payment above it credits what came in above the bill, no more.
func TestOverpaymentAfterAPartWithoutCents(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		tax                 int
		first, last, credit string
	}{
		{0, "100", "2", "1.5"},    // 102 for 100.50
		{10, "100", "20", "8.59"}, // 120 for 110.55, less the tax share
	} {
		t.Run(fmt.Sprintf("%d%% tax", c.tax), func(t *testing.T) {
			db := freshPG(t)
			repo := billing.NewRepo(db)
			mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "JPY"})
			mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "currency": "JPY", "status": "ACTIVE"})
			id := mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": "bp-1", "status": "SENT", "invoiceCurrency": "JPY",
				"taxRates": []any{pgdoc.M{"name": "Tax", "level": "ALL", "rateLevels": []any{pgdoc.M{"level": 1, "percentage": c.tax}}}},
				"items":    []any{pgdoc.M{"resourceType": "instance", "currency": "JPY", "netAmount": decimalOf(t, "100.50")}}})
			pay := billing.NewPayService(repo, pricing.NewRepo(db))
			var bill *pricing.Bill
			for _, amount := range []string{c.first, c.last} {
				d := decimalOf(t, amount)
				var err error
				if bill, _, err = pay.RecordManualPayment(ctx, id, billing.ManualPayment{Amount: &d, Method: "BANK_TRANSFER"}); err != nil {
					t.Fatal(err)
				}
			}
			credits, err := repo.AccountCreditsByProfile(ctx, "bp-1")
			if err != nil || bill.Status != pricing.BillStatusPaid || len(credits) != 1 || credits[0].Amount.String() != c.credit {
				t.Fatalf("bill %s, credits %+v, %v; want PAID and %s", bill.Status, credits, err, c.credit)
			}
		})
	}
}

// A percentage discount leaves fractions of a cent on the net (0.014), the invoice asks for 0.01. What came in above that is
// credited as it is: the fraction does not multiply it.
func TestOverpaymentOfABillWithAFractionalDiscount(t *testing.T) {
	db := freshPG(t)
	repo := billing.NewRepo(db)
	profile, _ := seedPostpaid(t, db, billing.PaymentModePostpaid)
	id := mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": profile.ID, "status": "SENT", "invoiceCurrency": "USD",
		"items":       []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "0.10")}},
		"adjustments": []any{pgdoc.M{"description": "Discount", "amount": decimalOf(t, "-0.086")}}})
	w := doAdmin(newAdminRouter(db, "test-iss", "test-cid", nil), &httpx.RequestContext{Sub: "op-1", Issuer: "test-iss", Azp: "test-cid"},
		http.MethodPost, "/admin/bill/"+id+"/record-payment", `{"amount":"10","method":"BANK_TRANSFER"}`)
	if w.Code != 200 || dataOf(t, w)["status"] != "PAID" {
		t.Fatalf("10 for a bill of 0.01: %d %s, want PAID", w.Code, w.Body)
	}
	credits, err := repo.AccountCreditsByProfile(context.Background(), profile.ID)
	if err != nil || len(credits) != 1 || credits[0].Amount.String() != "9.99" {
		t.Fatalf("credits %+v, %v; want one of 9.99", credits, err)
	}
}

// The answer of a recorded payment is lost and the form is sent again, also while the first request still runs.
func TestRecordBillPaymentAgain(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo := billing.NewRepo(db)
	profile, _ := seedPostpaid(t, db, billing.PaymentModePostpaid)
	id := mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": profile.ID, "status": "SENT", "invoiceCurrency": "USD",
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "100")}}})
	hooks := &recordingHooks{}
	h := newAdminRouter(db, "test-iss", "test-cid", hooks)
	post := func(body string) *httptest.ResponseRecorder {
		return doAdmin(h, &httpx.RequestContext{Sub: "op-1", Issuer: "test-iss", Azp: "test-cid"}, http.MethodPost, "/admin/bill/"+id+"/record-payment", body)
	}
	want := func(what string, payments int64, unpaid string) {
		t.Helper()
		n, err := db.C("collectTransaction").Count(ctx, pgdoc.M{"billId": id})
		if err != nil {
			t.Fatal(err)
		}
		b, err := repo.BillByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := pricing.GetUnpaidAmountBillProductCurrency(b); n != payments || got.String() != unpaid || len(b.CollectedAmounts) != int(payments) {
			t.Fatalf("%s: %d payments, %s unpaid; want %d and %s", what, n, got, payments, unpaid)
		}
	}
	const first = `{"amount":"40","method":"BANK_TRANSFER","reference":"TRX-1","operationId":"op-a"}`
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Go(func() { codes[i] = post(first).Code })
	}
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 {
		t.Fatalf("answers %v, want 200 twice", codes)
	}
	want("sent twice at once", 1, "60")
	if w := post(`{"amount":"40.00","method":"BANK_TRANSFER","reference":"TRX-1","operationId":"op-a"}`); w.Code != 200 || dataOf(t, w)["unpaidAmount"] != 60.0 {
		t.Fatalf("sent again: %d %s", w.Code, w.Body)
	}
	want("sent again", 1, "60")
	for _, body := range []string{`{"amount":"60","method":"OTHER","operationId":"op-a"}`, `{"method":"OTHER","operationId":"op-a"}`} {
		if w := post(body); w.Code != http.StatusConflict {
			t.Fatalf("the id of another amount: %d %s, want 409", w.Code, w.Body)
		}
	}
	want("another amount", 1, "60")
	if w := post(`{"amount":"40","method":"BANK_TRANSFER","reference":"TRX-1","operationId":"op-b"}`); w.Code != 200 {
		t.Fatalf("a second receipt: %d %s", w.Code, w.Body)
	}
	want("a second receipt", 2, "20")
	const rest = `{"method":"OTHER","operationId":"op-c"}`
	for range 2 { // the payment that closed the bill, and its repeat
		if w := post(rest); w.Code != 200 || dataOf(t, w)["status"] != "PAID" {
			t.Fatalf("the rest: %d %s", w.Code, w.Body)
		}
	}
	want("the rest", 3, "0")
	if len(hooks.mails) != 1 {
		t.Fatalf("mails %v, want one", hooks.mails)
	}
}

// A bill whose page shows 0 offers no payment, so it suspends nobody; one yen does.
func TestZeroYenBillDoesNotSuspend(t *testing.T) {
	for _, c := range []struct{ net, currency, want string }{
		{"0.30", "JPY", billing.StatusActive},
		{"0.30", "", billing.StatusActive}, // stored without its currency: the base currency
		{"1", "JPY", billing.StatusSuspended},
	} {
		t.Run(c.net+" "+c.currency, func(t *testing.T) {
			ctx := context.Background()
			f := newFollowFixture(t)
			if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"baseCurrency": "JPY"}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.C("billingProfile").SetByID(ctx, f.profile.ID, pgdoc.M{"currency": "JPY"}, nil); err != nil {
				t.Fatal(err)
			}
			f.profile.Currency = "JPY"
			bill := f.bill(c.net, 20)
			if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"invoiceCurrency": c.currency}, nil); err != nil {
				t.Fatal(err)
			}
			if c.want == billing.StatusActive { // and no card is asked for nothing
				if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 || f.count("collectTransaction", pgdoc.M{}) != 0 {
					t.Fatalf("collect: %d %v, %d charges", paid, err, f.count("collectTransaction", pgdoc.M{}))
				}
			}
			if _, err := f.db.C("creditCard").DeleteByID(ctx, f.card); err != nil {
				t.Fatal(err)
			}
			mails, want := &captureNotifier{}, 0
			if c.want == billing.StatusSuspended {
				want = 1
			}
			f.collect.SetNotifier(mails)
			if _, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || len(mails.calls) != want {
				t.Fatalf("without a card: %v, mails %+v; want %d", err, mails.calls, want)
			}
			if want == 1 && mails.calls[0].key != "notify_customer_has_no_card" {
				t.Fatalf("mail %s", mails.calls[0].key)
			}
			f.pass()
			f.wantProfile("past the threshold", c.want)
		})
	}
}

// The refund mail sends the customer to the history for the credit note: the refunded deposit is listed, and its note opens
// once the provider has confirmed the refund.
func TestRefundedDepositIsListedWithItsCreditNote(t *testing.T) {
	ctx := context.Background()
	a := newAuthzFixture(t)
	payer := a.org("payer", map[string]string{"owner": rbac.RoleOwner})
	profile, _ := seedPostpaid(t, a.db, billing.PaymentModePrepaid)
	if _, err := a.db.C("billingProfile").SetByID(ctx, profile.ID, pgdoc.M{"organizationId": payer}, nil); err != nil {
		t.Fatal(err)
	}
	id := pgdoc.NewID()
	mustInsert(t, a.db, "accountCredit", pgdoc.M{"_id": id, "billingProfileId": profile.ID, "currency": "USD", "initialAmount": decimalOf(t, "25"), "amount": decimalOf(t, "25")})
	mustInsert(t, a.db, "accountCreditTransaction", pgdoc.M{"_id": id, "billingProfileId": profile.ID, "status": "SUCCESS", "externalId": "pi_done", "createdAt": time.Now().UTC(),
		"paymentGatewayId": "gw-awx", "currency": "USD", "grossAmount": decimalOf(t, "25"), "amount": decimalOf(t, "25"), "accountCredit": pgdoc.M{"id": id}})
	r := chi.NewRouter()
	org.NewBillingHandler(a.orgSvc, a.orgPolicy, a.billing, nil, nil, nil, nil, nil, "", user.NewRepo(a.db), nil).Routes(r)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner"})))
		return w
	}
	check := func(what string, note int) {
		t.Helper()
		for _, paged := range []string{"", "&limit=10&after="} {
			w := get("/account-credit-transactions?billingProfileId=" + profile.ID + paged)
			var got struct {
				Data []struct{ ID, Status string } `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
				t.Fatalf("%s: list%s: %d %s", what, paged, w.Code, w.Body)
			}
			if len(got.Data) != 1 || got.Data[0].ID != id || got.Data[0].Status != "REFUNDED" {
				t.Fatalf("%s: list%s: %+v, want the refunded deposit", what, paged, got.Data)
			}
		}
		w := get("/account-credit-transactions/" + profile.ID + "/download/" + id)
		if w.Code != note || (note == 200) != bytes.HasPrefix(w.Body.Bytes(), []byte("%PDF")) {
			t.Fatalf("%s: credit note answers %d, want %d", what, w.Code, note)
		}
	}
	gw := &onceRefundGW{made: map[string]string{}, status: "pending"}
	funds := payment.NewAddFundsService(a.billing, pricing.NewRepo(a.db), func(*billing.Gateway) payment.Gateway { return gw })
	txn, err := funds.RefundFunds(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	check("pending", http.StatusConflict)
	gw.status = "succeeded"
	if err := funds.ReconcileRefund(ctx, txn); err != nil {
		t.Fatal(err)
	}
	check("confirmed", http.StatusOK)
	// A refund from before its state was stored has settled.
	if _, err := a.db.C("accountCreditTransaction").SetByID(ctx, id, pgdoc.M{"metadata": pgdoc.M{}}, nil); err != nil {
		t.Fatal(err)
	}
	check("older", http.StatusOK)
}
