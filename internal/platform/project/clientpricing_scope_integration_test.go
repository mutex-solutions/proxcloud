//go:build integration

package project

import (
	"context"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// The price preview derives an instance's rated values from the cached server its resourceId names. That server must
// be the project's own: with any id accepted, a member of one project read the flavor of another tenant's server
// off the price.
func TestPricePreviewReadsOnlyTheProjectsOwnServer(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("price"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	h := &Handler{cloud: cloud.NewRepo(db)}
	server := func(projectID string, vcpus int) string {
		id, err := db.C("cloudResource").InsertOne(ctx, pgdoc.M{"projectId": projectID, "serviceId": "svc", "type": cloud.TypeServer, "externalId": projectID + "-vm",
			"data": pgdoc.M{"flavorName": "f", "server": pgdoc.M{"flavor": pgdoc.M{"name": "f", "vcpus": vcpus, "ram": 2048, "disk": 20}}}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mine, theirs := server("p-mine", 2), server("p-theirs", 64)

	if vals, _, err := h.resourceValues(ctx, "p-mine", "svc", "r1", pricingResourceReq{ResourceID: mine, ResourceType: "instance"}); err != nil || vals == nil || vals["instance_type"] != "f" {
		t.Fatalf("the project's own server is not rated from its flavor: %v (%v)", vals, err)
	}
	if vals, _, err := h.resourceValues(ctx, "p-mine", "svc", "r1", pricingResourceReq{ResourceID: theirs, ResourceType: "instance"}); err != nil || vals != nil {
		t.Fatalf("another project's server was read for the preview: %v (%v)", vals, err)
	}
	if vals, _, err := h.resourceValues(ctx, "p-mine", "svc", "r1", pricingResourceReq{ResourceID: "no-such-id", ResourceType: "instance"}); err != nil || vals != nil {
		t.Fatalf("an unknown id: %v (%v)", vals, err)
	}
	// Values the caller sends are rated as sent, whatever id comes with them.
	sent := map[string]any{"vcpus": 1}
	if vals, _, err := h.resourceValues(ctx, "p-mine", "svc", "r1", pricingResourceReq{ResourceID: theirs, ResourceType: "instance", Values: sent}); err != nil || len(vals) != 1 || vals["vcpus"] != 1 {
		t.Fatalf("sent values: %v (%v)", vals, err)
	}

	// A sandbox without a GPU costs in the preview what its charge costs, also under a rule for sandboxes without a GPU.
	h.billing, h.pricing, h.engine = billing.NewRepo(db), pricing.NewRepo(db), pricing.NewEngine(nil)
	for table, doc := range map[string]pgdoc.M{
		"billingConfiguration": {"baseCurrency": "EUR"},
		"pricePlan":            {"enabled": true, "accessMode": "PUBLIC"},
		"pricePlanRule": {"pricePlanId": "x", "resourceType": "sandbox", "timeUnit": "minute", "applyMethod": "ADD_TO_TOTAL",
			"filters": []any{pgdoc.M{"attributeName": "gpu_count", "operator": "eq", "value": 0}, pgdoc.M{"attributeName": "gpu_model", "operator": "eq", "value": ""}},
			"prices":  []any{pgdoc.M{"attributeName": "vcpus", "tiers": []any{pgdoc.M{"value": "0.01"}}}}},
	} {
		if err := db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db.C(table).Upsert(ctx, "x", doc); err != nil {
			t.Fatal(err)
		}
	}
	metered, err := billingresource.NewSandboxProvider().GetBillingInformation(ctx, billingapi.BillingContext{}, &cloud.CloudResource{Type: cloud.TypeSandbox,
		Data: map[string]any{"status": "RUNNING", "runningSince": time.Now().UTC().Format(time.RFC3339), "cpu": 2, "memoryGiB": 4, "gpuModel": "", "gpuCount": 0}})
	if err != nil || len(metered) != 1 {
		t.Fatal("no charge of the sandbox", err)
	}
	profile := &billing.BillingProfile{ID: "payer", Currency: "EUR", PricePlanConfig: &billing.PricePlanConfiguration{IncludePublicPricePlans: true}}
	price := func(values map[string]any) string {
		t.Helper()
		dto, err := h.priceResource(ctx, "p-mine", "svc", "r1", profile, pricingResourceReq{ResourceType: "sandbox", Values: values})
		if err != nil || !dto.rated {
			t.Fatalf("no price for %v: %v", values, err)
		}
		return dto.BillingCycles[0].Value.String()
	}
	charge := price(metered[0].Values)
	if preview := price(map[string]any{"vcpus": 2, "ram_gb": 4}); preview != charge {
		t.Fatalf("preview %s, charge %s", preview, charge)
	}
}
