package payment

import (
	"math"
	"testing"

	"github.com/shopspring/decimal"
)

// What Stripe is asked for, per currency. Every one of these was amount × 100 before: 1000 JPY went
// out as 100000 (a hundred times the bill) and 5.120 KWD as 512 (a tenth of it).
func TestStripeAmountPerCurrency(t *testing.T) {
	for _, c := range []struct {
		amount, currency string
		want             int64
	}{
		{"10.50", "USD", 1050},
		{"10.50", "usd", 1050},
		{"1000", "JPY", 1000},
		{"1000", "jpy", 1000},
		{"250000", "VND", 250000},
		{"15000", "KRW", 15000},
		{"5000", "XOF", 5000},
		{"3000", "MGA", 3000},
		{"5.120", "KWD", 5120},
		{"5.12", "BHD", 5120},
		{"12.35", "CLF", 1235}, // manual receipts get four decimals, not card charges
		{"12.35", "UYW", 1235},
		{"5.13", "KWD", 5130}, // the last digit must be 0
		{"5", "ISK", 500},     // zero-decimal, sent as two decimals ending in 00
		{"5", "UGX", 500},
		{"10.45", "HUF", 1045},
		{"800.45", "TWD", 80045},
		{"80.05", "EUR", 8005},
		{"10.5000", "USD", 1050},
		{"1e3", "JPY", 1000},
		{"9223372036854775807", "JPY", math.MaxInt64},
		{"92233720368547758.07", "USD", math.MaxInt64},
		{"9223372036854775.8", "KWD", 9223372036854775800},
	} {
		got, err := StripeAmount(decimal.RequireFromString(c.amount), c.currency)
		if err != nil || got != c.want {
			t.Errorf("StripeAmount(%s %s) = %d, %v; want %d", c.amount, c.currency, got, err, c.want)
		}
		if back := StripeMajorAmount(got, c.currency); !back.Equal(decimal.RequireFromString(c.amount)) {
			t.Errorf("StripeMajorAmount(%d %s) = %s, want %s", got, c.currency, back, c.amount)
		}
	}
}

func TestStripeAmountRefusesNothing(t *testing.T) {
	for _, c := range []struct{ amount, currency string }{{"0", "USD"}, {"0.004", "USD"}, {"0.4", "JPY"}, {"-5", "USD"}, {"5", ""},
		// More decimals than a charge carries: another amount would be charged than the transaction records.
		{"10.005", "USD"}, {"10.006", "USD"}, {"1000.5", "JPY"}, {"5.126", "KWD"}, {"12.3456", "CLF"}, {"1e-9000", "USD"},
		// Above int64 in the smallest unit: these wrapped around to other digits.
		{"9223372036854775808", "JPY"}, {"92233720368547758.08", "USD"}, {"9223372036854775.81", "KWD"}, {"92233720368547759", "ISK"},
		{"184467440737095526.16", "USD"}, {"1e9000", "USD"}} {
		if got, err := StripeAmount(decimal.RequireFromString(c.amount), c.currency); err == nil {
			t.Errorf("StripeAmount(%s %q) = %d, want an error", c.amount, c.currency, got)
		}
		if got, err := wireAmount(decimal.RequireFromString(c.amount), c.currency); err == nil && c.currency != "KWD" && c.currency != "ISK" {
			t.Errorf("wireAmount(%s %q) = %s, want an error", c.amount, c.currency, got)
		}
	}
}

func TestChargeableAmount(t *testing.T) {
	for _, c := range []struct{ amount, currency, want string }{
		{"10.005", "USD", "10.01"}, {"1000.40", "JPY", "1000"}, {"1000.50", "JPY", "1001"}, {"5.1234", "KWD", "5.12"}, {"7.5", "ISK", "8"},
	} {
		if got := ChargeableAmount(decimal.RequireFromString(c.amount), c.currency); !got.Equal(decimal.RequireFromString(c.want)) {
			t.Errorf("ChargeableAmount(%s %s) = %s, want %s", c.amount, c.currency, got, c.want)
		}
	}
	if e := MinorUnitExponent("kwd"); e != 3 {
		t.Errorf("KWD exponent = %d, want 3", e)
	}
	if !CardVerificationAmount("JPY").Equal(decimal.NewFromInt(100)) || !CardVerificationAmount("EUR").Equal(decimal.NewFromInt(1)) {
		t.Errorf("card verification amount: JPY %s, EUR %s", CardVerificationAmount("JPY"), CardVerificationAmount("EUR"))
	}
}
