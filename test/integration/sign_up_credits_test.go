//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

const signUpDetails = `{"address":"1 Main St","city":"Austin","zipCode":"78701","country":"US","firstName":"Ann","lastName":"Lee","phone":"4155552671"}`

// signUpFixture is the customer API of a site that gives every new organization a credit of 25.
type signUpFixture struct{ *authzFixture }

func newSignUpFixture(t *testing.T) signUpFixture {
	t.Helper()
	f := signUpFixture{newAuthzFixture(t)}
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", user.NewRepo(f.db), nil).Routes(f.router)
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{
		"baseCurrency": "USD", "provisioningSettings": pgdoc.M{"promotionals": []any{pgdoc.M{"amount": 25, "daysValidity": 30}}},
	})
	return f
}

func (f signUpFixture) credits(want int64) {
	f.t.Helper()
	if n, err := f.db.C("promotionalCredit").Count(f.t.Context(), nil); err != nil || n != want {
		f.t.Errorf("%d sign-up credits, %v; want %d", n, err, want)
	}
}

// profile makes the billing profile of an organization through the API and fills in its details, which activates it.
func (f signUpFixture) profile(sub, orgID string) string {
	f.t.Helper()
	code, out := f.do(sub, http.MethodPost, "/billing-profile", `{"organizationId":"`+orgID+`"}`)
	var env struct{ Data struct{ ID string } }
	if err := json.Unmarshal([]byte(out), &env); code != http.StatusOK || err != nil || env.Data.ID == "" {
		f.t.Fatalf("create profile: %d %s", code, out)
	}
	f.fill(sub, env.Data.ID)
	return env.Data.ID
}

func (f signUpFixture) fill(sub, bpID string) {
	f.t.Helper()
	f.want(sub, http.MethodPut, "/billing-profile/"+bpID, signUpDetails, http.StatusOK)
	if bp, err := f.billing.FindByID(f.t.Context(), bpID); err != nil || bp == nil || bp.Status != billing.StatusActive {
		f.t.Fatalf("profile after its details: %+v, %v; want ACTIVE", bp, err)
	}
}

// An organization has one billing profile: the route makes and links it when there is none, and refuses a second one.
func TestBillingProfileCreateOncePerOrganization(t *testing.T) {
	f := newSignUpFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	bpID := f.profile("owner", o)
	if got, err := f.orgs.FindByID(t.Context(), o); err != nil || got.BillingProfileID != bpID {
		t.Fatalf("organization pays with %+v, %v; want %s", got, err, bpID)
	}
	if code, out := f.do("owner", http.MethodPost, "/billing-profile", `{"organizationId":"`+o+`"}`); code != http.StatusConflict ||
		!strings.Contains(out, "already has a billing profile") {
		t.Errorf("second create: %d %s, want 409", code, out)
	}
	if n, err := f.db.C("billingProfile").Count(t.Context(), nil); err != nil || n != 1 {
		t.Errorf("%d billing profiles, %v; want 1", n, err)
	}
	f.credits(1)
}

// Of creates that run at once, one makes the profile.
func TestBillingProfileCreateAtOnce(t *testing.T) {
	f := newSignUpFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	codes := make([]int, 6)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i], _ = f.do("owner", http.MethodPost, "/billing-profile", `{"organizationId":"`+o+`"}`) })
	}
	wg.Wait()
	made := 0
	for _, c := range codes {
		if c == http.StatusOK {
			made++
		} else if c != http.StatusConflict {
			t.Errorf("create answered %d", c)
		}
	}
	if n, err := f.db.C("billingProfile").Count(t.Context(), nil); err != nil || n != 1 || made != 1 {
		t.Errorf("%d creates answered 200, %d profiles, %v; want 1 and 1", made, n, err)
	}
}

// The sign-up credits come once for each organization, also when its profile is replaced, and an owner who replaces the
// organization does not get them again. A second organization next to the first one has its own.
func TestSignUpCreditsOncePerOrganization(t *testing.T) {
	f := newSignUpFixture(t)
	first := f.org("first", map[string]string{"owner": rbac.RoleOwner})
	bpID := f.profile("owner", first)
	f.credits(1)

	f.want("owner", http.MethodDelete, "/billing-profile/"+bpID, "", http.StatusAccepted)
	f.profile("owner", first)
	f.credits(1)

	f.profile("owner", f.org("second", map[string]string{"owner": rbac.RoleOwner}))
	f.credits(2)

	f.want("owner", http.MethodDelete, "/organizations/"+first, "", http.StatusOK)
	f.profile("owner", f.org("third", map[string]string{"owner": rbac.RoleOwner}))
	f.credits(2)

	f.profile("other", f.org("other", map[string]string{"other": rbac.RoleOwner}))
	f.credits(3)
}

// An organization whose profile was activated before the credits were recorded has had them.
func TestSignUpCreditsAfterAnEarlierActivation(t *testing.T) {
	f := newSignUpFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-old", "organizationId": o, "sub": "owner", "status": "ACTIVE", "activatedAt": "2026-01-02T03:04:05Z"})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-new", "organizationId": o, "sub": "owner", "status": "NEW", "currency": "USD"})
	f.fill("owner", "bp-new")
	f.credits(0)
}

// So has the owner of an organization that was deleted since. One whose organization is still there gets the next one's.
func TestSignUpCreditsAfterAnEarlierActivationOfADeletedOrganization(t *testing.T) {
	f := newSignUpFixture(t)
	old := f.org("old", map[string]string{"owner": rbac.RoleOwner})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-old", "organizationId": old, "sub": "owner", "status": "ACTIVE", "activatedAt": "2026-01-02T03:04:05Z"})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-none", "sub": "owner", "status": "ACTIVE", "activatedAt": "2026-01-02T03:04:05Z"})
	f.profile("owner", f.org("second", map[string]string{"owner": rbac.RoleOwner}))
	f.credits(1)

	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-gone", "organizationId": "deleted", "sub": "other", "status": "ACTIVE", "activatedAt": "2026-01-02T03:04:05Z"})
	f.profile("other", f.org("new", map[string]string{"other": rbac.RoleOwner}))
	f.credits(1)
}

// The owner can delete that profile, and then the organization: the delete of the profile keeps that it had the credits.
func TestSignUpCreditsAfterAnEarlierProfileIsDeleted(t *testing.T) {
	f := newSignUpFixture(t)
	old := f.org("old", map[string]string{"owner": rbac.RoleOwner})
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-old", "organizationId": old, "sub": "owner", "status": "ACTIVE", "activatedAt": "2026-01-02T03:04:05Z"})
	if _, err := f.db.C("organization").SetByID(t.Context(), old, pgdoc.M{"billingProfileId": "bp-old"}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("owner", http.MethodDelete, "/billing-profile/bp-old", "", http.StatusAccepted)
	again := f.profile("owner", old) // another profile of the same organization brings none
	f.credits(0)
	f.want("owner", http.MethodDelete, "/billing-profile/"+again, "", http.StatusAccepted)
	if n, err := f.db.C("promotionCodeRedemption").Count(t.Context(), pgdoc.M{"organizationId": old, "sub": "owner"}); err != nil || n != 1 {
		t.Fatalf("%d records, %v; want 1", n, err)
	}
	f.want("owner", http.MethodDelete, "/organizations/"+old, "", http.StatusOK)
	f.profile("owner", f.org("new", map[string]string{"owner": rbac.RoleOwner}))
	f.credits(0)
}
