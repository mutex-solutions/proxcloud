package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// fakeStripe answers as Stripe documents: a charge below the minimum is amount_too_small, a request repeated with its
// idempotency key gets the first answer, and a payment is refunded once (charge_already_refunded).
type fakeStripe struct {
	refunds    []map[string]any // newest first
	byKey      map[string]map[string]any
	loseRefund bool // the next refund is made and its answer lost
	refuse     string
	intent     map[string]string // the last payment made: its reference and status
}

func newFakeStripe(t *testing.T) (*fakeStripe, *StripeGateway) {
	f := &fakeStripe{byKey: map[string]map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, newStripeGatewayAt("sk_test_x", srv.URL)
}

// Stripe's smallest charges, in the wire's units (https://docs.stripe.com/currencies#minimum-and-maximum-charge-amounts).
// VND is not listed: it converts to 0.50 USD, about 13000 VND.
var stripeMinimum = map[string]int64{"usd": 50, "hkd": 400, "czk": 1500, "huf": 17500, "jpy": 50, "vnd": 13000}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	refuse := func(code, msg string) {
		answer(400, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": code, "message": msg}})
	}
	_ = r.ParseForm()
	switch p := strings.TrimPrefix(r.URL.Path, "/v1/"); {
	case p == "payment_methods/pm_1":
		answer(200, map[string]any{"id": "pm_1", "object": "payment_method", "card": map[string]any{"last4": "4444", "exp_month": 3, "exp_year": 2031}})
	case p == "payment_intents":
		units, _ := strconv.ParseInt(r.PostForm.Get("amount"), 10, 64)
		if units < stripeMinimum[r.PostForm.Get("currency")] {
			refuse("amount_too_small", "Amount must be at least the minimum")
			return
		}
		f.intent = map[string]string{"reference": r.PostForm.Get("metadata[reference]"), "status": "requires_confirmation"}
		answer(200, map[string]any{"id": "pi_1", "object": "payment_intent", "status": "requires_confirmation"})
	case p == "payment_intents/pi_1/confirm":
		f.intent["status"] = "succeeded"
		answer(200, map[string]any{"id": "pi_1", "object": "payment_intent", "status": "succeeded"})
	case p == "payment_intents/pi_1/cancel":
		if f.intent["status"] == "succeeded" {
			refuse("payment_intent_unexpected_state", "You cannot cancel this PaymentIntent because it has a status of succeeded.")
			return
		}
		f.intent["status"] = "canceled"
		answer(200, map[string]any{"id": "pi_1", "object": "payment_intent", "status": "canceled"})
	case p == "setup_intents":
		answer(200, map[string]any{"id": "seti_1", "object": "setup_intent", "status": "requires_payment_method", "client_secret": "seti_1_secret_x"})
	case p == "setup_intents/seti_1":
		answer(200, map[string]any{"id": "seti_1", "object": "setup_intent", "status": "succeeded",
			"payment_method": map[string]any{"id": "pm_1", "object": "payment_method", "card": map[string]any{"last4": "4242", "exp_month": 12, "exp_year": 2030}}})
	case p == "refunds" && r.Method == http.MethodPost:
		key := r.Header.Get("Idempotency-Key")
		if rf := f.byKey[key]; rf != nil {
			answer(200, rf)
			return
		}
		if f.refuse != "" {
			refuse("charge_disputed", f.refuse)
			return
		}
		for _, rf := range f.refunds {
			if rf["status"] != "failed" {
				refuse("charge_already_refunded", "Charge ch_1 has already been refunded.")
				return
			}
		}
		rf := map[string]any{"id": fmt.Sprintf("re_%d", len(f.refunds)+1), "object": "refund", "status": "succeeded",
			"metadata": map[string]any{"reference": r.PostForm.Get("metadata[reference]")}}
		f.refunds = append([]map[string]any{rf}, f.refunds...)
		f.byKey[key] = rf
		if f.loseRefund {
			f.loseRefund = false
			answer(502, map[string]any{"error": map[string]any{"type": "api_error", "message": "bad gateway"}})
			return
		}
		answer(200, rf)
	case p == "refunds":
		answer(200, map[string]any{"object": "list", "data": f.refunds, "has_more": false, "url": "/v1/refunds"})
	default:
		answer(404, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": p}})
	}
}

// 1.00 is below Stripe's smallest charge in twelve currencies it lists, and 100 in VND: no card could be added there.
func TestStripeCardCheckHasNoMinimum(t *testing.T) {
	_, g := newFakeStripe(t)
	for _, currency := range []string{"USD", "HKD", "CZK", "HUF", "VND"} {
		si, err := g.CreateSetupIntent(context.Background(), SetupIntentInput{CustomerID: "cus_1", Amount: CardVerificationAmount(currency), Currency: currency})
		if err != nil || !strings.HasPrefix(si.ClientSecret, "seti_") || !si.Hold.IsZero() {
			t.Fatalf("%s: %+v, %v", currency, si, err)
		}
		done, err := g.RetrieveSetupIntent(context.Background(), si.ID)
		if err != nil || done.Status != "succeeded" || done.Card != (CardDetails{TokenID: "pm_1", PanMasked: "*.4242", ExpMonth: 12, ExpYear: 2030}) {
			t.Fatalf("%s: %+v, %v", currency, done, err)
		}
	}
}

func TestStripeAmountTooSmall(t *testing.T) {
	_, g := newFakeStripe(t)
	ctx := context.Background()
	if _, err := g.CollectPaymentIntent(ctx, CollectInput{CardTokenID: "pm_1", Amount: decimal.RequireFromString("0.30"), Currency: "usd"}); err != ErrAmountTooSmall {
		t.Fatalf("collect 0.30 USD: %v", err)
	}
	if _, err := g.CreatePaymentIntent(ctx, PaymentIntentInput{CustomerID: "cus_1", Amount: decimal.NewFromInt(100), Currency: "vnd"}); err != ErrAmountTooSmall {
		t.Fatalf("add 100 VND: %v", err)
	}
	if pi, err := g.CollectPaymentIntent(ctx, CollectInput{CardTokenID: "pm_1", Amount: decimal.RequireFromString("0.50"), Currency: "usd"}); err != nil || pi.Status != "succeeded" {
		t.Fatalf("collect 0.50 USD: %+v %v", pi, err)
	}
}

// The portal knows the payment before the card is charged, and an operator finds it by the charge's id.
func TestStripeCollectIsKnownBeforeTheCharge(t *testing.T) {
	f, g := newFakeStripe(t)
	in := CollectInput{CardTokenID: "pm_1", Amount: decimal.NewFromInt(20), Currency: "usd", Reference: "txn-1"}
	lost := errors.New("connection reset by peer")
	in.Created = func(id string) error {
		if id != "pi_1" || f.intent["status"] != "requires_confirmation" || f.intent["reference"] != "txn-1" {
			t.Errorf("payment %s when it is stored: %v", id, f.intent)
		}
		return lost
	}
	if pi, err := g.CollectPaymentIntent(context.Background(), in); err != lost || pi.ID != "" || f.intent["status"] != "requires_confirmation" {
		t.Fatalf("charged without a stored id: %+v %v %v", pi, err, f.intent)
	}
	if err := g.CancelPaymentIntent(context.Background(), "pi_1"); err != nil || f.intent["status"] != "canceled" {
		t.Fatalf("cancel before the confirm: %v %v", err, f.intent)
	}
	lost = nil
	if pi, err := g.CollectPaymentIntent(context.Background(), in); err != nil || pi.Status != "succeeded" {
		t.Fatalf("%+v %v", pi, err)
	}
	if err := g.CancelPaymentIntent(context.Background(), "pi_1"); err == nil {
		t.Fatal("a payment that took the money reads as cancelled")
	}
}

func TestStripeRefundIsMadeOnce(t *testing.T) {
	f, g := newFakeStripe(t)
	ctx := context.Background()
	f.refuse = "This charge is disputed."
	if rf, err := g.Refund(ctx, "pi_1", "dep-0"); err != nil || rf.Status != "failed" || rf.ErrorMessage != f.refuse || rf.ID != "" {
		t.Fatalf("refused: %+v %v", rf, err)
	}
	f.refuse = ""
	f.loseRefund = true
	if rf, err := g.Refund(ctx, "pi_1", "dep-1"); err == nil {
		t.Fatalf("a lost answer must be an error: %+v", rf)
	}
	f.refuse = "" // the same key answers with the first refund …
	if rf, err := g.Refund(ctx, "pi_1", "dep-1"); err != nil || rf.ID != "re_1" || rf.Status != "succeeded" {
		t.Fatalf("asked again: %+v %v", rf, err)
	}
	f.byKey = map[string]map[string]any{} // … and once Stripe has dropped the key, the refund is looked up.
	if rf, err := g.Refund(ctx, "pi_1", "dep-1"); err != nil || rf.ID != "re_1" {
		t.Fatalf("asked again after a day: %+v %v", rf, err)
	}
	// Refunded in the Stripe dashboard: another reference finds the same refund.
	if rf, err := g.Refund(ctx, "pi_1", "dep-2"); err != nil || rf.ID != "re_1" || len(f.refunds) != 1 {
		t.Fatalf("refunded elsewhere: %+v %v, %d refunds", rf, err, len(f.refunds))
	}
	// A refund the bank returned does not stand for a new one.
	f.refunds[0]["status"] = "failed"
	if rf, err := g.Refund(ctx, "pi_1", "dep-3"); err != nil || rf.ID != "re_2" {
		t.Fatalf("after a failed refund: %+v %v", rf, err)
	}
}

func TestRefundDue(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	ago := func(days int) string { return now.AddDate(0, 0, -days).Format(time.RFC3339Nano) }
	for name, c := range map[string]struct {
		st   map[string]any
		want bool
	}{
		"none":                    {nil, false},
		"failed":                  {map[string]any{"status": "FAILED", "requestedAt": ago(1)}, false},
		"pending past 45 days":    {map[string]any{"status": "PENDING", "requestedAt": ago(46)}, true},
		"settled today":           {map[string]any{"status": "SUCCEEDED", "settledAt": ago(0)}, false},
		"settled yesterday":       {map[string]any{"status": "SUCCEEDED", "settledAt": ago(1)}, true},
		"checked today":           {map[string]any{"status": "SUCCEEDED", "settledAt": ago(20), "checkedAt": ago(0)}, false},
		"returned after 30 days":  {map[string]any{"status": "SUCCEEDED", "settledAt": ago(31), "checkedAt": ago(1)}, true},
		"no bank returns it now":  {map[string]any{"status": "SUCCEEDED", "settledAt": ago(36), "checkedAt": ago(2)}, false},
		"succeeded a second time": {map[string]any{"status": "SUCCEEDED", "settledAt": ago(40), "succeededAt": ago(10), "checkedAt": ago(1)}, true},
		"from before settledAt":   {map[string]any{"status": "SUCCEEDED", "requestedAt": ago(3)}, true},
		"a record without a time": {map[string]any{"status": "SUCCEEDED"}, false},
	} {
		if got := refundDue(c.st, now); got != c.want {
			t.Errorf("%s: due = %v, want %v", name, got, c.want)
		}
	}
}
