//go:build integration

package integration

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The price preview says "no price" only when it read that there is none. A document it cannot read, or a rule that
// cannot rate the resource, is an error: the customer decides on the answer, and high availability has no way back.
func TestPricePreviewTellsNoPriceFromAFailedRead(t *testing.T) {
	r := newQuotaRig(t, pgdoc.M{"servers": 5})
	ctx := context.Background()
	const single, list = "/pricing/p1/service/k8s", "/pricing/p1/service/k8s/types"
	const cluster = `{"resourceId":"a","resourceType":"kubernetes_cluster","values":{"cp_replicas":3}}`
	set := func(coll, id string, fields pgdoc.M, unset ...string) {
		t.Helper()
		if _, err := r.db.C(coll).SetByID(ctx, id, fields, unset); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(name string, code int, one, many string) {
		t.Helper()
		if got, body := r.call(http.MethodPost, single, cluster); got != code || !strings.Contains(body, one) {
			t.Errorf("%s: %d %s, want %d with %s", name, got, body, code, one)
		}
		if got, body := r.call(http.MethodPost, list, `{"billingResources":[`+cluster+`]}`); got != code || !strings.Contains(body, many) {
			t.Errorf("%s, list: %d %s, want %d with %s", name, got, body, code, many)
		}
	}
	none := func(name string) { t.Helper(); expect(name, http.StatusOK, `"billingCycles":[]`, `"data":[]`) }
	priced := func(name string) {
		t.Helper()
		expect(name, http.StatusOK, `"value":21.6`, `"value":21.6`) // 3 replicas, 0.01 an hour, 720 hours
	}

	none("billing is not set up")
	mustInsert(t, r.db, "billingConfiguration", pgdoc.M{"_id": "bc", "baseCurrency": "USD"})
	none("the profile does not exist")
	mustInsert(t, r.db, "billingProfile", pgdoc.M{"_id": "bp1", "currency": "USD"})
	expect("no plan", http.StatusOK, `"billingCycles":[]`, `"billingCycles":[]`)
	mustInsert(t, r.db, "pricePlan", pgdoc.M{"_id": "pp", "accessMode": "PUBLIC", "enabled": true})
	mustInsert(t, r.db, "pricePlanRule", pgdoc.M{"_id": "rule", "pricePlanId": "pp", "timeUnit": "hour", "resourceType": "kubernetes_cluster",
		"prices": []pgdoc.M{{"attributeName": "cp_replicas", "tiers": []pgdoc.M{{"value": "0.01"}}}}})
	priced("priced")

	for _, tc := range []struct {
		coll, id, field string
		code            int
		broken, whole   any
	}{
		{"billingConfiguration", "bc", "baseCurrency", 500, 5, "USD"},
		{"billingConfiguration", "bc", "settings", 500, "x", nil},
		{"organization", "o1", "name", 500, 5, "o"},
		{"billingProfile", "bp1", "pricePlanConfig", 500, "x", nil},
		{"pricePlan", "pp", "name", 500, 5, nil},
		{"pricePlanRule", "rule", "name", 500, 5, nil},
		{"pricePlanRule", "rule", "prices", 422, []pgdoc.M{{"attributeName": "no_such", "tiers": []pgdoc.M{{"value": "1"}}}},
			[]pgdoc.M{{"attributeName": "cp_replicas", "tiers": []pgdoc.M{{"value": "0.01"}}}}},
	} {
		set(tc.coll, tc.id, pgdoc.M{tc.field: tc.broken})
		expect(tc.coll+"."+tc.field, tc.code, `"errors"`, `"errors"`)
		if tc.whole == nil {
			set(tc.coll, tc.id, nil, tc.field)
		} else {
			set(tc.coll, tc.id, pgdoc.M{tc.field: tc.whole})
		}
		priced("after " + tc.coll + "." + tc.field)
	}
	// A plan the profile names is read by its id, not in the list of the public ones.
	set("billingProfile", "bp1", pgdoc.M{"pricePlanConfig": pgdoc.M{"pricePlanIds": []string{"own"}}})
	mustInsert(t, r.db, "pricePlan", pgdoc.M{"_id": "own", "accessMode": "SCOPED", "enabled": true, "name": 5})
	expect("the profile's own plan", 500, `"errors"`, `"errors"`)
}
