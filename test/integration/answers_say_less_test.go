//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func (f *authzFixture) billingRoutes() {
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", user.NewRepo(f.db), nil).Routes(f.router)
}

// A project paid by a profile of another organization shows its own costs. What the profile holds, and the bills of both
// organizations, are for those who may read the profile in the organization that owns it.
func TestProjectPaidByAnotherOrganizationShowsItsOwnCosts(t *testing.T) {
	f := newAuthzFixture(t)
	payer := f.org("payer", map[string]string{"p-owner": rbac.RoleOwner, "both": rbac.RoleMember})
	other := f.org("attached", map[string]string{"a-owner": rbac.RoleOwner, "a-member": rbac.RoleMember, "both": rbac.RoleMember})
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp", "organizationId": payer, "status": billing.StatusActive, "currency": "USD",
		"email": "payer@example.com", "phoneNumber": "+15550100", "firstName": "Pat", "lastName": "Payer", "company": true, "companyName": "Payer Ltd"})
	p, err := f.projects.Insert(context.Background(), &project.Project{Name: "shared", Status: project.StatusEnabled, OrganizationID: other, BillingProfileID: "bp",
		Memberships: []project.Membership{{Sub: "a-member", Role: project.RoleMember}, {Sub: "a-owner", Role: project.RoleOwner}, {Sub: "both", Role: project.RoleMember}}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mustInsert(t, f.db, "bill", pgdoc.M{"_id": "bill-of-both", "billingProfileId": "bp", "status": "SENT",
		"billingCycle": pgdoc.M{"startDate": time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)},
		"items": []pgdoc.M{{"netAmount": 7, "resourceType": "instance", "resourceId": "a", "projectId": p.ID},
			{"netAmount": 4321, "resourceType": "instance", "resourceId": "b", "projectId": "of-the-payer"}}})

	for sub, all := range map[string]bool{"a-member": false, "a-owner": false, "both": true} {
		data := f.costInfo(t, sub, p.ID)
		for _, k := range []string{"balance", "accountCredit", "promotionalCredits", "dueAmount", "payableAmount", "payableCurrency", "billingProfileCostInfo"} {
			if _, sent := data[k]; sent != all {
				t.Errorf("%s: %s sent = %v, want %v", sub, k, sent, all)
			}
		}
		if got := string(data["currentMonthCosts"]); got != "7" {
			t.Errorf("%s: the project's own costs = %s, want 7", sub, got)
		}
		code, body := f.do(sub, http.MethodGet, "/project/"+p.ID+"/billing", "")
		var summary struct{ Data map[string]json.RawMessage }
		if err := json.Unmarshal([]byte(body), &summary); code != http.StatusOK || err != nil {
			t.Fatalf("%s: billing summary %d %s", sub, code, body)
		}
		if _, sent := summary.Data["accountCredit"]; sent != all || strings.Contains(body, "Payer Ltd") != all || !all && len(summary.Data) != 3 ||
			string(summary.Data["id"]) != `"bp"` || string(summary.Data["status"]) != `"ACTIVE"` || string(summary.Data["currency"]) != `"USD"` {
			t.Errorf("%s: billing summary %s, want all of it = %v, and else id, status and currency", sub, body, all)
		}
		code, body = f.do(sub, http.MethodGet, "/project/"+p.ID+"/resource/count", "")
		if want := map[bool]string{false: `"unpaidBills":0`, true: `"unpaidBills":1`}[all]; code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: resource count %d %s, want %s", sub, code, body, want)
		}
		code, body = f.do(sub, http.MethodGet, "/search/"+p.ID, "")
		if found := strings.Contains(body, "bill-of-both"); code != http.StatusOK || found != all {
			t.Errorf("%s: search %d, the profile's bill shown = %v, want %v", sub, code, found, all)
		}
	}
}

// An id that belongs to somebody else and one that nobody has get the same answer.
func TestForeignAndMissingIDsAnswerTheSame(t *testing.T) {
	f := newAuthzFixture(t)
	f.billingRoutes()
	theirs := f.org("theirs", map[string]string{"them": rbac.RoleOwner})
	mine := f.org("mine", map[string]string{"me": rbac.RoleOwner})
	for id, orgID := range map[string]string{"bp-theirs": theirs, "bp-mine": mine} {
		mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": id, "organizationId": orgID, "status": billing.StatusActive, "currency": "USD"})
	}
	for _, c := range []string{"accountCreditTransaction", "creditCardTransaction", "creditCard", "collectTransaction"} {
		mustInsert(t, f.db, c, pgdoc.M{"_id": "id-theirs", "billingProfileId": "bp-theirs", "status": "NEW"})
	}
	p, err := f.projSvc.CreateProject(context.Background(), "me", "p", mine, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("project").SetByID(context.Background(), p.ID, pgdoc.M{"billingProfileId": "bp-mine"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, foreign string
		status                int
	}{
		{http.MethodGet, "/organizations/%s", theirs, 404},
		{http.MethodGet, "/organizations/%s/roles", theirs, 404},
		{http.MethodGet, "/bill/%s", "bp-theirs", 404},
		{http.MethodGet, "/billing-profile/%s", "bp-theirs", 404},
		{http.MethodGet, "/callbacks/payment/stripe/funds/confirm/%s", "id-theirs", 404},
		{http.MethodGet, "/callbacks/payment/stripe/card/confirm/%s", "id-theirs", 404},
		{http.MethodGet, "/account-credit-transactions/%s", "id-theirs", 404},
		{http.MethodGet, "/collect-transactions/%s", "id-theirs", 404},
		{http.MethodDelete, "/card/%s", "id-theirs", 404},
		{http.MethodPost, "/project/" + p.ID + "/billing/%s", "bp-theirs", 404},
	} {
		const missing = "00000000000000000000000a"
		code, body := f.do("me", tc.method, fmt.Sprintf(tc.path, tc.foreign), "")
		noCode, noBody := f.do("me", tc.method, fmt.Sprintf(tc.path, missing), "")
		if code != tc.status || noCode != code || strings.ReplaceAll(noBody, missing, tc.foreign) != body {
			t.Errorf("%s %s: another's id %d %s, no such id %d %s, want both %d", tc.method, tc.path, code, body, noCode, noBody, tc.status)
		}
	}
}

func TestCardListKeepsTheProvidersReference(t *testing.T) {
	f := newAuthzFixture(t)
	f.billingRoutes()
	orgID := f.org("shop", map[string]string{"owner": rbac.RoleOwner, "member": rbac.RoleMember})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp", "organizationId": orgID, "status": billing.StatusActive, "currency": "USD"})
	mustInsert(t, f.db, "creditCard", pgdoc.M{"_id": "card", "billingProfileId": "bp", "tokenId": "pm_secretref", "panMasked": "**** 4242", "metadata": pgdoc.M{"customer": "cus_ref"}})
	code, body := f.do("member", http.MethodGet, "/card/bp", "")
	if code != http.StatusOK || !strings.Contains(body, "**** 4242") || strings.Contains(body, "pm_secretref") || strings.Contains(body, "cus_ref") {
		t.Errorf("card list: %d %s", code, body)
	}
}

// One owner has at most 50 valid project tokens in a project. An expired or revoked one makes room.
func TestProjectTokensPerOwnerAreLimited(t *testing.T) {
	f := newAuthzFixture(t)
	store := f.db.C("access_tokens")
	f.projH.SetProjectTokens(store, 365)
	orgID := f.org("shop", map[string]string{"owner": rbac.RoleOwner})
	p, err := f.projSvc.CreateProject(context.Background(), "owner", "p", orgID, nil)
	if err != nil {
		t.Fatal(err)
	}
	path, body := "/project/"+p.ID+"/access-tokens", `{"name":"ci","level":"read"}`
	var id string
	for range 50 {
		code, answer := f.do("owner", http.MethodPost, path, body)
		var env struct{ Data struct{ ID string } }
		if code != http.StatusOK || json.Unmarshal([]byte(answer), &env) != nil {
			t.Fatalf("create: %d %s", code, answer)
		}
		id = env.Data.ID
	}
	f.want("owner", http.MethodPost, path, body, http.StatusConflict)
	if _, err := store.SetByID(context.Background(), id, pgdoc.M{"expiresAt": time.Now().UTC().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("owner", http.MethodPost, path, body, http.StatusOK)
	f.want("owner", http.MethodPost, path, body, http.StatusConflict)
}

// The new key of a rotation is answered also when the old one could not be removed; why, only the log says.
func TestKeyRotationWarningHidesTheStore(t *testing.T) {
	f := newAuthzFixture(t)
	drop, made := false, 0
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet: // the keys the user has before the rotation
			fmt.Fprintf(w, `{"user_id":%q,"keys":[{"access_key":"OLD","secret_key":"old"}]}`, r.URL.Query().Get("uid"))
		case r.Method == http.MethodPut:
			made++
			fmt.Fprintf(w, `[{"access_key":"NEWKEY%d","secret_key":"newsecret"}]`, made)
		case drop:
			panic(http.ErrAbortHandler)
		default:
			http.Error(w, "InternalStoreDetail", http.StatusBadRequest)
		}
	}))
	t.Cleanup(store.Close)
	enc := textcrypt.New("test-key")
	creds, keys := cephcred.New(f.db, enc), cephcred.NewKeyRepo(f.db, enc)
	f.projH.SetCephCreds(creds, keys)
	orgID := f.org("shop", map[string]string{"owner": rbac.RoleOwner})
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "s3", "name": "s3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "ceph-s3", "region": "r1", "uidPrefix": "pc-", "s3Endpoint": store.URL, "adminApiUrl": store.URL + "/admin"},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("a"), "adminSecretKey": enc.Encrypt("b")}})
	mustInsert(t, f.db, "project", pgdoc.M{"_id": "p1", "name": "p1", "organizationId": orgID, "status": project.StatusEnabled,
		"services": []pgdoc.M{{"serviceId": "s3", "provider": "ceph-s3", "rgwUid": "pc-p1"}}, "memberships": []pgdoc.M{{"sub": "owner", "role": project.RoleOwner}}})
	ctx := context.Background()
	if err := creds.Save(ctx, &cephcred.Credential{ProjectID: "p1", ServiceID: "s3", RGWUID: "pc-p1", AccessKey: "OLD", SecretKey: "old"}); err != nil {
		t.Fatal(err)
	}
	key := &cephcred.S3Key{ProjectID: "p1", ServiceID: "s3", Name: "ci", RGWUID: "pc-p1-ci"}
	if err := keys.Create(ctx, key, func(context.Context) (string, string, error) { return "OLD2", "old2", nil }); err != nil {
		t.Fatal(err)
	}
	for _, drop = range []bool{false, true} {
		for _, path := range []string{"/project/p1/s3-credentials/rotate", "/project/p1/s3-keys/" + key.ID + "/rotate"} {
			code, body := f.do("owner", http.MethodPost, path, "")
			if code != http.StatusOK || !strings.Contains(body, "NEWKEY") || !strings.Contains(body, "could not be removed") {
				t.Fatalf("%s (dropped %v): %d %s", path, drop, code, body)
			}
			var env struct{ Data struct{ Warning string } }
			_ = json.Unmarshal([]byte(body), &env)
			for _, inner := range []string{"InternalStoreDetail", "object store admin", "/user", "127.0.0.1"} {
				if strings.Contains(env.Data.Warning, inner) {
					t.Errorf("%s (dropped %v): the warning names %q: %s", path, drop, inner, env.Data.Warning)
				}
			}
		}
	}
}

// A secret that is shown once is not kept by a cache, whoever it was made for.
func TestMemberKeysAreNotCached(t *testing.T) {
	noStore := func(t *testing.T, router http.Handler, path string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"name":"ci"}`))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sbxA})))
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d, Cache-Control %q", path, w.Code, w.Header().Get("Cache-Control"))
		}
	}
	t.Run("registry token", func(t *testing.T) { noStore(t, newRegFixture(t).router, "/project/pa/registry/tokens") })
	t.Run("sandbox key", func(t *testing.T) {
		f := newSbxFixture(t, gatesHold)
		f.enableE2B()
		noStore(t, f.router, "/project/pa/sandbox-api-keys")
	})
	t.Run("personal access token", func(t *testing.T) {
		db := freshPG(t)
		mustInsert(t, db, "users", pgdoc.M{"_id": "user-1", "sub": sbxA, "email": "a@example.invalid"})
		r := chi.NewRouter()
		account.NewHandler(user.NewRepo(db), audit.NewService(audit.NewRepo(db), slog.Default()), db.C("client_api_keys")).Routes(r)
		noStore(t, r, "/user/api-keys")
	})
}
