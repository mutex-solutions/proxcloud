//go:build integration

package admin

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A list or a figure whose read failed is an error for the operator: never an empty list, a 0, "not configured", "every
// flavor is priced" or "this provider does not exist".
func TestUnreadListIsAnError(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("admin"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	must(err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pg) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	must(err)
	db, err := pgdoc.Connect(ctx, dsn)
	must(err)
	t.Cleanup(func() { db.Close(context.Background()) })

	h := &Handler{adminIssuer: "operator", repo: NewRepo(db), pricing: pricing.NewRepo(db), billing: billing.NewRepo(db),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("")), templateUpdates: &templateupdates.Service{}}
	h.pveFlavors = pveflavor.New(db)
	router := chi.NewRouter()
	h.Routes(router)
	operator := &httpx.RequestContext{Sub: "operator", Issuer: "operator"}
	must(db.C("externalService").Upsert(ctx, "svc", &externalservice.ExternalService{ID: "svc", Name: "Primary", Type: externalservice.TypeCloud,
		Config: map[string]any{"provider": "proxmox", "regions": map[string]any{"r1": map[string]any{}}}}))
	must(db.C("flavor").Upsert(ctx, "s1", pgdoc.M{"slug": "s1", "name": "s1-small", "vcpus": 1, "ramMb": 1024, "diskGb": 10, "active": true}))
	must(db.C("pricePlan").Upsert(ctx, "x", pgdoc.M{"enabled": true, "accessMode": "PUBLIC"}))
	get := func(path string) (int, string) {
		w := tuDo(router, http.MethodGet, "/admin"+path, "", operator)
		return w.Code, w.Body.String()
	}
	exec := func(sql string) {
		t.Helper()
		_, err := db.Pool.Exec(ctx, sql)
		must(err)
	}
	// Every read of the table fails. (A missing table would only read as an empty one: the store makes it again. So a view
	// that divides by zero stands in.)
	unread := func(table string) {
		t.Helper()
		exec(`ALTER TABLE "` + table + `" RENAME TO "unread-` + table + `"`)
		exec(`CREATE VIEW "` + table + `" AS SELECT * FROM "unread-` + table + `" OFFSET 1/(pg_backend_pid()*0)`)
	}
	for _, tc := range []struct {
		path, holds string
		tables      []string
	}{
		{"/stats", `"pricePlanConfigured":true`, []string{"users", "externalService", "pricePlan", "thirdPartyIntegration", "bill", "accountCreditTransaction", "collectTransaction", "billingProfile"}},
		{"/service/regions", `"svc"`, []string{"externalService"}},
		{"/service/os-images", `"svc"`, []string{"externalService"}},
		{"/flavor-categories/flavors", "s1-small", []string{"flavor"}},
		{"/service/svc/os-flavors", "s1", []string{"externalService", "flavor"}},
		{"/service/svc/unpriced-flavors", "no rule", []string{"externalService", "flavor", "pricePlan", "pricePlanRule"}},
	} {
		if code, body := get(tc.path); code != http.StatusOK || !strings.Contains(body, tc.holds) {
			t.Errorf("%s: %d %s, want 200 with %s", tc.path, code, body, tc.holds)
			continue
		}
		for _, table := range tc.tables {
			unread(table)
			if code, body := get(tc.path); code < 500 || strings.Contains(body, "Service not found") {
				t.Errorf("%s without %s: %d %s, want an error", tc.path, table, code, body)
			}
			exec(`DROP VIEW "` + table + `"`)
			exec(`ALTER TABLE "unread-` + table + `" RENAME TO "` + table + `"`)
		}
	}
	// The list of billing profiles stays, without the figures that need what could not be read.
	must(db.C("billingProfile").Upsert(ctx, "bp1", pgdoc.M{"email": "pat@example.com", "currency": "USD"}))
	figures := []string{"balance", "accountCredit", "promotionalCredit", "currentMonth", "lastMonth", "forecastedMonthEnd"}
	// The first read, with everything there, also makes the tables that the next ones take away.
	for _, tc := range [][2]string{
		{"", ""}, {"bill", "balance currentMonth lastMonth forecastedMonthEnd"}, {"accountCredit", "balance accountCredit"}, {"promotionalCredit", "balance promotionalCredit"},
	} {
		table, lost := tc[0], tc[1]
		if table != "" {
			unread(table)
		}
		code, body := get("/billing-profile")
		if code != http.StatusOK || !strings.Contains(body, `"bp1"`) {
			t.Errorf("billing profiles without %q: %d %s", table, code, body)
		}
		for _, name := range figures {
			if want := !slices.Contains(strings.Fields(lost), name); strings.Contains(body, `"`+name+`":0`) != want || strings.Contains(body, `"`+name+`"`) != want {
				t.Errorf("billing profiles without %q: %s sent = %t, want %t: %s", table, name, !want, want, body)
			}
		}
		if table != "" {
			exec(`DROP VIEW "` + table + `"`)
			exec(`ALTER TABLE "unread-` + table + `" RENAME TO "` + table + `"`)
		}
	}
	if _, body := get("/service/gone/unpriced-flavors"); !strings.Contains(body, "Service not found") {
		t.Errorf("a provider that does not exist: %s", body)
	}
	unread("pricePlanRule")
	if got := h.kubernetesGPUPrices(ctx, &externalservice.ExternalService{ID: "svc"}, nil, nil); !strings.Contains(strings.Join(got, " "), "Whether a price rule bills the GPUs could not be checked") {
		t.Errorf("the GPU price check without the price rules: %q", got)
	}
	unread("externalService")
	if _, _, err := h.providerViews(ctx); err == nil {
		t.Error("template updates of providers that could not be read: no error")
	}
}
