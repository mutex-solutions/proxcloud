//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestPricePlanAssignments(t *testing.T) {
	const plan = "/admin/price-plan/contract"
	const profile = "/admin/billing-profile/customer"
	const assign = `{"pricePlanConfig":{"pricePlanIds":["contract"],"includePublicPricePlans":false}}`
	for _, tc := range []struct {
		name, method, body, confirmed string
	}{
		{"disable", http.MethodPut, `{"enabled":false}`, `{"enabled":false,"confirm":true}`},
		{"publish", http.MethodPut, `{"enabled":true,"accessMode":"PUBLIC"}`, `{"enabled":true,"accessMode":"PUBLIC","confirm":true}`},
		{"delete", http.MethodDelete, "", `{"confirm":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := freshPG(t)
			mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "contract", "enabled": true, "accessMode": "SCOPED"})
			mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "rate", "pricePlanId": "contract"})
			mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "customer"})
			router := newAdminRouter(db, "iss", "cid", nil)
			call := func(method, path, body string, want int) string {
				t.Helper()
				w := doAdmin(router, &httpx.RequestContext{Sub: "op", Issuer: "iss", Azp: "cid"}, method, path, body)
				if w.Code != want {
					t.Errorf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
				}
				return w.Body.String()
			}

			// The assignment has started but cannot yet write. The plan change must wait and count it.
			whileLocked(t, db, "billingProfile", "customer",
				func() { call(http.MethodPut, profile, assign, 200) },
				func() { call(tc.method, plan, tc.body, 409) })
			// Count profiles, not occurrences, and allow edits that leave the plan in service.
			mustInsert(t, db, "billingProfile", pgdoc.M{"pricePlanConfig": pgdoc.M{"pricePlanIds": []string{"contract", "contract"}, "includePublicPricePlans": true}})
			mustInsert(t, db, "billingProfile", pgdoc.M{"pricePlanConfig": pgdoc.M{"pricePlanIds": []string{"other"}}})
			call(http.MethodPut, plan, `{"name":"Updated","enabled":true}`, 200)
			msg := call(tc.method, plan, tc.body, 409)
			if !strings.Contains(msg, "2 billing profiles") || !strings.Contains(msg, "confirm") || !strings.Contains(msg, `"reason":"plan_assigned"`) {
				t.Errorf("missing assignment count or confirmation: %s", msg)
			}
			if got := call(http.MethodGet, plan, "", 200); !strings.Contains(got, `"enabled":true`) || !strings.Contains(got, `"accessMode":"SCOPED"`) {
				t.Errorf("refused change affected the plan: %s", got)
			}
			call(http.MethodGet, "/admin/price-plan/rule/rate", "", 200)
			call(tc.method, plan, tc.confirmed, 200)
			if tc.method == http.MethodDelete {
				call(http.MethodGet, plan, "", 404)
				call(http.MethodGet, "/admin/price-plan/rule/rate", "", 404)
			} else {
				call(tc.method, plan, tc.body, 200) // not another transition
			}
			// Stored IDs can still be kept or removed, even after a confirmed change.
			call(http.MethodPut, profile, `{"pricePlanConfig":{"pricePlanIds":["contract"],"includePublicPricePlans":true}}`, 200)
			call(http.MethodPut, profile, `{"pricePlanConfig":{"pricePlanIds":[],"includePublicPricePlans":false}}`, 200)
			call(http.MethodPut, profile, assign, 409)
			if tc.name == "publish" {
				// The other profile still holds a public plan, as older consoles allowed.
				call(http.MethodPut, plan, `{"enabled":false}`, 409)
				call(http.MethodDelete, plan, "", 409)
				call(http.MethodDelete, plan, `{"confirm":true}`, 200)
			}

			// Reverse order: a change to an unassigned plan wins, and a stale picker cannot add it.
			mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "free", "enabled": true, "accessMode": "SCOPED"})
			whileLocked(t, db, "pricePlan", "free",
				func() { call(tc.method, "/admin/price-plan/free", tc.body, 200) },
				func() { call(http.MethodPut, profile, strings.ReplaceAll(assign, "contract", "free"), 409) })
		})
	}
}
