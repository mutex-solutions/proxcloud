//go:build integration

package integration

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-chi/chi/v5"
	"github.com/go-jose/go-jose/v4"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const personIssuer = "https://id.example.test/realms/main"

// personFixture is the customer API behind the real authentication, with both operator doors to the user delete. "gone"
// and "stays" signed in once and are admins of the organization that owns project pa, whose owner is sbxA.
type personFixture struct {
	*regFixture
	api     http.Handler
	signer  jose.Signer
	console *admin.Handler
	ops     chi.Router
}

// personKeys is one credential of each kind that acts as a person.
type personKeys struct{ personal, project, sandbox, registry string }

var personKeyTables = []string{"client_api_keys", "access_tokens", "sandbox_api_keys", "registry_tokens"}

func newPersonFixture(t *testing.T) *personFixture {
	t.Helper()
	f := &personFixture{regFixture: newRegFixture(t), ops: chi.NewRouter()}
	f.enableE2B()
	f.h.SetProjectTokens(f.db.C("access_tokens"), 365)
	users, as := user.NewRepo(f.db), audit.NewService(audit.NewRepo(f.db), slog.New(slog.DiscardHandler))
	users.SetIssuers("", "ops")
	if err := users.EnsureIndexes(t.Context()); err != nil {
		t.Fatal(err)
	}
	account.NewHandler(users, as, f.db.C("client_api_keys")).Routes(f.router)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if f.signer, err = jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil); err != nil {
		t.Fatal(err)
	}
	a := auth.New(slog.New(slog.DiscardHandler))
	a.SetRealms([]auth.Realm{{Name: "main", ClientID: "console", IssuerURI: personIssuer,
		Verifier: oidc.NewVerifier(personIssuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}},
			&oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: []string{oidc.ES256}})}})
	a.SetClientKeyLookup(account.ClientKeyLookup(f.db.C("client_api_keys"), users))
	a.SetProjectTokenLookup(f.h.LookupProjectToken)
	api := chi.NewRouter()
	api.Use(a.Enforce)
	api.Mount("/api/v1", f.router)
	f.api = api

	f.console = admin.NewHandler(admin.NewRepo(f.db), nil, users, nil, nil, nil, nil, nil, as, nil, "", "ops", "ops")
	f.console.Routes(f.ops)
	machines := chi.NewRouter()
	adminapi.NewHandler(f.db, org.NewRepo(f.db), users, nil, as, "", "").Routes(machines)
	f.ops.Mount("/machines", machines)

	members := []pgdoc.M{{"sub": sbxA, "role": project.RoleOwner}}
	for _, sub := range []string{"gone", "stays"} {
		if code := f.bearer(f.session(sub), http.MethodGet, "/account/details"); code != http.StatusOK {
			t.Fatalf("first sign-in of %s: %d", sub, code)
		}
		mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": sub, "roles": []string{"ADMIN"}})
		members = append(members, pgdoc.M{"sub": sub, "role": "MEMBER"})
	}
	if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"memberships": members}, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

// session is an access token of the identity provider that is valid for some minutes more.
func (f *personFixture) session(sub string) string {
	f.t.Helper()
	jws, err := f.signer.Sign(fmt.Appendf(nil, `{"iss":%q,"sub":%q,"email":"person@example.org","email_verified":true,"azp":"console","exp":%d}`,
		personIssuer, sub, time.Now().Add(10*time.Minute).Unix()))
	if err != nil {
		f.t.Fatal(err)
	}
	raw, err := jws.CompactSerialize()
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

func (f *personFixture) bearer(token, method, path string) int {
	req := httptest.NewRequest(method, "/api/v1"+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, req)
	return w.Code
}

// operate calls the operator console's API, or the Admin API under /machines.
func (f *personFixture) operate(method, path, body string) (int, string) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	rc := &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "ops"}
	if strings.HasPrefix(path, "/machines/") {
		rc = &httpx.RequestContext{SigV4KeyID: "pk-test"}
	}
	f.ops.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
	return w.Code, w.Body.String()
}

func (f *personFixture) secret(sub, path, body string) string {
	f.t.Helper()
	code, answer := f.do(sub, http.MethodPost, path, body)
	var env struct{ Data struct{ ID, Token string } }
	if code != http.StatusOK || json.Unmarshal([]byte(answer), &env) != nil {
		f.t.Fatalf("POST %s: %d %s", path, code, answer)
	}
	if env.Data.Token == "" {
		return env.Data.ID
	}
	return env.Data.Token
}

func (f *personFixture) keys(sub string) personKeys {
	f.t.Helper()
	_, reg := f.mint(sub, "pa", `{"name":"ci"}`)
	return personKeys{
		personal: f.secret(sub, "/user/api-keys", `{"description":"ci"}`),
		project:  f.secret(sub, "/project/pa/access-tokens", `{"name":"ci","level":"read"}`),
		sandbox:  f.mintKey(sub, "pa"), registry: reg,
	}
}

// expect uses each key once.
func (f *personFixture) expect(what string, k personKeys, want int) {
	f.t.Helper()
	got := map[string]int{
		"personal key":  f.bearer(k.personal, http.MethodGet, "/account/details"),
		"project token": f.bearer(k.project, http.MethodGet, "/project/pa/resources/counts"),
	}
	got["sandbox key"], _ = f.e2b(k.sandbox, http.MethodGet, "/sandboxes", "")
	got["registry token"], _, _, _ = f.pass("x", k.registry, regHost, scopeOf("pa/app", "pull"))
	for kind, code := range got {
		if code != want {
			f.t.Errorf("%s: %s answers %d, want %d", what, kind, code, want)
		}
	}
}

// rows counts what is stored of the person: the row, then the credentials of each table.
func (f *personFixture) rows(sub string) (n [5]int64) {
	f.t.Helper()
	for i, table := range append([]string{"users"}, personKeyTables...) {
		filter := pgdoc.M{"sub": sub}
		if table == "access_tokens" {
			filter = pgdoc.M{"principal.id": sub}
		}
		var err error
		if n[i], err = f.db.C(table).Count(f.t.Context(), filter); err != nil {
			f.t.Fatal(err)
		}
	}
	return n
}

func (f *personFixture) id(sub string) string {
	f.t.Helper()
	u, err := user.NewRepo(f.db).FindBySub(f.t.Context(), sub)
	if err != nil || u == nil {
		f.t.Fatalf("user %s: %v", sub, err)
	}
	return u.ID
}

func (f *personFixture) sessionRefused(sub string) {
	f.t.Helper()
	token := f.session(sub)
	for _, c := range [][2]string{{http.MethodGet, "/account/details"}, {http.MethodPost, "/user"}} {
		if code := f.bearer(token, c[0], c[1]); code != http.StatusUnauthorized {
			f.t.Errorf("session token of %s, %s %s: %d, want 401", sub, c[0], c[1], code)
		}
	}
	form := httptest.NewRequest(http.MethodPost, "/api/v1/user", strings.NewReader("init=1"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	form.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	if f.api.ServeHTTP(w, form); w.Code != http.StatusUnauthorized {
		f.t.Errorf("sign-in call of %s: %d %s, want 401", sub, w.Code, w.Body)
	}
}

func TestDeletedPersonsCredentialsEnd(t *testing.T) {
	for door, path := range map[string]string{"operator console": "/admin/user/", "admin api": "/machines/users/"} {
		t.Run(door, func(t *testing.T) {
			f := newPersonFixture(t)
			gone, stays := f.keys("gone"), f.keys("stays")
			accountID := f.secret("gone", "/project/pa/service-accounts", `{"name":"ci","level":"read"}`)
			accountToken := f.secret("gone", "/project/pa/service-accounts/"+accountID+"/access-tokens", `{"name":"ci","level":"read"}`)
			f.expect("before", gone, http.StatusOK)

			if code, b := f.operate(http.MethodDelete, path+f.id("gone"), ""); code != http.StatusOK {
				t.Fatalf("delete: %d %s", code, b)
			}
			if n := f.rows("gone"); n != [5]int64{} {
				t.Errorf("rows after the delete (user, then keys): %v", n)
			}
			f.expect("after", gone, http.StatusUnauthorized)
			f.sessionRefused("gone")
			if n := f.rows("gone"); n != [5]int64{} {
				t.Errorf("rows after the tries: %v", n)
			}

			f.expect("another person", stays, http.StatusOK)
			if code := f.bearer(accountToken, http.MethodGet, "/project/pa/resources/counts"); code != http.StatusOK {
				t.Errorf("token of the project's service account: %d, want 200", code)
			}
			if there, err := f.db.C("registry_tokens").Exists(t.Context(), pgdoc.M{"_id": "revoked/pa/reg"}); err != nil || !there {
				t.Errorf("the project's use of the registry is not remembered: %v", err)
			}
			// The same address signs up again: the identity provider gives a new sub.
			if code := f.bearer(f.session("gone-again"), http.MethodGet, "/account/details"); code != http.StatusOK {
				t.Errorf("new account with the same address: %d, want 200", code)
			}
			// An integrator's identity provider may use the sub again.
			if code, b := f.operate(http.MethodPost, "/machines/users", `{"email":"back@example.org","sub":"gone"}`); code != http.StatusOK {
				t.Fatalf("create with the same sub: %d %s", code, b)
			}
			if code := f.bearer(f.session("gone"), http.MethodGet, "/account/details"); code != http.StatusOK {
				t.Errorf("session of a sub an integrator made again: %d, want 200", code)
			}
			f.expect("keys from before", gone, http.StatusUnauthorized)
		})
	}
}

func TestDeleteEndsOnlyLocalOperatorAccess(t *testing.T) {
	f := newPersonFixture(t)
	ctx := t.Context()
	local := chi.NewRouter()
	users := user.NewRepo(f.db)
	users.SetIssuers(personIssuer, "")
	admin.NewHandler(admin.NewRepo(f.db), nil, users, nil, nil, nil, nil, nil,
		audit.NewService(audit.NewRepo(f.db), slog.Default()), nil, "", "", "").Routes(local)
	for _, sub := range []string{"gone", "stays"} {
		mustInsert(t, f.db, "adminPermission", pgdoc.M{"_id": sub, "role": "VIEWER"})
	}
	profile := func(sub string) int {
		return doAdmin(local, &httpx.RequestContext{Sub: sub}, http.MethodGet, "/admin/me", "").Code
	}
	if profile("gone") != 200 {
		t.Fatal("local operator cannot sign in")
	}
	id := f.id("gone")
	if err := users.MarkDeleting(ctx, id); err != nil {
		t.Fatal(err)
	}
	if profile("gone") != 403 {
		t.Error("local operator still acts during deletion")
	}
	if err := users.Delete(ctx, id, "gone"); err != nil {
		t.Fatal(err)
	}
	if ap, err := admin.NewRepo(f.db).FindBySub(ctx, "gone"); err != nil || ap != nil {
		t.Errorf("local operator grant left after deletion: %+v %v", ap, err)
	}
	// The gate refuses a grant that is there all the same. An account that never signed in may have one.
	for _, sub := range []string{"gone", "never-seen"} {
		mustInsert(t, f.db, "adminPermission", pgdoc.M{"_id": sub, "role": "VIEWER"})
	}
	if code := profile("gone"); code != 403 {
		t.Errorf("a deleted account with a grant: %d, want 403", code)
	}
	if code := profile("never-seen"); code != 200 {
		t.Errorf("a grant before the first sign-in: %d, want 200", code)
	}
	// A customer sub is not an account ID in a separate operator realm. Removing
	// that realm's row would grant the operator every permission.
	if code, body := f.operate(http.MethodDelete, "/machines/users/"+f.id("stays"), ""); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	if ap, err := admin.NewRepo(f.db).FindBySub(ctx, "stays"); err != nil || ap == nil || ap.Role != "VIEWER" {
		t.Errorf("operator of another realm changed: %+v %v", ap, err)
	}
}

// A grant that found the user and then waited for their delete must not bring the access back.
func TestGrantDuringADeleteIsRefused(t *testing.T) {
	f := newPersonFixture(t)
	local, users := chi.NewRouter(), user.NewRepo(f.db)
	users.SetIssuers(personIssuer, "")
	admin.NewHandler(admin.NewRepo(f.db), nil, users, nil, nil, nil, nil, nil,
		audit.NewService(audit.NewRepo(f.db), slog.Default()), nil, "", "", "").Routes(local)
	mustInsert(t, f.db, "adminPermission", pgdoc.M{"_id": "root", "role": "SUPER_ADMIN"})
	grant := func(sub string) int {
		return doAdmin(local, &httpx.RequestContext{Sub: "root"}, http.MethodPost, "/admin/admin-permissions", `{"sub":"`+sub+`","role":"VIEWER"}`).Code
	}
	id, answer := f.id("gone"), make(chan int, 1)
	err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		if err := users.Delete(ctx, id, "gone"); err != nil {
			return err
		}
		go func() { answer <- grant("gone") }()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var waiting int
			if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				return err
			}
			if waiting > 0 {
				return nil
			}
			if time.Now().After(end) {
				return errors.New("the grant did not wait for the delete")
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := <-answer; code != 400 {
		t.Errorf("the grant after the delete: %d, want 400", code)
	}
	if ap, err := admin.NewRepo(f.db).FindBySub(t.Context(), "gone"); err != nil || ap != nil {
		t.Errorf("the deleted account has a grant: %+v %v", ap, err)
	}
	if code := grant("never-seen"); code != 200 {
		t.Errorf("a grant before the first sign-in: %d, want 200", code)
	}
}

// From the moment the delete began nothing acts as the person, wherever it stops, and a repeat finishes it.
func TestDeleteOfAPersonThatStopsHalfway(t *testing.T) {
	for _, stop := range []string{"identity provider", "database"} {
		t.Run(stop, func(t *testing.T) {
			f := newPersonFixture(t)
			gone, id, want := f.keys("gone"), f.id("gone"), http.StatusInternalServerError
			allow := func() {}
			if stop == "database" {
				f.console.SetKeycloak(keycloakStandIn(t, func(int) int { return http.StatusNoContent }))
				allow = refuseUserDeletes(t, f.db)
			} else {
				want = http.StatusBadGateway
				f.console.SetKeycloak(keycloakStandIn(t, func(n int) int {
					if n == 1 {
						return http.StatusInternalServerError
					}
					return http.StatusNoContent
				}))
			}
			if code, b := f.operate(http.MethodDelete, "/admin/user/"+id, ""); code != want {
				t.Fatalf("delete that stops: %d %s, want %d", code, b, want)
			}
			if n := f.rows("gone"); n != [5]int64{1, 1, 1, 1, 1} {
				t.Errorf("rows after a delete that stopped: %v", n)
			}
			f.expect("delete stopped", gone, http.StatusUnauthorized)
			f.sessionRefused("gone")
			allow()
			if code, b := f.operate(http.MethodDelete, "/admin/user/"+id, ""); code != http.StatusOK {
				t.Fatalf("repeat: %d %s", code, b)
			}
			if n := f.rows("gone"); n != [5]int64{} {
				t.Errorf("rows after the repeat: %v", n)
			}
			f.expect("after the repeat", gone, http.StatusUnauthorized)
			f.sessionRefused("gone")
		})
	}
}

// A delete before the upgrade removed the row only.
func TestCredentialsOfPeopleDeletedEarlier(t *testing.T) {
	f := newPersonFixture(t)
	ctx := t.Context()
	gone, stays := f.keys("gone"), f.keys("stays")
	if _, err := f.db.C("users").DeleteMany(ctx, pgdoc.M{"sub": "gone"}); err != nil {
		t.Fatal(err)
	}
	f.expect("row gone", gone, http.StatusUnauthorized)
	if n := f.rows("gone"); n != [5]int64{0, 1, 1, 1, 1} {
		t.Errorf("a refused key made rows: %v", n)
	}

	// A key that was used after the delete made the row again: it is older than the row.
	mustInsert(t, f.db, "users", user.User{Sub: "gone", CreatedAt: new(time.Now().UTC().Add(time.Hour))})
	if n, err := project.EndOrphanedCredentials(ctx, f.db); err != nil || n != 4 {
		t.Fatalf("keys older than the row: ended %d, %v, want 4", n, err)
	}
	f.expect("after the sweep", gone, http.StatusUnauthorized)

	again := f.keys("gone")
	if n, err := project.EndOrphanedCredentials(ctx, f.db); err != nil || n != 4 {
		t.Fatalf("keys an hour older than the row: ended %d, %v, want 4", n, err)
	}
	f.expect("after the second sweep", again, http.StatusUnauthorized)

	accountID := f.secret("stays", "/project/pa/service-accounts", `{"name":"ci","level":"read"}`)
	f.secret("stays", "/project/pa/service-accounts/"+accountID+"/access-tokens", `{"name":"ci","level":"read"}`)
	// Rows without a creation time are an integrator's or an older portal's: nothing is judged by age then.
	if _, err := f.db.C("users").SetFields(ctx, pgdoc.M{"sub": "stays"}, nil, []string{"createdAt"}); err != nil {
		t.Fatal(err)
	}
	if n, err := project.EndOrphanedCredentials(ctx, f.db); err != nil || n != 0 {
		t.Fatalf("keys of a person who is there: ended %d, %v", n, err)
	}
	f.expect("a person who is there", stays, http.StatusOK)
}

// The operator ends all keys of a person who stays, for example after the account was disabled in the identity provider.
func TestOperatorEndsAllKeysOfAPerson(t *testing.T) {
	f := newPersonFixture(t)
	gone, stays := f.keys("gone"), f.keys("stays")
	code, b := f.operate(http.MethodDelete, "/admin/user/"+f.id("gone")+"/credentials", "")
	if code != http.StatusOK || !strings.Contains(b, `"ended":4`) {
		t.Fatalf("end the keys: %d %s", code, b)
	}
	f.expect("ended", gone, http.StatusUnauthorized)
	f.expect("another person", stays, http.StatusOK)
	if code := f.bearer(f.session("gone"), http.MethodGet, "/account/details"); code != http.StatusOK {
		t.Errorf("session of the person: %d, want 200", code)
	}
	f.expect("new keys", f.keys("gone"), http.StatusOK)
	if code, _ := f.operate(http.MethodDelete, "/admin/user/absent/credentials", ""); code != http.StatusNotFound {
		t.Errorf("unknown user: %d, want 404", code)
	}
}
