//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// onceRefundGW keeps the refunds it made by reference, as a card gateway does, and can lose the answer to one.
type onceRefundGW struct {
	fakeGW
	made       map[string]string // reference → refund id
	status     string            // what it says of a refund
	lose, down bool
}

func (g *onceRefundGW) Refund(_ context.Context, _, reference string) (payment.RefundResult, error) {
	if g.down {
		return payment.RefundResult{}, errors.New("dial tcp: connection refused")
	}
	if g.made[reference] == "" {
		g.made[reference] = "re_" + reference
	}
	if g.lose {
		return payment.RefundResult{}, errors.New("context deadline exceeded")
	}
	return g.RetrieveRefund(context.Background(), g.made[reference])
}

func (g *onceRefundGW) RetrieveRefund(_ context.Context, id string) (payment.RefundResult, error) {
	return payment.RefundResult{ID: id, Status: g.status, ErrorMessage: map[bool]string{true: "expired_or_canceled_card"}[g.status == "failed"]}, nil
}

type refundFixture struct {
	t     *testing.T
	repo  *billing.Repo
	gw    *onceRefundGW
	svc   *payment.AddFundsService
	mails *captureNotifier
	now   time.Time
	txn   string
}

func newRefundFixture(t *testing.T) *refundFixture {
	db := freshPG(t)
	repo, prices := billing.NewRepo(db), pricing.NewRepo(db)
	profile, _ := seedPostpaid(t, db, billing.PaymentModePrepaid)
	f := &refundFixture{t: t, repo: repo, gw: &onceRefundGW{made: map[string]string{}, status: "succeeded"}, mails: &captureNotifier{}, now: time.Now().UTC(), txn: pgdoc.NewID()}
	mustInsert(t, db, "accountCredit", pgdoc.M{"_id": f.txn, "billingProfileId": profile.ID, "currency": "USD", "initialAmount": decimalOf(t, "25"), "amount": decimalOf(t, "25")})
	mustInsert(t, db, "accountCreditTransaction", pgdoc.M{"_id": f.txn, "billingProfileId": profile.ID, "status": "SUCCESS", "externalId": "pi_done",
		"paymentGatewayId": "gw-awx", "currency": "USD", "grossAmount": decimalOf(t, "25"), "amount": decimalOf(t, "25"), "accountCredit": pgdoc.M{"id": f.txn}})
	f.svc = payment.NewAddFundsService(repo, prices, func(*billing.Gateway) payment.Gateway { return f.gw })
	f.svc.SetNotifier(f.mails)
	return f
}

func (f *refundFixture) scan() {
	f.t.Helper()
	collect := payment.NewCollectService(f.repo, nil, func(*billing.Gateway) payment.Gateway { return f.gw })
	if _, err := payment.NewTransactionScanner(f.repo, f.svc, collect, nil).WithNow(func() time.Time { return f.now }).Scan(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *refundFixture) want(what, status, refund, credit string, mails ...string) {
	f.t.Helper()
	txn, err := f.repo.AccountCreditTransactionByID(context.Background(), f.txn)
	if err != nil {
		f.t.Fatal(err)
	}
	st, _ := txn.Metadata["refund"].(map[string]any)
	ac, _ := f.repo.AccountCreditByID(context.Background(), f.txn)
	if txn.Status != status || st["status"] != refund || !ac.Amount.Equal(decimalOf(f.t, credit)) || (ac.RefundedAt == nil) != (credit != "0") {
		f.t.Fatalf("%s: deposit %s, refund %v, credit %+v; want %s, %s, %s", what, txn.Status, st, ac, status, refund, credit)
	}
	got := []string{}
	for _, m := range f.mails.calls {
		got = append(got, m.key)
	}
	if len(got) != len(mails) || (len(mails) > 0 && got[len(got)-1] != mails[len(mails)-1]) {
		f.t.Fatalf("%s: mails %v, want %v", what, got, mails)
	}
}

// The gateway made the refund and its answer never came: the customer had the money and the credit, and the operator's
// second click was refused for good.
func TestRefundSurvivesALostAnswer(t *testing.T) {
	ctx := context.Background()
	f := newRefundFixture(t)
	f.gw.lose = true
	if txn, err := f.svc.RefundFunds(ctx, f.txn); err != nil || txn.Status != "REFUNDED" {
		t.Fatalf("refund: %+v %v", txn, err)
	}
	f.want("answer lost", "REFUNDED", "PENDING", "0")
	if _, err := f.svc.RefundFunds(ctx, f.txn); err == nil {
		t.Fatal("a second click asked for a second refund")
	}
	f.scan()
	f.want("still no answer", "REFUNDED", "PENDING", "0")
	f.gw.lose = false
	f.scan()
	f.want("answered", "REFUNDED", "SUCCEEDED", "0", "send_refunded_invoice")
	f.scan()
	f.want("settled", "REFUNDED", "SUCCEEDED", "0", "send_refunded_invoice")
	if len(f.gw.made) != 1 {
		t.Fatalf("refunds made: %v", f.gw.made)
	}
}

// The request never reached the gateway, or the process ended before it was sent: it is sent later, however late.
func TestRefundIsSentAgain(t *testing.T) {
	f := newRefundFixture(t)
	f.gw.down = true
	if _, err := f.svc.RefundFunds(context.Background(), f.txn); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.AddDate(0, 0, 60)
	f.scan()
	f.want("gateway down", "REFUNDED", "PENDING", "0")
	f.gw.down = false
	f.scan()
	f.want("gateway back", "REFUNDED", "SUCCEEDED", "0", "send_refunded_invoice")
	if len(f.gw.made) != 1 {
		t.Fatalf("refunds made: %v", f.gw.made)
	}
}

// The bank returns the money weeks after the refund succeeded: the credit has to come back, and the deposit can be
// refunded again.
func TestRefundReturnedByTheBank(t *testing.T) {
	ctx := context.Background()
	f := newRefundFixture(t)
	if _, err := f.svc.RefundFunds(ctx, f.txn); err != nil {
		t.Fatal(err)
	}
	f.want("refunded", "REFUNDED", "SUCCEEDED", "0", "send_refunded_invoice")
	f.now = f.now.AddDate(0, 0, 29)
	f.scan()
	f.want("still with the bank", "REFUNDED", "SUCCEEDED", "0", "send_refunded_invoice")
	f.gw.status = "failed"
	f.now = f.now.AddDate(0, 0, 1)
	f.scan()
	f.want("returned", "SUCCESS", "FAILED", "25", "send_refunded_invoice", "refund_failed")
	f.gw.status = "succeeded"
	if _, err := f.svc.RefundFunds(ctx, f.txn); err != nil {
		t.Fatal(err)
	}
	f.want("refunded again", "REFUNDED", "SUCCEEDED", "0", "", "", "send_refunded_invoice")
	if len(f.gw.made) != 2 {
		t.Fatalf("the second refund was taken for the failed one: %v", f.gw.made)
	}
}

// A bank rejects a refund that had settled and the gateway sends it again: the credit note was issued the first time, and
// neither its date nor its mail is repeated. One that settled before 0.20.0 has only the time it was asked for.
func TestRefundSettledAgainKeepsItsDate(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"settledAt", "requestedAt"} {
		t.Run(key, func(t *testing.T) {
			f := newRefundFixture(t)
			if _, err := f.svc.RefundFunds(ctx, f.txn); err != nil {
				t.Fatal(err)
			}
			txn, err := f.repo.AccountCreditTransactionByID(ctx, f.txn)
			if err != nil {
				t.Fatal(err)
			}
			first := f.now.AddDate(0, -1, 0).Truncate(time.Second)
			st := billing.RefundState(txn)
			for _, k := range []string{"settledAt", "succeededAt", "checkedAt"} {
				delete(st, k)
			}
			st[key] = first
			if _, err := f.repo.SaveAccountCreditTransaction(ctx, txn); err != nil {
				t.Fatal(err)
			}
			f.gw.status = "pending"
			f.scan()
			f.want("sent again", "REFUNDED", "PENDING", "0", "send_refunded_invoice")
			f.gw.status = "succeeded"
			f.scan()
			f.want("settled again", "REFUNDED", "SUCCEEDED", "0", "send_refunded_invoice")
			if txn, err = f.repo.AccountCreditTransactionByID(ctx, f.txn); err != nil {
				t.Fatal(err)
			}
			if got := billing.RefundTime(billing.RefundState(txn), "settledAt"); !got.Equal(first) {
				t.Fatalf("the credit note is dated %s, want %s", got, first)
			}
		})
	}
}

// A bill below what the gateway charges at all: no failure mail, one attempt, no suspension for it.
func TestBillBelowTheMinimumCharge(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo, prices := billing.NewRepo(db), pricing.NewRepo(db)
	profile, _ := seedPostpaid(t, db, billing.PaymentModePostpaid)
	now := time.Now().UTC()
	overdue := func(net string) string {
		return mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": profile.ID, "status": "SENT", "invoiceCurrency": "USD", "dueAt": now.AddDate(0, 0, -10),
			"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, net)}}})
	}
	small := overdue("0.30")
	due := func() int {
		t.Helper()
		at, err := billing.NewBalanceService(repo).DueBills(ctx, profile.ID, now)
		if err != nil {
			t.Fatal(err)
		}
		return len(at)
	}
	charges := func() int64 {
		n, _ := db.C("collectTransaction").Count(ctx, pgdoc.M{"billId": small})
		return n
	}
	gw := &fakeGW{}
	svc := payment.NewCollectService(repo, prices, func(*billing.Gateway) payment.Gateway { return gw })
	mails := &captureNotifier{}
	svc.SetNotifier(mails)
	for range 2 {
		if paid, err := svc.CollectBillingProfile(ctx, profile); err != nil || paid != 0 {
			t.Fatalf("collect: %d %v", paid, err)
		}
	}
	if len(mails.calls) != 0 || charges() != 1 || due() != 0 {
		t.Fatalf("mails %+v, %d charges, %d bills due", mails.calls, charges(), due())
	}
	// The customer's own try is made and answered.
	if txn, err := svc.CollectBill(ctx, profile, small, payment.CollectBillRequest{}); err != nil || txn.Status != pricing.CollectTransactionStatusFailed || txn.ErrorMessage != payment.ErrAmountTooSmall.Error() {
		t.Fatalf("own try: %+v %v", txn, err)
	}
	// A bill that can be charged still counts, and one that grew is charged.
	overdue("20")
	if due() != 1 {
		t.Fatalf("%d bills due, want the one of 20.00", due())
	}
	if _, err := db.C("bill").SetByID(ctx, small, pgdoc.M{"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "0.60")}}}, nil); err != nil {
		t.Fatal(err)
	}
	if paid, err := svc.CollectBillingProfile(ctx, profile); err != nil || paid != 2 {
		t.Fatalf("collect after an edit: %d %v", paid, err)
	}
}

type renewedCardGW struct {
	fakeGW
	expires time.Time
}

func (g *renewedCardGW) RetrieveCard(_ context.Context, token string) (payment.CardDetails, error) {
	return payment.CardDetails{TokenID: token, PanMasked: "*.7777", ExpMonth: int64(g.expires.Month()), ExpYear: int64(g.expires.Year())}, nil
}

// A card is good to the end of its printed month, and one the bank renewed goes on under the same token.
func TestCardInItsExpiryMonth(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo, prices := billing.NewRepo(db), pricing.NewRepo(db)
	profile, cardID := seedPostpaid(t, db, billing.PaymentModePostpaid)
	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	expires := func(at time.Time) {
		t.Helper()
		if _, err := db.C("creditCard").SetByID(ctx, cardID, pgdoc.M{"tokenExpirationDate": at}, nil); err != nil {
			t.Fatal(err)
		}
		mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": profile.ID, "status": "SENT", "invoiceCurrency": "USD",
			"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "20")}}})
	}
	gw := &renewedCardGW{expires: month.AddDate(0, -1, 0)}
	svc := payment.NewCollectService(repo, prices, func(*billing.Gateway) payment.Gateway { return gw })
	mails := &captureNotifier{}
	svc.SetNotifier(mails)

	expires(month)
	if paid, err := svc.CollectBillingProfile(ctx, profile); err != nil || paid != 1 {
		t.Fatalf("in its expiry month: %d paid, %v", paid, err)
	}
	mails.calls = nil
	expires(month.AddDate(0, -1, 0))
	if paid, err := svc.CollectBillingProfile(ctx, profile); err != nil || paid != 0 || len(mails.calls) != 1 || mails.calls[0].key != "notify_customer_has_no_card" {
		t.Fatalf("expired: %d paid, %v, mails %+v", paid, err, mails.calls)
	}
	gw.expires = month.AddDate(3, 0, 0)
	if paid, err := svc.CollectBillingProfile(ctx, profile); err != nil || paid != 1 {
		t.Fatalf("renewed: %d paid, %v", paid, err)
	}
	card, err := repo.CreditCardByID(ctx, cardID)
	if err != nil || card.PanMasked != "*.7777" || !card.TokenExpirationDate.Equal(gw.expires) || card.TokenID != "cst_saved" {
		t.Fatalf("stored card: %+v %v", card, err)
	}
}

// The bank returned the first refund and the operator refunded again. A pass that had read the deposit before that brings the
// answer about the first one: it says nothing about the second.
func TestAnswerAboutAnEarlierRefundChangesNothing(t *testing.T) {
	ctx := context.Background()
	f := newRefundFixture(t)
	f.gw.status = "pending"
	if _, err := f.svc.RefundFunds(ctx, f.txn); err != nil {
		t.Fatal(err)
	}
	first, err := f.repo.AccountCreditTransactionByID(ctx, f.txn)
	if err != nil {
		t.Fatal(err)
	}
	f.gw.status = "failed"
	again, err := f.repo.AccountCreditTransactionByID(ctx, f.txn)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ReconcileRefund(ctx, again); err != nil {
		t.Fatal(err)
	}
	f.want("the first refund failed", "SUCCESS", "FAILED", "25", "refund_failed")
	f.gw.status = "pending"
	if _, err := f.svc.RefundFunds(ctx, f.txn); err != nil {
		t.Fatal(err)
	}
	f.want("refunded again", "REFUNDED", "PENDING", "0", "refund_failed")
	f.gw.status = "failed"
	if err := f.svc.ReconcileRefund(ctx, first); err != nil {
		t.Fatal(err)
	}
	f.want("the late answer about the first", "REFUNDED", "PENDING", "0", "refund_failed")
}
