package admin

import (
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMigrationRoutes(t *testing.T) {
	h := &Handler{adminIssuer: "operator"}
	r := chi.NewRouter()
	r.Route("/admin", h.routeMigrations)
	tenant := &httpx.RequestContext{Sub: "tenant", Issuer: "customer"}
	op := &httpx.RequestContext{Issuer: "operator"}
	for _, route := range []struct{ method, path string }{
		{"GET", "/admin/migrations"}, {"GET", "/admin/migrations/m"}, {"POST", "/admin/migrations"},
		{"POST", "/admin/migrations/m/cancel"}, {"POST", "/admin/migrations/m/retry"},
	} {
		if w := tuDo(r, route.method, route.path, `{}`, tenant); w.Code != http.StatusForbidden {
			t.Errorf("tenant: %v returned %d", route, w.Code)
		}
		if w := tuDo(r, route.method, route.path, `{}`, op); w.Code != http.StatusServiceUnavailable {
			t.Errorf("unwired: %v returned %d", route, w.Code)
		}
	}
	h.SetMigrations(&project.Handler{})
	for _, body := range []string{
		`{}`, `{"vm":{"vmid":1}}`,
		`{"projectId":"p","serviceId":"s","node":"n","storage":"data","disks":["files:import/../a.raw"]}`,
		`{"projectId":"p","serviceId":"s","node":"n","storage":"data","disks":["files:import/a.raw,discard=on"]}`,
		`{"projectId":"p","serviceId":"s","node":"n","storage":"data","disks":["files:import/a.raw","files:import/a.raw"]}`,
		`{"projectId":"p","serviceId":"s","node":"n","storage":"data","disks":["data:vm-101-disk-0"]}`,
	} {
		if w := tuDo(r, "POST", "/admin/migrations", body, op); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, w.Code)
		}
	}
	if w := tuDo(r, "POST", "/admin/migrations/m/cancel", `{"revision":1,"vmid":1}`, op); w.Code != http.StatusBadRequest {
		t.Fatal(w.Code)
	}
	if w := tuDo(r, "POST", "/admin/migrations/m/start", `{}`, op); w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
}
