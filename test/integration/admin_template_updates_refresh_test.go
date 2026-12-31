//go:build integration

package integration

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Reading the template updates is for every role that reads services; asking the registry again past the cache is not.
func TestTemplateUpdatesRefreshNeedsManage(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "admin-sub", "role": "ADMIN"})
	mustInsert(t, db, "adminPermission", pgdoc.M{"_id": "support-sub", "role": "SUPPORT"})
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "", "")
	h.SetTemplateUpdates(&templateupdates.Service{})
	router := chi.NewRouter()
	h.Routes(router)
	for _, c := range []struct {
		sub, path string
		want      int
	}{
		{"support-sub", "/catalog", http.StatusOK},
		{"support-sub", "/catalog?refresh=1", http.StatusForbidden},
		{"support-sub", "?refresh=1", http.StatusForbidden},
		{"admin-sub", "/catalog?refresh=1", http.StatusOK},
	} {
		r := httptest.NewRequest(http.MethodGet, "/admin/template-updates"+c.path, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: c.sub})))
		if w.Code != c.want {
			t.Errorf("%s GET %s: %d %s, want %d", c.sub, c.path, w.Code, w.Body, c.want)
		}
	}
}
