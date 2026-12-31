package pricing_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/deploy/seed"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// The seed prices a finished runner job with the sandbox's two rates in one rule that overwrites, which is the only shape
// the charge accepts, and an idle target of n machines like n servers of that size.
func TestSeedRunnerRules(t *testing.T) {
	var file struct {
		Rules []pricing.PricePlanRule `json:"rules"`
	}
	if err := json.Unmarshal(seed.PricePlan, &file); err != nil {
		t.Fatal(err)
	}
	var jobs []pricing.PricePlanRule
	sandbox := map[string]decimal.Decimal{}
	for _, r := range file.Rules {
		switch r.Name {
		case "GitHub runner jobs: CPU + RAM per minute":
			jobs = append(jobs, r)
		case "PLACEHOLDER sandbox: CPU + RAM per minute":
			for _, p := range r.Prices {
				sandbox[p.AttributeName] = *p.Tiers[0].Value
			}
		}
	}
	if len(jobs) != 1 || jobs[0].ResourceType != "runner" || jobs[0].TimeUnit != pricing.TimeUnitMinute || jobs[0].ApplyMethod != pricing.ApplyOverwriteTotal ||
		len(jobs[0].Prices) != 2 || jobs[0].Prices[0].AttributeName != "vcpu_minutes" || jobs[0].Prices[1].AttributeName != "gib_minutes" ||
		!jobs[0].Prices[0].Tiers[0].Value.Equal(sandbox["vcpus"]) || !jobs[0].Prices[1].Tiers[0].Value.Equal(sandbox["ram_gb"]) {
		t.Fatalf("job rules %+v, sandbox rates %v", jobs, sandbox)
	}

	hour := func(typ string, data map[string]any, p billingresource.Provider) decimal.Decimal {
		t.Helper()
		out, err := p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, &cloud.CloudResource{ID: "r", ProjectID: "p", Type: typ, Data: data})
		if err != nil || len(out) != 1 {
			t.Fatalf("out=%v err=%v", out, err)
		}
		results, err := pricing.NewEngine(nil).ApplyPricePlanRules(file.Rules, pricing.FromAPIResource(out[0]), pricing.TimeUnitHour)
		if err != nil {
			t.Fatal(err)
		}
		return pricing.SumNetAmount(results)
	}
	// 1500 MiB is 1.46 GiB as a server is billed: rounded for each machine, not for the sum.
	server := decimal.RequireFromString("2").Mul(decimal.RequireFromString("0.008")).Add(decimal.RequireFromString("1.46").Mul(decimal.RequireFromString("0.004")))
	got := hour(cloud.TypeRunnerStandby, map[string]any{"name": "linux", "minIdle": 3, "vcpus": 2, "ramMb": 1500, "diskGb": 40}, billingresource.RunnerStandbyProvider{})
	if want := server.Mul(decimal.NewFromInt(3)); !got.Equal(want) {
		t.Errorf("standby %s an hour, want 3 servers = %s", got, want)
	}
}
