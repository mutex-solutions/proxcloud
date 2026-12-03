package payment

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/shopspring/decimal"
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
		if _, err := g.CreateSetupIntent(ctx, SetupIntentInput{CustomerID: "cus_1", Amount: dec(c.amount), Currency: c.currency}); err != nil {
			t.Fatalf("verification %s %s: %v", c.amount, c.currency, err)
		}
		if len(amounts) != 3 {
			t.Fatalf("%s %s: %d amounts on the wire, want 3: %v", c.amount, c.currency, len(amounts), amounts)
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
