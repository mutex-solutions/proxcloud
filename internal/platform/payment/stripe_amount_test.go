package payment

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shopspring/decimal"
	stripe "github.com/stripe/stripe-go/v82"
)

// TestStripeGatewaySendsTheCurrencysUnits reads what the Stripe gateway puts on the wire for an
// amount in major units. It sent amount × 100 for every currency: 1000 JPY left as 100000, a
// hundred times the bill, and 5.120 KWD as 512, a tenth of it.
func TestStripeGatewaySendsTheCurrencysUnits(t *testing.T) {
	var mu sync.Mutex
	var amounts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet { // the collect reads the saved card first
			_, _ = w.Write([]byte(`{"id":"pm_1","object":"payment_method"}`))
			return
		}
		_ = r.ParseForm()
		mu.Lock()
		if a := r.PostForm.Get("amount"); a != "" {
			amounts = append(amounts, a+" "+r.PostForm.Get("currency"))
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"pi_1","object":"payment_intent","status":"succeeded","client_secret":"s"}`))
	}))
	defer srv.Close()
	g := newStripeGatewayAt("sk_test_x", srv.URL)
	ctx := context.Background()
	dec := decimal.RequireFromString

	for _, c := range []struct{ amount, currency, want string }{
		{"10.50", "usd", "1050 usd"},
		{"1000", "jpy", "1000 jpy"},
		{"250000", "vnd", "250000 vnd"},
		{"5.120", "kwd", "5120 kwd"},
		{"5", "isk", "500 isk"},
	} {
		amounts = nil
		if _, err := g.CreatePaymentIntent(ctx, PaymentIntentInput{CustomerID: "cus_1", Amount: dec(c.amount), Currency: c.currency}); err != nil {
			t.Fatalf("add funds %s %s: %v", c.amount, c.currency, err)
		}
		if _, err := g.CollectPaymentIntent(ctx, CollectInput{CardTokenID: "pm_1", Amount: dec(c.amount), Currency: c.currency}); err != nil {
			t.Fatalf("collect %s %s: %v", c.amount, c.currency, err)
		}
		if len(amounts) != 2 {
			t.Fatalf("%s %s: %d amounts on the wire, want 2: %v", c.amount, c.currency, len(amounts), amounts)
		}
		for _, got := range amounts {
			if got != c.want {
				t.Errorf("%s %s went out as %q, want %q", c.amount, c.currency, got, c.want)
			}
		}
	}
	// Nothing is sent for an amount that is nothing in the currency.
	amounts = nil
	if _, err := g.CreatePaymentIntent(ctx, PaymentIntentInput{CustomerID: "cus_1", Amount: dec("0.4"), Currency: "jpy"}); err == nil || len(amounts) != 0 {
		t.Fatalf("0.4 JPY must be refused before the gateway: err=%v wire=%v", err, amounts)
	}
}

// What a gateway says it took is read in major units of its currency: a payment settles only for that.
func TestGatewayCapturedAmount(t *testing.T) {
	for _, c := range []struct {
		units          int64
		currency, want string
	}{{1050, "usd", "10.5"}, {50000, "vnd", "50000"}, {1000, "jpy", "1000"}, {5120, "kwd", "5.12"}, {500, "isk", "5"}} {
		want := decimal.RequireFromString(c.want)
		got := stripeIntentResult(&stripe.PaymentIntent{AmountReceived: c.units, Amount: 7, Currency: stripe.Currency(c.currency)})
		if chargeDiffers(got, &want, " "+strings.ToUpper(c.currency)) != "" {
			t.Errorf("Stripe's %d %s = %s %s, want %s", c.units, c.currency, got.CapturedAmount, got.Currency, c.want)
		}
		var pi awxIntent
		if err := json.Unmarshal([]byte(`{"status":"SUCCEEDED","amount":7,"captured_amount":`+c.want+`,"currency":"`+strings.ToUpper(c.currency)+`"}`), &pi); err != nil {
			t.Fatal(err)
		}
		if got := intentResult(pi); chargeDiffers(got, &want, c.currency) != "" {
			t.Errorf("Airwallex's %s %s = %s %s", c.want, c.currency, got.CapturedAmount, got.Currency)
		}
	}
	ten := decimal.NewFromInt(10)
	for _, pi := range []PaymentIntentResult{{CapturedAmount: ten}, {Currency: "USD"}, {CapturedAmount: ten, Currency: "EUR"}, {CapturedAmount: decimal.NewFromInt(9), Currency: "USD"}} {
		if chargeDiffers(pi, &ten, "USD") == "" {
			t.Errorf("%s %s settles 10 USD", pi.CapturedAmount, pi.Currency)
		}
	}
	if chargeDiffers(PaymentIntentResult{Currency: "USD"}, nil, "USD") == "" {
		t.Error("no captured amount settles a transaction without a gross amount")
	}
	if chargeDiffers(PaymentIntentResult{CapturedAmount: ten}, &ten, "") == "" {
		t.Error("a transaction without a currency settles")
	}
}
