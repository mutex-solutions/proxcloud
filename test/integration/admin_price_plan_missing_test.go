//go:build integration

package integration

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// TestPricePlanMissingReadsAnswer404: the rules, the resource types and the price adjustments of a price plan that
// does not exist answer the same 404 as the plan itself, and an adjustment created under it is refused and stores
// nothing; of a plan that exists, they answer as before; the permission check comes first.
func TestPricePlanMissingReadsAnswer404(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "plan-1", "name": "Plan one", "enabled": true, "accessMode": "PUBLIC"})
	mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "rule-1", "name": "Rule one", "pricePlanId": "plan-1", "timeUnit": "hour",
		"resourceType": "instance", "applyMethod": "ADD_TO_TOTAL"})
	router := newAdminRouter(db, "test-iss", "test-cid", nil)
	admin := &httpx.RequestContext{Sub: "admin-sub", Issuer: "test-iss", Azp: "test-cid"}
	call := func(rc *httpx.RequestContext, method, path, body string) (int, string) {
		w := doAdmin(router, rc, method, path, body)
		return w.Code, w.Body.String()
	}

	for _, id := range []string{"no-such-plan", "not%20a%20plan"} {
		planCode, planBody := call(admin, http.MethodGet, "/admin/price-plan/"+id, "")
		if planCode != http.StatusNotFound || !strings.Contains(planBody, "Could not find price plan with id") {
			t.Fatalf("the plan %s: %d %s, want the 404 of a missing plan", id, planCode, planBody)
		}
		for _, path := range []string{"/admin/price-plan/" + id + "/rule", "/admin/price-plan/" + id + "/resource-types",
			"/admin/price-adjustment-rules/price-plan/" + id} {
			if code, body := call(admin, http.MethodGet, path, ""); code != planCode || body != planBody {
				t.Errorf("%s: %d %s, want %d %s", path, code, body, planCode, planBody)
			}
		}
	}
	_, missingBody := call(admin, http.MethodGet, "/admin/price-plan/no-such-plan", "")
	if code, body := call(admin, http.MethodPost, "/admin/price-adjustment-rules", `{"name":"Orphan","enabled":true,"pricePlanId":"no-such-plan"}`); code != http.StatusNotFound || body != missingBody {
		t.Errorf("adjustment create under a missing plan: %d %s, want 404 %s", code, body, missingBody)
	}
	if n, err := db.C("priceAdjustmentRule").Count(context.Background(), nil); err != nil || n != 0 {
		t.Errorf("adjustments stored after a refused create: %d (%v), want 0", n, err)
	}

	if code, body := call(admin, http.MethodGet, "/admin/price-plan/plan-1/rule", ""); code != http.StatusOK ||
		!strings.Contains(body, `"id":"rule-1"`) || !strings.Contains(body, `"name":"Rule one"`) {
		t.Errorf("the rules of an existing plan: %d %s", code, body)
	}
	_, catalog := call(admin, http.MethodGet, "/admin/price-plan/resource-types", "")
	if code, body := call(admin, http.MethodGet, "/admin/price-plan/plan-1/resource-types", ""); code != http.StatusOK || body != catalog {
		t.Errorf("the resource types of an existing plan: %d %s, want 200 %s", code, body, catalog)
	}
	if code, body := call(admin, http.MethodPost, "/admin/price-adjustment-rules", `{"name":"Loyalty","enabled":true,"pricePlanId":"plan-1"}`); code != http.StatusOK ||
		!strings.Contains(body, `"pricePlanId":"plan-1"`) {
		t.Errorf("adjustment create under an existing plan: %d %s", code, body)
	}
	if code, body := call(admin, http.MethodGet, "/admin/price-adjustment-rules/price-plan/plan-1", ""); code != http.StatusOK ||
		!strings.Contains(body, `"name":"Loyalty"`) {
		t.Errorf("the adjustments of an existing plan: %d %s", code, body)
	}

	other := &httpx.RequestContext{Sub: "admin-sub", Issuer: "other-iss", Azp: "test-cid"}
	for _, path := range []string{"/admin/price-plan/no-such-plan/rule", "/admin/price-plan/no-such-plan/resource-types",
		"/admin/price-adjustment-rules/price-plan/no-such-plan"} {
		if code, body := call(other, http.MethodGet, path, ""); code != http.StatusForbidden || !strings.Contains(body, "admin:price_plan:read") {
			t.Errorf("%s without the permission: %d %s, want 403", path, code, body)
		}
	}
	if code, body := call(other, http.MethodPost, "/admin/price-adjustment-rules", `{"name":"Orphan","pricePlanId":"no-such-plan"}`); code != http.StatusForbidden ||
		!strings.Contains(body, "admin:price_plan:manage") {
		t.Errorf("adjustment create without the permission: %d %s, want 403", code, body)
	}
}
