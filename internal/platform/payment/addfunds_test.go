package payment

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
)

// TestNewAccountCreditRefusesNotAboveZero: a payment amount not above zero (zero, below zero or missing) never becomes
// a credit.
func TestNewAccountCreditRefusesNotAboveZero(t *testing.T) {
	for _, s := range []string{"", "0", "-0", "-100", "-0.0001"} {
		func() {
			// Past the check, the nil repo panics: report that as the check missing.
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("newAccountCredit(%q) went past the amount check: %v", s, r)
				}
			}()
			var amount *decimal.Decimal
			if s != "" {
				d := decimal.RequireFromString(s)
				amount = &d
			}
			ac, err := newAccountCredit(context.Background(), nil, "bp-1", "USD", amount)
			if ac != nil || err != ErrCreditAmount {
				t.Errorf("newAccountCredit(%q) = %v, %v; want no credit and ErrCreditAmount", s, ac, err)
			}
		}()
	}
}
