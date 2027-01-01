//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// #721 (from #685): a billing profile an operator has set to pay for a second organization. Every
// route of the profile asks one organization, the profile's own: the routes that read through
// requireBillingProfileRead and those that go through requireBillingProfilePermission answer each
// caller the same. A member of the second organization alone gets the profile's 404, and a person in
// both organizations answers to their role in the owner, whatever role they hold in the other.
func TestSharedBillingProfileHasOneGate(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	const bpID = "bp-shared"
	payer := f.org("payer", map[string]string{"p-owner": rbac.RoleOwner, "p-member": rbac.RoleMember, "both": rbac.RoleMember})
	other := f.org("attached", map[string]string{"a-owner": rbac.RoleOwner, "a-member": rbac.RoleMember, "both": rbac.RoleOwner})
	f.person("stranger")
	for _, id := range []string{payer, other} {
		o, err := f.orgs.FindByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		o.BillingProfileID = bpID
		if err := f.orgs.Save(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": bpID, "organizationId": payer, "status": billing.StatusActive, "currency": "USD"})

	r := chi.NewRouter()
	org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, nil, nil, nil, nil, nil, "", user.NewRepo(f.db), nil).Routes(r)
	do := func(sub, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	reads := []string{
		// requireBillingProfileRead before
		"/promotional-credits/" + bpID,
		"/savings-contracts/" + bpID,
		"/card/" + bpID,
		// requireBillingProfilePermission before
		"/billing-profile/" + bpID + "/restricted",
		"/bill/" + bpID,
		"/collect-transactions?billingProfileId=" + bpID,
		// the read of one profile (membership only)
		"/billing-profile/" + bpID,
	}
	for _, c := range []struct {
		sub  string
		want int
	}{
		{"p-owner", http.StatusOK},
		{"p-member", http.StatusOK},
		{"both", http.StatusOK},
		{"a-owner", http.StatusNotFound},
		{"a-member", http.StatusNotFound},
		{"stranger", http.StatusNotFound},
	} {
		for _, path := range reads {
			if got := do(c.sub, http.MethodGet, path).Code; got != c.want {
				t.Errorf("GET %s as %s: %d, want %d", path, c.sub, got, c.want)
			}
		}
	}

	// The profile list follows the same gate: only the owner's members see the profile.
	for sub, want := range map[string]bool{"p-member": true, "both": true, "a-owner": false, "a-member": false} {
		w := do(sub, http.MethodGet, "/billing-profile")
		if w.Code != http.StatusOK {
			t.Fatalf("list as %s: %d %s", sub, w.Code, w.Body)
		}
		if listed := strings.Contains(w.Body.String(), `"id":"`+bpID+`"`); listed != want {
			t.Errorf("list as %s shows the profile: %v, want %v (%s)", sub, listed, want, w.Body)
		}
	}

	// A change of the profile: the other organization's OWNER is a stranger to it, and a person who is
	// OWNER there but MEMBER in the payer holds only the payer's MEMBER permissions.
	for _, c := range []struct {
		sub  string
		want int
	}{
		{"a-owner", http.StatusNotFound},
		{"both", http.StatusForbidden},
		{"p-member", http.StatusForbidden},
	} {
		if got := do(c.sub, http.MethodDelete, "/billing-profile/"+bpID).Code; got != c.want {
			t.Errorf("DELETE as %s: %d, want %d", c.sub, got, c.want)
		}
		if got := do(c.sub, http.MethodPut, "/billing-profile/"+bpID).Code; got != c.want {
			t.Errorf("PUT as %s: %d, want %d", c.sub, got, c.want)
		}
	}
	if bp, err := f.billing.FindByID(ctx, bpID); err != nil || bp == nil {
		t.Fatalf("the profile is gone after refused deletes: %v %v", bp, err)
	}

	// The operator moves the owner to a profile of its own: the owner still answers for its old
	// profile, the read of that profile answers that profile, and a redeem on it lands on it.
	const movedID = "bp-moved"
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": movedID, "organizationId": payer, "status": billing.StatusActive, "currency": "USD"})
	o, err := f.orgs.FindByID(ctx, payer)
	if err != nil {
		t.Fatal(err)
	}
	o.BillingProfileID = movedID
	if err := f.orgs.Save(ctx, o); err != nil {
		t.Fatal(err)
	}
	if w := do("p-member", http.MethodGet, "/billing-profile/"+bpID); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"`+bpID+`"`) {
		t.Errorf("GET /billing-profile/%s after the move: %d %s, want that profile", bpID, w.Code, w.Body)
	}
	if w := do("p-member", http.MethodGet, "/billing-profile"); strings.Contains(w.Body.String(), `"id":"`+bpID+`"`) {
		t.Errorf("list after the move shows %s, which the owner no longer pays with: %s", bpID, w.Body)
	}
	if orgID, target, err := org.PromotionRedeemTarget(f.orgSvc, f.orgPolicy, user.NewRepo(f.db))(ctx, bpID, "p-owner"); err != nil || orgID != payer || target != bpID {
		t.Errorf("redeem target of %s after the move: %q %q %v, want %q %q", bpID, orgID, target, err, payer, bpID)
	}
}
