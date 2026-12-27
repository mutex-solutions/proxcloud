package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestProjectTokenAuthentication(t *testing.T) {
	bearer := "pct_" + strings.Repeat("a", 40)
	a := New(nil)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	status, uses := 204, 0
	r.Get("/api/v1/project/{id}/resources/counts", func(w http.ResponseWriter, r *http.Request) {
		rc := httpx.FromRequest(r)
		if rc.Sub != "person" || rc.Issuer != "customer" || !rc.PAT || rc.ProjectToken == nil || a.isAdmin(rc) {
			t.Errorf("wrong principal: %+v", rc)
		}
		w.WriteHeader(status)
	})
	send := func(secret string, want int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/project/p/resources/counts", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("got %d %s, want %d", w.Code, w.Body, want)
		}
	}
	// The old dispatch is unchanged: this bearer is neither a pk.sk nor a compact JWT.
	old := httptest.NewRequest("GET", "/api/v1/project/p/resources/counts", nil)
	old.Header.Set("Authorization", "Bearer "+bearer)
	if _, ok := a.authenticate(old); ok || clientKeyRe.MatchString(bearer) || strings.Contains(bearer, ".") {
		t.Fatal("old verifier accepted project bearer")
	}
	send(bearer, 401)
	level := "read"
	var failure error
	a.SetProjectTokenLookup(func(_ context.Context, id string) (string, httpx.ProjectToken, func(), error) {
		if id != HashClientKeySecret(bearer) {
			t.Fatal("expected digest only")
		}
		return "person", httpx.ProjectToken{ProjectID: "p", Level: level}, func() { uses++ }, failure
	})
	send(bearer, 401) // discovery not done
	a.SetRealms([]Realm{{Name: "main", IssuerURI: "customer"}})
	send(bearer+"x", 401)
	send(bearer, 204)
	level = "unknown"
	send(bearer, 401)
	level = "full"
	failure = errors.New("offline")
	send(bearer, 503)
	failure = nil
	status = 404 // the handler refused a former member
	send(bearer, 404)
	a.SetGuard(func(context.Context, *httpx.RequestContext) string { return "sso_required" })
	send(bearer, 403)
	if uses != 1 {
		t.Errorf("recorded %d uses, want only the successful request", uses)
	}
}
