package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestPGAuthorizeDocumentedS3Tariff(t *testing.T) {
	db := templateUpdatesDB(t)
	ctx := t.Context()
	for name, doc := range map[string]pgdoc.M{
		"externalService": {"type": "CLOUD", "config": pgdoc.M{"provider": "rustfs", "platformInstallationId": "site", "s3Endpoint": "https://s3.example.invalid"}},
		"billingProfile":  {"status": "ACTIVE", "currency": "USD"},
	} {
		if err := db.C(name).Upsert(ctx, name, doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.C("pricePlanRule").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s3meter.Open(ctx, db, "externalService"); err != nil {
		t.Fatal(err)
	}
	guide, err := os.ReadFile("../../../docs/s3-verified-periods.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(guide), "```json\n")
	if len(blocks) < 4 {
		t.Fatal("expected the three documented tariff bodies")
	}
	body := func(n int, old, new string) string {
		text, _, _ := strings.Cut(blocks[n], "```")
		return strings.ReplaceAll(text, old, new)
	}
	h := &Handler{repo: NewRepo(db)}
	r := chi.NewRouter()
	const base = "/api/v1/admin"
	r.Route(base, func(r chi.Router) { h.routePricePlan(r); h.routeBillingProfile(r) })
	send := func(method, path, body string) []byte {
		t.Helper()
		w := tuDo(r, method, base+path, body, &httpx.RequestContext{SigV4KeyID: "test-operator"})
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var plan httpx.Response[struct{ ID string }]
	if err := json.Unmarshal(send(http.MethodPost, "/price-plan", body(1, "SITE", "externalService")), &plan); err != nil || plan.Data == nil || plan.Data.ID == "" {
		t.Fatalf("no plan id in create response: %v", err)
	}
	send(http.MethodPost, "/price-plan/rule", body(2, "PLAN", plan.Data.ID))
	send(http.MethodPut, "/billing-profile/billingProfile", body(3, "PLAN", plan.Data.ID))
	put := func(name string, doc pgdoc.M) {
		t.Helper()
		if err := db.C(name).Upsert(ctx, name, doc); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	nextMonth := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
	// What the posting would refuse is refused here, before the invoice waits for it.
	for _, base := range []string{"", "EUR"} {
		if base != "" {
			put("billingConfiguration", pgdoc.M{"baseCurrency": base})
		}
		if _, err := billingjob.AuthorizeS3Tariff(ctx, db, "externalService", nextMonth, "billingProfile", plan.Data.ID); err == nil || !strings.Contains(err.Error(), "base currency") {
			t.Fatalf("base currency %q: %v", base, err)
		}
	}
	put("billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	if digest, err := billingjob.AuthorizeS3Tariff(ctx, db, "externalService", nextMonth, "billingProfile", plan.Data.ID); err != nil || len(digest) != 64 {
		t.Fatalf("documented tariff failed authorization: %v", err)
	}
}
