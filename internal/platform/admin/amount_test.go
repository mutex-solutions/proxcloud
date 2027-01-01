package admin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
)

// Every amount of an operator's request is checked for its size before anything is computed with it.
func TestRequestAmountSize(t *testing.T) {
	decode := func(body string, req any) {
		t.Helper()
		if err := json.Unmarshal([]byte(body), req); err != nil {
			t.Fatal(err)
		}
	}
	rule := func(body string) error {
		var req pricePlanRuleReq
		decode(body, &req)
		if err := validatePricePlanRule(&req); err != nil {
			return err
		}
		return nil
	}
	adjustment := func(body string) error {
		var req priceAdjustmentRuleReq
		decode(body, &req)
		if err := req.validate(); err != nil {
			return err
		}
		return nil
	}
	plan := func(body string) error {
		var req savingsPlanReq
		decode(body, &req)
		return req.checkAmounts()
	}
	const head = `{"name":"r","timeUnit":"hour","resourceType":"INSTANCE","prices":`
	for _, c := range []struct {
		check func(string) error
		body  string // % is the amount
	}{
		{rule, head + `[{"tiers":[{"value":%}]}]}`},
		{rule, head + `[{"tiers":[{"from":%}]}]}`},
		{rule, head + `[{"tiers":[{"to":%}]}]}`},
		{rule, head + `[],"modifiers":[{"value":%}]}`},
		{rule, `{"name":"r","timeUnit":"hour","resourceType":"INSTANCE","modifiers":[{"value":%}]}`},
		{adjustment, `{"name":"a","pricePlanId":"p","tiers":[{"startAmount":%}]}`},
		{adjustment, `{"name":"a","pricePlanId":"p","tiers":[{"modifier":{"value":%}}]}`},
		{plan, `{"savingSchedule":[{"maxAmount":%}]}`},
		{plan, `{"savingSchedule":[{"noUpfrontTiers":[{"startAmount":%}]}]}`},
		{plan, `{"savingSchedule":[{"upfrontTiers":[{"discount":%}]}]}`},
	} {
		if err := c.check(strings.ReplaceAll(c.body, "%", "5")); err != nil {
			t.Errorf("%s with 5: %v", c.body, err)
		}
		if err := c.check(strings.ReplaceAll(c.body, "%", "1e300")); err == nil || err.Error() != billing.ErrAmountSize.Error() {
			t.Errorf("%s with 1e300: %v, want %v", c.body, err, billing.ErrAmountSize)
		}
	}
	for name, f := range map[string]func(string) bool{
		"transaction edit": func(s string) bool { _, ok := toDecimalVal(json.Number(s)); return ok },
		"account credit":   func(s string) bool { _, err := decimalFromNumber(json.Number(s)); return err == nil },
		"promotional credit": func(s string) bool {
			_, _, err := createPromotionalCreditReq{Amount: json.Number(s)}.amountDecimal()
			return err == nil
		},
		"promotion code": func(s string) bool {
			n := json.Number(s)
			_, _, err := promotionCodeReq{Amount: &n}.amountDecimal()
			return err == nil
		},
	} {
		if !f("5") || f("1e9000") {
			t.Errorf("%s: 5 accepted %v, 1e9000 accepted %v", name, f("5"), f("1e9000"))
		}
	}
}
