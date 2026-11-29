package pricing_test

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/deploy/seed"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// The seed's function rule is the sandbox's CPU + RAM price decided on 2026-11-28 (docs/pricing-rate-card.md), per
// minute, under a name without PLACEHOLDER: seed-operator.py matches rules by name and adds the function type's rules
// to a seeded site's plan. This holds the rule to the two decimal strings, the shape the charge reads (resource type,
// the two priced attributes, the lowercase time unit the rule query matches exactly) and its name, and rates one
// minute of a function, as its billing provider hands it to the charge, with every rule of the seed.
func TestSeedFunctionRule(t *testing.T) {
	var file struct {
		Rules []json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(seed.PricePlan, &file); err != nil {
		t.Fatal(err)
	}
	var rules []pricing.PricePlanRule
	found := 0
	for _, raw := range file.Rules {
		var r pricing.PricePlanRule
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		rules = append(rules, r)
		if r.ResourceType != "function" {
			continue
		}
		found++
		var written struct {
			Prices []struct {
				AttributeName string `json:"attributeName"`
				Tiers         []struct {
					From, To *string
					Value    string `json:"value"`
				} `json:"tiers"`
			} `json:"prices"`
		}
		if err := json.Unmarshal(raw, &written); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, p := range written.Prices {
			if len(p.Tiers) != 1 || p.Tiers[0].From != nil || p.Tiers[0].To != nil {
				t.Fatalf("%s: want one flat tier, got %+v", p.AttributeName, p.Tiers)
			}
			got[p.AttributeName] = p.Tiers[0].Value
		}
		if want := map[string]string{"vcpus": "0.00142", "ram_gb": "0.00018"}; !maps.Equal(got, want) {
			t.Errorf("prices %v, want %v", got, want)
		}
		if r.Name != "function: CPU + RAM per minute" || strings.Contains(r.Name, "PLACEHOLDER") || r.TimeUnit != pricing.TimeUnitMinute ||
			r.ApplyMethod != pricing.ApplyAddToTotal || len(r.Filters) != 0 || len(r.Modifiers) != 0 {
			t.Errorf("rule %+v", r)
		}
	}
	if found != 1 {
		t.Fatalf("%d function rules in the seed, want 1: every matching rule adds up", found)
	}

	for _, c := range []struct {
		cpuMillis, memoryMi, instances float64
		want                           string
	}{{250, 256, 1, "0.0004"}, {1000, 1024, 1, "0.0016"}, {500, 512, 3, "0.0024"}, {2000, 4096, 2, "0.00712"}} {
		out, err := billingresource.NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{},
			&cloud.CloudResource{ID: "r1", ProjectID: "p1", Type: cloud.TypeFunction, Data: map[string]any{
				"status": "RUNNING", "runningSince": "2026-11-28T10:00:00Z", "readyAt": "2026-11-28T10:00:02Z",
				"cpuMillis": c.cpuMillis, "memoryMi": c.memoryMi, "instances": c.instances, "billedInstances": c.instances,
			}})
		if err != nil || len(out) != 1 {
			t.Fatalf("out=%v err=%v", out, err)
		}
		results, err := pricing.NewEngine(nil).ApplyPricePlanRules(rules, pricing.FromAPIResource(out[0]), pricing.TimeUnitMinute)
		if err != nil {
			t.Fatal(err)
		}
		if got := pricing.SumNetAmount(results); !got.Equal(decimal.RequireFromString(c.want)) {
			t.Errorf("%v x %vm / %v Mi: %s a minute, want %s", c.instances, c.cpuMillis, c.memoryMi, got, c.want)
		}
	}
}
