//go:build integration

package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// POST /user refreshes the row from the token's claims only for a field in the body. A field in
// the query string, which access logs keep, is not read.
func TestUserInitReadsTheBodyOnly(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	mustInsert(t, db, "users", pgdoc.M{"_id": "user-1", "sub": "u1", "email": "a@b.c", "firstName": "Old"})
	users := user.NewRepo(db)
	r := chi.NewRouter()
	account.NewHandler(users, audit.NewService(audit.NewRepo(db), slog.Default()), db.C("client_api_keys")).Routes(r)
	firstName := func(target, body, given string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rc := &httpx.RequestContext{Sub: "u1", Issuer: "i", Email: "a@b.c", GivenName: given}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != http.StatusOK {
			t.Fatalf("POST %s: %d %s", target, w.Code, w.Body)
		}
		u, err := users.FindBySub(ctx, "u1")
		if err != nil || u == nil {
			t.Fatalf("no row: %v", err)
		}
		return u.FirstName
	}
	if got := firstName("/user?id_token=x", "", "New"); got != "Old" {
		t.Fatalf("query string read: firstName %q", got)
	}
	if got := firstName("/user", "init=1", "New"); got != "New" {
		t.Fatalf("marker not read: firstName %q", got)
	}
	// A console page loaded before the upgrade still posts id_token in the body.
	if got := firstName("/user", "id_token=x", "Newer"); got != "Newer" {
		t.Fatalf("body id_token not read: firstName %q", got)
	}
}
