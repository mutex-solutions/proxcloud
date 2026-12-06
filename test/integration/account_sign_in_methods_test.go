//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type signInMethodRow struct {
	Provider   string     `json:"provider"`
	UserID     string     `json:"userId"`
	UserName   string     `json:"userName"`
	AttachedAt *time.Time `json:"attachedAt"`
}

// The account page lists Keycloak's provider links of the account. The first read records them without
// a notice; a link attached later comes back with its attach time (the page's notice) and writes one
// line in the person's security log, whether the account page or the next sign-in sees it first.
func TestAccountSignInMethodsFollowKeycloak(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)

	var mu sync.Mutex
	links := `[{"identityProvider":"google","userId":"g-1","userName":"a@b.c"}]`
	setLinks := func(s string) { mu.Lock(); links = s; mu.Unlock() }
	holdNext, held, release := false, make(chan struct{}, 1), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /realms/r/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
	})
	mux.HandleFunc("GET /admin/realms/r/users/u1/federated-identity", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		answer, hold := links, holdNext
		holdNext = false
		mu.Unlock()
		if hold { // answer what Keycloak held when asked, once the test lets it
			held <- struct{}{}
			<-release
		}
		fmt.Fprint(w, answer)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	kc, err := sso.NewKCAdmin(srv.URL+"/realms/r", "", "c", "s")
	if err != nil {
		t.Fatal(err)
	}

	mustInsert(t, db, "users", pgdoc.M{"_id": "user-1", "sub": "u1", "email": "a@b.c"})
	seen := db.C("accountSignInMethods")
	if err := seen.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	auditSvc := audit.NewService(audit.NewRepo(db), slog.Default())
	h := account.NewHandler(user.NewRepo(db), auditSvc, db.C("client_api_keys"))
	h.SetKeycloak(kc, seen)
	r := chi.NewRouter()
	h.Routes(r)
	rc := &httpx.RequestContext{Sub: "u1", Issuer: "i", Email: "a@b.c"}
	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		return w
	}
	list := func() map[string]signInMethodRow {
		t.Helper()
		w := serve(httptest.NewRequest(http.MethodGet, "/account/sign-in-methods", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d: %s", w.Code, w.Body)
		}
		var out struct {
			Data []signInMethodRow `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		byKey := map[string]signInMethodRow{}
		for _, m := range out.Data {
			byKey[m.Provider+"/"+m.UserID] = m
		}
		return byKey
	}
	lines := func() []audit.AuditEvent {
		t.Helper()
		evs, _, _, err := auditSvc.Query(ctx, audit.Filter{ActorID: "u1", RequestInterface: audit.InterfaceUserAccount,
			ResourceType: audit.ResourceSignInMethod}, "", "", 50)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}

	// First read: Keycloak's one link, recorded silently.
	got := list()
	if len(got) != 1 || got["google/g-1"].UserName != "a@b.c" || got["google/g-1"].AttachedAt != nil {
		t.Fatalf("first read = %+v", got)
	}
	if n := len(lines()); n != 0 {
		t.Fatalf("%d audit lines after the first read", n)
	}

	// A link attached in Keycloak: listed with its attach time, one audit line, and only one on a re-read.
	setLinks(`[{"identityProvider":"google","userId":"g-1","userName":"a@b.c"},
		{"identityProvider":"github","userId":"gh-7","userName":"octo"}]`)
	got = list()
	gh := got["github/gh-7"]
	if len(got) != 2 || got["google/g-1"].AttachedAt != nil || gh.UserName != "octo" || gh.AttachedAt == nil {
		t.Fatalf("after attach = %+v", got)
	}
	again := list()
	if len(again) != 2 || again["github/gh-7"].AttachedAt == nil || !again["github/gh-7"].AttachedAt.Equal(*gh.AttachedAt) {
		t.Fatalf("re-read = %+v", again)
	}
	evs := lines()
	if len(evs) != 1 || evs[0].Action != audit.ActionCreate || evs[0].ResourceID != "github" || evs[0].Outcome != audit.OutcomeSuccess {
		t.Fatalf("audit lines = %+v", evs)
	}

	// A second Google identity is a new method: methods are told apart by the provider's id, not the provider.
	// The sign-in that follows the attach (POST /user) writes its line before the page is opened.
	setLinks(`[{"identityProvider":"google","userId":"g-1","userName":"a@b.c"},
		{"identityProvider":"github","userId":"gh-7","userName":"octo"},
		{"identityProvider":"google","userId":"g-2","userName":"a@b.c"}]`)
	req := httptest.NewRequest(http.MethodPost, "/user", strings.NewReader(url.Values{"id_token": {"x"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := serve(req); w.Code != http.StatusOK {
		t.Fatalf("POST /user = %d: %s", w.Code, w.Body)
	}
	if n := len(lines()); n != 2 {
		t.Fatalf("%d audit lines after the sign-in", n)
	}
	if got = list(); len(got) != 3 || got["google/g-2"].AttachedAt == nil || len(lines()) != 2 {
		t.Fatalf("after second Google = %+v", got)
	}

	// A removed link leaves the list; attached again, it is new again.
	setLinks(`[{"identityProvider":"google","userId":"g-1","userName":"a@b.c"}]`)
	if got = list(); len(got) != 1 {
		t.Fatalf("after removal = %+v", got)
	}
	setLinks(`[{"identityProvider":"google","userId":"g-1","userName":"a@b.c"},
		{"identityProvider":"github","userId":"gh-7","userName":"octo"}]`)
	if got = list(); got["github/gh-7"].AttachedAt == nil || len(lines()) != 3 {
		t.Fatalf("after re-attach = %+v, %d lines", got, len(lines()))
	}

	// A read held at Keycloak with the old answer, a read that sees a new link, then one more read: one line.
	// Keycloak is asked under the account's lock, so the held read cannot record its old answer last.
	mu.Lock()
	holdNext = true
	mu.Unlock()
	listCode := func(done chan<- int) {
		done <- serve(httptest.NewRequest(http.MethodGet, "/account/sign-in-methods", nil)).Code
	}
	a, b := make(chan int, 1), make(chan int, 1)
	go listCode(a)
	<-held
	setLinks(`[{"identityProvider":"google","userId":"g-1","userName":"a@b.c"},
		{"identityProvider":"github","userId":"gh-7","userName":"octo"},
		{"identityProvider":"gitlab","userId":"gl-1","userName":"octo"}]`)
	go listCode(b)
	// Let the held read answer once the second one is done or waits for the lock.
	for waiting, end := 0, time.Now().Add(30*time.Second); waiting == 0 && len(b) == 0; time.Sleep(20 * time.Millisecond) {
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(end) {
			t.Fatal("the second read neither ended nor waited for the lock")
		}
	}
	close(release)
	if ca, cb := <-a, <-b; ca != http.StatusOK || cb != http.StatusOK {
		t.Fatalf("held read = %d, second read = %d", ca, cb)
	}
	if got = list(); got["gitlab/gl-1"].AttachedAt == nil || len(lines()) != 4 {
		t.Fatalf("after a held read = %+v, %d lines", got, len(lines()))
	}
}

// Without the customer realm's service account the route says so instead of answering an empty list.
func TestAccountSignInMethodsWithoutKeycloak(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "users", pgdoc.M{"_id": "user-1", "sub": "u1", "email": "a@b.c"})
	r := chi.NewRouter()
	account.NewHandler(user.NewRepo(db), audit.NewService(audit.NewRepo(db), slog.Default()), db.C("client_api_keys")).Routes(r)
	req := httptest.NewRequest(http.MethodGet, "/account/sign-in-methods", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "u1", Issuer: "i"})))
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("code = %d: %s", w.Code, w.Body)
	}
}
