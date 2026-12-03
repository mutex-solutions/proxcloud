//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// TestPaymentForAnOrderThatDoesNotTakeItBecomesCredit: a deposit or a card charge that names an order
// took the money and, when the order did not bind (another profile's, a smaller amount than it owes,
// paid already, gone), credited nothing: the binder returned nil either way. The order's own binder
// (order.Repo.BindPaid, what cmd/api wires) now says whether the order took the payment, and money
// no order took is spendable credit.
func TestPaymentForAnOrderThatDoesNotTakeItBecomesCredit(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	repo := billing.NewRepo(db)
	pricingRepo := pricing.NewRepo(db)
	orders := order.NewRepo(db)

	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{
		"_id": "gw1", "name": "Stripe", "thirdParty": "Stripe",
		"config": pgdoc.M{"publicKey": "pk_test_x"}, "secret": pgdoc.M{"privateKey": "sk_test_x"},
	})
	const bpID, otherBP = "6a37e2f547f3b4378ba78549", "6a37e2f547f3b4378ba7854a"
	for _, id := range []string{bpID, otherBP} {
		mustInsert(t, db, "billingProfile", pgdoc.M{"_id": id, "currency": "USD", "country": "US", "email": "a@b.c", "firstName": "Ada"})
	}
	ten := decimalOf(t, "10")
	newOrder := func(profile, net string) string {
		n := decimal.RequireFromString(net)
		o, err := orders.Create(ctx, &order.Order{BillingProfileID: profile, NetAmount: &n, Status: "NEW"})
		if err != nil {
			t.Fatal(err)
		}
		return o.ID
	}
	credits := func() (int64, decimal.Decimal) {
		var all []pricing.AccountCredit
		if err := db.C("accountCredit").Find(ctx, pgdoc.M{"billingProfileId": bpID}, &all); err != nil {
			t.Fatal(err)
		}
		sum := decimal.Zero
		for _, c := range all {
			sum = sum.Add(*c.Amount)
		}
		return int64(len(all)), sum
	}
	orderStatus := func(id string) string {
		o, err := orders.Get(ctx, id)
		if err != nil || o == nil {
			t.Fatalf("order %s: %+v %v", id, o, err)
		}
		return o.Status
	}

	addFunds := payment.NewAddFundsService(repo, pricingRepo, func(*billing.Gateway) payment.Gateway { return &fakeGW{} })
	addFunds.SetOrderStatusUpdater(orders.BindPaid)
	deposit := func(orderID string) *billing.AccountCreditTransaction {
		id := mustInsertID(t, db, "accountCreditTransaction", pgdoc.M{
			"status": "PENDING", "billingProfileId": bpID, "paymentGatewayId": "gw1", "externalId": "pi_fake",
			"currency": "USD", "amount": ten, "grossAmount": ten, "orderId": orderID, "metadata": pgdoc.M{},
		})
		done, err := addFunds.ProcessAddFunds(ctx, id)
		if err != nil || done.Status != "SUCCESS" {
			t.Fatalf("deposit for order %s: %+v %v", orderID, done, err)
		}
		return done
	}

	// The profile's own order, covered: PAID, and no credit on top.
	own := newOrder(bpID, "10")
	if txn := deposit(own); txn.Metadata["orderNotBound"] != nil {
		t.Fatalf("a bound order must not be flagged: %+v", txn.Metadata)
	}
	if n, _ := credits(); n != 0 || orderStatus(own) != order.StatusPaid {
		t.Fatalf("own order: credits=%d status=%s, want 0 and PAID", n, orderStatus(own))
	}

	// Each of these took 10.00 and credited nothing.
	foreign := newOrder(otherBP, "10")
	short := newOrder(bpID, "25")
	want := decimal.Zero
	for _, c := range []struct{ name, orderID string }{
		{"another profile's order", foreign},
		{"an order that owes more", short},
		{"an order paid already", own},
		{"an order that is gone", pgdoc.NewID()},
	} {
		txn := deposit(c.orderID)
		want = want.Add(ten)
		if _, sum := credits(); !sum.Equal(want) {
			t.Fatalf("%s: credit balance = %s, want %s (the 10.00 paid must not vanish)", c.name, sum, want)
		}
		if txn.Metadata["orderNotBound"] != true {
			t.Fatalf("%s: the transaction must say the order did not take it: %+v", c.name, txn.Metadata)
		}
	}
	if orderStatus(foreign) != "NEW" || orderStatus(short) != "NEW" {
		t.Fatalf("an order that did not take the payment must stay as it was: %s %s", orderStatus(foreign), orderStatus(short))
	}

	// The card charge has the same leg.
	cardID := mustInsertID(t, db, "creditCard", pgdoc.M{"billingProfileId": bpID, "tokenId": "pm_saved", "panMasked": "*.4242", "paymentGatewayId": "gw1"})
	collect := payment.NewCollectService(repo, pricingRepo, func(*billing.Gateway) payment.Gateway { return &fakeGW{} })
	collect.SetOrderStatusUpdater(orders.BindPaid)
	profile := &billing.BillingProfile{ID: bpID, Currency: "USD", Country: "US", Email: "a@b.c", FirstName: "Ada"}
	amt := decimal.NewFromInt(10)
	byCard, err := collect.CollectByCard(ctx, profile, payment.CollectRequest{CardID: cardID, Amount: &amt, OrderID: foreign})
	if err != nil || byCard.Status != pricing.CollectTransactionStatusSuccess {
		t.Fatalf("card charge for a foreign order: %+v %v", byCard, err)
	}
	want = want.Add(ten)
	if _, sum := credits(); !sum.Equal(want) || byCard.Metadata["orderNotBound"] != true {
		t.Fatalf("card charge for a foreign order: credit balance = %s, want %s; metadata %+v", sum, want, byCard.Metadata)
	}
	paidByCard := newOrder(bpID, "10")
	if _, err := collect.CollectByCard(ctx, profile, payment.CollectRequest{CardID: cardID, Amount: &amt, OrderID: paidByCard}); err != nil {
		t.Fatal(err)
	}
	if _, sum := credits(); !sum.Equal(want) || orderStatus(paidByCard) != order.StatusPaid {
		t.Fatalf("card charge for the profile's order: credit balance = %s (want %s), order %s", sum, want, orderStatus(paidByCard))
	}

	// A settle retried after the order was flipped (the save further on failed) finds the order paid
	// by this very transaction: bound again, and no credit beside the paid order.
	o, _ := orders.Get(ctx, paidByCard)
	if bound, err := orders.BindPaid(ctx, paidByCard, bpID, o.PaidByTransactionID, ten); err != nil || !bound {
		t.Fatalf("the paying transaction must find its order bound: %v %v", bound, err)
	}
	if bound, err := orders.BindPaid(ctx, paidByCard, bpID, "another-transaction", ten); err != nil || bound {
		t.Fatalf("a second payment must not bind a paid order: %v %v", bound, err)
	}
}
