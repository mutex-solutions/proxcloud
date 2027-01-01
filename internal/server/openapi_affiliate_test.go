package server

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestOpenAPIAffiliateAndCallbacks(t *testing.T) {
	type object = map[string]any
	var doc object
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	get := func(path string, statuses ...string) (object, object) {
		t.Helper()
		op := doc["paths"].(object)["/api/v1/"+path].(object)["get"].(object)
		if _, ok := op["security"]; ok {
			t.Errorf("%s: success must require the inherited bearer", path)
		}
		responses := op["responses"].(object)
		if got := slices.Sorted(maps.Keys(responses)); !slices.Equal(got, statuses) {
			t.Fatalf("%s: statuses %v, want %v", path, got, statuses)
		}
		ok := responses["200"].(object)
		if ok["headers"].(object)["X-Proxcloud-Api-Level"].(object)["$ref"] != "#/components/headers/ApiLevel" {
			t.Errorf("%s: missing API level", path)
		}
		return op, ok["content"].(object)["application/json"].(object)["schema"].(object)
	}
	op, check := get("affiliate/check", "200", "401", "404", "429", "default")
	params := op["parameters"].([]any)
	if len(params) != 1 || params[0].(object)["name"] != "cfy" || params[0].(object)["in"] != "query" || params[0].(object)["required"] != true {
		t.Errorf("check params %v", params)
	}
	if check["type"] != "object" || len(check["properties"].(object)) != 1 || check["properties"].(object)["amount"].(object)["const"] != float64(10) || !slices.Equal(check["required"].([]any), []any{"amount"}) {
		t.Errorf("check schema %v", check)
	}
	missing := op["responses"].(object)["404"].(object)
	if missing["content"] != nil || missing["$ref"] != nil {
		t.Errorf("expected bare 404: %v", missing)
	}
	_, config := get("affiliate/project/{id}/config", "200", "400", "401", "404", "default")
	props := config["properties"].(object)
	if config["type"] != "object" || len(props) != 2 || props["cfyAff"].(object)["type"] != "string" || props["percent"].(object)["const"] != "20" || !slices.Equal(config["required"].([]any), []any{"cfyAff", "percent"}) {
		t.Errorf("config schema %v", config)
	}
	_, log := get("affiliate/project/{id}/log", "200", "400", "401", "404", "default")
	item := log["items"].(object)
	now := time.Now()
	entry := affiliate.Entry{ID: "a", BillingProfileID: "p", Amount: 10, OriginAmount: "50", CreatedAt: &now, UpdatedAt: &now}
	if log["type"] != "array" || item["type"] != "object" || item["required"] != nil || len(sortedJSONKeys(t, affiliate.Entry{})) != 0 || !slices.Equal(slices.Sorted(maps.Keys(item["properties"].(object))), sortedJSONKeys(t, entry)) {
		t.Errorf("log schema %v", log)
	}
	for _, kind := range []string{"card", "funds"} {
		op, body := get("callbacks/payment/{gateway}/"+kind+"/confirm/{transactionId}", "200", "400", "401", "403", "404", "default")
		if body["properties"].(object)["data"].(object)["$ref"] != "#/components/schemas/PaymentConfirmation" || len(op["parameters"].([]any)) != 2 {
			t.Errorf("%s confirm: %v", kind, op)
		}
	}
	sso := doc["paths"].(object)["/api/v1/callbacks/auth/websso"].(object)["post"].(object)
	responses := sso["responses"].(object)
	if len(sso["security"].([]any)) != 0 || len(responses) != 2 || responses["default"] == nil || responses["501"].(object)["$ref"] != "#/components/responses/Error" {
		t.Errorf("websso: %v", sso)
	}

	// Neither rejection needs a datastore or a configured provider.
	r := chi.NewRouter()
	affiliate.NewHandler(nil, nil, nil, nil, nil).Routes(r)
	new(org.BillingHandler).Routes(r)
	for _, path := range []string{"/affiliate/check", "/affiliate/check?cfy="} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "ann"})))
		if w.Code != 404 || w.Body.Len() != 0 {
			t.Errorf("%s: status %d, %d response bytes", path, w.Code, w.Body.Len())
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/callbacks/auth/websso", nil))
	var reply object
	if w.Code != 501 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply["errors"].(object)["code"] != float64(501) {
		t.Errorf("websso response: status %d, body %v", w.Code, reply)
	}
}
