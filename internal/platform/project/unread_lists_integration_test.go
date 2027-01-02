//go:build integration

package project

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
)

// unreadTable makes every read of a table fail until the returned func is called. (A missing table would only read as an
// empty one: the store makes it again. So a view that divides by zero stands in.)
func unreadTable(t *testing.T, db *pgdoc.DB, table string) (restore func()) {
	t.Helper()
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE "` + table + `" RENAME TO unread`)
	exec(`CREATE VIEW "` + table + `" AS SELECT * FROM unread OFFSET 1/(pg_backend_pid()*0)`)
	return func() {
		t.Helper()
		exec(`DROP VIEW "` + table + `"`)
		exec(`ALTER TABLE unread RENAME TO "` + table + `"`)
	}
}

// A list whose read failed is an error for the customer, never "there is nothing", and the teardown of a project does not
// take it for done.
func TestUnreadListIsAnError(t *testing.T) {
	h, ctx, router := consoleSessionFixture(t)
	db := h.cloud.DB()
	h.sbPaused, h.billing, h.orgSvc = db.C("sandbox_paused"), billing.NewRepo(db), org.NewService(org.NewRepo(db), nil, nil)
	if err := db.C("organization").Upsert(ctx, "org", pgdoc.M{"name": "Org", "billingProfileId": "payer"}); err != nil {
		t.Fatal(err)
	}
	if err := db.C("bill").Upsert(ctx, "bill-1", pgdoc.M{"billingProfileId": "payer", "status": "ISSUED"}); err != nil {
		t.Fatal(err)
	}
	if err := db.C("sandbox_paused").Upsert(ctx, "sb1", pausedSandbox{ID: "sb1", ProjectID: "p", ServiceID: "svc"}); err != nil {
		t.Fatal(err)
	}
	if err := db.C("sandbox_templates").Upsert(ctx, "t1", &sandboxTemplateDoc{ID: "t1", ProjectID: "p", ServiceID: "svc", Name: "mine"}); err != nil {
		t.Fatal(err)
	}
	if err := db.C("cloudResource").Upsert(ctx, "v1", pgdoc.M{"type": cloud.TypeVolume, "projectId": "p", "serviceId": "svc", "data": pgdoc.M{"name": "disk-one"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.C("externalService").Upsert(ctx, "svc", &externalservice.ExternalService{ID: "svc", Type: "CLOUD", Config: map[string]any{
		"provider": "sandbox", "regions": map[string]any{"r1": map[string]any{}}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ table, path, holds string }{
		{"externalService", "/project/p/service", `"svc"`},
		{"externalService", "/project/p/service/CLOUD/location", `"svc"`},
		{"externalService", "/project/p/quota-usage?serviceId=svc", `"svc"`},
		{"cloudResource", "/search/p", "disk-one"},
		{"bill", "/search/p", "bill-1"},
		{"sandbox_paused", "/project/p/sandbox-paused", "sb1"},
		{"sandbox_templates", "/project/p/sandbox-templates", "t1"},
	} {
		get := func() (int, string) {
			w := consoleSessionRequest(router, ctx, "owner-p", http.MethodGet, tc.path, "")
			return w.Code, w.Body.String()
		}
		if code, body := get(); code != http.StatusOK || !strings.Contains(body, tc.holds) {
			t.Errorf("%s: %d %s, want 200 with %s", tc.path, code, body, tc.holds)
		}
		restore := unreadTable(t, db, tc.table)
		if code, body := get(); code < 500 {
			t.Errorf("%s without %s: %d %s, want an error", tc.path, tc.table, code, body)
		}
		restore()
	}

	restore := unreadTable(t, db, "sandbox_paused")
	if err := h.deleteProjectPaused(ctx, "p", "svc"); err == nil {
		t.Error("the teardown counts paused sandboxes it could not read as removed")
	}
	restore()

	// The events of a server, and a bound provider that was removed: that one alone is left out.
	cr := &cloud.CloudResource{ExternalID: "101"}
	es := &externalservice.ExternalService{ID: "svc", Config: map[string]any{}}
	if got, err := h.pveServerEvents(ctx, es, "p", cr); err != nil || got == nil {
		t.Errorf("events: %v, %v", got, err)
	}
	restore = unreadTable(t, db, "vmTaskEvent")
	if got, err := h.pveServerEvents(ctx, es, "p", cr); err == nil {
		t.Errorf("events that could not be read: %v", got)
	}
	restore()
	if _, err := db.C("externalService").DeleteByID(ctx, "svc"); err != nil {
		t.Fatal(err)
	}
	if w := consoleSessionRequest(router, ctx, "owner-p", http.MethodGet, "/project/p/service", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "[]") {
		t.Errorf("a removed provider: %d %s", w.Code, w.Body)
	}
}
