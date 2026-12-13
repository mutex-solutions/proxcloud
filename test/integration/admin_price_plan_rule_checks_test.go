//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func pricePlanRuleChecksCall(t *testing.T, db *pgdoc.DB, method, path, body string) (int, string) {
	t.Helper()
	const cid = "test-cid"
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "test-iss", cid)
	router := chi.NewRouter()
	h.Routes(router)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: "test-iss", Azp: cid}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func pricePlanRuleChecksData(t *testing.T, body string) map[string]any {
	t.Helper()
	var out struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Data == nil {
		t.Fatalf("answer %s: %v", body, err)
	}
	return out.Data
}

// A rule created under a price plan that does not exist is refused with the plan's 404 and stores nothing.
func TestPricePlanRuleChecksCreateUnderMissingPlanAnswers404(t *testing.T) {
	db := freshPG(t)
	code, body := pricePlanRuleChecksCall(t, db, http.MethodPost, "/admin/price-plan/rule",
		`{"name":"Orphan","timeUnit":"hour","resourceType":"instance","pricePlanId":"no-such-plan"}`)
	if code != http.StatusNotFound || body != `{"errors":{"code":404,"message":"Could not find price plan with id no-such-plan"}}`+"\n" {
		t.Errorf("create under a missing plan: %d %s, want 404 Could not find price plan with id no-such-plan", code, body)
	}
	if n, _ := db.C("pricePlanRule").Count(t.Context(), nil); n != 0 {
		t.Errorf("rules stored: %d, want 0", n)
	}
}

// The charge matches a rule's type ignoring letter case, so "Instance" is accepted by the create and by an update of a
// rule stored that way, and both store the catalog's spelling "instance".
func TestPricePlanRuleChecksStoreTheCatalogSpelling(t *testing.T) {
	db := freshPG(t)
	code, body := pricePlanRuleChecksCall(t, db, http.MethodPost, "/admin/price-plan", `{"name":"Plan","enabled":true}`)
	if code != http.StatusOK {
		t.Fatalf("plan create: %d %s", code, body)
	}
	plan, _ := pricePlanRuleChecksData(t, body)["id"].(string)

	code, body = pricePlanRuleChecksCall(t, db, http.MethodPost, "/admin/price-plan/rule",
		`{"name":"New","timeUnit":"hour","resourceType":"Instance","pricePlanId":"`+plan+`"}`)
	if code != http.StatusOK {
		t.Fatalf("create with Instance: %d %s", code, body)
	}
	created, _ := pricePlanRuleChecksData(t, body)["id"].(string)

	if _, err := db.C("pricePlanRule").InsertOne(t.Context(), pgdoc.M{"_id": "rule-old", "name": "Old", "timeUnit": "hour",
		"resourceType": "Instance", "pricePlanId": plan}); err != nil {
		t.Fatal(err)
	}
	code, body = pricePlanRuleChecksCall(t, db, http.MethodPut, "/admin/price-plan/rule/rule-old",
		`{"name":"Old renamed","timeUnit":"hour","resourceType":"Instance"}`)
	if code != http.StatusOK {
		t.Fatalf("update of a rule stored as Instance: %d %s", code, body)
	}

	for _, id := range []string{created, "rule-old"} {
		code, body = pricePlanRuleChecksCall(t, db, http.MethodGet, "/admin/price-plan/rule/"+id, "")
		if code != http.StatusOK {
			t.Fatalf("read %s: %d %s", id, code, body)
		}
		if got := pricePlanRuleChecksData(t, body)["resourceType"]; got != "instance" {
			t.Errorf("rule %s stored resourceType %v, want instance", id, got)
		}
	}
}
