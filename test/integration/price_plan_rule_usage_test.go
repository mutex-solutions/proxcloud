//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// TestPricePlanRuleUsageCountsWhatTheRuleCharged: the charge job bills 100 MB of traffic at 0.01 through the rule
// (an OPEN bill, item net 1); a second profile's OPEN bill holds 2 + 0.5 from the rule and 7 from another rule; a
// SENT bill holds 100 from the rule. The rule's usage is those two OPEN bills and 1 + 2 + 0.5 = 3.5.
func TestPricePlanRuleUsageCountsWhatTheRuleCharged(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	now := time.Now().UTC()
	y, mo, _ := now.Date()
	cycleStart := time.Date(y, mo, 1, 0, 0, 0, 0, time.UTC)
	cycleEnd := cycleStart.AddDate(0, 1, 0)

	cloudRepo, metricsRepo := cloud.NewRepo(db), metrics.NewRepo(db)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	profileID := mustInsertID(t, db, "billingProfile", pgdoc.M{
		"status": billing.StatusActive, "currency": "USD", "pricePlanConfig": pgdoc.M{"includePublicPricePlans": true},
	})
	orgID := mustInsertID(t, db, "organization", pgdoc.M{"name": "acme", "billingProfileId": profileID})
	projectID := mustInsertID(t, db, "project", pgdoc.M{
		"name": "p1", "status": project.StatusEnabled, "organizationId": orgID,
		"memberships": []any{}, "services": []any{pgdoc.M{"serviceId": "svc-x"}},
	})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-x", "type": externalservice.TypeCloud, "name": "dev", "config": pgdoc.M{}})
	seededAt := now.Truncate(time.Minute).Add(-time.Minute)
	srv, err := cloudRepo.Insert(ctx, &cloud.CloudResource{
		ExternalID: "vm-1", ServiceID: "svc-x", ProjectID: projectID, Type: cloud.TypeServer,
		Data:      map[string]any{"flavorName": "m5.large", "server": map[string]any{"name": "vm", "status": "ACTIVE", "flavor": map[string]any{"ram": int64(2048), "vcpus": int64(2), "disk": int64(20)}}},
		CreatedAt: &seededAt, UpdatedAt: &seededAt,
	})
	if err != nil {
		t.Fatalf("seed server: %v", err)
	}
	if _, err := metricsRepo.Save(ctx, &metrics.UsageMetrics{
		ResourceID: srv.ID, ResourceType: cloud.TypeServer,
		BillingCycle: &metrics.BillBillingCycle{StartDate: &cycleStart, EndDate: &cycleEnd},
		Details:      &metrics.UsageMetricsDetails{TotalTrafficMb: decimal.RequireFromString("100")},
	}); err != nil {
		t.Fatalf("seed usage metrics: %v", err)
	}
	mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "pp-public", Enabled: true, AccessMode: pricing.AccessPublic})
	mustInsert(t, db, "pricePlanRule", pricing.PricePlanRule{
		ID: "ppr-traffic", Name: "traffic", PricePlanID: "pp-public", TimeUnit: pricing.TimeUnitMinute, ResourceType: "instance_traffic",
		Prices: []pricing.PricePlanRulePrice{{AttributeName: "total_traffic_mb", Tiers: []pricing.PriceTier{{From: dptr("0"), Value: dptr("0.01")}}}},
	})
	mustInsert(t, db, "pricePlanRule", pricing.PricePlanRule{ID: "ppr-idle", Name: "idle", PricePlanID: "pp-public", TimeUnit: pricing.TimeUnitHour, ResourceType: "instance"})
	// Two free rules: one beside ppr-traffic on the traffic item (recorded there with 0), one alone on the server's
	// item (a pass that rates to 0 writes nothing). Neither charged anything: both answer zeros.
	mustInsert(t, db, "pricePlanRule", pricing.PricePlanRule{
		ID: "ppr-free-beside", Name: "free beside", PricePlanID: "pp-public", TimeUnit: pricing.TimeUnitMinute, ResourceType: "instance_traffic",
		Prices: []pricing.PricePlanRulePrice{{AttributeName: "total_traffic_mb", Tiers: []pricing.PriceTier{{From: dptr("0"), Value: dptr("0")}}}},
	})
	mustInsert(t, db, "pricePlanRule", pricing.PricePlanRule{
		ID: "ppr-free-alone", Name: "free alone", PricePlanID: "pp-public", TimeUnit: pricing.TimeUnitMinute, ResourceType: "instance",
		Prices: []pricing.PricePlanRulePrice{{AttributeName: "vcpus", Tiers: []pricing.PriceTier{{From: dptr("0"), Value: dptr("0")}}}},
	})

	pricingRepo := pricing.NewRepo(db)
	driver := billingjob.New(billingjob.Deps{
		Billing: billing.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("dev-key")),
		Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Pricing: pricingRepo, Engine: pricing.NewEngine(pricing.SystemClock()),
		Cloud: cloudRepo, Registry: map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(metricsRepo)},
		Now: func() time.Time { return now },
	})
	if err := driver.Charge(ctx, pricing.TimeUnitMinute, now); err != nil {
		t.Fatalf("charge driver: %v", err)
	}

	ruleUsageItem := func(rules ...pgdoc.M) pgdoc.M {
		return pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "0"), "appliedPricePlanRules": rules}
	}
	ruleUsageApplied := func(ruleID string, nets ...string) pgdoc.M {
		amounts := []any{}
		for _, n := range nets {
			amounts = append(amounts, pgdoc.M{"attributeName": "a", "netAmount": decimalOf(t, n)})
		}
		return pgdoc.M{"pricePlanRuleId": ruleID, "timeUnit": "hour", "appliedAmounts": amounts}
	}
	ruleUsageBill := func(status string, items ...pgdoc.M) {
		mustInsert(t, db, "bill", pgdoc.M{"billingProfileId": "bp-other", "status": status, "invoiceCurrency": "EUR", "items": items})
	}
	ruleUsageBill("OPEN", ruleUsageItem(ruleUsageApplied("ppr-other", "7")), ruleUsageItem(ruleUsageApplied("ppr-traffic", "2", "0.5")))
	ruleUsageBill("SENT", ruleUsageItem(ruleUsageApplied("ppr-traffic", "100")))
	ruleUsageBill("OPEN", ruleUsageItem(ruleUsageApplied("ppr-other", "9")))

	const iss, cid = "test-iss", "test-cid"
	h := newAdminRouter(db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Email: "op@example.com", Issuer: iss, Azp: cid}
	ruleUsageGet := func(id string) (int, map[string]any) {
		w := doAdmin(h, op, http.MethodGet, "/admin/price-plan/rule/"+id+"/usage", "")
		if w.Code != http.StatusOK {
			return w.Code, nil
		}
		return w.Code, dataOf(t, w)
	}

	if code, d := ruleUsageGet("ppr-traffic"); code != 200 || d["openBillsCount"] != float64(2) || d["totalAppliedAmount"] != float64(3.5) || d["ruleName"] != "traffic" {
		t.Errorf("usage of the charging rule: status %d, %v; want 200, openBillsCount 2, totalAppliedAmount 3.5", code, d)
	}
	for _, id := range []string{"ppr-idle", "ppr-free-beside", "ppr-free-alone"} {
		if code, d := ruleUsageGet(id); code != 200 || d["openBillsCount"] != float64(0) || d["totalAppliedAmount"] != float64(0) {
			t.Errorf("usage of %s, which never charged: status %d, %v; want 200 and zeros", id, code, d)
		}
	}
	if s := ruleUsageStored(t, db, "ppr-free-beside"); s != 1 {
		t.Errorf("ppr-free-beside is recorded on %d open bills, want 1 (the case this test pins)", s)
	}
	if code, _ := ruleUsageGet("ppr-missing"); code != http.StatusNotFound {
		t.Errorf("usage of a rule that does not exist: status %d, want 404", code)
	}
}

// ruleUsageStored counts the open bills with an item on which the rule is recorded, whatever the amount.
func ruleUsageStored(t *testing.T, db *pgdoc.DB, ruleID string) int64 {
	t.Helper()
	n, err := db.C("bill").Count(context.Background(), pgdoc.M{
		"status": "OPEN",
		"items":  pgdoc.M{"$elemMatch": pgdoc.M{"appliedPricePlanRules": []pgdoc.M{{"pricePlanRuleId": ruleID}}}},
	})
	if err != nil {
		t.Fatalf("count bills of %s: %v", ruleID, err)
	}
	return n
}

// TestPricePlanRuleUsageAnswersTheBaseCurrency: the amounts of both usage reads (a price-plan rule's, an adjustment
// rule's) are in the base currency, and each answer names it; with no billing configuration the currency is empty.
func TestPricePlanRuleUsageAnswersTheBaseCurrency(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "ppr-eur", "name": "eur"})
	mustInsert(t, db, "priceAdjustmentRule", pgdoc.M{"_id": "par-eur", "name": "eur"})
	mustInsert(t, db, "bill", pgdoc.M{"status": "OPEN", "invoiceCurrency": "USD", "items": []pgdoc.M{{"netAmount": decimalOf(t, "3.15"),
		"appliedPricePlanRules": []pgdoc.M{{"pricePlanRuleId": "ppr-eur", "appliedAmounts": []pgdoc.M{{"attributeName": "a", "netAmount": decimalOf(t, "3.15")}}}}}}})
	const iss, cid = "test-iss", "test-cid"
	h := newAdminRouter(db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Email: "op@example.com", Issuer: iss, Azp: cid}
	ruleUsageCurrencies := func() (string, any, any) {
		a := dataOf(t, doAdmin(h, op, http.MethodGet, "/admin/price-plan/rule/ppr-eur/usage", ""))
		b := dataOf(t, doAdmin(h, op, http.MethodGet, "/admin/price-adjustment-rules/par-eur/usage", ""))
		return fmt.Sprint(a["totalAppliedAmount"]), a["currency"], b["currency"]
	}
	if _, rule, adj := ruleUsageCurrencies(); rule != "" || adj != "" {
		t.Errorf("no billing configuration: currencies %v and %v, want empty", rule, adj)
	}
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "EUR"})
	if total, rule, adj := ruleUsageCurrencies(); total != "3.15" || rule != "EUR" || adj != "EUR" {
		t.Errorf("base EUR: total %s, currencies %v and %v; want 3.15, EUR and EUR", total, rule, adj)
	}
}
