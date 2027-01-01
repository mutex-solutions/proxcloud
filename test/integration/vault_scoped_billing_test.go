//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func TestLegacyScopedVaultHourlyBilling(t *testing.T) {
	for base, def := range map[string]string{"USD": "JPY", "JPY": "USD"} {
		t.Run(base, func(t *testing.T) { testLegacyScopedVaultHour(t, base, def) })
	}
}

func testLegacyScopedVaultHour(t *testing.T, base, def string) {
	t.Helper()
	ctx := t.Context()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"_id": "first", "baseCurrency": base})
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"_id": "second", "baseCurrency": def, "defaultConfiguration": true})
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "payer", "status": billing.StatusActive, "currency": base,
		"pricePlanConfig": pgdoc.M{"pricePlanIds": []string{"legacy"}, "includePublicPricePlans": false}})
	mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "legacy", "enabled": true, "accessMode": pricing.AccessScoped})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "vault", "type": externalservice.TypeCloud, "status": externalservice.StatusPrivate,
		"config": pgdoc.M{"provider": "vault", "region": "region", "platformInstallationId": "site", externalservice.AttachPolicyKey: false}})

	payers, prices := billing.NewRepo(db), pricing.NewRepo(db)
	job := billingjob.New(billingjob.Deps{DB: db, Billing: payers, Pricing: prices, Engine: pricing.NewEngine(nil), Cloud: cloud.NewRepo(db),
		Projects: project.NewRepo(db), Orgs: org.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), nil), VaultMetering: true})
	if err := job.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	usage := cloud.NewVaultUsageRepo(db)
	profile, err := payers.FindByID(ctx, "payer")
	if err != nil || profile == nil {
		t.Fatalf("read profile: %v", err)
	}
	start := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return start.Add(time.Duration(minute) * time.Minute) }
	scope := cloud.VaultUsageScope{Project: "project", Service: "vault", Region: "region", Payer: "payer", Organization: "org",
		Installation: "site", Generation: "generation", Cluster: "cluster", Seal: "seal", Continuity: strings.Repeat("a", 64)}
	observe := func(minute int, tariff string) {
		t.Helper()
		now := at(minute)
		if ok, err := usage.Begin(ctx, scope.Project, scope.Service, now); err != nil || !ok {
			t.Fatalf("start observation: %v", err)
		}
		if err := usage.Finish(ctx, scope.Project, scope.Service, now, &cloud.VaultUsageObservation{
			Scope: scope, Observed: now, Revision: "inventory", Tariff: tariff, Secrets: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	observe(50, "") // no rule yet; this hour cannot be recovered later
	h := newAdminRouter(db, "test-iss", "test-cid", nil)
	w := doAdmin(h, billingConfigOperator, http.MethodPost, "/admin/price-plan/rule", `{
		"name":"Vault", "pricePlanId":"legacy", "resourceType":"vault", "timeUnit":"hour", "applyMethod":"ADD_TO_TOTAL",
		"prices":[{"attributeName":"secret_count","tiers":[{"value":"1"}]},{"attributeName":"key_count","tiers":[{"value":"0"}]}]
	}`)
	if w.Code != http.StatusOK {
		t.Fatalf("create rate: %d %s", w.Code, w.Body)
	}
	plans, rules, err := prices.ChargeRules(ctx, profile.PricePlanConfig.PricePlanIDs, false, "vault", pricing.TimeUnitHour)
	if err != nil {
		t.Fatal(err)
	}
	rule, tariff := profile.VaultPrice(plans, rules, at(65))
	if rule == nil || tariff == "" {
		t.Fatal("assigned legacy plan has no Vault tariff")
	}
	for _, minute := range []int{65, 110, 125, 170, 185} {
		observe(minute, tariff)
	}
	for _, minute := range []int{185, 186} {
		if err := job.Charge(ctx, pricing.TimeUnitMinute, at(minute)); err != nil {
			t.Fatal(err)
		}
	}
	var bill pricing.Bill
	if found, err := db.C("bill").FindOne(ctx, pgdoc.M{"billingProfileId": "payer"}, &bill); err != nil || !found ||
		bill.InvoiceCurrency != base || len(bill.Items) != 1 || bill.Items[0].Currency != base || !bill.Items[0].NetAmount.Equal(decimal.NewFromInt(1)) {
		t.Fatalf("want one Vault hour at 1 %s after retry, got %+v: %v", base, bill, err)
	}

	cfg := profile.PricePlanConfig.AssignPlans(nil, false, at(190))
	profile.PricePlanConfig = &cfg
	if chosen, digest := profile.VaultPrice(plans, rules, at(190)); chosen != nil || digest != "" {
		t.Fatal("unassigned plan still selects a tariff")
	}
	cfg = cfg.AssignPlans([]string{"legacy"}, false, at(191))
	_, reassigned := profile.VaultPrice(plans, rules, at(230))
	if reassigned == "" || reassigned == tariff {
		t.Fatal("reassignment did not start a new tariff")
	}
	observe(230, reassigned)
	observe(245, reassigned)
	rows, err := usage.Hours(ctx, "payer", "vault", start, at(245))
	if err != nil || len(rows) != 1 || !rows[0].From.Equal(at(120)) {
		t.Fatalf("want only first fully observed hour, got %+v: %v", rows, err)
	}

	plans[0].ActiveSince = at(246)
	if chosen, digest := profile.VaultPrice(plans, rules, at(246)); chosen == nil || digest == "" || digest == reassigned {
		t.Fatal("reactivation did not start a new tariff")
	}

	// The invoice must settle against a credit in the first configuration's currency.
	one := decimal.NewFromInt(1)
	mustInsert(t, db, "accountCredit", pgdoc.M{"billingProfileId": profile.ID, "currency": base, "invoiceCurrency": base,
		"amount": one, "initialAmount": one})
	if err := db.C("promotionalCredit").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := billing.NewBillSendService(payers, prices).SendBillForProfile(ctx, profile, start.AddDate(0, 1, 0)); err != nil || !ok {
		t.Fatalf("issue and settle invoice in %s: %v", base, err)
	}
	settled, err := payers.BillByID(ctx, bill.ID)
	if err != nil || settled == nil || settled.Status != pricing.BillStatusPaid || len(settled.AppliedAccountCredits) != 1 || settled.AppliedAccountCredits[0].Currency != base {
		t.Fatalf("want invoice paid with %s credit, got %+v: %v", base, settled, err)
	}
}
