//go:build integration

package integration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// followGW counts the charges it takes and runs a step while one is taken, once the portal has its id.
type followGW struct {
	fakeGW
	charges int
	during  func()
}

func (g *followGW) CollectPaymentIntent(ctx context.Context, in payment.CollectInput) (payment.PaymentIntentResult, error) {
	if in.Created != nil {
		if err := in.Created("pi_collect"); err != nil {
			return payment.PaymentIntentResult{}, err
		}
	}
	res, err := g.fakeGW.CollectPaymentIntent(ctx, in)
	if err == nil {
		g.charges++
	}
	if g.during != nil {
		g.during()
	}
	return res, err
}

type mailStep func(key string)

func (f mailStep) SendTemplate(_ context.Context, key string, _ []string, _ map[string]any) error {
	f(key)
	return nil
}

func (f mailStep) TrySendTemplate(ctx context.Context, key string, to []string, vars map[string]any) (bool, error) {
	return true, f.SendTemplate(ctx, key, to, vars)
}

// followFixture is the payment services wired as the API wires them, over one profile with a saved card.
type followFixture struct {
	t       *testing.T
	db      *pgdoc.DB
	repo    *billing.Repo
	gw      *followGW
	pay     *billing.PayService
	funds   *payment.AddFundsService
	collect *payment.CollectService
	job     *billing.SuspensionJob
	payErr  error // what paying a deposit's bill answers instead of paying it
	profile *billing.BillingProfile
	card    string
}

func newFollowFixture(t *testing.T) *followFixture {
	db := freshPG(t)
	repo, prices := billing.NewRepo(db), pricing.NewRepo(db)
	f := &followFixture{t: t, db: db, repo: repo, gw: &followGW{}, pay: billing.NewPayService(repo, prices), job: billing.NewSuspensionJob(repo, nil)}
	f.profile, f.card = seedPostpaid(t, db, billing.PaymentModePostpaid)
	mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-bank", "thirdParty": "BankTransfer"})
	if _, err := db.C("billingConfiguration").SetFieldsOne(context.Background(), pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"suspensionConfiguration": pgdoc.M{
		"enabled": true, "type": "DUE_DATE", "suspendedAt": pgdoc.M{"days": 14}}}, nil); err != nil {
		t.Fatal(err)
	}
	factory := func(*billing.Gateway) payment.Gateway { return f.gw }
	f.funds, f.collect = payment.NewAddFundsService(repo, prices, factory), payment.NewCollectService(repo, prices, factory)
	f.pay.SetReviewer(f.job)
	f.funds.SetReviewer(f.job)
	f.collect.SetReviewer(f.job)
	f.funds.SetBillPayer(func(ctx context.Context, profile *billing.BillingProfile, billID string) error {
		if f.payErr != nil {
			return f.payErr
		}
		_, err := f.pay.PayBillWithCredits(ctx, profile, billID, time.Now().UTC())
		return err
	})
	return f
}

func (f *followFixture) bill(net string, overdueDays int) string {
	f.t.Helper()
	return mustInsertID(f.t, f.db, "bill", pgdoc.M{"billingProfileId": f.profile.ID, "status": "SENT", "invoiceCurrency": "USD",
		"dueAt": time.Now().UTC().AddDate(0, 0, -overdueDays),
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(f.t, net)}}})
}

func (f *followFixture) deposit(billID, gateway, status string, age time.Duration) string {
	f.t.Helper()
	at := time.Now().UTC().Add(-age)
	f.gw.captured, f.gw.currency = decimal.NewFromInt(20), "USD"
	return mustInsertID(f.t, f.db, "accountCreditTransaction", pgdoc.M{"billingProfileId": f.profile.ID, "status": status, "billId": billID,
		"paymentGatewayId": gateway, "externalId": "pi_fake", "currency": "USD", "amount": decimalOf(f.t, "20"), "grossAmount": decimalOf(f.t, "20"),
		"createdAt": at, "updatedAt": at})
}

func (f *followFixture) scanIn(d time.Duration) {
	f.t.Helper()
	if _, err := payment.NewTransactionScanner(f.repo, f.funds, f.collect, nil).
		WithNow(func() time.Time { return time.Now().UTC().Add(d) }).Scan(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *followFixture) pass() {
	f.t.Helper()
	if _, err := f.job.ExecuteDunning(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// operatorSuspends suspends the profile from the console's side while a warning is open.
func (f *followFixture) operatorSuspends() {
	f.t.Helper()
	ctx := context.Background()
	if err := f.repo.SaveSuspensionProcess(ctx, &billing.SuspensionProcess{BillingProfileID: f.profile.ID, Status: billing.SuspensionInProgress}); err != nil {
		f.t.Fatal(err)
	}
	if err := billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, f.profile, billing.SourceAdmin); err != nil {
		f.t.Fatal(err)
	}
}

func (f *followFixture) wantProfile(what, status string) *billing.BillingProfile {
	f.t.Helper()
	p, err := f.repo.FindByID(context.Background(), f.profile.ID)
	if err != nil || p == nil || p.Status != status {
		f.t.Fatalf("%s: profile %+v %v, want %s", what, p, err, status)
	}
	return p
}

func (f *followFixture) wantBill(what, id string, status pricing.BillStatus) {
	f.t.Helper()
	if b, err := f.repo.BillByID(context.Background(), id); err != nil || b == nil || b.Status != status {
		f.t.Fatalf("%s: bill %+v %v, want %s", what, b, err, status)
	}
}

func (f *followFixture) count(table string, filter pgdoc.M) int64 {
	f.t.Helper()
	n, err := f.db.C(table).Count(context.Background(), filter)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// The browser leaves while the card is charged: the bill was charged and stayed unpaid, the deposit gave no credit.
func TestChargeOutlivesTheRequest(t *testing.T) {
	f := newFollowFixture(t)
	leave := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		f.gw.during = cancel
		return ctx
	}
	bill := f.bill("20", 0)
	if txn, err := f.collect.CollectBill(leave(), f.profile, bill, payment.CollectBillRequest{}); err != nil || txn.Status != pricing.CollectTransactionStatusSuccess {
		t.Fatalf("bill charge: %+v %v", txn, err)
	}
	f.wantBill("after the charge", bill, pricing.BillStatusPaid)
	amount := decimal.NewFromInt(15)
	if txn, err := f.collect.CollectByCard(leave(), f.profile, payment.CollectRequest{CardID: f.card, Amount: &amount}); err != nil || txn.Status != pricing.CollectTransactionStatusSuccess {
		t.Fatalf("deposit by card: %+v %v", txn, err)
	}
	if n := f.count("accountCredit", pgdoc.M{"billingProfileId": f.profile.ID}); n != 1 {
		t.Fatalf("%d credits, want 1", n)
	}
	// The collect job stopping during a charge: that one is settled, and no other is started.
	first, second := f.bill("20", 0), f.bill("20", 0)
	before := f.gw.charges
	if paid, _ := f.collect.CollectBillingProfile(leave(), f.profile); paid != 1 || f.gw.charges != before+1 {
		t.Fatalf("stopped job: %d paid, %d charges", paid, f.gw.charges-before)
	}
	if n := f.count("bill", pgdoc.M{"status": "PAID", "_id": pgdoc.M{"$in": []string{first, second}}}); n != 1 {
		t.Fatalf("%d of the job's bills are paid, want 1", n)
	}
}

// The process stops while the card is charged: the row knows the payment, so the scanner settles it and nobody charges again.
func TestChargeSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	bill := f.bill("20", 0)
	f.gw.during = func() { panic("stopped") }
	func() {
		defer func() { _ = recover() }()
		_, _ = f.collect.CollectBill(ctx, f.profile, bill, payment.CollectBillRequest{})
	}()
	f.gw.during = nil
	if n := f.count("collectTransaction", pgdoc.M{"billId": bill, "status": "PENDING", "externalId": "pi_collect"}); n != 1 {
		t.Fatalf("%d charges that can be asked about, want 1", n)
	}
	f.scanIn(30 * time.Minute)
	f.wantBill("after the scan", bill, pricing.BillStatusPaid)
	if f.gw.charges != 1 {
		t.Fatalf("%d charges, want 1", f.gw.charges)
	}
}

// unconfirmedGW has a payment that waits for its confirm, until it is cancelled.
type unconfirmedGW struct {
	followGW
	status    string
	cancelErr error
	cancelled int
}

func (g *unconfirmedGW) RetrievePaymentIntent(context.Context, string) (payment.PaymentIntentResult, error) {
	res := g.paid("pi_collect")
	res.Status = g.status
	return res, nil
}

func (g *unconfirmedGW) CancelPaymentIntent(context.Context, string) error {
	if g.cancelErr == nil {
		g.status, g.cancelled = "canceled", g.cancelled+1
	}
	return g.cancelErr
}

// The process stopped after it stored the payment's id and before the confirm: nothing was charged, and the bill could not
// be paid any more. The scan cancels the payment at the gateway, and only then frees the bill.
func TestUnconfirmedChargeFreesItsBill(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"requires_confirmation", "requires_payment_method"} { // Stripe's and Airwallex's word for it
		t.Run(status, func(t *testing.T) {
			f := newFollowFixture(t)
			gw := &unconfirmedGW{status: status, cancelErr: errors.New("connection reset by peer")}
			prices := pricing.NewRepo(f.db)
			factory := func(*billing.Gateway) payment.Gateway { return gw }
			f.funds, f.collect = payment.NewAddFundsService(f.repo, prices, factory), payment.NewCollectService(f.repo, prices, factory)
			bill := f.bill("20", 0)
			charge := mustInsertID(t, f.db, "collectTransaction", pgdoc.M{"billId": bill, "billingProfileId": f.profile.ID, "status": "PENDING",
				"externalId": "pi_collect", "paymentGatewayId": "gw-awx", "currency": "USD", "amount": decimalOf(t, "20"), "grossAmount": decimalOf(t, "20"),
				"exchangeRate": decimalOf(t, "1"), "creditCardId": f.card, "createdAt": time.Now().UTC()})
			want := func(when string, status pricing.CollectTransactionStatus, cancelled int) {
				t.Helper()
				if row, err := f.repo.CollectTransactionByID(ctx, charge); err != nil || row.Status != status || gw.cancelled != cancelled {
					t.Fatalf("%s: %+v %v, cancelled %d times", when, row, err, gw.cancelled)
				}
			}
			f.scanIn(30 * time.Minute)
			want("the cancel failed", pricing.CollectTransactionStatusPending, 0)
			if paid, _ := f.collect.CollectBillingProfile(ctx, f.profile); paid != 0 || gw.charges != 0 {
				t.Fatalf("charged beside a payment that is not cancelled: %d paid, %d charges", paid, gw.charges)
			}
			gw.cancelErr = nil
			scanner := payment.NewTransactionScanner(f.repo, f.funds, f.collect, nil)
			if _, err := scanner.RecheckCollect(ctx, charge); err != nil {
				t.Fatal(err)
			}
			want("a re-check while the charge may still run", pricing.CollectTransactionStatusPending, 0)
			f.scanIn(30 * time.Minute)
			want("the scan", pricing.CollectTransactionStatusFailed, 1)
			gw.status = "succeeded" // the next payment's
			if txn, err := f.collect.CollectBill(ctx, f.profile, bill, payment.CollectBillRequest{}); err != nil || txn.Status != pricing.CollectTransactionStatusSuccess {
				t.Fatalf("the customer pays again: %+v %v", txn, err)
			}
			f.wantBill("paid again", bill, pricing.BillStatusPaid)
			if gw.charges != 1 {
				t.Fatalf("%d charges, want 1", gw.charges)
			}
		})
	}
}

// An operator suspends the customer while the job sends its warning: the job's own save took the mark away, and the next
// pass after the payment ended the operator's suspension.
func TestOperatorSuspensionDuringTheWarningStays(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"suspensionConfiguration": pgdoc.M{
		"enabled": true, "type": "DUE_DATE", "suspendedAt": pgdoc.M{"days": 14}, "notifications": []any{pgdoc.M{"days": 1}}}}, nil); err != nil {
		t.Fatal(err)
	}
	bill := f.bill("20", 20)
	warned := false
	f.job.SetNotifier(mailStep(func(key string) {
		if key == "notify_customer_is_suspended" {
			t.Error("the job sent a second suspension notice after the operator suspended the profile")
		}
		if key != "notify_customer_before_suspension" {
			return
		}
		warned = true
		p, err := f.repo.FindByID(ctx, f.profile.ID)
		if err == nil {
			err = billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, p, billing.SourceAdmin)
		}
		if err != nil {
			t.Error(err)
		}
	}))
	f.pass()
	if proc, err := f.repo.FindFirstSuspensionByStatus(ctx, f.profile.ID, billing.SuspensionSuspended); err != nil || !warned || proc == nil || proc.SuspendedBy != billing.SourceAdmin || len(proc.Notifications) != 1 {
		t.Fatalf("warned %v, process %+v %v", warned, proc, err)
	}
	if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"status": "PAID"}, nil); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.wantProfile("the operator's suspension", billing.StatusSuspended)
}

// Both calls read the old automatic suspension. The operator is first in line to mark the process.
func TestStaleReviewCannotResumeANewSuspension(t *testing.T) {
	ctx := t.Context()
	f := newFollowFixture(t)
	bill := f.bill("20", 20)
	f.pass()
	p := f.wantProfile("automatic suspension", billing.StatusSuspended)
	proc, err := f.repo.FindFirstSuspensionByStatus(ctx, p.ID, billing.SuspensionSuspended)
	if err != nil || proc == nil {
		t.Fatalf("automatic suspension: %v %v", proc, err)
	}
	if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"status": "PAID"}, nil); err != nil {
		t.Fatal(err)
	}
	f.job.SetNotifier(mailStep(func(key string) { t.Errorf("stale review sent %s", key) }))
	operator := *p
	var suspendErr, reviewErr error
	whileLocked(t, f.db, "suspension", proc.ID, func() {
		suspendErr = billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, &operator, billing.SourceAdmin)
	}, func() {
		reviewErr = f.job.ReviewBillingProfile(billing.WithoutNewPayment(ctx), p)
	})
	if suspendErr != nil || reviewErr != nil {
		t.Fatal(suspendErr, reviewErr)
	}
	f.wantProfile("operator won", billing.StatusSuspended)
}

// The pass read the debt and found no process. The customer pays and an operator suspends before the pass writes: a process
// opened then carried no mark, and the next pass ended the operator's suspension.
func TestStalePassCannotOpenAProcessOnAnOperatorsSuspension(t *testing.T) {
	ctx := t.Context()
	f := newFollowFixture(t)
	bill := f.bill("20", 20)
	operator := *f.profile
	var suspendErr, passErr error
	whileLocked(t, f.db, "billingProfile", f.profile.ID, func() {
		suspendErr = billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, &operator, billing.SourceAdmin)
	}, func() {
		_, passErr = f.job.ExecuteDunning(ctx)
	})
	if suspendErr != nil || passErr != nil {
		t.Fatal(suspendErr, passErr)
	}
	if n := f.count("suspension", pgdoc.M{}); n != 0 {
		t.Errorf("the stale pass opened %d processes", n)
	}
	if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"status": "PAID"}, nil); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.wantProfile("the operator's suspension", billing.StatusSuspended)
}

// The same operator suspends the profile again during the resume mail. Only the next payment can end that suspension.
func TestOperatorSuspensionDuringResumeStaysUntilNextPayment(t *testing.T) {
	ctx := t.Context()
	f := newFollowFixture(t)
	bill := f.bill("20", 20)
	f.operatorSuspends()
	f.job.SetNotifier(mailStep(func(key string) {
		if key == "notify_customer_is_resumed" {
			f.job.SetNotifier(nil)
			p := f.wantProfile("during the resume mail", billing.StatusActive)
			if err := billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, p, billing.SourceAdmin); err != nil {
				t.Fatal(err)
			}
		}
	}))
	pay := func(billID string) {
		t.Helper()
		if _, err := f.funds.ProcessAddFunds(ctx, f.deposit(billID, "gw-awx", "PENDING", 0)); err != nil {
			t.Fatal(err)
		}
	}
	pay(bill)
	f.wantBill("first payment", bill, pricing.BillStatusPaid)
	f.pass()
	f.wantProfile("operator suspended again", billing.StatusSuspended)
	pay("")
	f.wantProfile("next payment", billing.StatusActive)
}

// The customer pays and leaves while the mail is sent: the suspension ended only when the page stayed open.
func TestPaidBillResumesWhenTheBrowserLeaves(t *testing.T) {
	f := newFollowFixture(t)
	bill := f.bill("20", 20)
	f.pass()
	p := f.wantProfile("overdue", billing.StatusSuspended)
	mustInsert(t, f.db, "accountCredit", pgdoc.M{"billingProfileId": p.ID, "amount": decimalOf(t, "20"), "currency": "USD",
		"invoiceCurrency": "USD", "invoiceExchangeRate": decimalOf(t, "1"), "createdAt": time.Now().UTC()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	atMail := ""
	f.pay.SetNotifier(mailStep(func(string) {
		if p, _ := f.repo.FindByID(context.Background(), p.ID); p != nil {
			atMail = p.Status
		}
		cancel()
	}))
	if _, err := f.pay.PayBillWithCredits(ctx, p, bill, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if atMail != billing.StatusActive {
		t.Fatalf("profile while the mail is sent: %q, the mail server kept the customer suspended", atMail)
	}
	f.wantProfile("paid", billing.StatusActive)
}

// The review after a payment never ran: the next pass runs it. A suspension an operator made stays.
func TestSuspensionPassRepeatsAMissedReview(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	clouds := &scriptedClouds{}
	f.job.SetCloudSuspender(clouds)
	bill := f.bill("20", 20)
	f.pass()
	f.pass()
	f.wantProfile("still overdue", billing.StatusSuspended)
	paid := pgdoc.M{"status": "PAID"}
	if _, err := f.db.C("bill").SetByID(ctx, bill, paid, nil); err != nil {
		t.Fatal(err)
	}
	f.pass()
	p := f.wantProfile("paid", billing.StatusActive)
	if len(clouds.resumed) != 1 || f.count("suspension", pgdoc.M{"billingProfileId": p.ID, "status": billing.SuspensionResolved}) != 1 {
		t.Fatalf("resumed %v", clouds.resumed)
	}

	f.operatorSuspends()
	// An older unmarked process sorts first by ID. It must not hide the operator's mark.
	mustInsert(t, f.db, "suspension", pgdoc.M{"_id": "0", "billingProfileId": p.ID, "status": billing.SuspensionSuspended})
	f.pass()
	f.wantProfile("suspended by an operator", billing.StatusSuspended)
}

// The Admin API suspends and resumes like the console: a process left from before does not let a pass end its suspension, not
// even one that runs while the servers are still being paused.
func TestSuspensionPassLeavesAnAdminAPISuspension(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	clouds := &scriptedClouds{}
	act := billing.NewActivationService(f.repo, nil, nil)
	act.SetClouds(clouds)
	h := adminapi.NewHandler(f.db, org.NewRepo(f.db), user.NewRepo(f.db), nil, audit.NewService(audit.NewRepo(f.db), slog.Default()), "", "")
	h.SetActivation(act)
	r := chi.NewRouter()
	h.Routes(r)
	call := func(action string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/billing_profiles/"+f.profile.ID+"/"+action, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body)
		}
	}
	bill := f.bill("20", 20)
	f.pass()
	f.wantProfile("overdue", billing.StatusSuspended)
	call("resume")
	f.wantProfile("resumed", billing.StatusActive)
	if n := f.count("suspension", pgdoc.M{"status": billing.SuspensionResolved}); n != 1 {
		t.Fatalf("%d processes resolved by the resume, want 1", n)
	}
	if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"status": "PAID"}, nil); err != nil {
		t.Fatal(err)
	}
	// What a resume of an earlier release left, and a warning beside it.
	for _, status := range []string{billing.SuspensionSuspended, billing.SuspensionInProgress} {
		if err := f.repo.SaveSuspensionProcess(ctx, &billing.SuspensionProcess{BillingProfileID: f.profile.ID, Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	clouds.during = func(context.Context, string) { f.pass() }
	call("suspend")
	f.wantProfile("a pass during the walk", billing.StatusSuspended)
	f.pass()
	f.wantProfile("the next pass", billing.StatusSuspended)
	if len(clouds.suspended) != 1 {
		t.Fatalf("walks %v", clouds.suspended)
	}
}

// Only a payment that settles ends a suspension an operator made: a repeat and a refused charge bring no money.
func TestOnlyAPaymentEndsAnOperatorsSuspension(t *testing.T) {
	ctx := context.Background()
	process := func(f *followFixture, deposit string) {
		f.t.Helper()
		if _, err := f.funds.ProcessAddFunds(ctx, deposit); err != nil {
			f.t.Fatal(err)
		}
	}
	credit := func(f *followFixture) {
		mustInsert(f.t, f.db, "accountCredit", pgdoc.M{"billingProfileId": f.profile.ID, "amount": decimalOf(f.t, "20"), "currency": "USD",
			"invoiceCurrency": "USD", "invoiceExchangeRate": decimalOf(f.t, "1"), "createdAt": time.Now().UTC()})
	}
	for name, c := range map[string]struct {
		run  func(f *followFixture)
		want string
	}{
		"old deposit called again": {func(f *followFixture) { process(f, f.deposit("", "gw-awx", "SUCCESS", 90*24*time.Hour)) }, billing.StatusSuspended},
		"scan pays the bill": {func(f *followFixture) {
			bill := f.bill("20", 0)
			f.deposit(bill, "gw-awx", "SUCCESS", time.Hour)
			credit(f)
			f.scanIn(0)
			f.wantBill("scan", bill, pricing.BillStatusPaid)
		}, billing.StatusSuspended},
		"scan cannot pay the bill": {func(f *followFixture) {
			f.deposit(f.bill("20", 0), "gw-awx", "SUCCESS", time.Hour)
			f.payErr = errors.New("connection reset by peer")
			f.scanIn(0)
		}, billing.StatusSuspended},
		"charge below the minimum": {func(f *followFixture) {
			txn, err := f.collect.CollectBill(ctx, f.profile, f.bill("0.30", 0), payment.CollectBillRequest{})
			if err != nil || txn.Status != pricing.CollectTransactionStatusFailed {
				f.t.Fatalf("%+v %v", txn, err)
			}
		}, billing.StatusSuspended},
		"deposit": {func(f *followFixture) { process(f, f.deposit("", "gw-awx", "PENDING", 0)) }, billing.StatusActive},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			f.operatorSuspends()
			c.run(f)
			f.wantProfile(name, c.want)
		})
	}
}

// A deposit made for a bill leaves it unpaid when the step after the credit is lost: the callback and the scanner repeat it.
func TestDepositPaysItsBillLater(t *testing.T) {
	ctx := context.Background()
	for name, repeat := range map[string]func(f *followFixture, deposit string){
		"repeated callback": func(f *followFixture, deposit string) {
			if _, err := f.funds.ProcessAddFunds(ctx, deposit); err != nil {
				f.t.Fatal(err)
			}
		},
		"scan": func(f *followFixture, _ string) { f.scanIn(30 * time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			bill := f.bill("20", 20)
			f.pass()
			deposit := f.deposit(bill, "gw-awx", "PENDING", 0)
			f.payErr = errors.New("connection reset by peer")
			if txn, err := f.funds.ProcessAddFunds(ctx, deposit); err != nil || txn.Status != "SUCCESS" {
				t.Fatalf("%+v %v", txn, err)
			}
			f.wantBill("store down", bill, pricing.BillStatusSent)
			f.payErr = nil
			// The saved card is not charged for it meanwhile.
			f.profile.Status = billing.StatusActive
			if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 || f.gw.charges != 0 {
				t.Fatalf("collect: %d paid, %d charges, %v", paid, f.gw.charges, err)
			}
			repeat(f, deposit)
			repeat(f, deposit)
			f.wantBill("repeated", bill, pricing.BillStatusPaid)
			f.wantProfile("repeated", billing.StatusActive)
			if n := f.count("accountCredit", pgdoc.M{}); n != 1 {
				t.Fatalf("%d credits, want 1", n)
			}
			if total, err := f.repo.AccountCreditTotal(ctx, f.profile.ID); err != nil || !total.IsZero() {
				t.Fatalf("credit left: %s %v", total, err)
			}
		})
	}
}

func TestBillDepositScanAfterCreditSpentElsewhere(t *testing.T) {
	f := newFollowFixture(t)
	bill := f.bill("20", 0)
	f.deposit(bill, "gw-awx", "SUCCESS", time.Hour)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(old) })

	f.scanIn(0) // the deposit succeeded, but there is no credit left
	f.wantBill("credit spent", bill, pricing.BillStatusSent)
	if logs.Len() != 0 {
		t.Errorf("unexpected scan error: %s", &logs)
	}
	f.payErr = errors.New("cannot read credits")
	f.scanIn(0)
	if !bytes.Contains(logs.Bytes(), []byte(f.payErr.Error())) {
		t.Errorf("missing store error: %s", &logs)
	}
}

// The browser leaves while the deposit is settled.
func TestDepositSettleOutlivesTheRequest(t *testing.T) {
	f := newFollowFixture(t)
	bill := f.bill("20", 0)
	deposit := f.deposit(bill, "gw-awx", "PENDING", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.funds.SetNotifier(mailStep(func(string) { cancel() }))
	if txn, err := f.funds.ProcessAddFunds(ctx, deposit); err != nil || txn.Status != "SUCCESS" {
		t.Fatalf("%+v %v", txn, err)
	}
	f.wantBill("settled", bill, pricing.BillStatusPaid)
}

// The collect job charges only what nobody is paying: the customer paid by bank transfer and by card.
func TestCollectJobLeavesABillBeingPaid(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	for name, c := range map[string]struct {
		gateway, status string
		age             time.Duration
		charged         bool
	}{
		"transfer under way":  {"gw-bank", "PENDING", 5 * day, false},
		"transfer given up":   {"gw-bank", "PENDING", 11 * day, true},
		"transfer cancelled":  {"gw-bank", "CANCELLED", day, true},
		"card payment now":    {"gw-awx", "PENDING", time.Minute, false},
		"card payment left":   {"gw-awx", "PENDING", 2 * day, true},
		"deposit being taken": {"gw-bank", "PROCESSING", day, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			bill := f.bill("20", 0)
			f.deposit(bill, c.gateway, c.status, c.age)
			paid, err := f.collect.CollectBillingProfile(ctx, f.profile)
			if err != nil || (paid == 1) != c.charged || (f.gw.charges == 1) != c.charged {
				t.Fatalf("%d paid, %d charges, %v; want charged %v", paid, f.gw.charges, err, c.charged)
			}
			if !c.charged { // the customer can still choose the card
				if txn, err := f.collect.CollectBill(ctx, f.profile, bill, payment.CollectBillRequest{}); err != nil || txn.Status != pricing.CollectTransactionStatusSuccess {
					t.Fatalf("own payment: %+v %v", txn, err)
				}
			}
		})
	}
	t.Run("paid during the run", func(t *testing.T) {
		f := newFollowFixture(t)
		bills := []string{f.bill("20", 0), f.bill("20", 0)}
		f.gw.during = func() { // whichever is charged first, the other one is paid from credit now
			for _, id := range bills {
				if f.count("collectTransaction", pgdoc.M{"billId": id}) == 0 {
					if _, err := f.db.C("bill").SetByID(ctx, id, pgdoc.M{"status": "PAID"}, nil); err != nil {
						t.Error(err)
					}
				}
			}
		}
		if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 1 || f.gw.charges != 1 {
			t.Fatalf("%d paid, %d charges, %v", paid, f.gw.charges, err)
		}
	})
}

// 0.19.1 stored a refusal for the amount as any other failure: the customer was suspended over a bill no card can pay.
func TestBillBelowTheMinimumChargeFromBefore(t *testing.T) {
	ctx := context.Background()
	for name, message := range map[string]string{
		"Stripe":    `{"code":"amount_too_small","status":400,"message":"Amount must be at least $0.50 usd","type":"invalid_request_error"}`,
		"Airwallex": "airwallex: The amount is below the limit (amount_below_limit)",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			small := f.bill("0.30", 20)
			f.pass()
			f.wantProfile("no charge yet", billing.StatusSuspended)
			charge := pgdoc.M{"billId": small, "billingProfileId": f.profile.ID, "status": "FAILED", "paymentGatewayId": "gw-awx", "currency": "USD",
				"grossAmount": decimalOf(t, "0.30"), "errorMessage": "Your card was declined. (card_declined)", "metadata": pgdoc.M{}}
			mustInsert(t, f.db, "collectTransaction", charge)
			f.pass()
			f.wantProfile("declined", billing.StatusSuspended)
			charge["errorMessage"] = message
			delete(charge, "_id")
			mustInsert(t, f.db, "collectTransaction", charge)
			f.pass()
			f.wantProfile("too small", billing.StatusActive)
			f.pass()
			f.wantProfile("next pass", billing.StatusActive)
		})
	}
	t.Run("own try", func(t *testing.T) {
		f := newFollowFixture(t)
		small := f.bill("0.30", 20)
		f.pass()
		p := f.wantProfile("no charge yet", billing.StatusSuspended)
		if txn, err := f.collect.CollectBill(ctx, p, small, payment.CollectBillRequest{}); err != nil || txn.Status != pricing.CollectTransactionStatusFailed {
			t.Fatalf("%+v %v", txn, err)
		}
		f.wantProfile("after the try", billing.StatusActive)
	})
}

// Before v0.20.0 the Admin API suspended a profile and left its open warning as it was. A payment ends that suspension, and
// nothing else does.
func TestPaymentEndsASuspensionWithAnOpenWarning(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	if err := f.repo.SaveSuspensionProcess(ctx, &billing.SuspensionProcess{BillingProfileID: f.profile.ID, Status: billing.SuspensionInProgress}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("billingProfile").SetByID(ctx, f.profile.ID, pgdoc.M{"status": billing.StatusSuspended}, nil); err != nil {
		t.Fatal(err)
	}
	open := pgdoc.M{"status": billing.SuspensionInProgress}
	billing.ReviewAfterPayment(billing.WithoutNewPayment(ctx), f.job, f.wantProfile("suspended", billing.StatusSuspended))
	f.pass()
	p := f.wantProfile("no payment", billing.StatusSuspended)
	if n := f.count("suspension", open); n != 1 {
		t.Fatalf("%d open warnings without a payment, want 1", n)
	}
	billing.ReviewAfterPayment(ctx, f.job, p)
	f.wantProfile("paid", billing.StatusActive)
	if n := f.count("suspension", open); n != 0 {
		t.Fatalf("%d open warnings after the payment", n)
	}
}

// A resume or a suspend whose profile cannot be written leaves the process as it was: a payment can still end the suspension.
func TestStatusAndSuspensionProcessChangeTogether(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	act := billing.NewActivationService(f.repo, nil, nil)
	refuse := func(on bool) {
		t.Helper()
		sql := `DROP TRIGGER refuse ON "billingProfile"`
		if on {
			sql = `CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
CREATE TRIGGER refuse BEFORE UPDATE ON "billingProfile" FOR EACH ROW EXECUTE FUNCTION refuse()`
		}
		if _, err := f.db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.repo.SaveSuspensionProcess(ctx, &billing.SuspensionProcess{BillingProfileID: f.profile.ID, Status: billing.SuspensionInProgress}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		change        func(context.Context, *billing.BillingProfile, string) error
		profile, proc string
	}{{act.Suspend, billing.StatusActive, billing.SuspensionInProgress}, {act.Unsuspend, billing.StatusSuspended, billing.SuspensionSuspended}} {
		p := f.wantProfile("before", c.profile)
		refuse(true)
		if err := c.change(ctx, p, billing.SourceAdmin); err == nil || p.Status != c.profile {
			t.Fatalf("the refused write: %v, profile %s", err, p.Status)
		}
		f.wantProfile("refused", c.profile)
		if n := f.count("suspension", pgdoc.M{"status": c.proc}); n != 1 {
			t.Fatalf("%d processes %s after the refused write, want 1", n, c.proc)
		}
		refuse(false)
		if err := c.change(ctx, p, billing.SourceAdmin); err != nil {
			t.Fatal(err)
		}
	}
	f.wantProfile("resumed", billing.StatusActive)
}

// race starts first and then second while the profile's row is locked, each up to where it waits for it, and lets them go on.
func (f *followFixture) race(first, second func()) {
	f.t.Helper()
	ctx := context.Background()
	var both sync.WaitGroup
	err := f.db.WithTx(ctx, func(held context.Context) error {
		if _, err := f.db.C("billingProfile").GetForUpdate(held, f.profile.ID, &pgdoc.M{}); err != nil {
			return err
		}
		for i, run := range []func(){first, second} {
			both.Go(run)
			for n, end := 0, time.Now().Add(20*time.Second); n <= i; time.Sleep(10 * time.Millisecond) {
				if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n); err != nil || time.Now().After(end) {
					return fmt.Errorf("%d connections wait for a lock, want %d: %v", n, i+1, err)
				}
			}
		}
		return nil
	})
	both.Wait()
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestOverlappingPassesOpenOneWarning(t *testing.T) {
	f := newFollowFixture(t)
	f.bill("20", 20)
	var first, second error
	f.race(func() { _, first = f.job.ExecuteDunning(t.Context()) }, func() { _, second = f.job.ExecuteDunning(t.Context()) })
	if first != nil || second != nil {
		t.Fatal(first, second)
	}
	if n := f.count("suspension", pgdoc.M{}); n != 1 {
		t.Fatalf("opened %d processes for one debt, want 1", n)
	}
}

// A process left by an older release or an interrupted resume must not count as notice of the next debt.
func TestNewDebtAfterDuplicateWarnings(t *testing.T) {
	for _, tc := range []struct {
		review    string
		days      int
		duplicate string
	}{
		{"payment", 5, billing.SuspensionInProgress},
		{"next pass", 5, billing.SuspensionInProgress},
		{"operator", 5, billing.SuspensionInProgress},
		{"resume", 20, billing.SuspensionInProgress},
		{"resume", 20, billing.SuspensionSuspended},
		{"old operator resume", 20, ""},
		{"old operator resume", 20, billing.SuspensionInProgress},
		{"interrupted resume", 20, ""},
	} {
		t.Run(tc.review+"/"+tc.duplicate, func(t *testing.T) {
			f, ctx := newFollowFixture(t), t.Context()
			if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"suspensionConfiguration": pgdoc.M{
				"enabled": true, "type": "DUE_DATE", "notifications": []any{pgdoc.M{"days": 1}}, "suspendedAt": pgdoc.M{"days": 14}}}, nil); err != nil {
				t.Fatal(err)
			}
			mails := &warningMails{up: true}
			f.job.SetNotifier(mails)
			bill := f.bill("20", tc.days)
			f.pass()
			proc, err := f.repo.FindFirstSuspensionByStatusIn(ctx, f.profile.ID, billing.SuspensionInProgress, billing.SuspensionSuspended)
			if err != nil || proc == nil || mails.tried != 1 {
				t.Fatalf("first warning: %v, %v, %d mails", proc, err, mails.tried)
			}
			want := int64(1)
			if tc.duplicate != "" {
				dup := *proc
				dup.ID, dup.Status = "", tc.duplicate
				if err := f.repo.SaveSuspensionProcess(ctx, &dup); err != nil {
					t.Fatal(err)
				}
				want++
			}
			if tc.review == "operator" {
				if err := billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, f.profile, billing.SourceAdmin); err != nil {
					t.Fatal(err)
				}
			}
			if tc.review == "payment" || tc.review == "operator" {
				if _, _, err := f.pay.RecordManualPayment(ctx, bill, billing.ManualPayment{}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"status": "PAID"}, nil); err != nil {
					t.Fatal(err)
				}
				switch tc.review {
				case "old operator resume": // Older releases changed only the profile.
					if _, err := f.db.C("billingProfile").SetByID(ctx, f.profile.ID, pgdoc.M{"status": billing.StatusActive}, nil); err != nil {
						t.Fatal(err)
					}
				case "interrupted resume":
					p := f.wantProfile("before resume", billing.StatusSuspended)
					walk, cancel := context.WithCancel(ctx)
					defer cancel()
					f.job.SetCloudSuspender(&scriptedClouds{during: func(context.Context, string) {
						f.pass()
						if f.count("suspension", pgdoc.M{"status": billing.SuspensionSuspended}) != 1 {
							t.Fatal("pass closed the process during the resume walk")
						}
						cancel() // The profile is ACTIVE, but the final RESOLVED write cannot run.
					}})
					if err := f.job.ReviewBillingProfile(walk, p); !errors.Is(err, context.Canceled) {
						t.Fatalf("interrupted resume: %v", err)
					}
					f.job.SetCloudSuspender(nil)
				}
				if tc.review == "old operator resume" || tc.review == "interrupted resume" {
					if _, err := f.db.C("suspension").SetByID(ctx, proc.ID, pgdoc.M{"updatedAt": time.Now().UTC().Add(-3 * time.Hour)}, nil); err != nil {
						t.Fatal(err)
					}
				}
				f.pass()
			}
			f.wantProfile("paid", billing.StatusActive)
			if n := f.count("suspension", pgdoc.M{"status": billing.SuspensionResolved}); n != want {
				t.Errorf("resolved %d processes, want %d", n, want)
			}
			f.bill("20", 20)
			f.pass()
			f.wantProfile("new debt", billing.StatusSuspended)
			if mails.tried != 2 {
				t.Errorf("%d warnings for two debts, want 2", mails.tried)
			}
		})
	}
}

// An operator suspends the profile while a pass that read it as ACTIVE is about to open a warning. Without a warning from
// before, no payment ends the suspension. With one, it has the operator's mark.
func TestWarningAndAnOperatorsSuspensionAtOnce(t *testing.T) {
	ctx := context.Background()
	for name, operatorFirst := range map[string]bool{"the operator is first": true, "the pass is first": false} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"suspensionConfiguration": pgdoc.M{
				"enabled": true, "type": "DUE_DATE", "notifications": []any{pgdoc.M{"days": 1}}, "suspendedAt": pgdoc.M{"days": 14}}}, nil); err != nil {
				t.Fatal(err)
			}
			bill := f.bill("20", 5)
			operators := f.wantProfile("before", billing.StatusActive)
			var suspendErr, passErr error
			suspend := func() {
				suspendErr = billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, operators, billing.SourceAdmin)
			}
			pass := func() { _, passErr = f.job.ExecuteDunning(ctx) }
			want, marked := billing.StatusSuspended, int64(0)
			if operatorFirst {
				f.race(suspend, pass)
			} else {
				f.race(pass, suspend)
				want, marked = billing.StatusActive, 1
			}
			if suspendErr != nil || passErr != nil {
				t.Fatal(suspendErr, passErr)
			}
			p := f.wantProfile("after both", billing.StatusSuspended)
			if n := f.count("suspension", pgdoc.M{}); n != marked || f.count("suspension", pgdoc.M{"status": billing.SuspensionSuspended, "suspendedBy": billing.SourceAdmin}) != marked {
				t.Fatalf("%d processes, want %d, each with the operator's mark", n, marked)
			}
			if _, err := f.db.C("bill").SetByID(ctx, bill, pgdoc.M{"status": "PAID"}, nil); err != nil {
				t.Fatal(err)
			}
			billing.ReviewAfterPayment(ctx, f.job, p)
			f.wantProfile("paid", want)
		})
	}
}

// A customer pays while a pass that read the unpaid bill is about to suspend the profile. Whoever is first, the profile ends
// ACTIVE without an open process, and a pass that lost says nothing to the customer.
func TestPaymentWhileAPassSuspends(t *testing.T) {
	ctx := context.Background()
	for name, paidFirst := range map[string]bool{"the payment is first": true, "the pass is first": false} {
		t.Run(name, func(t *testing.T) {
			f := newFollowFixture(t)
			if _, err := f.db.C("billingConfiguration").SetFieldsOne(ctx, pgdoc.M{"baseCurrency": "USD"}, pgdoc.M{"suspensionConfiguration": pgdoc.M{
				"enabled": true, "type": "DUE_DATE", "notifications": []any{pgdoc.M{"days": 1}}, "suspendedAt": pgdoc.M{"days": 14}}}, nil); err != nil {
				t.Fatal(err)
			}
			bill := f.bill("20", 20)
			var payErr, passErr error
			suspended, suspendedMails := 0, 0
			pay := func() { _, _, payErr = f.pay.RecordManualPayment(ctx, bill, billing.ManualPayment{}) }
			pass := func() { suspended, passErr = f.job.ExecuteDunning(ctx) }
			f.job.SetNotifier(mailStep(func(key string) {
				switch key {
				case "notify_customer_before_suspension": // the last step before the pass suspends
					if paidFirst {
						pay()
					}
				case "notify_customer_is_suspended":
					suspendedMails++
				}
			}))
			want := 0
			if paidFirst {
				pass()
			} else {
				if err := f.repo.SaveSuspensionProcess(ctx, &billing.SuspensionProcess{BillingProfileID: f.profile.ID, Status: billing.SuspensionInProgress}); err != nil {
					t.Fatal(err)
				}
				f.race(pass, pay)
				want = 1
			}
			if payErr != nil || passErr != nil {
				t.Fatal(payErr, passErr)
			}
			if suspended != want || suspendedMails != want {
				t.Fatalf("%d suspended, %d mails about it, want %d", suspended, suspendedMails, want)
			}
			f.wantBill("after both", bill, pricing.BillStatusPaid)
			f.wantProfile("after both", billing.StatusActive)
			if all, resolved := f.count("suspension", pgdoc.M{}), f.count("suspension", pgdoc.M{"status": billing.SuspensionResolved}); all != 1 || resolved != 1 {
				t.Fatalf("%d processes, %d resolved, want 1 and 1", all, resolved)
			}
		})
	}
}

// An operator suspends the profile while a review that read it before is about to end its process: the suspension and its
// mark stay, unless a payment has just been made.
func TestReviewKeepsASuspensionMadeMeanwhile(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, profile, proc string
		review              context.Context
		want                string
	}{
		{"a repeat after a warning", billing.StatusActive, billing.SuspensionInProgress, billing.WithoutNewPayment(ctx), billing.StatusSuspended},
		{"a repeat after a suspension by the job", billing.StatusSuspended, billing.SuspensionSuspended, billing.WithoutNewPayment(ctx), billing.StatusSuspended},
		{"a payment after a warning", billing.StatusActive, billing.SuspensionInProgress, ctx, billing.StatusActive},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFollowFixture(t)
			if err := f.repo.SaveSuspensionProcess(ctx, &billing.SuspensionProcess{BillingProfileID: f.profile.ID, Status: c.proc}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.C("billingProfile").SetByID(ctx, f.profile.ID, pgdoc.M{"status": c.profile}, nil); err != nil {
				t.Fatal(err)
			}
			operators, reviewed := f.wantProfile("before", c.profile), f.wantProfile("before", c.profile)
			var suspendErr error
			f.race(func() {
				suspendErr = billing.NewActivationService(f.repo, nil, nil).Suspend(ctx, operators, billing.SourceAdmin)
			}, func() { billing.ReviewAfterPayment(c.review, f.job, reviewed) })
			if suspendErr != nil {
				t.Fatal(suspendErr)
			}
			p := f.wantProfile("after both", c.want)
			marked := int64(1)
			if c.want == billing.StatusActive {
				marked = 0
			}
			if n := f.count("suspension", pgdoc.M{"status": billing.SuspensionSuspended, "suspendedBy": billing.SourceAdmin}); n != marked || reviewed.Status != c.want {
				t.Fatalf("%d processes with the operator's mark, want %d, reviewed profile %s", n, marked, reviewed.Status)
			}
			billing.ReviewAfterPayment(ctx, f.job, p)
			f.wantProfile("paid", billing.StatusActive)
		})
	}
}

// A bank transfer for an upfront savings contract names it: a top-up of the same amount does not.
func TestBankTransferNamesItsSavingsContract(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	contract := mustInsertID(t, f.db, "savingsContract", pgdoc.M{"status": billing.SavingsStatusPendingPayment, "billingProfileId": f.profile.ID,
		"savingsPlanName": "Compute", "paidUpfront": true, "upfrontAmount": decimalOf(t, "960")})
	amount := decimal.NewFromInt(960)
	for _, id := range []string{contract, ""} {
		out, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{Amount: &amount, PaymentGatewayID: "gw-bank", SavingsContractID: id})
		if err != nil {
			t.Fatal(err)
		}
		bt, err := f.repo.BankTransferByID(ctx, out.ExternalPaymentID)
		named, _ := bt["savingsContractId"].(string)
		plan, _ := bt["savingsPlanName"].(string)
		if err != nil || named != id || (plan == "Compute") != (id != "") {
			t.Fatalf("the transfer for %q: %+v %v", id, bt, err)
		}
	}
}

// The deposit of a contract cannot be saved with its transfer: no transfer is listed or mailed, as an approval would give
// credit for it. The next try works, and its approval starts the contract.
func TestBankTransferIsNotListedWithoutItsDeposit(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	contract := mustInsertID(t, f.db, "savingsContract", pgdoc.M{"status": billing.SavingsStatusPendingPayment, "billingProfileId": f.profile.ID,
		"savingsPlanName": "Compute", "paidUpfront": true, "upfrontAmount": decimalOf(t, "960")})
	mails := 0
	f.funds.SetNotifier(mailStep(func(string) { mails++ }))
	if err := f.db.C("accountCreditTransaction").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(ctx, `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
CREATE TRIGGER refuse BEFORE UPDATE ON "accountCreditTransaction" FOR EACH ROW EXECUTE FUNCTION refuse()`); err != nil {
		t.Fatal(err)
	}
	req := payment.AddFundsRequest{PaymentGatewayID: "gw-bank", SavingsContractID: contract}
	if _, err := f.funds.AddFunds(ctx, f.profile, req); err == nil {
		t.Fatal("the interrupted deposit succeeded")
	}
	listed, err := f.repo.ListBankTransfers(ctx, f.profile.ID)
	if err != nil || len(listed) != 0 || mails != 0 {
		t.Fatalf("listed %+v, %d mails: %v", listed, mails, err)
	}
	if n := f.count("accountCreditTransaction", pgdoc.M{"metadata.savingsContractId": contract}); n != 1 {
		t.Fatalf("%d deposits name the contract from their first save, want 1", n)
	}
	if _, err := f.db.Pool.Exec(ctx, `DROP TRIGGER refuse ON "accountCreditTransaction"`); err != nil {
		t.Fatal(err)
	}
	out, err := f.funds.AddFunds(ctx, f.profile, req)
	if err != nil {
		t.Fatal(err)
	}
	if txn, err := f.repo.AccountCreditTransactionByID(ctx, out.TransactionID); err != nil || txn == nil || txn.ExternalID == "" || txn.ExternalID != out.ExternalPaymentID {
		t.Fatalf("the deposit of transfer %q: %+v %v", out.ExternalPaymentID, txn, err)
	}
	if _, err := f.funds.ProcessBankTransfer(ctx, out.TransactionID, "APPROVED", ""); err != nil {
		t.Fatal(err)
	}
	c, err := f.repo.SavingsContractByID(ctx, contract)
	if err != nil || c == nil || c.Status != billing.SavingsStatusActive || f.count("accountCredit", pgdoc.M{}) != 0 {
		t.Fatalf("after the approval: %+v %v", c, err)
	}
}

// Two requests for one bill, on two replicas: both saw no open charge and both saved theirs. The one saved later gives way.
func TestSecondChargeForABillGivesWay(t *testing.T) {
	ctx := context.Background()
	f := newFollowFixture(t)
	bill := f.bill("20", 0)
	if err := f.db.C("collectTransaction").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// The other replica's row lands between this one's check and its own row. Ids are in order of time, so it is older.
	if _, err := f.db.Pool.Exec(ctx, `CREATE FUNCTION other_replica() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		INSERT INTO "collectTransaction"(id, doc) VALUES ('000000000000000000000001', NEW.doc || '{"externalId":"pi_other"}') ON CONFLICT DO NOTHING;
		RETURN NEW; END $$;
		CREATE TRIGGER other_replica BEFORE INSERT ON "collectTransaction" FOR EACH ROW WHEN (NEW.id <> '000000000000000000000001') EXECUTE FUNCTION other_replica()`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.collect.CollectBill(ctx, f.profile, bill, payment.CollectBillRequest{}); !errors.Is(err, payment.ErrCollectInFlight) || f.gw.charges != 0 {
		t.Fatalf("charged beside another charge: %v, %d charges", err, f.gw.charges)
	}
	if pending, done := f.count("collectTransaction", pgdoc.M{"billId": bill, "status": "PENDING"}), f.count("collectTransaction", pgdoc.M{"billId": bill, "status": "CANCELLED"}); pending != 1 || done != 1 {
		t.Fatalf("%d charges open and %d given up, want 1 and 1", pending, done)
	}
}
