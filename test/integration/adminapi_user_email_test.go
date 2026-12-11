//go:build integration

package integration

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// userEmailAccounts stands in for the identity provider and counts the logins asked of it.
type userEmailAccounts struct{ created []string }

func (a *userEmailAccounts) CreateUser(_ context.Context, email, _, _ string) (string, string, error) {
	a.created = append(a.created, email)
	return "kc-sub-" + email, "temp-pass", nil
}
func (a *userEmailAccounts) DeleteUser(context.Context, string) error { return nil }

type userEmailFixture struct {
	t   *testing.T
	db  *pgdoc.DB
	acc *userEmailAccounts
	r   chi.Router
}

func newUserEmailFixture(t *testing.T) *userEmailFixture {
	t.Helper()
	db := freshPG(t)
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil, audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	f := &userEmailFixture{t: t, db: db, acc: &userEmailAccounts{}, r: chi.NewRouter()}
	h.SetKeycloak(f.acc)
	h.Routes(f.r)
	return f
}

func (f *userEmailFixture) call(method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	f.r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})))
	return w.Code, w.Body.String()
}

func (f *userEmailFixture) users() int64 {
	f.t.Helper()
	n, err := f.db.C("users").Count(context.Background(), pgdoc.M{})
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// A create whose email is not an address is refused before anything is stored or any login is made.
func TestAdminAPIUserCreateRefusesAnEmailThatIsNotAnAddress(t *testing.T) {
	for _, email := range []string{"not-an-address", "a@", "@b.c", "a b@example.com", "Name <a@example.com>",
		"a@example.com, d@example.com", `a@exa\nmple.com`} {
		for _, sub := range []string{"", `,"sub":"some-sub"`} {
			body := `{"email":"` + email + `"` + sub + `}`
			t.Run(body, func(t *testing.T) {
				f := newUserEmailFixture(t)
				code, b := f.call(http.MethodPost, "/users", body)
				if code != http.StatusBadRequest || b != `{"error":{"code":"BAD_REQUEST","message":"email is not a valid address"}}`+"\n" {
					t.Errorf("POST /users %s: %d %s, want 400", body, code, b)
				}
				if n := f.users(); n != 0 {
					t.Errorf("POST /users %s: %d users stored, want none", body, n)
				}
				if len(f.acc.created) != 0 {
					t.Errorf("POST /users %s: logins made %v, want none", body, f.acc.created)
				}
			})
		}
	}
}

// An address the product takes elsewhere is taken here, stored in lower case.
func TestAdminAPIUserCreateAcceptsAnAddress(t *testing.T) {
	f := newUserEmailFixture(t)
	for email, stored := range map[string]string{
		"first.last+tag@example.com":  "first.last+tag@example.com",
		"Upper.Case@Example.COM":      "upper.case@example.com",
		"someone@example.photography": "someone@example.photography",
		"someone@bücher.example":      "someone@bücher.example",
		"jane@corp":                   "jane@corp",
	} {
		code, b := f.call(http.MethodPost, "/users", `{"email":"`+email+`"}`)
		if code != http.StatusOK || !bytes.Contains([]byte(b), []byte(`"email":"`+stored+`"`)) {
			t.Errorf("POST /users %s: %d %s, want 200 with %s", email, code, b, stored)
		}
	}
}

// The identity provider the product ships holds an email of at most 255 characters, so a longer address is refused
// before the provider is asked, and a create with sub does not store a user no shipped login can carry.
func TestAdminAPIUserCreateRefusesAnAddressOverTheLimit(t *testing.T) {
	label := strings.Repeat("b", 50) + "."
	email := strings.Repeat("a", 64) + "@" + strings.Repeat(label, 4) + "example.com" // 280 characters, labels of at most 63
	for _, sub := range []string{"", `,"sub":"ext-1"`} {
		t.Run("sub="+sub, func(t *testing.T) {
			f := newUserEmailFixture(t)
			code, b := f.call(http.MethodPost, "/users", `{"email":"`+email+`"`+sub+`}`)
			if code != http.StatusBadRequest || b != `{"error":{"code":"BAD_REQUEST","message":"email is not a valid address"}}`+"\n" ||
				len(f.acc.created) != 0 || f.users() != 0 {
				t.Errorf("POST /users <280 characters>%s: %d %.80s, logins asked %d, users stored %d; want 400, 0, 0",
					sub, code, b, len(f.acc.created), f.users())
			}
		})
	}
}
