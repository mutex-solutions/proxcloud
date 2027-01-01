//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// otherGW answers that it took what differs says instead of what it was asked for, and counts how often it is asked.
type otherGW struct {
	fakeGW
	differs func(*payment.PaymentIntentResult)
	later   error // what every lookup after the first one answers
	asked   int
	during  func()                             // runs while a lookup is under way
	confirm func(*payment.PaymentIntentResult) // changes the answer of a card charge itself
}

func (g *otherGW) CollectPaymentIntent(ctx context.Context, in payment.CollectInput) (payment.PaymentIntentResult, error) {
	if in.Created != nil {
		if err := in.Created("pi_collect"); err != nil {
			return payment.PaymentIntentResult{}, err
		}
	}
	res, err := g.fakeGW.CollectPaymentIntent(ctx, in)
	for _, change := range []func(*payment.PaymentIntentResult){g.differs, g.confirm} {
		if err == nil && change != nil {
			change(&res)
		}
	}
	return res, err
}

func (g *otherGW) RetrievePaymentIntent(_ context.Context, id string) (payment.PaymentIntentResult, error) {
	g.asked++
	if during := g.during; during != nil {
		g.during = nil
		during()
	}
	if g.asked > 1 && g.later != nil {
		return payment.PaymentIntentResult{}, g.later
	}
	res := g.paid(id)
	if g.differs != nil {
		g.differs(&res)
	}
	return res, nil
}

// amountFixture is the payment services over one profile, its card and everything a payment can be for, in one currency.
type amountFixture struct {
	t                         *testing.T
	db                        *pgdoc.DB
	repo                      *billing.Repo
	gw                        *otherGW
	funds                     *payment.AddFundsService
	collect                   *payment.CollectService
	scanner                   *payment.TransactionScanner
	profile                   *billing.BillingProfile
	card, bill, contract      string
	orderPaid                 bool
	price                     decimal.Decimal
	collection, transactionID string
}

func newAmountFixture(t *testing.T, currency string) *amountFixture {
	t.Helper()
	ctx, db := context.Background(), freshPG(t)
	repo, prices := billing.NewRepo(db), pricing.NewRepo(db)
	f := &amountFixture{t: t, db: db, repo: repo, gw: &otherGW{}, price: decimal.NewFromInt(50000)}
	f.profile, f.card = seedPostpaid(t, db, billing.PaymentModePostpaid)
	f.profile.Currency = currency
	for c, set := range map[string]pgdoc.M{"billingConfiguration": {"baseCurrency": currency}, "billingProfile": {"currency": currency}} {
		if _, err := db.C(c).SetFieldsOne(ctx, pgdoc.M{}, set, nil); err != nil {
			t.Fatal(err)
		}
	}
	f.bill = mustInsertID(t, db, "bill", pgdoc.M{"billingProfileId": f.profile.ID, "status": "SENT", "invoiceCurrency": currency,
		"items": []any{pgdoc.M{"resourceType": "instance", "currency": currency, "netAmount": f.price}}})
	f.contract = mustInsertID(t, db, "savingsContract", pgdoc.M{"status": billing.SavingsStatusPendingPayment, "billingProfileId": f.profile.ID,
		"paidUpfront": true, "savingsPlanName": "Saver", "durationMonths": 12, "upfrontAmount": f.price})
	factory := func(*billing.Gateway) payment.Gateway { return f.gw }
	f.funds, f.collect = payment.NewAddFundsService(repo, prices, factory), payment.NewCollectService(repo, prices, factory)
	total := func(context.Context, string, string) (decimal.Decimal, decimal.Decimal, bool, error) {
		return f.price, f.price, true, nil
	}
	bind := func(context.Context, string, string, string, decimal.Decimal) (bool, error) {
		f.orderPaid = true
		return true, nil
	}
	f.funds.SetOrderTotal(total)
	f.funds.SetOrderStatusUpdater(bind)
	f.collect.SetOrderTotal(total)
	f.collect.SetOrderStatusUpdater(bind)
	pay := billing.NewPayService(repo, prices)
	f.funds.SetBillPayer(func(ctx context.Context, profile *billing.BillingProfile, billID string) error {
		_, err := pay.PayBillWithCredits(ctx, profile, billID, time.Now().UTC())
		return err
	})
	f.scanner = payment.NewTransactionScanner(repo, f.funds, f.collect, nil)
	return f
}

// pay makes a payment the way the console does, up to the gateway's first answer.
func (f *amountFixture) pay(kind string) {
	f.t.Helper()
	ctx := context.Background()
	var err error
	deposit := func(req payment.AddFundsRequest) {
		var res *payment.AddFundsResponse
		req.PaymentGatewayID, f.collection = "gw-awx", "accountCreditTransaction"
		if res, err = f.funds.AddFunds(ctx, f.profile, req); err == nil {
			f.transactionID = res.TransactionID
			_, err = f.funds.ProcessAddFunds(ctx, f.transactionID)
		}
	}
	charge := func(txn *pricing.CollectTransaction, cerr error) {
		f.collection, err = "collectTransaction", cerr
		if txn != nil {
			f.transactionID = txn.ID
		}
	}
	switch kind {
	case "deposit":
		deposit(payment.AddFundsRequest{Amount: &f.price})
	case "deposit for a bill":
		deposit(payment.AddFundsRequest{BillID: f.bill})
	case "deposit for an order":
		deposit(payment.AddFundsRequest{OrderID: "ord-1"})
	case "deposit for a contract":
		deposit(payment.AddFundsRequest{SavingsContractID: f.contract})
	case "card deposit":
		charge(f.collect.CollectByCard(ctx, f.profile, payment.CollectRequest{CardID: f.card, Amount: &f.price}))
	case "card charge for an order":
		charge(f.collect.CollectByCard(ctx, f.profile, payment.CollectRequest{CardID: f.card, OrderID: "ord-1"}))
	case "card charge for a bill":
		charge(f.collect.CollectBill(ctx, f.profile, f.bill, payment.CollectBillRequest{}))
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// got says what the customer has of the payments: "" when nothing.
func (f *amountFixture) got() string {
	f.t.Helper()
	ctx := context.Background()
	out := []string{}
	bill, err := f.repo.BillByID(ctx, f.bill)
	if err != nil {
		f.t.Fatal(err)
	}
	if bill.Status == pricing.BillStatusPaid {
		out = append(out, "bill")
	} else if len(bill.CollectedAmounts) != 0 {
		out = append(out, "part of the bill")
	}
	if f.orderPaid {
		out = append(out, "order")
	}
	if c, err := f.repo.SavingsContractByID(ctx, f.contract); err != nil {
		f.t.Fatal(err)
	} else if c.Status == billing.SavingsStatusActive {
		out = append(out, "contract")
	}
	if n, err := f.db.C("accountCredit").Count(ctx, pgdoc.M{}); err != nil {
		f.t.Fatal(err)
	} else if n != 0 && bill.Status != pricing.BillStatusPaid { // a paid bill may have used it
		out = append(out, "credit")
	}
	return strings.Join(out, ", ")
}

func (f *amountFixture) row() (status, note string, marked bool) {
	f.t.Helper()
	var row struct {
		Status, GatewayMessage, ErrorMessage string
		Metadata                             map[string]any
	}
	if ok, err := f.db.C(f.collection).FindOne(context.Background(), pgdoc.M{"_id": f.transactionID}, &row); err != nil || !ok {
		f.t.Fatalf("transaction %q: %v %v", f.transactionID, ok, err)
	}
	return row.Status, row.GatewayMessage + row.ErrorMessage, row.Metadata["amountMismatch"] != nil
}

var amountKinds = map[string]string{
	"deposit": "credit", "deposit for a bill": "bill", "deposit for an order": "order", "deposit for a contract": "contract",
	"card deposit": "credit", "card charge for an order": "order", "card charge for a bill": "bill",
}

func TestPaymentSettlesForTheChargedAmount(t *testing.T) {
	for _, currency := range []string{"USD", "VND", "JPY"} {
		for kind, want := range amountKinds {
			t.Run(currency+" "+kind, func(t *testing.T) {
				f := newAmountFixture(t, currency)
				f.pay(kind)
				if status, note, marked := f.row(); status != "SUCCESS" || marked || f.got() != want {
					t.Fatalf("%s %q marked=%v, got %q; want SUCCESS and %q", status, note, marked, f.got(), want)
				}
			})
		}
	}
}

// A payment of another amount or currency gives nothing, waits for an operator without being asked about again, and
// settles when the gateway's answer matches at a re-check.
func TestPaymentOfAnotherAmountSettlesNothing(t *testing.T) {
	differs := map[string]func(*payment.PaymentIntentResult){
		"less":           func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(1) },
		"more":           func(r *payment.PaymentIntentResult) { r.CapturedAmount = r.CapturedAmount.Add(decimal.NewFromInt(1)) },
		"other currency": func(r *payment.PaymentIntentResult) { r.Currency = "JPY" },
		"no answer":      func(r *payment.PaymentIntentResult) { r.CapturedAmount, r.Currency = decimal.Zero, "" },
	}
	for name, d := range differs {
		for kind, want := range amountKinds {
			t.Run(name+" "+kind, func(t *testing.T) {
				ctx := context.Background()
				f := newAmountFixture(t, "USD")
				f.gw.differs = d
				f.pay(kind)
				held := func(when string) {
					t.Helper()
					if status, note, marked := f.row(); status != "PENDING" || !marked || !strings.Contains(note, "an operator has to check it") || f.got() != "" {
						t.Fatalf("%s: %s %q marked=%v, got %q; want it PENDING for an operator and nothing given", when, status, note, marked, f.got())
					}
				}
				held("after the payment")

				if _, err := f.db.C(f.collection).SetFieldsOne(ctx, pgdoc.M{"_id": f.transactionID}, pgdoc.M{"createdAt": time.Now().UTC().Add(-time.Hour)}, nil); err != nil {
					t.Fatal(err)
				}
				asked := f.gw.asked
				if _, err := f.scanner.Scan(ctx); err != nil || f.gw.asked != asked {
					t.Fatalf("the scan asked %d times, %v; want it left alone", f.gw.asked-asked, err)
				}
				held("after a scan")

				recheck := func() {
					t.Helper()
					var err error
					if f.collection == "collectTransaction" {
						_, err = f.scanner.RecheckCollect(ctx, f.transactionID)
					} else {
						_, err = f.funds.ProcessAddFunds(ctx, f.transactionID)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				recheck()
				held("after a re-check")
				f.gw.differs = nil
				recheck()
				if status, note, marked := f.row(); status != "SUCCESS" || marked || f.got() != want {
					t.Fatalf("after the correction: %s %q marked=%v, got %q; want SUCCESS and %q", status, note, marked, f.got(), want)
				}
			})
		}
	}
}

// A bill whose charge took another amount is not charged again until an operator closes that charge.
func TestChargeOfAnotherAmountHoldsItsBill(t *testing.T) {
	ctx := context.Background()
	f := newAmountFixture(t, "USD")
	f.gw.differs = func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(1) }
	f.pay("card charge for a bill")
	if _, err := f.collect.CollectBill(ctx, f.profile, f.bill, payment.CollectBillRequest{}); !errors.Is(err, payment.ErrCollectStuck) {
		t.Fatalf("a second charge: %v, want %v", err, payment.ErrCollectStuck)
	}
	if _, err := f.db.C(f.collection).SetFieldsOne(ctx, pgdoc.M{"_id": f.transactionID}, pgdoc.M{"createdAt": time.Now().UTC().Add(-time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	if row, err := f.scanner.CloseCollect(ctx, f.transactionID); err != nil || row.Status != pricing.CollectTransactionStatusCancelled || !strings.Contains(row.ErrorMessage, "The gateway took 1 USD") {
		t.Fatalf("close: %+v %v", row, err)
	}
	f.gw.differs = nil
	f.pay("card charge for a bill")
	if f.got() != "bill" {
		t.Fatalf("got %q after the close, want the bill paid", f.got())
	}
}

func TestDepositBounds(t *testing.T) {
	ctx := context.Background()
	f := newAmountFixture(t, "USD")
	for _, amount := range []string{"1e9000", "1e-9000", "-1e9000", strings.Repeat("9", 400), "1000000000.01", "92233720368547758.08", "184467440737095526.16"} {
		var req payment.AddFundsRequest
		if err := json.Unmarshal([]byte(`{"paymentGatewayId":"gw-awx","amount":`+amount+`}`), &req); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		for name, call := range map[string]func() error{
			"deposit": func() error { _, err := f.funds.AddFunds(ctx, f.profile, req); return err },
			"card deposit": func() error {
				_, err := f.collect.CollectByCard(ctx, f.profile, payment.CollectRequest{CardID: f.card, Amount: req.Amount})
				return err
			},
		} {
			var refused *httpx.HTTPError
			if err := call(); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
				t.Errorf("%s of %.40s: %v, want a 400", name, amount, err)
			}
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%.40s took %s to refuse", amount, d)
		}
	}
	for _, c := range []string{"accountCreditTransaction", "collectTransaction"} {
		if n, _ := f.db.C(c).Count(ctx, pgdoc.M{}); n != 0 {
			t.Errorf("refused deposits stored %d rows in %s", n, c)
		}
	}
	if _, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-awx", Amount: &payment.MaxDeposit}); err != nil {
		t.Errorf("the maximum deposit: %v", err)
	}
	// What is owed has its own price, above the maximum too.
	f.price = payment.MaxDeposit.Add(decimal.NewFromInt(1))
	f.pay("deposit for an order")
	if f.got() != "order" {
		t.Errorf("an order above the maximum deposit: %q", f.got())
	}
}

func (f *amountFixture) configuration() string {
	f.t.Helper()
	var conf struct {
		ID string `json:"id"`
	}
	if ok, err := f.db.C("billingConfiguration").FindOne(context.Background(), pgdoc.M{}, &conf); err != nil || !ok {
		f.t.Fatal(ok, err)
	}
	return conf.ID
}

func (f *amountFixture) set(collection, id string, set pgdoc.M, unset ...string) {
	f.t.Helper()
	if _, err := f.db.C(collection).SetFieldsOne(context.Background(), pgdoc.M{"_id": id}, set, unset); err != nil {
		f.t.Fatal(err)
	}
}

// charge stores a card charge of the price, an hour old, that the process left after the gateway took it.
func (f *amountFixture) charge(billID string) {
	f.t.Helper()
	one := decimal.NewFromInt(1)
	saved, err := f.repo.SaveCollectTransaction(context.Background(), &pricing.CollectTransaction{
		BillID: billID, BillingProfileID: f.profile.ID, Status: pricing.CollectTransactionStatusPending, PaymentGatewayID: "gw-awx",
		ExternalID: "pi_left", Currency: f.profile.Currency, Amount: &f.price, GrossAmount: &f.price, ExchangeRate: &one})
	if err != nil {
		f.t.Fatal(err)
	}
	f.collection, f.transactionID = "collectTransaction", saved.ID
	f.set(f.collection, f.transactionID, pgdoc.M{"createdAt": time.Now().UTC().Add(-time.Hour)})
}

func refused(err error) bool {
	var e *httpx.HTTPError
	return errors.As(err, &e) && e.Status == http.StatusBadRequest
}

// A deposit gives the credit that was charged: one that a charge in the currency cannot carry is refused, not rounded.
func TestDepositCreditIsWhatWasCharged(t *testing.T) {
	ctx := context.Background()
	for _, currency := range []string{"USD", "VND", "JPY"} {
		t.Run(currency, func(t *testing.T) {
			bad, good := []string{"1000.49", "0.4", "0.5"}, "1000"
			if currency == "USD" {
				bad, good = []string{"10.005", "0.004"}, "10.01"
			}
			f := newAmountFixture(t, currency)
			mustInsert(t, f.db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-bank", "thirdParty": "BankTransfer"})
			for _, s := range bad {
				amount := decimal.RequireFromString(s)
				for _, gateway := range []string{"gw-awx", "gw-bank"} {
					if _, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: gateway, Amount: &amount}); !refused(err) {
						t.Errorf("%s %s at %s: %v, want a 400", s, currency, gateway, err)
					}
				}
				if _, err := f.collect.CollectByCard(ctx, f.profile, payment.CollectRequest{CardID: f.card, Amount: &amount}); !refused(err) {
					t.Errorf("%s %s by card: %v, want a 400", s, currency, err)
				}
			}
			// A contract has its own price, and still no transfer of nothing.
			if currency != "USD" {
				f.set("savingsContract", f.contract, pgdoc.M{"upfrontAmount": decimal.RequireFromString("0.4")})
				if _, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-bank", SavingsContractID: f.contract}); !refused(err) {
					t.Errorf("a contract of 0.4 %s: %v, want a 400", currency, err)
				}
			}
			for _, c := range []string{"accountCreditTransaction", "bankTransfer", "collectTransaction"} {
				if n, _ := f.db.C(c).Count(ctx, pgdoc.M{}); n != 0 {
					t.Errorf("%s: refused deposits stored %d rows in %s", currency, n, c)
				}
			}
			f.price = decimal.RequireFromString(good)
			f.pay("deposit")
			f.pay("card deposit")
			credits, err := f.repo.AccountCreditsByProfile(ctx, f.profile.ID)
			if err != nil || len(credits) != 2 {
				t.Fatalf("%s: %d credits, %v; want 2", currency, len(credits), err)
			}
			for _, c := range credits {
				if !c.Amount.Equal(f.gw.captured) || c.Amount.String() != good {
					t.Errorf("%s: a credit of %s for a charge of %s, want %s", currency, c.Amount, f.gw.captured, good)
				}
			}
		})
	}
}

// A deposit for a bill that took another amount keeps the saved card from being charged, however old it is, until the
// operator ends it.
func TestHeldDepositKeepsItsBillFromTheCard(t *testing.T) {
	ctx := context.Background()
	f := newAmountFixture(t, "USD")
	f.gw.differs = func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(1) }
	f.pay("deposit for a bill")
	f.gw.differs = nil
	f.set(f.collection, f.transactionID, pgdoc.M{"createdAt": time.Now().UTC().AddDate(0, 0, -40)})
	charges := func() int64 {
		n, err := f.db.C("collectTransaction").Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		return int64(n)
	}
	if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 || charges() != 0 {
		t.Fatalf("with the deposit held: %d paid, %d charges, %v; want none", paid, charges(), err)
	}
	f.set(f.collection, f.transactionID, pgdoc.M{"status": "CANCELLED"})
	if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 1 || f.got() != "bill" {
		t.Fatalf("after the operator ended it: %d paid, %q, %v; want the bill paid", paid, f.got(), err)
	}
}

// templateHook runs at the first mail.
type templateHook struct{ run func() }

func (h *templateHook) SendTemplate(context.Context, string, []string, map[string]any) error {
	if run := h.run; run != nil {
		h.run = nil
		run()
	}
	return nil
}

// While an operator's re-check settles an old deposit that was held, the saved card is not charged for the same bill.
func TestSettlingAHeldDepositKeepsItsBillFromTheCard(t *testing.T) {
	ctx := context.Background()
	f := newAmountFixture(t, "USD")
	f.gw.differs = func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(1) }
	f.pay("deposit for a bill")
	f.gw.differs = nil
	f.set(f.collection, f.transactionID, pgdoc.M{"createdAt": time.Now().UTC().AddDate(0, 0, -40)})
	ran := 0
	collect := func() {
		ran++
		if status, _, _ := f.row(); status != []string{"", "PROCESSING", "SUCCESS"}[ran] {
			t.Errorf("the deposit is %s at step %d of its settle", status, ran)
		}
		if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 {
			t.Errorf("the card paid %d bills during the settle, %v", paid, err)
		}
	}
	f.funds.SetNotifier(&templateHook{run: collect})
	f.funds.SetBillPayer(func(ctx context.Context, profile *billing.BillingProfile, billID string) error {
		collect() // the credit is there and the bill is not paid yet
		_, err := billing.NewPayService(f.repo, pricing.NewRepo(f.db)).PayBillWithCredits(ctx, profile, billID, time.Now().UTC())
		return err
	})
	if _, err := f.funds.ProcessAddFunds(ctx, f.transactionID); err != nil || ran != 2 {
		t.Fatalf("re-check: %v, collected %d times during it", err, ran)
	}
	n, err := f.db.C("collectTransaction").Count(ctx, pgdoc.M{})
	if err != nil || n != 0 || f.got() != "bill" {
		t.Fatalf("%d card charges, got %q, %v; want the bill paid by the deposit alone", n, f.got(), err)
	}
}

// A scan whose lookup fails, or says that nothing or the right amount was taken, after another request held the payment
// leaves the hold alone, and the card is not charged again. A lookup that is made after the hold settles it.
func TestStaleScanKeepsAHold(t *testing.T) {
	ctx := context.Background()
	for name, stale := range map[string]error{"no answer": errors.New("connection reset by peer"), "not found": &payment.AirwallexError{HTTPStatus: 404, Code: "not_found"},
		"requires_payment_method": nil, "failed": nil, "canceled": nil, "succeeded": nil} {
		for _, kind := range []string{"deposit", "charge", "charge of a paid bill"} {
			t.Run(name+" "+kind, func(t *testing.T) {
				f := newAmountFixture(t, "USD")
				if kind == "deposit" {
					res, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-awx", BillID: f.bill})
					if err != nil {
						t.Fatal(err)
					}
					f.collection, f.transactionID = "accountCreditTransaction", res.TransactionID
					f.set(f.collection, f.transactionID, pgdoc.M{"createdAt": time.Now().UTC().Add(-time.Hour)})
				} else {
					f.charge(f.bill)
				}
				if kind == "charge of a paid bill" {
					f.set("bill", f.bill, pgdoc.M{"status": "PAID"})
				}
				// The scan's lookup is answered late: a re-check asks and holds the payment meanwhile.
				scanned := &otherGW{later: stale, asked: 1}
				match := func(r *payment.PaymentIntentResult) {
					r.Status, r.CapturedAmount, r.Currency = "succeeded", f.price, "USD"
				}
				scanned.differs = func(r *payment.PaymentIntentResult) { r.Status, r.CapturedAmount = name, decimal.Zero }
				if name == "succeeded" {
					scanned.differs = match
				}
				f.gw.differs = func(r *payment.PaymentIntentResult) { r.CapturedAmount, r.Currency = decimal.NewFromInt(1), "USD" }
				recheck := func() {
					var err error
					if kind == "deposit" {
						_, err = f.funds.ProcessAddFunds(ctx, f.transactionID)
					} else {
						_, err = f.scanner.RecheckCollect(ctx, f.transactionID)
					}
					if err != nil {
						t.Error(err)
					}
				}
				scanned.during = recheck
				prices, factory := pricing.NewRepo(f.db), func(*billing.Gateway) payment.Gateway { return scanned }
				scanner := payment.NewTransactionScanner(f.repo, payment.NewAddFundsService(f.repo, prices, factory), payment.NewCollectService(f.repo, prices, factory), nil)
				if _, err := scanner.Scan(ctx); err != nil || scanned.asked != 2 {
					t.Fatalf("the scan asked %d times, %v; want once", scanned.asked-1, err)
				}
				if status, note, marked := f.row(); status != "PENDING" || !marked || !strings.Contains(note, "The gateway took 1 USD") {
					t.Fatalf("%s %q marked=%v; want the hold as it was", status, note, marked)
				}
				before, _ := f.db.C("collectTransaction").Count(ctx, pgdoc.M{})
				if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 {
					t.Fatalf("collected %d, %v", paid, err)
				}
				if after, _ := f.db.C("collectTransaction").Count(ctx, pgdoc.M{}); after != before {
					t.Fatalf("the card was charged again: %d charges, then %d", before, after)
				}
				credits := func() int {
					all, err := f.repo.AccountCreditsByProfile(ctx, f.profile.ID)
					if err != nil {
						t.Fatal(err)
					}
					return len(all)
				}
				if bill, err := f.repo.BillByID(ctx, f.bill); err != nil || len(bill.CollectedAmounts) != 0 || credits() != 0 {
					t.Fatalf("%+v, %d credits, %v; want nothing given", bill, credits(), err)
				}
				f.gw.differs = match
				recheck()
				if status, note, marked := f.row(); status != "SUCCESS" || marked || f.got() != "bill" || kind == "charge of a paid bill" && credits() != 1 {
					t.Fatalf("after a new lookup: %s %q marked=%v, got %q, %d credits; want it settled", status, note, marked, f.got(), credits())
				}
			})
		}
	}
}

// What the gateway says when it confirms a card charge counts, whether or not it can be asked again.
func TestConfirmationOfACardCharge(t *testing.T) {
	ctx := context.Background()
	gone := &payment.AirwallexError{HTTPStatus: 404, Code: "not_found"}
	for name, c := range map[string]struct {
		confirm func(*payment.PaymentIntentResult)
		later   error
		held    bool
	}{
		"another amount":               {func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(1) }, gone, true},
		"another currency":             {func(r *payment.PaymentIntentResult) { r.Currency = "JPY" }, gone, true},
		"no amount":                    {func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.Zero }, gone, true},
		"no currency":                  {func(r *payment.PaymentIntentResult) { r.Currency = "" }, gone, true},
		"the amount":                   {nil, gone, false},
		"no amount, and a good lookup": {func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.Zero }, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAmountFixture(t, "USD")
			f.gw.confirm, f.gw.later, f.gw.asked = c.confirm, c.later, 1
			f.gw.during = func() { // an operator's re-check while the charge itself asks again
				pending, err := f.repo.PendingCollectForBill(ctx, f.bill)
				if err != nil || len(pending) != 1 {
					t.Fatalf("%d pending charges, %v", len(pending), err)
				}
				if _, err := f.scanner.RecheckCollect(ctx, pending[0].ID); err != nil {
					t.Error(err)
				}
				if !c.held {
					return
				}
				// The bill is not free for a moment either.
				if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 {
					t.Errorf("collected %d during the lookup, %v", paid, err)
				}
				f.collection, f.transactionID = "collectTransaction", pending[0].ID
				n, _ := f.db.C(f.collection).Count(ctx, pgdoc.M{})
				if status, note, marked := f.row(); n != 1 || status != "PENDING" || !marked {
					t.Errorf("during the lookup: %d charges, %s %q marked=%v; want one that is held", n, status, note, marked)
				}
			}
			f.pay("card charge for a bill")
			if !c.held {
				if status, note, marked := f.row(); status != "SUCCESS" || marked || note != "" || f.got() != "bill" {
					t.Fatalf("%s %q marked=%v, got %q; want the bill paid", status, note, marked, f.got())
				}
				return
			}
			f.set(f.collection, f.transactionID, pgdoc.M{"createdAt": time.Now().UTC().Add(-time.Hour)})
			if _, err := f.scanner.Scan(ctx); err != nil {
				t.Fatal(err)
			}
			if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 {
				t.Fatalf("collected %d, %v", paid, err)
			}
			var row struct{ ExternalID string }
			if _, err := f.db.C(f.collection).FindOne(ctx, pgdoc.M{"_id": f.transactionID}, &row); err != nil || row.ExternalID != "pi_collect" {
				t.Fatalf("gateway reference %q, %v", row.ExternalID, err)
			}
			n, _ := f.db.C(f.collection).Count(ctx, pgdoc.M{})
			if status, note, marked := f.row(); n != 1 || status != "PENDING" || !marked || f.got() != "" {
				t.Fatalf("%d charges, %s %q marked=%v, got %q; want one that is held", n, status, note, marked, f.got())
			}
		})
	}
}

// A charge of a bill that is stored without a currency took money too: a later 404 does not free its bill, and it settles
// once the operator has corrected it. What else stops it at the re-check is on the charge.
func TestChargeWithoutACurrencyIsHeld(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]struct {
		set     pgdoc.M
		missing []string
	}{
		"":             {pgdoc.M{}, []string{"currency"}},
		"and no net":   {pgdoc.M{}, []string{"currency", "amount"}},
		"and a zero":   {pgdoc.M{"amount": decimal.Zero}, []string{"currency"}},
		"and below it": {pgdoc.M{"amount": decimal.NewFromInt(-1)}, []string{"currency"}},
	} {
		t.Run("no currency "+name, func(t *testing.T) {
			var logs bytes.Buffer
			before := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(before) })
			f := newAmountFixture(t, "USD")
			f.charge(f.bill)
			f.set(f.collection, f.transactionID, change.set, change.missing...)
			f.gw.captured, f.gw.currency, f.gw.later = f.price, "USD", &payment.AirwallexError{HTTPStatus: 404, Code: "not_found"}
			held := func(reason string) {
				t.Helper()
				if status, note, marked := f.row(); status != "PENDING" || !marked || !strings.Contains(note, reason) || f.got() != "" {
					t.Fatalf("%s %q marked=%v, got %q; want it held with %q", status, note, marked, f.got(), reason)
				}
			}
			for range 2 {
				if _, err := f.scanner.Scan(ctx); err != nil || f.gw.asked != 1 {
					t.Fatalf("asked %d times, %v; want once", f.gw.asked, err)
				}
				held("the charge currency is required")
			}
			if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 {
				t.Fatalf("collected %d, %v", paid, err)
			}
			recheck := func() {
				t.Helper()
				if _, err := f.scanner.RecheckCollect(ctx, f.transactionID); err != nil {
					t.Fatal(err)
				}
			}
			recheck()
			held("the charge currency is required")

			f.gw.later = nil
			recheck()
			held("the charge currency is required")
			if n := strings.Count(logs.String(), "alert=payment_amount_mismatch"); n != 1 {
				t.Fatalf("%d alerts, want one for the hold and none for a re-check:\n%s", n, logs.String())
			}
			f.set(f.collection, f.transactionID, pgdoc.M{"currency": "USD", "amount": f.price})
			f.set("billingConfiguration", f.configuration(), pgdoc.M{"baseCurrency": "EUR"})
			f.set(f.collection, f.transactionID, pgdoc.M{}, "exchangeRate")
			recheck()
			held("A positive exchange rate is required")
			f.set(f.collection, f.transactionID, pgdoc.M{"exchangeRate": decimal.NewFromInt(1)})
			recheck()
			if status, note, marked := f.row(); status != "SUCCESS" || marked || note != "" || f.got() != "bill" {
				t.Fatalf("%s %q marked=%v, got %q; want the bill paid", status, note, marked, f.got())
			}
		})
	}
}

// A re-check that is told that nothing, or the right amount, was taken does not end a charge that another one held anew
// meanwhile, nor does Close.
func TestStaleRecheckKeepsANewerHold(t *testing.T) {
	ctx := context.Background()
	for _, status := range []pricing.BillStatus{pricing.BillStatusSent, pricing.BillStatusPaid} {
		for name, end := range map[string]func(*payment.TransactionScanner, string) error{
			"re-check": func(s *payment.TransactionScanner, id string) error { _, err := s.RecheckCollect(ctx, id); return err },
			"close": func(s *payment.TransactionScanner, id string) error {
				if _, err := s.CloseCollect(ctx, id); err == nil {
					return errors.New("closed")
				}
				return nil
			},
		} {
			for _, answer := range []string{"requires_payment_method", "succeeded"} {
				t.Run(name+" "+string(status)+" "+answer, func(t *testing.T) {
					f := newAmountFixture(t, "USD")
					f.set("bill", f.bill, pgdoc.M{"status": string(status)})
					f.charge(f.bill)
					took := func(n int64) func(*payment.PaymentIntentResult) {
						return func(r *payment.PaymentIntentResult) { r.CapturedAmount, r.Currency = decimal.NewFromInt(n), "USD" }
					}
					f.gw.differs = took(1)
					if _, err := f.scanner.Scan(ctx); err != nil {
						t.Fatal(err)
					}
					late := &otherGW{differs: func(r *payment.PaymentIntentResult) {
						r.Status, r.CapturedAmount, r.Currency = answer, decimal.Zero, "USD"
						if answer == "succeeded" {
							r.CapturedAmount = f.price
						}
					}}
					late.during = func() {
						f.gw.differs = took(2)
						if _, err := f.scanner.RecheckCollect(ctx, f.transactionID); err != nil {
							t.Error(err)
						}
					}
					prices, factory := pricing.NewRepo(f.db), func(*billing.Gateway) payment.Gateway { return late }
					if err := end(payment.NewTransactionScanner(f.repo, f.funds, payment.NewCollectService(f.repo, prices, factory), nil), f.transactionID); err != nil {
						t.Fatal(err)
					}
					if status, note, marked := f.row(); status != "PENDING" || !marked || !strings.Contains(note, "The gateway took 2 USD") {
						t.Fatalf("%s %q marked=%v; want the newer hold", status, note, marked)
					}
					if n, err := f.db.C("accountCredit").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
						t.Fatalf("%d credits, %v; want none", n, err)
					}
				})
			}
		}
	}
}

// Money that the gateway took counts although a lookup that found nothing ended the payment meanwhile: it settles, or it is
// held, and the card is not charged again.
func TestProofOfMoneyOutlivesALookupThatFoundNothing(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		kind, status, got string
		took              int64
	}{{"charge", "SUCCESS", "bill", 50000}, {"charge", "PENDING", "", 1}, {"deposit", "PENDING", "", 1}} {
		t.Run(c.kind+" "+c.status, func(t *testing.T) {
			f := newAmountFixture(t, "USD")
			proof := &otherGW{differs: func(r *payment.PaymentIntentResult) { r.CapturedAmount, r.Currency = decimal.NewFromInt(c.took), "USD" }}
			f.gw.later, f.gw.asked = &payment.AirwallexError{HTTPStatus: 404, Code: "not_found"}, 1
			if c.kind == "charge" {
				f.charge(f.bill)
			} else {
				res, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-awx", BillID: f.bill})
				if err != nil {
					t.Fatal(err)
				}
				f.collection, f.transactionID = "accountCreditTransaction", res.TransactionID
				f.set(f.collection, f.transactionID, pgdoc.M{"createdAt": time.Now().UTC().Add(-time.Hour)})
			}
			proof.during = func() {
				if _, err := f.scanner.Scan(ctx); err != nil {
					t.Error(err)
				}
				if status, _, _ := f.row(); status != "FAILED" {
					t.Errorf("%s after the lookup that found nothing", status)
				}
			}
			prices, factory := pricing.NewRepo(f.db), func(*billing.Gateway) payment.Gateway { return proof }
			funds, collect := payment.NewAddFundsService(f.repo, prices, factory), payment.NewCollectService(f.repo, prices, factory)
			var err error
			if c.kind == "charge" {
				_, err = payment.NewTransactionScanner(f.repo, funds, collect, nil).RecheckCollect(ctx, f.transactionID)
			} else {
				_, err = funds.ProcessAddFunds(ctx, f.transactionID)
			}
			if status, note, marked := f.row(); err != nil || status != c.status || marked != (c.status == "PENDING") || f.got() != c.got {
				t.Fatalf("%s %q marked=%v, got %q, %v; want %s and %q", status, note, marked, f.got(), err, c.status, c.got)
			}
			if paid, err := f.collect.CollectBillingProfile(ctx, f.profile); err != nil || paid != 0 {
				t.Fatalf("the card paid %d bills, %v", paid, err)
			}
		})
	}
}

// A charge whose credit exists already, because the process stopped between the two writes, settles at the next scan or
// re-check and gives no second credit.
func TestChargeWhoseCreditExistsSettles(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"card deposit", "charge of a paid bill"} {
		for _, by := range []string{"scan", "re-check"} {
			t.Run(kind+" "+by, func(t *testing.T) {
				f := newAmountFixture(t, "USD")
				bill := ""
				if kind != "card deposit" {
					bill = f.bill
					f.set("bill", f.bill, pgdoc.M{"status": "PAID"})
				}
				f.charge(bill)
				if err := f.repo.CreateAccountCreditForTxn(ctx, f.transactionID, &pricing.AccountCredit{
					BillingProfileID: f.profile.ID, InitialAmount: &f.price, Amount: &f.price, Currency: "USD"}); err != nil {
					t.Fatal(err)
				}
				f.gw.captured, f.gw.currency = f.price, "USD"
				var err error
				if by == "scan" {
					_, err = f.scanner.Scan(ctx)
				} else {
					_, err = f.scanner.RecheckCollect(ctx, f.transactionID)
				}
				if err != nil {
					t.Fatal(err)
				}
				credits, err := f.repo.AccountCreditsByProfile(ctx, f.profile.ID)
				if status, note, _ := f.row(); err != nil || status != "SUCCESS" || len(credits) != 1 || !credits[0].Amount.Equal(f.price) {
					t.Fatalf("%s %q, %d credits, %v; want it settled with the one credit", status, note, len(credits), err)
				}
			})
		}
	}
}

// A re-check that is answered while the charge itself waits for its confirmation counts: what it settled stays settled, and
// what it held stays held.
func TestConfirmationKeepsWhatARecheckWrote(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		took   int64
		status string
	}{{50000, "SUCCESS"}, {1, "PENDING"}} {
		for _, confirmed := range []string{"succeeded", "processing", "failed"} {
			t.Run(c.status+" then "+confirmed, func(t *testing.T) {
				f := newAmountFixture(t, "USD")
				f.gw.confirm = func(r *payment.PaymentIntentResult) {
					pending, err := f.repo.PendingCollectForBill(ctx, f.bill)
					if err != nil || len(pending) != 1 {
						t.Fatalf("%d pending charges, %v", len(pending), err)
					}
					f.gw.differs = func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(c.took) }
					if _, err := f.scanner.RecheckCollect(ctx, pending[0].ID); err != nil {
						t.Error(err)
					}
					r.Status = confirmed
				}
				f.pay("card charge for a bill")
				if status, note, marked := f.row(); status != c.status || marked != (c.status == "PENDING") || (f.got() == "bill") != (c.status == "SUCCESS") {
					t.Fatalf("%s %q marked=%v, got %q; want what the re-check wrote", status, note, marked, f.got())
				}
			})
		}
	}
}

// A charge that was held ends when the gateway says by now that it took nothing, on a bill that was paid otherwise too.
func TestHeldChargeEndsWithTheGatewaysAnswer(t *testing.T) {
	ctx := context.Background()
	for _, status := range []pricing.BillStatus{pricing.BillStatusSent, pricing.BillStatusPaid} {
		t.Run(string(status), func(t *testing.T) {
			f := newAmountFixture(t, "USD")
			f.set("bill", f.bill, pgdoc.M{"status": string(status)})
			f.charge(f.bill)
			f.gw.differs = func(r *payment.PaymentIntentResult) { r.CapturedAmount = decimal.NewFromInt(1) }
			if _, err := f.scanner.Scan(ctx); err != nil {
				t.Fatal(err)
			}
			if _, _, marked := f.row(); !marked {
				t.Fatal("the charge is not held")
			}
			f.gw.differs = func(r *payment.PaymentIntentResult) { r.Status, r.CapturedAmount = "canceled", decimal.Zero }
			if row, err := f.scanner.RecheckCollect(ctx, f.transactionID); err != nil || row.Status != pricing.CollectTransactionStatusCancelled {
				t.Fatalf("%+v %v, want it CANCELLED", row, err)
			}
		})
	}
}

// The scan that finds a charge of another amount asks once and keeps the reason; a later lookup that fails, or finds
// nothing, does not end the charge either.
func TestScanThatFindsAnotherAmount(t *testing.T) {
	ctx := context.Background()
	for name, later := range map[string]error{"no answer": errors.New("connection reset by peer"), "not found": &payment.AirwallexError{HTTPStatus: 404, Code: "not_found"}} {
		for _, bill := range []pricing.BillStatus{pricing.BillStatusSent, pricing.BillStatusPaid, ""} {
			t.Run(name+" "+string(bill), func(t *testing.T) {
				f := newAmountFixture(t, "USD")
				f.gw.differs, f.gw.later = func(r *payment.PaymentIntentResult) { r.CapturedAmount, r.Currency = decimal.NewFromInt(1), "USD" }, later
				billID := ""
				if bill != "" {
					billID = f.bill
					f.set("bill", f.bill, pgdoc.M{"status": string(bill)})
				}
				f.charge(billID)
				held := func(when string) {
					t.Helper()
					if status, note, marked := f.row(); status != "PENDING" || !marked || !strings.Contains(note, "The gateway took 1 USD") {
						t.Fatalf("%s: %s %q marked=%v; want it PENDING with the reason", when, status, note, marked)
					}
				}
				if _, err := f.scanner.Scan(ctx); err != nil || f.gw.asked != 1 {
					t.Fatalf("the scan asked %d times, %v; want once", f.gw.asked, err)
				}
				held("after the scan")
				if _, err := f.scanner.RecheckCollect(ctx, f.transactionID); err != nil || f.gw.asked != 2 {
					t.Fatalf("the re-check asked %d times in all, %v; want twice", f.gw.asked, err)
				}
				held("after a re-check that failed")
			})
		}
	}
}

// An amount or a currency that is missing on either side is no match, and no reason to free the bill.
func TestPaymentWithMissingFactsIsHeld(t *testing.T) {
	ctx := context.Background()
	silent := func(r *payment.PaymentIntentResult) { r.CapturedAmount, r.Currency = decimal.Zero, "USD" }
	t.Run("no gross and no captured amount", func(t *testing.T) {
		f := newAmountFixture(t, "USD")
		res, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-awx", Amount: &f.price})
		if err != nil {
			t.Fatal(err)
		}
		f.collection, f.transactionID, f.gw.differs = "accountCreditTransaction", res.TransactionID, silent
		f.set(f.collection, f.transactionID, pgdoc.M{}, "grossAmount")
		if _, err := f.funds.ProcessAddFunds(ctx, f.transactionID); err != nil {
			t.Fatal(err)
		}
		if status, note, marked := f.row(); status != "PENDING" || !marked || f.got() != "" {
			t.Fatalf("%s %q marked=%v, got %q; want it held", status, note, marked, f.got())
		}
	})
	for name, c := range map[string]struct {
		missing string
		differs func(*payment.PaymentIntentResult)
	}{"no currency": {"currency", nil}, "no gross": {"grossAmount", nil}, "no captured amount": {"", silent}} {
		t.Run("close with "+name, func(t *testing.T) {
			f := newAmountFixture(t, "USD")
			f.charge(f.bill)
			f.gw.differs = func(r *payment.PaymentIntentResult) {
				if r.CapturedAmount, r.Currency = f.price, "USD"; c.differs != nil {
					c.differs(r)
				}
			}
			if c.missing != "" {
				f.set(f.collection, f.transactionID, pgdoc.M{}, c.missing)
			}
			var e *httpx.HTTPError
			if _, err := f.scanner.CloseCollect(ctx, f.transactionID); !errors.As(err, &e) || e.Status != http.StatusConflict {
				t.Fatalf("close: %v, want a 409", err)
			}
			if status, _, _ := f.row(); status != "PENDING" {
				t.Fatalf("status %s after the refused close", status)
			}
		})
	}
}

// limitGW has a maximum below the portal's, which it says before or after it made the payment.
type limitGW struct {
	fakeGW
	id string
}

func (g *limitGW) CollectPaymentIntent(context.Context, payment.CollectInput) (payment.PaymentIntentResult, error) {
	return payment.PaymentIntentResult{ID: g.id, Status: "pending"}, payment.ErrAmountTooLarge
}

func TestChargeAboveTheProvidersMaximum(t *testing.T) {
	ctx := context.Background()
	for _, id := range []string{"", "pi_limit"} {
		t.Run("intent "+id, func(t *testing.T) {
			f := newAmountFixture(t, "USD")
			collect := payment.NewCollectService(f.repo, pricing.NewRepo(f.db), func(*billing.Gateway) payment.Gateway { return &limitGW{id: id} })
			if _, err := collect.CollectByCard(ctx, f.profile, payment.CollectRequest{CardID: f.card, Amount: &f.price}); !errors.Is(err, payment.ErrAmountTooLarge) || !refused(err) {
				t.Errorf("deposit with intent %q: %v, want the 400 about the maximum", id, err)
			}
			txn, err := collect.CollectBill(ctx, f.profile, f.bill, payment.CollectBillRequest{})
			if err != nil || txn.Status != pricing.CollectTransactionStatusFailed || txn.ErrorMessage != payment.ErrAmountTooLarge.Error() {
				t.Errorf("bill with intent %q: %+v %v, want it FAILED with the reason", id, txn, err)
			}
			if n, _ := f.db.C("collectTransaction").Count(ctx, pgdoc.M{"status": "FAILED", "errorMessage": payment.ErrAmountTooLarge.Error()}); n != 2 {
				t.Errorf("intent %q: %d charges stored FAILED with the reason, want 2", id, n)
			}
		})
	}
}

// Limits and prices that nothing could read later are refused when an operator saves them, and a stored one stops nothing.
func TestUnreadableAmountsAreNotStored(t *testing.T) {
	ctx := context.Background()
	f := newAmountFixture(t, "USD")
	plan := mustInsertID(t, f.db, "pricePlan", pgdoc.M{"name": "Plan", "enabled": true, "accessMode": pricing.AccessPublic})
	rule := mustInsertID(t, f.db, "pricePlanRule", pgdoc.M{"name": "r", "timeUnit": "hour", "resourceType": "instance", "pricePlanId": plan})
	cfg, err := f.db.C("billingConfiguration").Count(ctx, pgdoc.M{})
	if err != nil || cfg != 1 {
		t.Fatal(cfg, err)
	}
	conf := f.configuration()
	ruleBody := func(rest string) string {
		return `{"name":"r","timeUnit":"hour","resourceType":"instance","pricePlanId":"` + plan + `",` + rest + `}`
	}
	gateway := func(minimum string) string {
		return `{"name":"Airwallex","thirdParty":"Airwallex","config":{"clientId":"cid","minDeposit":` + minimum + `}}`
	}
	activation := func(minimum string) string {
		return `{"baseCurrency":"USD","defaultConfiguration":true,"autoActivationFlow":{"autoActivationEnabled":true,"paymentMethod":"REQUIRED","minimumDepositAmount":` + minimum + `}}`
	}
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"POST", "/admin/price-plan/rule", ruleBody(`"prices":[{"attributeName":"vcpus","tiers":[{"value":"1e99999999999"}]}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"prices":[{"attributeName":"vcpus","tiers":[{"value":"1e99999999999"}]}]`), 400},
		{"POST", "/admin/price-plan/rule", ruleBody(`"modifiers":[{"value":"1e99999999999"}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"modifiers":[{"value":1e300}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"prices":[{"attributeName":"vcpus","tiers":[{"value":"0.5"}]}],"modifiers":[{"value":2}]`), 200},
		{"POST", "/admin/price-plan/rule", ruleBody(`"prices":[{"attributeName":"vcpus","amount":1e999,"tiers":[{"value":"0.5"}]}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"prices":[{"attributeName":"vcpus","tiers":[{"value":"0.5","amount":1e999}]}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"prices":[{"attributeName":"vcpus","tiers":[{"value":1e300,"Value":5}]}]`), 400},
		{"POST", "/admin/price-plan/rule", ruleBody(`"modifiers":[{"value":2,"amount":1e999}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"modifiers":[{"value":2,"amount":1e999}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"filters":[{"attributeName":"vcpus","operator":"=","amount":1e999}]`), 400},
		{"PUT", "/admin/price-plan/rule/" + rule, ruleBody(`"modifiers":[{"value":2,"amount":5}]`), 200},
		{"POST", "/admin/price-plan", `{"name":"Other","enabled":true,"serviceProviders":[{"serviceId":"s","amount":1e999}]}`, 400},
		{"PUT", "/admin/price-plan/" + plan, `{"name":"Plan","enabled":true,"serviceProviders":"s"}`, 400},
		{"PUT", "/admin/price-plan/" + plan, `{"name":"Plan","enabled":true,"serviceProviders":[{"serviceId":"s"}]}`, 200},
		{"POST", "/admin/integrations", gateway(`"1e999"`), 400},
		{"PUT", "/admin/integrations/gw-awx", gateway(`"1e999"`), 400},
		{"PUT", "/admin/integrations/gw-awx", gateway(`"ten"`), 400},
		{"PUT", "/admin/integrations/gw-awx", gateway(`""`), 200},
		{"PUT", "/admin/integrations/gw-awx", gateway(`"12.5"`), 200},
		{"PUT", "/admin/billing/configuration/" + conf, activation(`"ten"`), 400},
		{"PUT", "/admin/billing/configuration/" + conf, activation(`"10.5"`), 200},
	} {
		if code, out := depositAmountConsoleCall(t, f.db, c.method, c.path, c.body); code != c.code {
			t.Errorf("%s %s %s: %d %s, want %d", c.method, c.path, c.body, code, out, c.code)
		}
		if _, _, err := pricing.NewRepo(f.db).ChargeRules(ctx, []string{plan}, true, "s", "hour"); err != nil {
			t.Fatalf("the plan cannot be charged after %s %s: %v", c.path, c.body, err)
		}
	}
	ten := decimal.NewFromInt(10)
	if _, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-awx", Amount: &ten}); !refused(err) {
		t.Errorf("10 below the minimum of 12.5: %v, want a 400", err)
	}
	f.set("thirdPartyIntegration", "gw-awx", pgdoc.M{"config": pgdoc.M{"minDeposit": "1e999"}})
	if _, err := f.funds.AddFunds(ctx, f.profile, payment.AddFundsRequest{PaymentGatewayID: "gw-awx", Amount: &ten}); err != nil {
		t.Errorf("a deposit with an unreadable minimum stored: %v", err)
	}
}
