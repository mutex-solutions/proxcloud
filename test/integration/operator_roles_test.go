//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/job"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const operatorRealm, operatorClient = "https://id.example.invalid/realms/operators", "console"

// operatorSite is the operator surface as an installed site has it: with an operator issuer.
type operatorSite struct {
	t      *testing.T
	db     *pgdoc.DB
	router *chi.Mux
}

func newOperatorSite(t *testing.T) *operatorSite {
	t.Helper()
	db, enc := freshPG(t), textcrypt.New("test-key")
	store := platformlife.NewStore(db, enc)
	if err := store.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-pve", "name": "lab", "type": "CLOUD", "config": pgdoc.M{"provider": "proxmox", "region": "lab", "importStorage": "templates"}})
	auditSvc := audit.NewService(audit.NewRepo(db), slog.Default())
	es := externalservice.NewService(externalservice.NewRepo(db), enc)
	h := admin.NewHandler(admin.NewRepo(db), nil, user.NewRepo(db), nil, pricing.NewRepo(db), billing.NewRepo(db), nil, nil, auditSvc, es, "", operatorRealm, operatorClient)
	h.SetPlatform(store)
	h.SetPVEIncidents(nil)
	h.SetCollectChecker(noCharges{})
	metalAPI := adminapi.NewHandler(db, nil, nil, es, auditSvc, "", "")
	metalAPI.SetMetalHosts(&metal.HostService{ReadOnly: true})
	h.SetMetalRoutes(metalAPI.MetalRoutes)
	r := chi.NewRouter()
	h.Routes(r)
	job.NewHandler(job.Runners{}, h.Require).Routes(r)
	sso.NewHandler(nil, nil, nil, "", h.Require).Routes(r)
	return &operatorSite{t: t, db: db, router: r}
}

type noCharges struct{}

func (noCharges) RecheckCollect(context.Context, string) (*pricing.CollectTransaction, error) {
	return nil, nil
}
func (noCharges) CloseCollect(context.Context, string) (*pricing.CollectTransaction, error) {
	return nil, nil
}

func (s *operatorSite) as(sub, email, method, path, body string) *httptest.ResponseRecorder {
	return doAdmin(s.router, &httpx.RequestContext{Sub: sub, Email: email, Issuer: operatorRealm, Azp: operatorClient}, method, path, body)
}

func (s *operatorSite) want(sub, method, path, body string, code int, has string) string {
	s.t.Helper()
	w := s.as(sub, sub+"@example.invalid", method, path, body)
	if w.Code != code || !strings.Contains(w.Body.String(), has) {
		s.t.Errorf("%s %s as %s: %d %s, want %d with %s", method, path, sub, w.Code, w.Body, code, has)
	}
	return w.Body.String()
}

// role stores a row as an earlier release did.
func (s *operatorSite) role(sub, role string) {
	s.t.Helper()
	mustInsert(s.t, s.db, "adminPermission", pgdoc.M{"_id": sub, "role": role, "pending": false})
}

func (s *operatorSite) dump(table string) string {
	s.t.Helper()
	rows := []pgdoc.M{}
	if err := s.db.C(table).Find(context.Background(), nil, &rows, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
		s.t.Fatal(err)
	}
	b, _ := json.Marshal(rows)
	return string(b)
}

func TestOperatorRoleDecidesWrites(t *testing.T) {
	s := newOperatorSite(t)
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "USER_DESK", "permissions": []string{"admin:user:*", "admin:tax:read"}})
	mustInsert(t, s.db, "users", pgdoc.M{"_id": "u1", "sub": "customer", "email": "customer@example.invalid"})
	roles := map[string]string{"vera": "VIEWER", "sam": "SUPPORT", "bill": "BILLING_ADMIN", "desk": "USER_DESK", "root": "SUPER_ADMIN"}
	for sub, role := range roles {
		s.role(sub, role)
	}
	writes := []struct {
		area, table, method, path, body string
		allowed                         string // beside a SUPER_ADMIN and an account without a row
	}{
		{"users", "users", http.MethodPut, "/admin/user/u1", `{"sub":"customer","email":"customer@example.invalid","firstName":"%s"}`, "desk"},
		{"billing", "taxRate", http.MethodPost, "/admin/tax", `{"name":"%s","level":"LEVEL1"}`, "bill"},
		{"providers", "externalResourceProvider", http.MethodPost, "/admin/external-resource-providers", `{"name":"%s","url":"https://x.example.invalid","externalServiceId":"svc-pve"}`, ""},
		{"platform", "platformInstallation", http.MethodPost, "/admin/platform/installations", platformBody("10.200.200.1", 2, 0), ""},
		{"settings", "platformConfiguration", http.MethodPost, "/admin/platform-configuration", `{"name":"%s"}`, ""},
		{"menu", "customMenuItem", http.MethodPost, "/admin/menu", `{"displayName":"%s"}`, ""},
		{"keys", "hmac_keys", http.MethodPost, "/admin/hmac-keys", `{"description":"%s"}`, ""},
		{"roles", "adminRole", http.MethodPost, "/admin/admin-roles", `{"name":"R_%s","permissions":["admin:tax:read"]}`, ""},
		{"operators", "adminPermission", http.MethodPost, "/admin/admin-permissions", `{"sub":"new-%s@example.invalid","role":"VIEWER"}`, ""},
	}
	for _, w := range writes {
		// A site runs one installation of a provider: the second caller who may is refused for that, not for a role.
		callers := []string{"vera", "sam", "bill", "desk", "root", "norow"}
		for _, sub := range callers {
			may := sub == "root" || sub == "norow" || sub == w.allowed
			before := s.dump(w.table)
			body := w.body
			if strings.Contains(body, "%s") {
				body = fmt.Sprintf(body, sub)
			}
			got := s.as(sub, sub+"@example.invalid", w.method, w.path, body)
			changed := s.dump(w.table) != before
			switch {
			case !may && (got.Code != http.StatusForbidden || changed || !strings.Contains(got.Body.String(), `"role":"`+roles[sub]+`"`)):
				t.Errorf("%s as %s: %d %s, changed %t, want a 403 that names the role and no change", w.area, sub, got.Code, got.Body, changed)
			case may && got.Code == http.StatusForbidden, sub == "root" && (got.Code != http.StatusOK || !changed):
				t.Errorf("%s as %s: %d %s, changed %t", w.area, sub, got.Code, got.Body, changed)
			}
		}
	}

	// What a VIEWER does see, so that the console works for them.
	s.want("vera", http.MethodGet, "/admin/me", "", 200, `"role":"VIEWER"`)
	s.want("vera", http.MethodGet, "/admin/init", "", 200, "")
	s.want("vera", http.MethodGet, "/admin/tax", "", 200, "")
	if me := s.want("desk", http.MethodGet, "/admin/me", "", 200, `"role":"USER_DESK"`); !strings.Contains(me, "admin:user:delete") || strings.Contains(me, "admin:bill:read") {
		t.Errorf("the custom role's permissions: %s", me)
	}
	s.want("norow", http.MethodGet, "/admin/me", "", 200, `"role":"SUPER_ADMIN"`)
	// Another client of the same realm, and the customers' realm, are no operators at all.
	for _, rc := range []*httpx.RequestContext{{Sub: "root", Issuer: operatorRealm, Azp: "other"}, {Sub: "root", Issuer: "https://id.example.invalid/realms/customers", Azp: operatorClient}} {
		if w := doAdmin(s.router, rc, http.MethodGet, "/admin/me", ""); w.Code != http.StatusForbidden {
			t.Errorf("%+v: %d", rc, w.Code)
		}
	}
	// An Admin API key stays what it was.
	if w := doAdmin(s.router, &httpx.RequestContext{SigV4KeyID: "pk1"}, http.MethodPost, "/admin/tax", `{"name":"key","level":"LEVEL1"}`); w.Code != http.StatusOK {
		t.Errorf("an Admin API key: %d %s", w.Code, w.Body)
	}

	// The audit log says which role acted. It is written in the background.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if ok, err := s.db.C("auditEvent").Exists(context.Background(), pgdoc.M{"actor.id": "bill", "actor.role": "BILLING_ADMIN"}); err != nil {
			t.Fatal(err)
		} else if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no audit event names the role of the actor")
		}
	}
}

func TestOperatorRoleThatCannotBeReadIs503(t *testing.T) {
	s := newOperatorSite(t)
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "TAXES", "permissions": []string{"admin:tax:*"}})
	s.role("vera", "VIEWER")
	s.role("tess", "TAXES")
	s.role("gone", "DELETED_ROLE")
	restore := unreadable(t, s.db, "adminPermission")
	for _, sub := range []string{"vera", "norow"} {
		s.want(sub, http.MethodPost, "/admin/tax", `{"name":"x","level":"LEVEL1"}`, 503, "Try again")
		s.want(sub, http.MethodGet, "/admin/me", "", 503, "Try again")
	}
	restore()
	restore = unreadable(t, s.db, "adminRole")
	s.want("tess", http.MethodGet, "/admin/tax", "", 503, "Try again")
	s.want("vera", http.MethodGet, "/admin/tax", "", 200, "")
	restore()
	s.want("tess", http.MethodPost, "/admin/tax", `{"name":"x","level":"LEVEL1"}`, 200, "")
	s.want("gone", http.MethodGet, "/admin/tax", "", 403, "DELETED_ROLE")
	s.want("gone", http.MethodGet, "/admin/me", "", 403, "")
}

// Two grants of one person stay two: a sign-in neither removes one nor changes a role, and the row that decided goes on deciding.
func TestOperatorSignInKeepsBothGrants(t *testing.T) {
	s := newOperatorSite(t)
	for name, roles := range map[string][2]string{
		"root": {"SUPER_ADMIN", "VIEWER"}, "vera": {"VIEWER", "SUPER_ADMIN"}, "sam": {"REVOKED", "ADMIN"}, "kim": {"ADMIN", "REVOKED"},
	} {
		address := name + "@example.invalid"
		s.role(name, roles[0])
		s.role(address, roles[1])
		code := 200
		if roles[0] == "REVOKED" {
			code = 403
		}
		for _, email := range []string{address, address, "changed-" + address} {
			if w := s.as(name, email, http.MethodGet, "/admin/me", ""); w.Code != code || code == 200 && !strings.Contains(w.Body.String(), `"role":"`+roles[0]+`"`) {
				t.Errorf("%s as %s: %d %s, want %s", name, email, w.Code, w.Body, roles[0])
			}
		}
		for i, id := range []string{name, address} {
			if ok, err := s.db.C("adminPermission").Exists(t.Context(), pgdoc.M{"_id": id, "role": roles[i]}); err != nil || !ok {
				t.Errorf("grant %s with %s after the sign-in: %t %v", id, roles[i], ok, err)
			}
		}
	}
}

// The address on a grant for an account ID is shown and gives nothing to another account that has it.
func TestOperatorAddressOnAnIDGrantIsNoGrant(t *testing.T) {
	s := newOperatorSite(t)
	const list, address = "/admin/admin-permissions", "shared@example.invalid"
	me := func(sub, email, want string) {
		t.Helper()
		code := 200
		if want == "" {
			code = 403
		}
		if w := s.as(sub, email, http.MethodGet, "/admin/me", ""); w.Code != code || code == 200 && !strings.Contains(w.Body.String(), `"role":"`+want+`"`) {
			t.Errorf("%s with %s: %d %s, want %q", sub, email, w.Code, w.Body, want)
		}
	}
	s.role("root", "SUPER_ADMIN")
	s.want("root", http.MethodPost, list, `{"sub":"ada","role":"SUPPORT"}`, 200, "")
	me("ada", address, "SUPPORT")
	// Another account with the address neither gets that role nor, without a row, everything. Its own row keeps the refusal
	// when its address or ada's role changes, until somebody gives it a role.
	me("other", address, "")
	me("other", "new@example.invalid", "")
	s.want("root", http.MethodPut, list+"/ada", `{"role":"SUPER_ADMIN"}`, 200, "")
	me("other", address, "")
	s.want("root", http.MethodGet, list, "", 200, `"other"`)
	// A grant to the address would not reach the refused account: the answer names it.
	s.want("root", http.MethodPost, list, `{"sub":"`+address+`","role":"VIEWER"}`, 400, "account other ")
	s.want("root", http.MethodPut, list+"/other", `{"role":"BILLING_ADMIN"}`, 200, `"sub":"other"`)
	me("other", address, "BILLING_ADMIN")
	me("ada", address, "SUPER_ADMIN")
	// With only rows of account IDs that hold a role, the address can be given one before the next account signs in.
	s.want("root", http.MethodPost, list, `{"sub":"`+address+`","role":"VIEWER"}`, 200, `"role":"VIEWER"`)
	me("third", address, "VIEWER")
	me("ada", address, "SUPER_ADMIN")
	me("other", address, "BILLING_ADMIN")
	// The revoke of one row ends the access of its account alone.
	s.want("root", http.MethodDelete, list+"/ada", "", 200, "")
	me("ada", address, "")
	me("third", address, "VIEWER")
	// An old row that an operator typed the address into is a grant to it.
	mustInsert(t, s.db, "adminPermission", pgdoc.M{"_id": "customer-id", "email": "typed@example.invalid", "role": "VIEWER"})
	me("typed", "typed@example.invalid", "VIEWER")
	me("typed", "changed@example.invalid", "VIEWER")
}

// Accounts that sign in at once under one address all stay tied to its row: one that got lost would hold everything as soon
// as its address changes.
func TestOperatorSignInsAtOnceAreAllKept(t *testing.T) {
	s := newOperatorSite(t)
	const address = "shared@example.invalid"
	s.role(address, "VIEWER")
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() { s.as(fmt.Sprint("op-", i), address, http.MethodGet, "/admin/me", "") })
	}
	wg.Wait()
	for i := range 24 {
		if w := s.as(fmt.Sprint("op-", i), fmt.Sprintf("new-%d@example.invalid", i), http.MethodGet, "/admin/me", ""); !strings.Contains(w.Body.String(), `"role":"VIEWER"`) {
			t.Errorf("op-%d with a new address: %d %s, want VIEWER", i, w.Code, w.Body)
		}
	}
}

// A change and a revoke take the row that was named, also when the person's other row sorts first and decides the sign-in.
func TestOperatorChangeTakesTheNamedRow(t *testing.T) {
	s := newOperatorSite(t)
	const list, address = "/admin/admin-permissions", "a@example.invalid"
	s.role("root", "SUPER_ADMIN")
	s.role(address, "SUPPORT")
	if w := s.as("kim", address, http.MethodGet, "/admin/me", ""); w.Code != 200 {
		t.Fatalf("sign-in: %d %s", w.Code, w.Body)
	}
	s.role("kim", "ADMIN")
	want := func(byID, byAddress string) {
		t.Helper()
		for id, role := range map[string]string{"kim": byID, address: byAddress} {
			if ok, err := s.db.C("adminPermission").Exists(t.Context(), pgdoc.M{"_id": id, "role": role}); err != nil || !ok {
				t.Errorf("%s has not %s: %v", id, role, err)
			}
		}
	}
	s.want("root", http.MethodPut, list+"/kim", `{"role":"BILLING_ADMIN"}`, 200, `"sub":"kim"`)
	want("BILLING_ADMIN", "SUPPORT")
	s.want("root", http.MethodDelete, list+"/kim", "", 200, "")
	want("REVOKED", "SUPPORT")
	s.want("root", http.MethodDelete, list+"/a%40example.invalid", "", 200, "")
	want("REVOKED", "REVOKED")
	if w := s.as("kim", address, http.MethodGet, "/admin/me", ""); w.Code != 403 {
		t.Errorf("both rows are revoked: %d %s", w.Code, w.Body)
	}
}

func TestOperatorGrantChangeRevoke(t *testing.T) {
	s := newOperatorSite(t)
	const list = "/admin/admin-permissions"
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "GATEKEEPER", "permissions": []string{"admin:permission:*", "admin:role:*", "admin:hmac_key:*", "admin:tax:read"}})
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "TAX_READER", "permissions": []string{"admin:tax:read"}})
	// A customer with the same address must not take the grant: customers live in another realm.
	mustInsert(t, s.db, "users", pgdoc.M{"sub": "customer-sub", "email": "vera@example.invalid"})
	s.role("root", "SUPER_ADMIN")

	// By e-mail address, before the first sign-in.
	s.want("root", http.MethodPost, list, `{"sub":" Vera@Example.invalid","role":"VIEWER"}`, 200, `"pending":true`)
	s.want("vera", http.MethodGet, "/admin/me", "", 200, `"role":"VIEWER"`)
	// The role is tied to the account: another address does not shake it off.
	if w := s.as("vera", "other@example.invalid", http.MethodGet, "/admin/me", ""); !strings.Contains(w.Body.String(), `"role":"VIEWER"`) {
		t.Errorf("with a new e-mail address: %s", w.Body)
	}
	// Nor does a new account with the old address.
	if w := s.as("vera-2", "vera@example.invalid", http.MethodGet, "/admin/me", ""); !strings.Contains(w.Body.String(), `"role":"VIEWER"`) {
		t.Errorf("with a new account: %s", w.Body)
	}
	// A second grant changes the row there is.
	s.want("root", http.MethodPost, list, `{"sub":"vera@example.invalid","role":"SUPPORT"}`, 200, `"role":"SUPPORT"`)
	s.want("root", http.MethodPost, list, `{"sub":"vera","role":"VIEWER"}`, 200, `"role":"VIEWER"`)
	if n, err := s.db.C("adminPermission").Count(context.Background(), nil); err != nil || n != 2 {
		t.Errorf("%d rows, %v, want root's and vera's", n, err)
	}
	// By account ID.
	s.want("root", http.MethodPost, list, `{"sub":"kim","role":"GATEKEEPER"}`, 200, "")
	s.want("kim", http.MethodGet, "/admin/me", "", 200, `"role":"GATEKEEPER"`)
	s.want("root", http.MethodPost, list, `{"sub":"x@example.invalid","role":"NOPE"}`, 400, "NOPE")
	s.want("root", http.MethodPost, list, `{"sub":"x@example.invalid","role":""}`, 400, "")
	s.want("root", http.MethodPost, list, `{"sub":" ","role":"VIEWER"}`, 400, "")
	// Two people in one entry fit nobody: both would go on with every permission.
	for _, two := range []string{"a@b.example, d@e.example", "a@b.example,d@e.example", "a@b.example;d@e.example", "a@b.example d@e.example", `a\tb`} {
		s.want("root", http.MethodPost, list, `{"sub":"`+two+`","role":"VIEWER"}`, 400, "one person")
	}

	// Nobody changes their own row, by whatever name.
	for _, id := range []string{"kim", "KIM@example.invalid"} {
		s.want("kim", http.MethodPost, list, `{"sub":"`+id+`","role":"TAX_READER"}`, 400, "your own role")
	}
	s.want("vera", http.MethodPut, list+"/vera%40example.invalid", `{"role":"SUPER_ADMIN"}`, 403, "admin:permission:manage")
	s.want("kim", http.MethodPut, list+"/kim", `{"role":"TAX_READER"}`, 400, "your own role")
	s.want("kim", http.MethodDelete, list+"/kim", "", 400, "your own admin access")
	s.want("norow", http.MethodPost, list, `{"sub":"norow@example.invalid","role":"VIEWER"}`, 400, "your own role")

	// Nobody gives, changes or takes away more than they hold.
	s.role("tom", "TAX_READER")
	s.role("ada", "ADMIN")
	s.want("ada", http.MethodGet, "/admin/me", "", 200, `"role":"ADMIN"`)
	before := s.dump("adminPermission") + s.dump("adminRole") + s.dump("hmac_keys")
	s.want("kim", http.MethodPut, list+"/tom", `{"role":"VIEWER"}`, 403, "no more than your own")
	s.want("kim", http.MethodPut, list+"/root", `{"role":"TAX_READER"}`, 403, "no more than your own")
	s.want("kim", http.MethodDelete, list+"/root", "", 403, "no more than your own")
	s.want("kim", http.MethodPost, list, `{"sub":"root","role":"TAX_READER"}`, 403, "no more than your own")
	s.want("kim", http.MethodPost, list, `{"sub":"owner@example.invalid","role":"TAX_READER"}`, 403, "no more than your own")
	s.want("kim", http.MethodPost, "/admin/admin-roles", `{"name":"ALL","permissions":["admin:tax:*"]}`, 403, "admin:tax:manage")
	s.want("kim", http.MethodPost, "/admin/admin-roles", `{"name":"ALL","permissions":["*"]}`, 403, "")
	s.want("kim", http.MethodPost, "/admin/hmac-keys", `{}`, 403, "every permission")
	s.want("ada", http.MethodPost, "/admin/hmac-keys", `{}`, 403, "every permission")
	if after := s.dump("adminPermission") + s.dump("adminRole") + s.dump("hmac_keys"); after != before {
		t.Errorf("a refused change was made:\n%s\n%s", before, after)
	}
	var own pgdoc.M
	if _, err := s.db.C("adminRole").FindOne(context.Background(), pgdoc.M{"name": "GATEKEEPER"}, &own); err != nil {
		t.Fatal(err)
	}
	s.want("kim", http.MethodPut, fmt.Sprintf("/admin/admin-roles/%v", own["_id"]), `{"permissions":["admin:permission:*","admin:bill:manage"]}`, 403, "admin:bill:manage")
	s.want("kim", http.MethodPost, "/admin/admin-roles", `{"name":"REVOKED","permissions":["admin:tax:read"]}`, 400, "reserved")
	s.want("kim", http.MethodDelete, list+"/tom", "", 200, "")

	// A revoked operator has nothing, not everything, whatever they sign in with.
	s.want("root", http.MethodDelete, list+"/vera%40example.invalid", "", 200, "")
	for _, at := range [][2]string{{"vera", "vera@example.invalid"}, {"vera", "other@example.invalid"}, {"vera-3", "VERA@example.invalid"}} {
		for _, path := range []string{"/admin/me", "/admin/init", "/admin/tax", "/admin/job/cloud-resource"} {
			if w := s.as(at[0], at[1], http.MethodGet, path, ""); w.Code != http.StatusForbidden {
				t.Errorf("a revoked operator (%s, %s) on %s: %d %s", at[0], at[1], path, w.Code, w.Body)
			}
		}
	}
	s.want("root", http.MethodGet, list, "", 200, `"role":"REVOKED"`)
	s.want("root", http.MethodPost, list, `{"sub":"vera@example.invalid","role":"VIEWER"}`, 200, "")
	s.want("vera", http.MethodGet, "/admin/me", "", 200, `"role":"VIEWER"`)
	// Somebody who is not in the list cannot be revoked: a success would leave them everything.
	s.want("root", http.MethodDelete, list+"/norow", "", 404, "norow")
}

// Who may give operators a role reads the roles to choose from, without admin:role:read. Who only sees the operators does not.
func TestOperatorManagerReadsTheRoles(t *testing.T) {
	s := newOperatorSite(t)
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "STAFF", "permissions": []string{"admin:permission:*"}})
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "LOOKS", "permissions": []string{"admin:permission:read"}})
	s.role("kim", "STAFF")
	s.role("lou", "LOOKS")
	s.want("kim", http.MethodGet, "/admin/admin-roles", "", 200, `"STAFF"`)
	s.want("kim", http.MethodPost, "/admin/admin-roles", `{"name":"MORE","permissions":["admin:permission:read"]}`, 403, "admin:role:")
	s.want("lou", http.MethodGet, "/admin/admin-roles", "", 403, "admin:role:read")
}

// Every operator route asks for a permission: a role with one unrelated permission gets through none, and a role that only
// reads writes nothing. The routes are those that are registered, so a new one is in this test by itself.
func TestEveryAdminRouteAsksForAPermission(t *testing.T) {
	s := newOperatorSite(t)
	mustInsert(t, s.db, "adminRole", pgdoc.M{"name": "UNRELATED", "permissions": []string{"admin:stats:read"}})
	s.role("una", "UNRELATED")
	s.role("vera", "VIEWER")
	open := map[string]bool{
		"GET /admin/me": true, "GET /admin/init": true, // any operator: the console needs them to start
		"GET /admin/stats":                            true, // the one permission of UNRELATED
		"GET /admin/onboarding/status":                true, // public (pkg/auth)
		"GET /admin/billing/configuration/countries":  true,
		"GET /admin/billing/configuration/currencies": true,
	}
	reads := map[string]bool{ // a POST that changes nothing
		"POST /admin/service/proxmox/auth":                                         true,
		"POST /admin/service/{id}/bulk-attach/preview":                             true,
		"POST /admin/integrations/healthcheck":                                     true,
		"POST /admin/integrations/healthcheck/{id}":                                true,
		"POST /admin/pdf-templates/{id}/download":                                  true,
		"POST /admin/pdf-templates/{id}/preview":                                   true,
		"POST /admin/external-resource-providers/{id}/test/billing-resources":      true,
		"POST /admin/external-resource-providers/{id}/test/billing-resource-types": true,
	}
	param := regexp.MustCompile(`\{[^}]+\}|\*`)
	code := func(sub, method, path string) (got string) {
		defer func() {
			if p := recover(); p != nil {
				got = fmt.Sprintf("ran the handler: %v", p)
			}
		}()
		w := s.as(sub, sub+"@example.invalid", method, path, `{"items":["flavors"]}`)
		if w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "permission") {
			return ""
		}
		return fmt.Sprintf("%d %s", w.Code, w.Body)
	}
	n, walked := 0, map[string]bool{}
	err := chi.Walk(s.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*/", "/")
		if !strings.HasPrefix(route, "/admin/") {
			return nil
		}
		n++
		walked[strings.TrimSuffix(route, "/")] = true
		name, path := method+" "+strings.TrimSuffix(route, "/"), param.ReplaceAllString(route, "x1")
		if got := code("una", method, path); got != "" && !open[name] {
			t.Errorf("%s asks for no permission: %s", name, got)
		}
		if method != http.MethodGet && !reads[name] {
			if got := code("vera", method, path); got != "" {
				t.Errorf("%s lets a VIEWER in: %s", name, got)
			}
		}
		return nil
	})
	if err != nil || n < 350 {
		t.Fatalf("walked %d routes: %v", n, err)
	}
	// The route table of the whole API names every operator route, also one that another package registers.
	table, err := os.ReadFile("../../internal/server/testdata/project_token_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`(?m)^/api/v1(/admin/\S+)`).FindAllStringSubmatch(string(table), -1) {
		if !walked[strings.TrimSuffix(m[1], "/")] {
			t.Errorf("%s is not in this test: register its handler in newOperatorSite", m[1])
		}
	}
}
