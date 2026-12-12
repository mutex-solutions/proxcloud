//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// userDeleteFixture is an Admin API with two users made with POST /users (owner-sub, gone-sub) and an
// organization owned by owner-sub where gone-sub is a MEMBER.
type userDeleteFixture struct {
	t      *testing.T
	db     *pgdoc.DB
	acc    *fakeAccounts
	h      *adminapi.Handler
	r      chi.Router
	userID string // gone-sub's
	orgID  string
}

func newUserDeleteFixture(t *testing.T) *userDeleteFixture {
	t.Helper()
	db := freshPG(t)
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil, audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	f := &userDeleteFixture{t: t, db: db, acc: &fakeAccounts{}, h: h, r: chi.NewRouter()}
	h.SetKeycloak(f.acc)
	h.Routes(f.r)
	f.post("/users", `{"email":"owner@example.com","sub":"owner-sub"}`, http.StatusOK)
	f.userID = f.id(f.post("/users", `{"email":"gone@example.com","sub":"gone-sub"}`, http.StatusOK))
	f.orgID = f.id(f.post("/organizations", `{"name":"o","owner_sub":"owner-sub"}`, http.StatusOK))
	f.post("/organizations/"+f.orgID+"/members", `{"sub":"gone-sub","role":"MEMBER"}`, http.StatusCreated)
	return f
}

func (f *userDeleteFixture) call(method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	f.r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"})))
	return w.Code, w.Body.String()
}

func (f *userDeleteFixture) post(path, body string, want int) string {
	f.t.Helper()
	code, b := f.call(http.MethodPost, path, body)
	if code != want {
		f.t.Fatalf("POST %s %s: %d %s", path, body, code, b)
	}
	return b
}

func (f *userDeleteFixture) id(b string) string {
	var out struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(b), &out)
	return out.Data.ID
}

func (f *userDeleteFixture) project(doc pgdoc.M) {
	f.t.Helper()
	doc["_id"] = pgdoc.NewID()
	if _, err := f.db.C("project").InsertOne(context.Background(), doc); err != nil {
		f.t.Fatal(err)
	}
}

// After a refused delete the user, its login and its membership are all still there.
func (f *userDeleteFixture) untouched() {
	f.t.Helper()
	if code, b := f.call(http.MethodGet, "/users/"+f.userID, ""); code != http.StatusOK {
		f.t.Errorf("user after a refused delete: %d %s", code, b)
	}
	if code, b := f.call(http.MethodGet, "/organizations/"+f.orgID+"/members", ""); code != http.StatusOK ||
		b != `[{"sub":"owner-sub","email":"owner@example.com","role":"OWNER"},{"sub":"gone-sub","email":"gone@example.com","role":"MEMBER"}]`+"\n" {
		f.t.Errorf("members after a refused delete: %d %s", code, b)
	}
	if len(f.acc.deleted) != 0 {
		f.t.Errorf("logins removed by a refused delete: %v", f.acc.deleted)
	}
}

// A deleted user is no longer a member of any organization or project, and a later user with the same sub starts in none.
func TestAdminAPIUserDeleteLeavesNoMembership(t *testing.T) {
	f := newUserDeleteFixture(t)
	f.project(pgdoc.M{"name": "in-org", "organizationId": f.orgID, "status": "DISABLED",
		"memberships": pgdoc.A{pgdoc.M{"sub": "owner-sub", "role": "OWNER"}, pgdoc.M{"sub": "gone-sub", "role": "MEMBER"}}})
	f.project(pgdoc.M{"name": "no-org", "status": "DISABLED", "memberships": pgdoc.A{pgdoc.M{"sub": "gone-sub", "role": "MEMBER"}}})

	if code, b := f.call(http.MethodDelete, "/users/"+f.userID, ""); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, b)
	}

	code, b := f.call(http.MethodGet, "/organizations/"+f.orgID+"/members", "")
	if code != http.StatusOK || b != `[{"sub":"owner-sub","email":"owner@example.com","role":"OWNER"}]`+"\n" {
		t.Errorf("members after the delete: %d %s, want only the owner", code, b)
	}
	if code, b := f.call(http.MethodGet, "/projects?member_sub=gone-sub", ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
		t.Errorf("projects of the deleted user: %d %s, want none", code, b)
	}
	if n, _ := f.db.C("project").Count(context.Background(), pgdoc.M{"memberships": pgdoc.M{"$contains": pgdoc.M{"sub": "owner-sub"}}}); n != 1 {
		t.Errorf("the owner's project memberships: %d, want 1", n)
	}

	f.post("/users", `{"email":"new@example.com","sub":"gone-sub"}`, http.StatusOK)
	if code, b := f.call(http.MethodGet, "/organizations?member_sub=gone-sub", ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
		t.Errorf("organizations of a new user with the deleted user's sub: %d %s, want none", code, b)
	}
}

// The only owner of an organization is not deleted, as they cannot be removed from it, and nothing of them is removed
// from the other organizations either.
func TestAdminAPIUserDeleteRefusesTheLastOwner(t *testing.T) {
	f := newUserDeleteFixture(t)
	f.post("/organizations", `{"name":"theirs","owner_sub":"gone-sub"}`, http.StatusOK)

	code, b := f.call(http.MethodDelete, "/users/"+f.userID, "")
	if code != http.StatusConflict || b != `{"error":{"code":"CONFLICT","message":"Cannot remove the last owner"}}`+"\n" {
		t.Errorf("delete of the last owner: %d %s, want 409", code, b)
	}
	f.untouched()
}

// keycloakStandIn is a Keycloak admin endpoint for sso.KCAdmin: the token call answers, and the n-th DELETE of a user
// answers onDelete(n).
func keycloakStandIn(t *testing.T, onDelete func(n int) int) *sso.KCAdmin {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"t","expires_in":300}`))
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(onDelete(int(n.Add(1))))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	kc, err := sso.NewKCAdmin(srv.URL+"/realms/customer", "", "cid", "secret")
	if err != nil {
		t.Fatal(err)
	}
	return kc
}

// openTransactions counts the transactions open on db's database and idle, as one is while it waits for a caller;
// -1 when it cannot tell. It reports with t.Error, so the stand-in's handler may call it.
func openTransactions(t *testing.T, db *pgdoc.DB) int {
	var name string
	n := -1
	if err := db.Pool.QueryRow(context.Background(), `SELECT current_database()`).Scan(&name); err != nil {
		t.Error(err)
	} else if err := testPG.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND state = 'idle in transaction'`, name).Scan(&n); err != nil {
		t.Error(err)
	}
	return n
}

// While the identity provider is asked, no transaction is open, and a membership write of the user's organization
// does not wait for the provider.
func TestAdminAPIUserDeleteHoldsNoTransactionWhileTheProviderIsAsked(t *testing.T) {
	f := newUserDeleteFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.h.SetKeycloak(keycloakStandIn(t, func(int) int {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		return http.StatusNoContent
	}))
	done := make(chan int)
	go func() { code, _ := f.call(http.MethodDelete, "/users/"+f.userID, ""); done <- code }()
	<-entered

	if n := openTransactions(t, f.db); n != 0 {
		t.Errorf("transactions open while the provider is asked: %d, want 0", n)
	}
	roleDone := make(chan int, 1)
	go func() {
		code, _ := f.call(http.MethodPut, "/organizations/"+f.orgID+"/members/owner-sub/role", `{"role":"OWNER"}`)
		roleDone <- code
	}()
	select {
	case <-roleDone:
	case <-time.After(2 * time.Second):
		t.Errorf("role change in the user's organization: still waiting after 2s, want an answer")
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("delete: %d, want 200", code)
	}
}

// refuseUserDeletes makes every delete of a users row fail, after whatever ran before it in the same transaction,
// until the returned func is called.
func refuseUserDeletes(t *testing.T, db *pgdoc.DB) func() {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`CREATE FUNCTION refuse_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`,
		`CREATE TRIGGER refuse_delete BEFORE DELETE ON users FOR EACH ROW EXECUTE FUNCTION refuse_delete()`,
	} {
		if _, err := db.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		if _, err := db.Pool.Exec(ctx, `DROP TRIGGER refuse_delete ON users`); err != nil {
			t.Fatal(err)
		}
	}
}

// A delete that stopped half way, the login gone and the rest kept, is finished by sending it again: the provider
// takes a login it no longer has as removed.
func TestAdminAPIUserDeleteRetryFinishesAHalfDoneDelete(t *testing.T) {
	t.Run("login gone, database part failed", func(t *testing.T) {
		f := newUserDeleteFixture(t)
		f.h.SetKeycloak(keycloakStandIn(t, func(n int) int {
			if n == 1 {
				return http.StatusNoContent
			}
			return http.StatusNotFound
		}))
		allow := refuseUserDeletes(t, f.db)
		code, b := f.call(http.MethodDelete, "/users/"+f.userID, "")
		if code != http.StatusBadRequest ||
			b != `{"error":{"code":"BAD_REQUEST","message":"The user could not be deleted. Send the request again."}}`+"\n" {
			t.Errorf("first delete: %d %s, want 400 without the database's words", code, b)
		}
		f.untouched() // the memberships went back with the row
		allow()
		if code, b := f.call(http.MethodDelete, "/users/"+f.userID, ""); code != http.StatusOK {
			t.Errorf("retry: %d %s, want 200", code, b)
		}
		if _, b := f.call(http.MethodGet, "/organizations/"+f.orgID+"/members", ""); strings.Contains(b, "gone-sub") {
			t.Errorf("members after the retry: %s", b)
		}
	})
	t.Run("login gone, provider answered an error", func(t *testing.T) {
		f := newUserDeleteFixture(t)
		f.h.SetKeycloak(keycloakStandIn(t, func(n int) int {
			if n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusNotFound
		}))
		if code, b := f.call(http.MethodDelete, "/users/"+f.userID, ""); code != http.StatusBadGateway {
			t.Errorf("first delete: %d %s, want 502", code, b)
		}
		f.untouched()
		if code, b := f.call(http.MethodDelete, "/users/"+f.userID, ""); code != http.StatusOK {
			t.Errorf("retry: %d %s, want 200", code, b)
		}
	})
}

// A user who becomes an organization's only owner while the provider is asked is refused by the database part, after
// the login is gone; the row and the memberships stay, and once the organization has another owner, sending the
// delete again finishes it.
func TestAdminAPIUserDeleteRefusedAfterTheLoginFinishesOnceHandedOver(t *testing.T) {
	f := newUserDeleteFixture(t)
	shared := f.id(f.post("/organizations", `{"name":"shared","owner_sub":"owner-sub"}`, http.StatusOK))
	f.post("/organizations/"+shared+"/members", `{"sub":"gone-sub","role":"OWNER"}`, http.StatusCreated)
	var removed atomic.Int32
	f.h.SetKeycloak(keycloakStandIn(t, func(n int) int {
		if n > 1 {
			return http.StatusNotFound // the login is gone
		}
		if err := org.NewRepo(f.db).UpdateMemberRole(context.Background(), shared, "owner-sub", "MEMBER"); err != nil {
			t.Error(err)
		}
		removed.Add(1)
		return http.StatusNoContent
	}))

	code, b := f.call(http.MethodDelete, "/users/"+f.userID, "")
	if code != http.StatusConflict || b != `{"error":{"code":"CONFLICT","message":"Cannot remove the last owner"}}`+"\n" {
		t.Errorf("delete of a user who became the last owner: %d %s, want 409", code, b)
	}
	if n := removed.Load(); n != 1 {
		t.Errorf("logins removed: %d, want 1", n)
	}
	f.untouched()
	if code, b := f.call(http.MethodGet, "/organizations?member_sub=gone-sub", ""); code != http.StatusOK || !strings.Contains(b, `"name":"shared"`) {
		t.Errorf("organizations of the refused user: %d %s, want shared still", code, b)
	}

	if code, b := f.call(http.MethodPut, "/organizations/"+shared+"/members/owner-sub/role", `{"role":"OWNER"}`); code != http.StatusOK {
		t.Fatalf("another owner: %d %s", code, b)
	}
	if code, b := f.call(http.MethodDelete, "/users/"+f.userID, ""); code != http.StatusOK {
		t.Errorf("delete again: %d %s, want 200", code, b)
	}
	if code, b := f.call(http.MethodGet, "/users/"+f.userID, ""); code != http.StatusNotFound {
		t.Errorf("user after the delete: %d %s, want 404", code, b)
	}
	if code, b := f.call(http.MethodGet, "/organizations?member_sub=gone-sub", ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
		t.Errorf("organizations after the delete: %d %s, want none", code, b)
	}
	if code, b := f.call(http.MethodGet, "/projects?member_sub=gone-sub", ""); code != http.StatusOK || b != `{"data":[]}`+"\n" {
		t.Errorf("projects after the delete: %d %s, want none", code, b)
	}
}
