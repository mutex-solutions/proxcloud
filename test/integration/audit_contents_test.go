//go:build integration

package integration

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/catalog"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/feature"
	"github.com/mutex-solutions/proxcloud/internal/platform/job"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/projectinvite"
	"github.com/mutex-solutions/proxcloud/internal/platform/promotion"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/server"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// operatorLog is the operator console's API over a database, and what its audit log says.
type operatorLog struct {
	t      *testing.T
	db     *pgdoc.DB
	h      *admin.Handler
	router *chi.Mux
	seen   int
}

func newOperatorLog(t *testing.T, db *pgdoc.DB, funds *settlingGateway) *operatorLog {
	t.Helper()
	as := audit.NewService(audit.NewRepo(db), nil)
	l := &operatorLog{t: t, db: db, router: chi.NewRouter()}
	l.h = admin.NewHandler(admin.NewRepo(db), nil, user.NewRepo(db), funds, pricing.NewRepo(db), billing.NewRepo(db), nil, nil, as, nil, "", operatorRealm, operatorClient)
	l.h.SetCollectChecker(funds)
	l.h.Routes(l.router)
	return l
}

func (l *operatorLog) request(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	return r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "ops", Issuer: operatorRealm, Azp: operatorClient}))
}

func (l *operatorLog) call(method, path, body string, code int) {
	l.t.Helper()
	l.serve(l.request(method, path, body), code)
}

func (l *operatorLog) serve(r *http.Request, code int) {
	l.t.Helper()
	w := httptest.NewRecorder()
	l.router.ServeHTTP(w, r)
	if w.Code != code {
		l.t.Fatalf("%s %s: %d %s, want %d", r.Method, r.URL, w.Code, w.Body, code)
	}
}

// next waits for the one event written since the last call.
func (l *operatorLog) next() audit.AuditEvent {
	l.t.Helper()
	l.seen++
	var events []audit.AuditEvent
	for deadline := time.Now().Add(5 * time.Second); len(events) < l.seen && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if events, err = audit.NewRepo(l.db).QueryAll(l.t.Context(), audit.Filter{RequestInterface: audit.InterfaceAdminArea, Operator: true}, 100); err != nil {
			l.t.Fatal(err)
		}
	}
	if len(events) != l.seen {
		l.t.Fatalf("%d operator events, want %d: %+v", len(events), l.seen, events)
	}
	if ev := events[0]; ev.Actor == nil || ev.Actor.ID != "ops" { // newest first
		l.t.Fatalf("actor of %+v", ev)
	}
	return events[0]
}

func (l *operatorLog) want(action, resource, id string) audit.AuditEvent {
	l.t.Helper()
	ev := l.next()
	if ev.Action != action || ev.ResourceType != resource || ev.ResourceID != id {
		l.t.Errorf("event %s %s %q, want %s %s %q", ev.Action, ev.ResourceType, ev.ResourceID, action, resource, id)
	}
	return ev
}

// settlingGateway is a gateway where every payment went through.
type settlingGateway struct{ db *pgdoc.DB }

func (g settlingGateway) settle(ctx context.Context, table, id string) error {
	_, err := g.db.C(table).SetByID(ctx, id, pgdoc.M{"status": "SUCCESS"}, nil)
	return err
}

func (g settlingGateway) ProcessAddFunds(ctx context.Context, id string) (*billing.AccountCreditTransaction, error) {
	return &billing.AccountCreditTransaction{ID: id, Status: "SUCCESS"}, g.settle(ctx, "accountCreditTransaction", id)
}

func (g settlingGateway) RecheckCollect(ctx context.Context, id string) (*pricing.CollectTransaction, error) {
	return &pricing.CollectTransaction{ID: id, Status: pricing.CollectTransactionStatusSuccess}, g.settle(ctx, "collectTransaction", id)
}

func (settlingGateway) RefundFunds(context.Context, string) (*billing.AccountCreditTransaction, error) {
	return nil, errors.New("not here")
}

func (settlingGateway) ProcessBankTransfer(context.Context, string, string, string) (*billing.AccountCreditTransaction, error) {
	return nil, errors.New("not here")
}

func (settlingGateway) CloseCollect(context.Context, string) (*pricing.CollectTransaction, error) {
	return nil, errors.New("not here")
}

// Names in the log are the customers' own, and a spreadsheet runs a cell that begins like a formula.
func TestAuditExportsHoldNoFormula(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner})
	as := audit.NewService(audit.NewRepo(f.db), nil)
	ev := audit.ClientUserEvent("owner", "=1+1")
	ev.OrganizationID, ev.Action, ev.ResourceDisplayName = orgID, audit.ActionUpdate, "@SUM(1),2"
	if err := as.Log(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	org.NewAuditHandler(f.orgSvc, f.orgPolicy, user.NewRepo(f.db), as).Routes(f.router)
	_, customer := f.do("owner", http.MethodGet, "/organizations/"+orgID+"/audit/export", "")
	w := httptest.NewRecorder()
	l := newOperatorLog(t, f.db, &settlingGateway{f.db})
	l.router.ServeHTTP(w, l.request(http.MethodGet, "/admin/audit/export", ""))
	for who, body := range map[string]string{"organization": customer, "operator": w.Body.String()} {
		rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\ufeff"))).ReadAll()
		if err != nil || len(rows) != 2 {
			t.Fatalf("%s: %v %q", who, err, body)
		}
		if rows[1][6] != "'@SUM(1),2" || rows[1][7] != "'=1+1" {
			t.Errorf("%s: %q", who, rows[1])
		}
	}
}

func TestOrganizationAuditIncludesNativeVault(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner})
	otherID := f.org("other", map[string]string{"owner": rbac.RoleOwner})
	as := audit.NewService(audit.NewRepo(f.db), nil)
	// Use the persisted interface strings to cover events written before the fix.
	for _, event := range []struct{ requestInterface, outcome string }{
		{"CLIENT_AREA", audit.OutcomeFailure},
		{"VAULT_APP", audit.OutcomeFailure},
		{"VAULT_NATIVE", audit.OutcomeFailure},
		{"VAULT_NATIVE", "INTENT"},
		{"ADMIN_AREA", audit.OutcomeFailure},
		{"SYSTEM_JOB", audit.OutcomeFailure},
		{"USER_ACCOUNT", audit.OutcomeFailure},
	} {
		for _, id := range []string{orgID, otherID} {
			if err := as.Log(t.Context(), audit.AuditEvent{
				OrganizationID: id, RequestInterface: event.requestInterface, EventContext: audit.ContextProject,
				ResourceType: "VAULT", Action: audit.ActionUpdate, Outcome: event.outcome,
				InternalReason: "operator diagnostic",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	all := []string{"CLIENT_AREA FAILURE", "VAULT_APP FAILURE", "VAULT_NATIVE FAILURE", "VAULT_NATIVE INTENT"}
	intent := []string{"VAULT_NATIVE INTENT"}
	for _, tc := range []struct {
		endpoint string
		want     []string
	}{
		{"/audit?resourceType=VAULT", all},
		{"/audit/export?resourceType=VAULT&format=json", all},
		{"/audit?resourceType=VAULT&outcome=INTENT", intent},
		{"/audit/export?resourceType=VAULT&format=json&outcome=INTENT", intent},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			code, body := f.do("owner", http.MethodGet, "/organizations/"+orgID+tc.endpoint, "")
			if code != http.StatusOK {
				t.Fatalf("status %d, want %d", code, http.StatusOK)
			}
			var events []audit.AuditEvent
			dst := any(&events)
			if strings.HasPrefix(tc.endpoint, "/audit?") {
				dst = &struct {
					Data *[]audit.AuditEvent `json:"data"`
				}{Data: &events}
			}
			if err := json.Unmarshal([]byte(body), dst); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, ev := range events {
				if ev.OrganizationID != orgID || ev.InternalReason != "" {
					t.Fatalf("event %s crossed the organization or operator visibility boundary", ev.ID)
				}
				got = append(got, ev.RequestInterface+" "+ev.Outcome)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("interface/outcome pairs = %v, want %v", got, tc.want)
			}
		})
	}
}

// The custom info of a person is read with every read of the person, so it has a size: the key, the value and the entries.
func TestCustomInfoHasLimits(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "users", pgdoc.M{"_id": "user-1", "sub": "u1", "email": "a@example.invalid"})
	r := chi.NewRouter()
	account.NewHandler(user.NewRepo(db), audit.NewService(audit.NewRepo(db), nil), db.C("client_api_keys")).Routes(r)
	set := func(key, value string, want int) {
		t.Helper()
		if w := doAdmin(r, &httpx.RequestContext{Sub: "u1", Issuer: "i"}, http.MethodPost, "/user/custom-info/"+key+"?value="+value, ""); w.Code != want {
			t.Errorf("a key of %d and a value of %d bytes: %d %s, want %d", len(key), len(value), w.Code, w.Body, want)
		}
	}
	set("k", strings.Repeat("v", 1001), http.StatusBadRequest)
	set(strings.Repeat("k", 101), "v", http.StatusBadRequest)
	set(strings.Repeat("k", 100), strings.Repeat("v", 1000), http.StatusOK)
	for i := 1; i < user.MaxCustomInfo; i++ {
		set(fmt.Sprint("key", i), "v", http.StatusOK)
	}
	set("one-more", "v", http.StatusConflict)
	set("key1", "changed", http.StatusOK)

	// What an older version stored past the limit stays: it can be changed and removed.
	many := pgdoc.M{"long": strings.Repeat("v", 5000)}
	for i := range 2 * user.MaxCustomInfo {
		many[fmt.Sprint("key", i)] = "v"
	}
	if _, err := db.C("users").SetByID(t.Context(), "user-1", pgdoc.M{"customInfo": many}, nil); err != nil {
		t.Fatal(err)
	}
	set("long", "short", http.StatusOK)
	set("one-more", "v", http.StatusConflict)
	if w := doAdmin(r, &httpx.RequestContext{Sub: "u1", Issuer: "i"}, http.MethodDelete, "/user/custom-info/key1", ""); w.Code != http.StatusOK {
		t.Errorf("remove: %d %s", w.Code, w.Body)
	}
}

func TestTokensAndCustomInfoAreInThePersonsSecurityLog(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "users", pgdoc.M{"_id": "user-1", "sub": "u1", "email": "a@example.invalid"})
	r := chi.NewRouter()
	account.NewHandler(user.NewRepo(db), audit.NewService(audit.NewRepo(db), nil), db.C("client_api_keys")).Routes(r)
	rc := &httpx.RequestContext{Sub: "u1", Issuer: "i"}
	call := func(method, path string) {
		t.Helper()
		if w := doAdmin(r, rc, method, path, ""); w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
	}
	call(http.MethodPost, "/user/api-keys")
	var key struct {
		ID string `json:"id"`
	}
	if found, err := db.C("client_api_keys").FindOne(t.Context(), pgdoc.M{"sub": "u1"}, &key); err != nil || !found {
		t.Fatal(found, err)
	}
	call(http.MethodDelete, "/user/api-keys/"+key.ID)
	call(http.MethodPost, "/user/custom-info/team?value=a")
	call(http.MethodDelete, "/user/custom-info/team")

	var events []audit.AuditEvent
	for deadline := time.Now().Add(5 * time.Second); len(events) < 4 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if events, err = audit.NewRepo(db).QueryAll(t.Context(), audit.Filter{ActorID: "u1", RequestInterface: audit.InterfaceUserAccount}, 10); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]int{}
	for _, ev := range events {
		got[ev.Action+" "+ev.ResourceType+" "+ev.ResourceID]++
	}
	if len(events) != 4 || got["CREATE API_KEY "+key.ID] != 1 || got["DELETE API_KEY "+key.ID] != 1 || got["UPDATE USER user-1"] != 2 {
		t.Errorf("security log: %v", got)
	}
}

func TestOperatorEventsNameWhatWasDone(t *testing.T) {
	db := freshPG(t)
	l := newOperatorLog(t, db, &settlingGateway{db})

	mustInsert(t, db, "users", pgdoc.M{"_id": "u-alice", "sub": "alice", "email": "alice@example.invalid"})
	cred := pgdoc.NewID()
	mustInsert(t, db, "userCredential", pgdoc.M{"_id": cred, "sub": "alice", "type": "OTP"})
	l.call(http.MethodDelete, "/admin/user-management/credentials/"+cred+"?sub=alice", "", http.StatusOK)
	if ev := l.want(audit.ActionDelete, "USER", cred); ev.ResourceMetadata["sub"] != "alice" {
		t.Errorf("credential delete: %v", ev.ResourceMetadata)
	}
	l.call(http.MethodPut, "/admin/user-management/password?sub=alice", `{"newPassword":"n3w-Password"}`, http.StatusOK)
	l.want(audit.ActionUpdate, "USER", "alice")

	cat, g1, g2 := pgdoc.NewID(), pgdoc.NewID(), pgdoc.NewID()
	mustInsert(t, db, "imageCategory", pgdoc.M{"_id": cat, "name": "Linux"})
	mustInsert(t, db, "imageGroup", pgdoc.M{"_id": g1, "name": "Debian", "categoryId": cat})
	mustInsert(t, db, "imageGroup", pgdoc.M{"_id": g2, "name": "Ubuntu", "categoryId": cat})
	l.call(http.MethodDelete, "/admin/images/categories/"+cat, "", http.StatusOK)
	gone := map[string]any{}
	for _, c := range l.want(audit.ActionDelete, "IMAGE_CATEGORY", cat).Changes {
		gone[c.Field] = c.OldValue
	}
	if len(gone) != 2 || gone["groups."+g1] != "Debian" || gone["groups."+g2] != "Ubuntu" {
		t.Errorf("deleted groups: %v", gone)
	}

	// A re-check is a GET that can settle a payment. One that finds nothing new is no event.
	for table, route := range map[string]string{"accountCreditTransaction": "account-credit-transactions", "collectTransaction": "collect-transactions"} {
		id := pgdoc.NewID()
		mustInsert(t, db, table, pgdoc.M{"_id": id, "status": "PENDING"})
		for range 2 {
			l.call(http.MethodGet, "/admin/"+route+"/"+id+"/sync", "", http.StatusOK)
		}
		ev := l.want(audit.ActionUpdate, strings.ToUpper(strings.ReplaceAll(strings.TrimSuffix(route, "s"), "-", "_")), id)
		if len(ev.Changes) != 1 || ev.Changes[0] != (audit.PropertyChange{Field: "status", OldValue: "PENDING", NewValue: "SUCCESS"}) {
			t.Errorf("%s: %+v", route, ev.Changes)
		}
	}
}

func TestOperatorEventsRecordTheAddressTheProxySaw(t *testing.T) {
	db := freshPG(t)
	l := newOperatorLog(t, db, &settlingGateway{db})
	mustInsert(t, db, "users", pgdoc.M{"_id": "u-alice", "sub": "alice", "email": "alice@example.invalid"})
	for _, c := range []struct{ peer, forwarded, want string }{
		{"10.0.0.5:443", "1.2.3.4, 10.0.0.7", "10.0.0.7"},
		{"203.0.113.9:443", "1.2.3.4", "203.0.113.9"},
		{"[fd00::1]:443", "", "fd00::1"},
	} {
		r := l.request(http.MethodPut, "/admin/user-management/password?sub=alice", `{"newPassword":"n3w-Password"}`)
		r.RemoteAddr = c.peer
		if c.forwarded != "" {
			r.Header.Set("X-Forwarded-For", c.forwarded)
		}
		l.serve(r, http.StatusOK)
		if got := l.next().Actor.IPAddress; got != c.want {
			t.Errorf("peer %s, forwarded %q: recorded %q, want %q", c.peer, c.forwarded, got, c.want)
		}
	}
}

func TestOperatorMemberEventsNameTheAction(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner})
	pid := f.newProject(orgID, map[string]string{"owner": "OWNER"})
	for _, sub := range []string{"mia", "max"} {
		mustInsert(t, f.db, "users", pgdoc.M{"_id": "u-" + sub, "sub": sub, "email": sub + "@example.invalid"})
	}
	l := newOperatorLog(t, f.db, &settlingGateway{f.db})
	l.h.SetInviteToProject(func(_ context.Context, _ *user.User, email, _ string) error {
		if strings.HasPrefix(email, "max") {
			return errors.New("refused")
		}
		return nil
	})
	member := "/admin/organizations/" + orgID + "/member"
	l.call(http.MethodPost, member, `{"userId":"u-mia","role":"MEMBER"}`, http.StatusOK)
	l.want(audit.ActionAddMember, "ORGANIZATION", orgID)
	l.call(http.MethodPut, member+"/mia/role", `{"role":"MEMBER"}`, http.StatusOK) // the role they have: no event
	l.call(http.MethodPut, member+"/mia/role", `{"role":"ADMIN"}`, http.StatusOK)
	l.want(audit.ActionChangeRole, "ORGANIZATION", orgID)
	l.call(http.MethodPost, "/admin/projects/manage", `{"userId":"u-mia","projectId":"`+pid+`","role":"MEMBER"}`, http.StatusOK)
	l.want(audit.ActionAddMember, "PROJECT", pid)
	l.call(http.MethodPost, "/admin/projects/manage/remove", `{"projectId":"`+pid+`","sub":"mia"}`, http.StatusOK)
	l.want(audit.ActionRemoveMember, "PROJECT", pid)
	l.call(http.MethodDelete, member+"/owner", "", http.StatusBadRequest)
	l.call(http.MethodDelete, member+"/mia", "", http.StatusOK)
	l.want(audit.ActionRemoveMember, "ORGANIZATION", orgID)
	l.call(http.MethodDelete, member+"/mia", "", http.StatusOK) // nobody left to remove: no event

	invite := func(ids string) {
		t.Helper()
		l.call(http.MethodPost, "/admin/projects/manage/invite", `{"projectId":"`+pid+`","userIds":[`+ids+`]}`, http.StatusOK)
	}
	invite(`"u-max"`) // nobody invited: no event
	invite(`"u-mia","u-max","no-such"`)
	invited := map[string]any{}
	for _, c := range l.want(audit.ActionInvite, "PROJECT", "").Changes {
		invited[c.Field] = c.NewValue
	}
	if fmt.Sprint(invited["invited"]) != `["u-mia"]` || invited["projectId"] != pid {
		t.Errorf("invited: %v", invited)
	}
}

// As on the customer console, a person removed from an organization that requires single sign-on loses their tokens when
// the rule covers them, and one it merely added keeps them.
func TestOperatorRemovalEndsTokensUnderRequiredSSO(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	e.verified(t, id, "acme.test")
	e.configure(t, id, func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"owner"} })
	l := newOperatorLog(t, e.db, &settlingGateway{e.db})
	l.h.SetMemberRemovedHook(e.svc.OnMemberRemoved)
	api := adminapi.NewHandler(e.db, e.orgs, e.users, nil, audit.NewService(audit.NewRepo(e.db), nil), "", "")
	api.SetMemberRemovedHook(e.svc.OnMemberRemoved)
	apiRouter := chi.NewRouter()
	api.Routes(apiRouter)

	for route, remove := range map[string]func(sub string){
		"operator console": func(sub string) {
			l.call(http.MethodDelete, "/admin/organizations/"+id+"/member/"+sub, "", http.StatusOK)
		},
		"Admin API": func(sub string) {
			path := "/organizations/" + id + "/members/" + sub
			if w := doAdmin(apiRouter, &httpx.RequestContext{SigV4KeyID: "pk-test"}, http.MethodDelete, path, ""); w.Code != http.StatusNoContent {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body)
			}
		},
	} {
		for sub, want := range map[string]int64{"staff": 0, "guest": 1} {
			email := map[string]string{"staff": "s@acme.test", "guest": "g@other.test"}[sub]
			if _, err := e.users.FromClaims(ctx, user.Claims{Sub: sub, Email: email, EmailVerified: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.orgs.AddMember(ctx, id, sub, rbac.RoleMember); err != nil {
				t.Fatal(err)
			}
			if _, err := e.db.C("client_api_keys").DeleteMany(ctx, pgdoc.M{"sub": sub}); err != nil {
				t.Fatal(err)
			}
			mustInsert(t, e.db, "client_api_keys", pgdoc.M{"sub": sub, "secretKey": "x"})
			remove(sub)
			if n, err := e.db.C("client_api_keys").Count(ctx, pgdoc.M{"sub": sub}); err != nil || n != want {
				t.Errorf("%s, %s: %d tokens left, want %d (%v)", route, sub, n, want, err)
			}
		}
	}
}

// changes is the event's changes by field.
func changes(ev audit.AuditEvent) map[string]audit.PropertyChange {
	out := map[string]audit.PropertyChange{}
	for _, c := range ev.Changes {
		out[c.Field] = c
	}
	return out
}

func TestOperatorEventsNameTheResource(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner})
	l := newOperatorLog(t, f.db, &settlingGateway{f.db})

	roles := "/admin/organizations/" + orgID + "/roles"
	l.call(http.MethodPost, roles, `{"name":"AUDITOR","permissions":["organization:audit"]}`, http.StatusOK)
	var role struct {
		ID string `json:"id"`
	}
	if found, err := f.db.C("roleDefinition").FindOne(t.Context(), pgdoc.M{"name": "AUDITOR"}, &role); err != nil || !found {
		t.Fatal(found, err)
	}
	if c := changes(l.want(audit.ActionCreate, audit.ResourceOrganizationRole, role.ID)); c["name"].NewValue != "AUDITOR" || c["permissions"].NewValue != `["organization:audit"]` {
		t.Errorf("role create: %v", c)
	}
	l.call(http.MethodPut, roles+"/"+role.ID, `{"description":"reads"}`, http.StatusOK)
	if c := changes(l.want(audit.ActionUpdate, audit.ResourceOrganizationRole, role.ID)); len(c) != 1 || c["description"].NewValue != "reads" {
		t.Errorf("role update: %v", c)
	}
	l.call(http.MethodDelete, roles+"/"+role.ID, "", http.StatusOK)
	ev := l.want(audit.ActionDelete, audit.ResourceOrganizationRole, role.ID)
	if c := changes(ev); c["name"].OldValue != "AUDITOR" || c["permissions"].OldValue != `["organization:audit"]` || c["organizationId"].OldValue != orgID {
		t.Errorf("role delete: %v", c)
	}

	// The profile made for an organization that has none; the repeat makes nothing.
	if _, err := f.db.C("organization").SetByID(t.Context(), orgID, nil, []string{"billingProfileId"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		l.call(http.MethodPost, "/admin/organizations/"+orgID+"/billing-profile", "", http.StatusOK)
	}
	var o struct {
		BillingProfileID string `json:"billingProfileId"`
	}
	if _, err := f.db.C("organization").Get(t.Context(), orgID, &o); err != nil {
		t.Fatal(err)
	}
	l.want(audit.ActionCreate, "BILLING_PROFILE", o.BillingProfileID)

	pid := f.newProject(orgID, map[string]string{"owner": "OWNER"})
	l.h.SetProjectCloudOps(&admin.ProjectCloudOps{CanDelete: func(context.Context, string) error { return nil }})
	for range 2 { // scheduled already: no event
		l.call(http.MethodDelete, "/admin/project/"+pid, "", http.StatusOK)
	}
	l.want(audit.ActionDelete, audit.ResourceProject, pid)
	l.call(http.MethodDelete, "/admin/project/"+pid+"/cancel", "", http.StatusOK)
	if c := changes(l.want(audit.ActionCancelDeletion, audit.ResourceProject, pid)); c["status"].OldValue != project.StatusScheduledForDeletion || c["status"].NewValue != project.StatusEnabled {
		t.Errorf("cancelled deletion: %v", c)
	}
}

func TestOperatorEventsHoldTheAmounts(t *testing.T) {
	db := freshPG(t)
	l := newOperatorLog(t, db, &settlingGateway{db})
	for route, table := range map[string]string{
		"account-credit-transactions": "accountCreditTransaction",
		"collect-transactions":        "collectTransaction",
		"credit-card-transaction":     "creditCardTransaction",
	} {
		id := pgdoc.NewID()
		kind := strings.ToUpper(strings.ReplaceAll(strings.TrimSuffix(route, "s"), "-", "_"))
		mustInsert(t, db, table, pgdoc.M{"_id": id, "status": "PENDING", "currency": "EUR", "amount": "10.50", "orderId": "o1",
			"metadata": pgdoc.M{"client_secret": "never-in-the-log", "customerId": "cus-1"}})
		l.call(http.MethodPut, "/admin/"+route+"/"+id, `{"status":"PENDING","currency":"EUR","amount":25}`, http.StatusOK)
		updated := l.want(audit.ActionUpdate, kind, id)
		if c := changes(updated)["amount"]; c.OldValue != "10.50" || c.NewValue != "25" {
			t.Errorf("%s update: %+v", route, updated.Changes)
		}
		l.call(http.MethodDelete, "/admin/"+route+"/"+id, "", http.StatusOK)
		deleted := l.want(audit.ActionDelete, kind, id)
		if c := changes(deleted); c["amount"].OldValue != "25" || c["orderId"].OldValue != "o1" {
			t.Errorf("%s delete: %+v", route, deleted.Changes)
		}
		if strings.Contains(fmt.Sprint(updated.Changes, deleted.Changes), "never-in-the-log") {
			t.Errorf("%s: a payment secret is in the log", route)
		}
	}
	for route, c := range map[string]struct{ table, kind, field string }{
		"account-credit":      {"accountCredit", "ACCOUNT_CREDIT", "amount"},
		"promotional-credits": {"promotionalCredit", "PROMOTIONAL_CREDIT", "amount"},
		"bill":                {"bill", "BILL", "total"},
		"savings-contracts":   {"savingsContract", "SAVINGS_CONTRACT", "total"},
	} {
		id := pgdoc.NewID()
		mustInsert(t, db, c.table, pgdoc.M{"_id": id, c.field: "10.50", "billingProfileId": "bp1"})
		l.call(http.MethodDelete, "/admin/"+route+"/"+id, "", http.StatusOK)
		if ev := l.want(audit.ActionDelete, c.kind, id); changes(ev)[c.field].OldValue != "10.50" {
			t.Errorf("%s delete: %+v", route, ev.Changes)
		}
	}
	// Nothing was there to delete: no event.
	l.call(http.MethodDelete, "/admin/bill/"+pgdoc.NewID(), "", http.StatusOK)
	l.call(http.MethodDelete, "/admin/promotional-credits/"+pgdoc.NewID(), "", http.StatusOK)
	time.Sleep(200 * time.Millisecond)
	if n, err := db.C("auditEvent").Count(t.Context(), nil); err != nil || int(n) != l.seen {
		t.Errorf("%d events, want %d (%v)", n, l.seen, err)
	}
}

// A job trigger is in the operator's log with who ran it, also when the job failed after a part of its work. One that ran
// nothing is not.
func TestOperatorJobTriggersAreAudited(t *testing.T) {
	db := freshPG(t)
	pk, sk := "pk"+strings.Repeat("e", 32), "sk"+strings.Repeat("f", 40)
	authn := auth.New(slog.Default())
	authn.SetHmacLookup(func(_ context.Context, id string) (string, bool) { return sk, id == pk })
	adminH := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), nil), nil, "", "", "")
	jobH := job.NewHandler(job.Runners{
		Collect: func(context.Context) error { return nil },
		Charge:  func(context.Context, string) error { return errors.New("half of it") },
	}, adminH.Require)
	router := server.AppRouter(slog.Default(), nil, authn, &account.Handler{}, &org.Handler{}, &org.RoleHandler{},
		&org.AuditHandler{}, &org.BillingHandler{}, &billing.ConfigHandler{}, &project.Handler{}, &platformconfig.Handler{},
		&feature.Handler{}, &promotion.Handler{}, &affiliate.Handler{}, &catalog.Handler{}, &order.Handler{},
		&projectinvite.Handler{}, adminH, &adminapi.Handler{}, &sse.Handler{}, jobH, mcp.New(slog.Default(), nil, "", "", ""), &sso.Handler{})
	for _, c := range []struct {
		path string
		code int
	}{
		{"collect", http.StatusAccepted},
		{"billing/rate?timeUnit=hour", http.StatusInternalServerError},
		{"billing/rate", http.StatusBadRequest},
		{"send-bill", http.StatusAccepted}, // runs nothing
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/admin/job/"+c.path, nil)
		auth.SignSigV4(r, pk, sk, nil, time.Now())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Fatalf("%s: %d %s, want %d", c.path, w.Code, w.Body, c.code)
		}
	}
	time.Sleep(300 * time.Millisecond) // a wrong third event would be here by now
	events, err := audit.NewRepo(db).QueryAll(t.Context(), audit.Filter{RequestInterface: audit.InterfaceAdminArea, Operator: true}, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, ev := range events {
		got[strings.Join([]string{ev.Actor.ID, ev.Action, ev.ResourceType, ev.ResourceID, ev.Outcome}, " ")]++
	}
	if len(events) != 2 || got[pk+" RUN JOB collect SUCCESS"] != 1 || got[pk+" RUN JOB billing/rate FAILURE"] != 1 {
		t.Errorf("job events: %v", got)
	}
}

// The routes of one cluster are under its provider: the event names the cluster too, and says when it was a dry run.
func TestOperatorClusterEventsNameTheCluster(t *testing.T) {
	db := freshPG(t)
	l := newOperatorLog(t, db, &settlingGateway{db})
	services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("dev-key"))
	l.h = admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), nil), services, "", operatorRealm, operatorClient)
	l.h.SetKamaji(func(*externalservice.ExternalService) (*kamaji.Service, error) { return nil, nil })
	l.h.SetCSIMigrator(func(context.Context, *externalservice.ExternalService, *kamaji.Service, string, bool, bool, []string) (any, error) {
		return map[string]any{}, nil
	})
	l.h.SetBlockVolumesEnabler(func(context.Context, *externalservice.ExternalService, *kamaji.Service, string, bool, bool, bool) (any, error) {
		return map[string]any{}, nil
	})
	l.router = chi.NewRouter()
	l.h.Routes(l.router)
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "kamaji"}})
	for _, action := range []string{"csi-gateway", "block-volumes"} {
		for query, dry := range map[string]any{"": nil, "?dryRun=true": "true"} {
			l.call(http.MethodPost, "/admin/service/k8s/k8s-clusters/pc-c-one/"+action+query, "", http.StatusOK)
			ev := l.want(audit.ActionCreate, "EXTERNAL_SERVICE", "k8s")
			if ev.ResourceMetadata["clusterId"] != "pc-c-one" || changes(ev)["dryRun"].NewValue != dry {
				t.Errorf("%s%s: %v %v", action, query, ev.ResourceMetadata, ev.Changes)
			}
		}
	}
}

// A batch answers with a list: the event names each migration and how its go-live was answered.
func TestOperatorBatchGoLiveNamesTheMigrations(t *testing.T) {
	db := freshPG(t)
	l := newOperatorLog(t, db, &settlingGateway{db})
	l.h.SetMigrations(&project.Handler{})
	l.call(http.MethodPost, "/admin/migrations/go-live", `{"migrations":[{"id":"mig-1"},{"id":"mig-2"}]}`, http.StatusAccepted)
	if c := changes(l.want(audit.ActionCreate, "PVE_MIGRATION", ""))["migrations"]; c.NewValue != `[{"id":"mig-1","status":400},{"id":"mig-2","status":400}]` {
		t.Errorf("batch go-live: %v", c)
	}
}

// The Admin API's credit events say whose credit it was and how much, also after the delete.
func TestAdminAPICreditEventsNameTheProfile(t *testing.T) {
	db := creditAmountProfile(t)
	code, out := creditAdminAPICall(t, db, http.MethodPost, "/account_credits", `{"billing_profile_id":"bp-1","amount":12.5}`)
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &created); code != http.StatusOK || err != nil {
		t.Fatal(code, out, err)
	}
	if code, out = creditAdminAPICall(t, db, http.MethodDelete, "/account_credits/"+created.Data.ID, ""); code != http.StatusAccepted {
		t.Fatal(code, out)
	}
	for action, value := range map[string]func(audit.PropertyChange) any{
		audit.ActionCreate: func(c audit.PropertyChange) any { return c.NewValue },
		audit.ActionDelete: func(c audit.PropertyChange) any { return c.OldValue },
	} {
		var events []audit.AuditEvent
		for deadline := time.Now().Add(5 * time.Second); len(events) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var err error
			if events, err = audit.NewRepo(db).QueryAll(t.Context(), audit.Filter{Action: action, ResourceID: created.Data.ID}, 10); err != nil {
				t.Fatal(err)
			}
		}
		if len(events) != 1 {
			t.Fatalf("%s: %+v", action, events)
		}
		if c := changes(events[0]); value(c["billingProfileId"]) != "bp-1" || value(c["amount"]) != "12.5" || events[0].EventContext != audit.ContextPlatform {
			t.Errorf("%s: %+v", action, events[0])
		}
	}
}

// A figure of a billing profile that cannot be read is an error, never a 0.
func TestOperatorBillingFiguresFailWithTheirRead(t *testing.T) {
	for table, broken := range map[string]pgdoc.M{
		"accountCredit":     {"amount": "no number"},
		"promotionalCredit": {"remainingAmount": "no number", "expirationDate": time.Now().Add(time.Hour).UTC()},
		"bill":              {"items": []pgdoc.M{{"netAmount": "no number"}}},
	} {
		t.Run(table, func(t *testing.T) {
			db := creditAmountProfile(t)
			l := newOperatorLog(t, db, &settlingGateway{db})
			read := func(code int) {
				t.Helper()
				l.call(http.MethodGet, "/admin/billing-profile/financial/bp-1", "", code)
				l.call(http.MethodGet, "/admin/billing-profile/bp-1/cost-info", "", code)
			}
			read(http.StatusOK)
			broken["_id"], broken["billingProfileId"] = pgdoc.NewID(), "bp-1"
			mustInsert(t, db, table, broken)
			read(http.StatusInternalServerError)
		})
	}
}
