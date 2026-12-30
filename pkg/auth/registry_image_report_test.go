package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestRegistryImageReportProjectTokenScope(t *testing.T) {
	a := New(nil)
	a.SetRealms([]Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(func(context.Context, string) (string, httpx.ProjectToken, func(), error) {
		return "fixture-user", httpx.ProjectToken{ProjectID: "demo", Level: "read"}, nil, nil
	})
	r := chi.NewRouter()
	r.Use(a.Enforce)
	const route = "/api/v1/project/{id}/registry/image-report"
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	r.Get(route, ok)
	r.Post(route, ok) // check that listing the GET does not allow a mutation, even if one were registered
	for _, tc := range []struct {
		method, project string
		want            int
	}{{"GET", "demo", 204}, {"GET", "other", 404}, {"POST", "demo", 403}} {
		req := httptest.NewRequest(tc.method, "/api/v1/project/"+tc.project+"/registry/image-report", nil)
		req.Header.Set("Authorization", "Bearer pct_"+strings.Repeat("a", 40))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s project %s: got %d, want %d", tc.method, tc.project, w.Code, tc.want)
		}
	}
}
