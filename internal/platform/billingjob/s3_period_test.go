package billingjob

import (
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"testing"
	"time"
)

func TestS3ExplicitPlan(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, kind := range []string{"ok", "unassigned", "unknown-start", "assigned-late", "enabled-late", "disabled", "public", "all-services", "other-service", "missing-rule", "overlap"} {
		t.Run(kind, func(t *testing.T) {
			cfg := &billing.PricePlanConfiguration{PricePlanIDs: []string{"p"}, AssignedSince: map[string]time.Time{"p": start}}
			p := pricing.PricePlan{ID: "p", Enabled: true, AccessMode: pricing.AccessScoped, ActiveSince: start, ServiceProviders: []pricing.PricePlanServiceProvider{{ServiceID: "site"}}}
			rules := []pricing.PricePlanRule{{PricePlanID: "p", ResourceType: pricing.S3PeriodType}}
			switch kind {
			case "unassigned":
				cfg = nil
			case "unknown-start":
				cfg.AssignedSince = nil
			case "assigned-late":
				cfg.AssignedSince["p"] = start.Add(time.Second)
			case "enabled-late":
				p.ActiveSince = start.Add(time.Second)
			case "disabled":
				p.Enabled = false
			case "public":
				p.AccessMode = pricing.AccessPublic
			case "all-services":
				p.ServiceProviders = nil
			case "other-service":
				p.ServiceProviders[0].ServiceID = "other"
			case "missing-rule":
				rules = nil
			case "overlap":
				rules = append(rules, rules[0])
			}
			_, err := s3Rule(cfg, []pricing.PricePlan{p}, rules, "site", "p", start)
			if (err == nil) != (kind == "ok") {
				t.Fatal(err)
			}
		})
	}
}
