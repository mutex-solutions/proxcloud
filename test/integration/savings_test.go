//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// TestExpireSavingsContracts exercises expiring savings contracts: only ACTIVE
// contracts whose endDate is strictly before now flip to EXPIRED; ACTIVE-future and already
// non-ACTIVE contracts are untouched.
func TestExpireSavingsContracts(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	now := time.Now().UTC()
	past := now.Add(-24 * time.Hour)
	future := now.Add(24 * time.Hour)

	expiredID := mustInsertID(t, db, "savingsContract", pgdoc.M{
		"status": billing.SavingsStatusActive, "billingProfileId": "bp1", "endDate": past,
	})
	activeFutureID := mustInsertID(t, db, "savingsContract", pgdoc.M{
		"status": billing.SavingsStatusActive, "billingProfileId": "bp1", "endDate": future,
	})
	alreadyExpiredID := mustInsertID(t, db, "savingsContract", pgdoc.M{
		"status": billing.SavingsStatusExpired, "billingProfileId": "bp1", "endDate": past,
	})
	cancelledID := mustInsertID(t, db, "savingsContract", pgdoc.M{
		"status": billing.SavingsStatusCancelled, "billingProfileId": "bp1", "endDate": past,
	})

	svc := billing.NewSavingsService(billing.NewRepo(db))
	n, err := svc.ExpireContracts(ctx)
	if err != nil {
		t.Fatalf("ExpireContracts: %v", err)
	}
	if n != 1 {
		t.Fatalf("expired count = %d, want 1", n)
	}

	wantStatus := map[string]string{
		expiredID:        billing.SavingsStatusExpired,   // ACTIVE + past → flipped
		activeFutureID:   billing.SavingsStatusActive,    // ACTIVE + future → untouched
		alreadyExpiredID: billing.SavingsStatusExpired,   // already EXPIRED → untouched
		cancelledID:      billing.SavingsStatusCancelled, // CANCELLED → untouched
	}
	for id, want := range wantStatus {
		var got struct {
			Status string `json:"status"`
		}
		found, err := db.C("savingsContract").FindOne(ctx, pgdoc.M{"_id": id}, &got)
		if err != nil {
			t.Fatalf("reread %s: %v", id, err)
		}
		if !found {
			t.Fatalf("reread %s: not found", id)
		}
		if got.Status != want {
			t.Fatalf("contract %s status = %s, want %s", id, got.Status, want)
		}
	}

	// idempotent: a second run flips nothing.
	if n2, err := svc.ExpireContracts(ctx); err != nil || n2 != 0 {
		t.Fatalf("second run = %d (err %v), want 0", n2, err)
	}
}

func savingsPlanDoc(t *testing.T) pgdoc.M {
	return pgdoc.M{"name": "Saver", "available": true, "accessMode": "PUBLIC", "savingSchedule": []any{pgdoc.M{"durationMonths": 12,
		"noUpfrontTiers": []any{pgdoc.M{"startAmount": decimalOf(t, "1"), "discount": decimalOf(t, "10")}},
		"upfrontTiers":   []any{pgdoc.M{"startAmount": decimalOf(t, "1"), "discount": decimalOf(t, "20")}},
	}}}
}

func TestSavingsContractMonthlyMaximum(t *testing.T) {
	f := newAuthzFixture(t)
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", user.NewRepo(f.db), nil).Routes(f.router)
	orgID := f.org("shop", map[string]string{"owner": rbac.RoleOwner})
	const iss, cid = "https://kc/realms/master", "admin"
	admin := newAdminRouter(f.db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op", Issuer: iss, Azp: cid}
	for _, bp := range []string{"customer", "operator"} {
		mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": bp, "organizationId": orgID, "currency": "USD", "status": "ACTIVE"})
	}
	for _, tc := range []struct {
		amount  string
		limited bool
		want    int
	}{{"100.01", true, 400}, {"100", true, 200}, {"100.01", false, 200}} {
		plan := savingsPlanDoc(t)
		if tc.limited {
			plan["savingSchedule"].([]any)[0].(pgdoc.M)["maxAmount"] = decimalOf(t, "100")
		}
		id := mustInsertID(t, f.db, "savingsPlan", plan)
		body := `{"savingsPlanId":"` + id + `","durationMonths":12,"monthlyCommittedAmount":` + tc.amount + `,"paidUpfront":true,"startDate":"CURRENT_MONTH"}`
		code, answer := f.do("owner", http.MethodPost, "/savings-contracts/customer", body)
		w := doAdmin(admin, op, http.MethodPost, "/admin/savings-contracts/operator", body)
		if code != tc.want || w.Code != tc.want || tc.want == 400 && (!strings.Contains(answer, "100") || !strings.Contains(w.Body.String(), "100")) {
			t.Errorf("%+v: customer %d %s; operator %d %s", tc, code, answer, w.Code, w.Body)
		}
	}
}

// Two contracts of one plan would add up their discounts: of creates that arrive together, the customer's and the
// operator's, one makes a contract and the others are told that there is one.
func TestSavingsContractsCreatedTogetherAreOne(t *testing.T) {
	db := freshPG(t)
	repo := billing.NewRepo(db)
	planID := mustInsertID(t, db, "savingsPlan", savingsPlanDoc(t))
	const iss, cid = "https://kc/realms/master", "admin"
	h := newAdminRouter(db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Issuer: iss, Azp: cid}

	for _, bp := range []string{"bp-1", "bp-2", "bp-3"} {
		mustInsert(t, db, "billingProfile", pgdoc.M{"_id": bp, "currency": "USD"})
		var created, refused atomic.Int32
		count := func(status int) {
			switch status {
			case http.StatusOK:
				created.Add(1)
			case http.StatusBadRequest:
				refused.Add(1)
			default:
				t.Errorf("status %d", status)
			}
		}
		var fns []func()
		for range 9 {
			fns = append(fns, func() {
				_, err := repo.CreateSavingsContract(context.Background(), bp, billing.CreateSavingsContractInput{
					SavingsPlanID: planID, DurationMonths: 12, MonthlyCommittedAmount: decimalOf(t, "100"),
				}, time.Now().UTC())
				if he, ok := err.(*httpx.HTTPError); ok {
					count(he.Status)
				} else if err != nil {
					t.Error(err)
				} else {
					count(http.StatusOK)
				}
			})
		}
		fns = append(fns, func() {
			count(doAdmin(h, op, http.MethodPost, "/admin/savings-contracts/"+bp,
				`{"savingsPlanId":"`+planID+`","durationMonths":12,"monthlyCommittedAmount":100,"startDate":"CURRENT_MONTH"}`).Code)
		})
		together(fns...)
		stored, err := db.C("savingsContract").Count(context.Background(), pgdoc.M{"billingProfileId": bp})
		if err != nil || stored != 1 || created.Load() != 1 || refused.Load() != 9 {
			t.Fatalf("%s: %d contracts stored, %d created, %d refused (%v), want 1, 1 and 9", bp, stored, created.Load(), refused.Load(), err)
		}
	}
	// The operator's create alone is refused too.
	if w := doAdmin(h, op, http.MethodPost, "/admin/savings-contracts/bp-1",
		`{"savingsPlanId":"`+planID+`","durationMonths":12,"monthlyCommittedAmount":100,"startDate":"CURRENT_MONTH"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("operator's second contract: %d %s", w.Code, w.Body)
	}
}

// A plan for some billing profiles is listed and sold to those only. To another organization it answers like a plan that
// does not exist. An operator may give it to anybody by hand, and a contract goes on when its plan is withdrawn.
func TestScopedSavingsPlanIsOfferedToItsProfilesOnly(t *testing.T) {
	f := newAuthzFixture(t)
	prices := pricing.NewRepo(f.db)
	gw := func(*billing.Gateway) payment.Gateway { return &fakeGW{} }
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, prices, billing.NewPayService(f.billing, prices),
		payment.NewAddFundsService(f.billing, prices, gw), payment.NewRegisterCardService(f.billing, gw), nil, "", user.NewRepo(f.db), nil).Routes(f.router)
	const iss, cid = "https://kc/realms/master", "admin"
	admin := newAdminRouter(f.db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Issuer: iss, Azp: cid}

	for _, c := range []struct{ owner, bp string }{{"ann", "bp-a"}, {"bob", "bp-b"}} {
		orgID := f.org(c.owner, map[string]string{c.owner: rbac.RoleOwner})
		mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": c.bp, "organizationId": orgID, "currency": "USD", "status": "ACTIVE"})
	}
	plan := func(name string, set pgdoc.M) string {
		doc := savingsPlanDoc(t)
		doc["name"] = name
		for k, v := range set {
			doc[k] = v
		}
		return mustInsertID(t, f.db, "savingsPlan", doc)
	}
	forA := []any{pgdoc.M{"billingProfileId": "bp-a"}}
	public := plan("public", nil)
	scoped := plan("scoped", pgdoc.M{"accessMode": "SCOPED", "billingProfiles": forA})
	nobody := plan("nobody", pgdoc.M{"accessMode": "SCOPED"})
	withdrawn := plan("withdrawn", pgdoc.M{"available": false, "accessMode": "SCOPED", "billingProfiles": forA})

	names := func(body string) []string {
		t.Helper()
		var list struct{ Data []struct{ Name string } }
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatal(err, body)
		}
		out := []string{}
		for _, p := range list.Data {
			out = append(out, p.Name)
		}
		slices.Sort(out)
		return out
	}
	for _, c := range []struct {
		owner, bp string
		want      []string
	}{{"ann", "bp-a", []string{"public", "scoped"}}, {"bob", "bp-b", []string{"public"}}} {
		code, body := f.do(c.owner, http.MethodGet, "/savings-plans?billingProfileId="+c.bp, "")
		if code != 200 || !slices.Equal(names(body), c.want) || strings.Contains(body, "billingProfiles") {
			t.Errorf("plans of %s: %d %s, want %v and no billing profiles", c.owner, code, body, c.want)
		}
		w := doAdmin(admin, op, http.MethodGet, "/admin/savings-plans/available/"+c.bp, "")
		if w.Code != 200 || !slices.Equal(names(w.Body.String()), c.want) || strings.Contains(w.Body.String(), "billingProfiles") != (c.owner == "ann") {
			t.Errorf("the operator's list for %s: %d %s, want %v", c.owner, w.Code, w.Body, c.want)
		}
	}

	buy := func(planID string) string {
		return `{"savingsPlanId":"` + planID + `","durationMonths":12,"monthlyCommittedAmount":100,"startDate":"CURRENT_MONTH"}`
	}
	missing, answer := f.do("bob", http.MethodPost, "/savings-contracts/bp-b", buy("no-such-plan"))
	if missing != http.StatusNotFound {
		t.Fatal(missing, answer)
	}
	for _, id := range []string{scoped, nobody, withdrawn} {
		if code, body := f.do("bob", http.MethodPost, "/savings-contracts/bp-b", buy(id)); code != missing || body != answer {
			t.Errorf("bob buys %s: %d %s, want the answer of a missing plan %d %s", id, code, body, missing, answer)
		}
		f.want("bob", http.MethodGet, "/savings-contracts/bp-b/"+id+"/eligible", "", http.StatusNotFound)
	}
	f.want("ann", http.MethodPost, "/savings-contracts/bp-a", buy(nobody), http.StatusNotFound)
	f.want("ann", http.MethodPost, "/savings-contracts/bp-a", buy(withdrawn), http.StatusNotFound)
	f.want("ann", http.MethodGet, "/savings-contracts/bp-a/"+scoped+"/eligible", "", http.StatusOK)
	f.want("ann", http.MethodPost, "/savings-contracts/bp-a", buy(scoped), http.StatusOK)
	f.want("bob", http.MethodPost, "/savings-contracts/bp-b", buy(public), http.StatusOK)

	// By hand.
	w := doAdmin(admin, op, http.MethodPost, "/admin/savings-contracts/bp-b", buy(scoped))
	if w.Code != 200 {
		t.Fatalf("the operator gives the plan to bob: %d %s", w.Code, w.Body)
	}
	if w := doAdmin(admin, op, http.MethodPost, "/admin/savings-contracts/bp-b", buy(withdrawn)); w.Code != 404 {
		t.Errorf("the operator sells a withdrawn plan: %d %s", w.Code, w.Body)
	}
	// Bob's contract is his, whoever the plan is offered to.
	id, _ := dataOf(t, w)["id"].(string)
	f.want("bob", http.MethodPost, "/savings-contracts/bp-b/"+id+"/extend", "", http.StatusOK)

	// The console changes the access of a plan: it reads the plan and sends it back whole, with its billing profiles.
	path := "/admin/savings-plans/" + nobody
	before := dataOf(t, doAdmin(admin, op, http.MethodGet, path, ""))
	before["billingProfiles"] = []any{map[string]any{"billingProfileId": "bp-b"}}
	body, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if w := doAdmin(admin, op, http.MethodPut, path, string(body)); w.Code != 200 {
		t.Fatalf("change the access: %d %s", w.Code, w.Body)
	}
	if after := dataOf(t, doAdmin(admin, op, http.MethodGet, path, "")); !reflect.DeepEqual(after, before) {
		t.Errorf("the plan after the change: %v, want %v", after, before)
	}
	f.want("bob", http.MethodPost, "/savings-contracts/bp-b", buy(nobody), http.StatusOK)
}
