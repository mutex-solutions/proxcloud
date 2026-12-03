//go:build integration

package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// sendFixture is a site with billing configured and a send service; bills are seeded as the charge
// job leaves them (OPEN, one item).
type sendFixture struct {
	t    *testing.T
	db   *pgdoc.DB
	repo *billing.Repo
	send *billing.BillSendService
}

func newSendFixture(t *testing.T) *sendFixture {
	t.Helper()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	repo := billing.NewRepo(db)
	return &sendFixture{t: t, db: db, repo: repo, send: billing.NewBillSendService(repo, pricing.NewRepo(db))}
}

// openBill seeds an OPEN bill for the month starting at `start`, with one item of `net` and the given
// adjustments.
func (f *sendFixture) openBill(profileID string, start time.Time, net string, adjustments ...string) string {
	f.t.Helper()
	adj := []any{}
	for _, a := range adjustments {
		adj = append(adj, pgdoc.M{"amount": decimalOf(f.t, a), "type": "PRICE_ADJUSTMENT_RULE", "description": "discount"})
	}
	return mustInsertID(f.t, f.db, "bill", pgdoc.M{
		"billingProfileId": profileID, "status": "OPEN", "invoiceCurrency": "USD",
		"billingCycle": pgdoc.M{"startDate": start, "endDate": start.AddDate(0, 1, 0)},
		"items":        []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(f.t, net)}},
		"adjustments":  adj,
	})
}

func (f *sendFixture) bill(id string) *pricing.Bill {
	f.t.Helper()
	b, err := f.repo.BillByID(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func month(m time.Month) time.Time { return time.Date(2026, m, 1, 0, 0, 0, 0, time.UTC) }

// M3. A bill not sent in the month after its cycle was never sent: the send looked at the previous
// month only. Every OPEN bill whose cycle has ended is sent, oldest first; the running month's is not.
func TestSendIssuesEveryEndedOpenBill(t *testing.T) {
	ctx := context.Background()
	f := newSendFixture(t)
	profile := &billing.BillingProfile{ID: "bp-1", Currency: "USD", Status: billing.StatusActive}
	june := f.openBill(profile.ID, month(time.June), "10")
	august := f.openBill(profile.ID, month(time.August), "20")
	running := f.openBill(profile.ID, month(time.September), "5")

	now := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	n, err := f.send.SendAllBills(ctx, now)
	if err != nil || n != 0 {
		t.Fatalf("no stored profile, nothing to send: %d %v", n, err)
	}
	if ok, err := f.send.SendBillForProfile(ctx, profile, now); err != nil || !ok {
		t.Fatalf("send: %v %v", ok, err)
	}
	jb, ab, rb := f.bill(june), f.bill(august), f.bill(running)
	if jb.Status != pricing.BillStatusSent || jb.InvoiceNumber == "" {
		t.Fatalf("the June bill, two months late: status %s number %q, want SENT and numbered", jb.Status, jb.InvoiceNumber)
	}
	if ab.Status != pricing.BillStatusSent || ab.InvoiceNumber == "" {
		t.Fatalf("the August bill: status %s number %q", ab.Status, ab.InvoiceNumber)
	}
	if jb.InvoiceNumber >= ab.InvoiceNumber {
		t.Fatalf("the older bill is numbered first: June %s, August %s", jb.InvoiceNumber, ab.InvoiceNumber)
	}
	if rb.Status != pricing.BillStatusOpen {
		t.Fatalf("the running month's bill must stay OPEN, got %s", rb.Status)
	}
	// Nothing left to send.
	if ok, err := f.send.SendBillForProfile(ctx, profile, now); err != nil || ok {
		t.Fatalf("second send: %v %v, want nothing", ok, err)
	}
}

// M2. A promotional credit valid during the cycle and expired by the send was dropped. It pays for the
// cycle it was valid in; one that expired before the cycle began does not.
func TestSendUsesAPromotionalCreditValidDuringTheCycle(t *testing.T) {
	ctx := context.Background()
	f := newSendFixture(t)
	profile := &billing.BillingProfile{ID: "bp-1", Currency: "USD", Status: billing.StatusActive}
	promo := func(amount string, expires time.Time) string {
		return mustInsertID(t, f.db, "promotionalCredit", pgdoc.M{
			"billingProfileId": profile.ID, "initialAmount": decimalOf(t, amount), "remainingAmount": decimalOf(t, amount), "expirationDate": expires,
		})
	}
	expiredBefore := promo("100", time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC))
	validInCycle := promo("6", time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC))
	billID := f.openBill(profile.ID, month(time.August), "10")

	if ok, err := f.send.SendBillForProfile(ctx, profile, time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)); err != nil || !ok {
		t.Fatalf("send: %v %v", ok, err)
	}
	b := f.bill(billID)
	if unpaid := pricing.GetUnpaidAmountBillProductCurrency(b); !unpaid.Equal(decimal.NewFromInt(4)) {
		t.Fatalf("unpaid = %s, want 4 (10 less the 6 of the credit valid until 20 August)", unpaid)
	}
	if len(b.AppliedPromotionalCredits) != 1 || b.AppliedPromotionalCredits[0].PromotionalCreditID != validInCycle {
		t.Fatalf("applied promotional credits: %+v", b.AppliedPromotionalCredits)
	}
	var old pricing.PromotionalCredit
	if _, err := f.db.C("promotionalCredit").Get(ctx, expiredBefore, &old); err != nil || !old.RemainingAmount.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("a credit that expired before the cycle must stay untouched: %+v %v", old.RemainingAmount, err)
	}
}

// M7. A bill whose discounts exceed its usage was settled at its negative total, and the settle added
// the difference to the customer's account credit.
func TestSendNeverMintsCreditFromANegativeBill(t *testing.T) {
	ctx := context.Background()
	f := newSendFixture(t)
	profile := &billing.BillingProfile{ID: "bp-1", Currency: "USD", Status: billing.StatusActive}
	created := month(time.July)
	creditID := mustInsertID(t, f.db, "accountCredit", pricing.AccountCredit{
		BillingProfileID: profile.ID, Amount: dptr("40"), InitialAmount: dptr("40"), Currency: "USD", InvoiceCurrency: "USD",
		InvoiceExchangeRate: dptr("1"), CreatedAt: &created,
	})
	billID := f.openBill(profile.ID, month(time.August), "20", "-50")

	if ok, err := f.send.SendBillForProfile(ctx, profile, time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)); err != nil || !ok {
		t.Fatalf("send: %v %v", ok, err)
	}
	var credit pricing.AccountCredit
	if _, err := f.db.C("accountCredit").Get(ctx, creditID, &credit); err != nil {
		t.Fatal(err)
	}
	if !credit.Amount.Equal(decimal.NewFromInt(40)) {
		t.Fatalf("account credit after the send = %s, want 40 (was 70: the bill's -30 was added to it)", credit.Amount)
	}
	b := f.bill(billID)
	if b.Status != pricing.BillStatusPaid || !pricing.GetNetAmountBillProductCurrencyWithAdjustments(b).IsZero() || len(b.AppliedAccountCredits) != 0 {
		t.Fatalf("the bill: status %s net %s applied %+v; want PAID at 0 with nothing applied",
			b.Status, pricing.GetNetAmountBillProductCurrencyWithAdjustments(b), b.AppliedAccountCredits)
	}
}

// A recorded payment above what the bill owes closed the bill and the excess was nowhere.
func TestRecordedOverpaymentBecomesCredit(t *testing.T) {
	ctx := context.Background()
	f := newSendFixture(t)
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-1", "status": billing.StatusActive, "currency": "USD"})
	billID := mustInsertID(t, f.db, "bill", pgdoc.M{
		"billingProfileId": "bp-1", "status": "SENT", "invoiceCurrency": "USD",
		"billingCycle": pgdoc.M{"startDate": month(time.August), "endDate": month(time.September)},
		"items":        []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "10")}},
	})
	pay := billing.NewPayService(f.repo, pricing.NewRepo(f.db))
	received := decimal.NewFromInt(25)
	b, txn, err := pay.RecordManualPayment(ctx, billID, billing.ManualPayment{Amount: &received, Method: "OTHER"})
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != pricing.BillStatusPaid || !pricing.GetUnpaidAmountBillProductCurrency(b).IsZero() {
		t.Fatalf("the bill: %s, unpaid %s; want PAID at 0", b.Status, pricing.GetUnpaidAmountBillProductCurrency(b))
	}
	credits, err := f.repo.AccountCreditsByProfile(ctx, "bp-1")
	if err != nil || len(credits) != 1 || !credits[0].Amount.Equal(decimal.NewFromInt(15)) {
		t.Fatalf("credit from the overpayment: %+v %v, want one of 15", credits, err)
	}
	if !txn.Amount.Equal(decimal.NewFromInt(10)) || !txn.GrossAmount.Equal(received) {
		t.Fatalf("the transaction: applied %s of %s received; want 10 of 25", txn.Amount, txn.GrossAmount)
	}
	// An exact payment mints nothing.
	exact := mustInsertID(t, f.db, "bill", pgdoc.M{
		"billingProfileId": "bp-1", "status": "SENT", "invoiceCurrency": "USD",
		"billingCycle": pgdoc.M{"startDate": month(time.July), "endDate": month(time.August)},
		"items":        []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "7")}},
	})
	if _, _, err := pay.RecordManualPayment(ctx, exact, billing.ManualPayment{Method: "OTHER"}); err != nil {
		t.Fatal(err)
	}
	if credits, _ := f.repo.AccountCreditsByProfile(ctx, "bp-1"); len(credits) != 1 {
		t.Fatalf("an exact payment must mint no credit: %d credits", len(credits))
	}
}

// Two activations that both read the profile NEW (a deposit callback and an operator) both minted the
// provisioning credits.
func TestConcurrentActivationsMintOnce(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo := billing.NewRepo(db)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{
		"baseCurrency":         "USD",
		"provisioningSettings": pgdoc.M{"promotionals": []any{pgdoc.M{"amount": 10, "daysValidity": 30}}},
	})
	bpID := mustInsertID(t, db, "billingProfile", pgdoc.M{"status": "NEW", "email": "new@demo", "currency": "USD"})
	svc := billing.NewActivationService(repo, nil, nil)

	const racers = 8
	stale := make([]*billing.BillingProfile, racers)
	for i := range stale {
		bp, err := repo.FindByID(ctx, bpID)
		if err != nil || bp == nil {
			t.Fatal(err)
		}
		stale[i] = bp // each one read the profile while it was NEW
	}
	var wg sync.WaitGroup
	for i := range stale {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := svc.Activate(ctx, stale[i], billing.SourceAdmin); err != nil {
				t.Errorf("activate: %v", err)
			}
		}()
	}
	wg.Wait()
	if n, _ := db.C("promotionalCredit").Count(ctx, pgdoc.M{"billingProfileId": bpID}); n != 1 {
		t.Fatalf("provisioning credits minted = %d, want 1", n)
	}
	got, _ := repo.FindByID(ctx, bpID)
	if got.Status != billing.StatusActive || len(got.ActivationConstraints) != 1 {
		t.Fatalf("the profile: %s with %d constraints, want ACTIVE with 1", got.Status, len(got.ActivationConstraints))
	}
}
