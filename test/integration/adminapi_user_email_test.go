//go:build integration

package integration

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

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
	h   *adminapi.Handler
	r   chi.Router
}

func newUserEmailFixture(t *testing.T) *userEmailFixture {
	t.Helper()
	db := freshPG(t)
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil, audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	f := &userEmailFixture{t: t, db: db, acc: &userEmailAccounts{}, h: h, r: chi.NewRouter()}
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

// The email filter finds a user whatever the letter case given, and whatever the case the row holds: a row of a
// sign-in or of the operator console's edit keeps the address as it came.
func TestAdminAPIUserEmailFilterIgnoresLetterCase(t *testing.T) {
	f := newUserEmailFixture(t)
	if code, b := f.call(http.MethodPost, "/users", `{"email":"Made@Example.com","sub":"made-sub"}`); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, b)
	}
	if code, b := f.call(http.MethodPost, "/users", `{"email":"first+tag@example.com","sub":"tag-sub"}`); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, b)
	}
	if _, err := f.db.C("users").InsertOne(context.Background(), &user.User{ID: pgdoc.NewID(), Sub: "signed-sub", Email: "Signed.In@Example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("users").InsertOne(context.Background(), &user.User{ID: pgdoc.NewID(), Sub: "other-sub", Email: "made@example.co"}); err != nil {
		t.Fatal(err)
	}
	for _, decoy := range []string{"xmade@example.com", "made@example.com.x"} { // a prefix and a suffix of no address asked
		if _, err := f.db.C("users").InsertOne(context.Background(), &user.User{ID: pgdoc.NewID(), Sub: "decoy-" + decoy, Email: decoy}); err != nil {
			t.Fatal(err)
		}
	}
	for q, sub := range map[string]string{
		"made@example.com":        "made-sub",
		"MADE@EXAMPLE.COM":        "made-sub",
		"signed.in@example.com":   "signed-sub",
		"SIGNED.IN@example.COM":   "signed-sub",
		"First%2BTag@example.com": "tag-sub",
	} {
		code, b := f.call(http.MethodGet, "/users?email="+q, "")
		if code != http.StatusOK || !bytes.Contains([]byte(b), []byte(`"sub":"`+sub+`"`)) || bytes.Count([]byte(b), []byte(`"identities":`)) != 1 {
			t.Errorf("GET /users?email=%s: %d %s, want only %s", q, code, b, sub)
		}
	}
	if code, b := f.call(http.MethodGet, "/users?email=made@example.c.m", ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
		t.Errorf("GET /users?email=made@example.c.m: %d %s, want none (the address is matched literally)", code, b)
	}
}

// An email filter of white space only finds nobody: it is not "no filter", which would hand over the whole list.
func TestAdminAPIUserEmailFilterOfSpacesFindsNobody(t *testing.T) {
	f := newUserEmailFixture(t)
	for _, body := range []string{`{"email":"one@example.com","sub":"one-sub"}`, `{"email":"two@example.com","sub":"two-sub"}`} {
		if code, b := f.call(http.MethodPost, "/users", body); code != http.StatusOK {
			t.Fatalf("create: %d %s", code, b)
		}
	}
	for _, q := range []string{"%20", "%20%20", "%09", "%0A"} {
		if code, b := f.call(http.MethodGet, "/users?email="+q, ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
			t.Errorf("GET /users?email=%s: %d %s, want 200 {\"data\":[]}", q, code, b)
		}
	}
}

// A filter longer than any address finds nobody at once; it is not answered with an error of the database.
func TestAdminAPIUserEmailFilterOfALongValueFindsNobody(t *testing.T) {
	f := newUserEmailFixture(t)
	q := url.QueryEscape(strings.Repeat("a", 50000) + "@example.com")
	start := time.Now()
	if code, b := f.call(http.MethodGet, "/users?email="+q, ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
		t.Errorf("GET /users?email=<50012 characters>: %d %s, want 200 {\"data\":[]}", code, b)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("GET /users?email=<50012 characters> took %s, want an answer at once", d)
	}
}

// userEmailReusingAccounts reuses an account that already holds the address in any letter case, as sso.KCAdmin's
// CreateUser does (it looks the address up first and returns that account's id with no password).
type userEmailReusingAccounts struct {
	byEmail map[string]string
	calls   int
}

func (a *userEmailReusingAccounts) CreateUser(_ context.Context, email, _, _ string) (string, string, error) {
	a.calls++
	if id, ok := a.byEmail[strings.ToLower(email)]; ok {
		return id, "", nil
	}
	a.byEmail[strings.ToLower(email)] = "kc-" + email
	return "kc-" + email, "temp-pass", nil
}
func (a *userEmailReusingAccounts) DeleteUser(context.Context, string) error { return nil }

// A row that holds the address in mixed case (the operator console's user edit stores it as typed) blocks a second
// user with that address, as the email filter finds it: 409, nothing stored, no login asked for.
func TestAdminAPIUserCreateRefusesAnEmailHeldInAnotherCase(t *testing.T) {
	for _, body := range []string{`{"email":"dup@example.com","sub":"ext-2"}`, `{"email":"dup@example.com"}`} {
		t.Run(body, func(t *testing.T) {
			f := newUserEmailFixture(t)
			ctx := context.Background()
			if err := user.NewRepo(f.db).EnsureIndexes(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.C("users").InsertOne(ctx, &user.User{ID: pgdoc.NewID(), Sub: "kc-dup", Email: "Dup@Example.com"}); err != nil {
				t.Fatal(err)
			}
			acc := &userEmailReusingAccounts{byEmail: map[string]string{"dup@example.com": "kc-dup"}}
			f.h.SetKeycloak(acc)
			code, b := f.call(http.MethodPost, "/users", body)
			if code != http.StatusConflict || b != `{"error":{"code":"CONFLICT","message":"A user with this email already exists."}}`+"\n" {
				t.Errorf("POST /users %s: %d %s, want 409", body, code, b)
			}
			if n := f.users(); n != 1 {
				t.Errorf("users stored: %d, want 1", n)
			}
			if acc.calls != 0 {
				t.Errorf("logins asked for: %d, want none", acc.calls)
			}
		})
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

// A filter value the database cannot take (a NUL byte, invalid UTF-8) answers the package's message, not the database's.
func TestAdminAPIUserEmailFilterTheDatabaseRefusesAnswersNoDatabaseText(t *testing.T) {
	f := newUserEmailFixture(t)
	for _, q := range []string{"%00", "a%00b@example.com", "%FF"} {
		code, b := f.call(http.MethodGet, "/users?email="+q, "")
		if code != http.StatusBadRequest || b != `{"error":{"code":"BAD_REQUEST","message":"The users could not be listed. Send the request again."}}`+"\n" {
			t.Errorf("GET /users?email=%s: %d %s, want 400 with the package's message", q, code, b)
		}
	}
}
