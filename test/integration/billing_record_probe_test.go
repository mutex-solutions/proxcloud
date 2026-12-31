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
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A billing profile, a transaction or a card of another organization is answered like one that does not exist. A member
// of the organization without the permission still gets 403.
func TestForeignBillingRecordsLookMissing(t *testing.T) {
	ctx := context.Background()
	f := newSbxFixture(t, nil)
	orgRepo, billingRepo, users := org.NewRepo(f.db), billing.NewRepo(f.db), user.NewRepo(f.db)
	router := chi.NewRouter()
	org.NewBillingHandler(org.NewService(orgRepo, billingRepo, nil), org.NewPolicy(orgRepo),
		billingRepo, nil, nil, nil, nil, nil, "", users, order.NewRepo(f.db)).Routes(router)
	if _, err := orgRepo.InsertRole(ctx, &org.Role{OrganizationID: "ob", Name: "no-billing", Permissions: []string{"organization:read"}}); err != nil {
		t.Fatal(err)
	}
	const member = "billing-member"
	mustInsert(t, f.db, "users", pgdoc.M{"sub": member, "email": "member@example.org"})
	if _, err := orgRepo.AddMember(ctx, "ob", member, "no-billing"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"accountCreditTransaction", "collectTransaction", "creditCardTransaction", "creditCard"} {
		mustInsert(t, f.db, table, pgdoc.M{"_id": "theirs", "billingProfileId": "bpb"})
	}
	call := func(sub, method, path string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub})))
		return w.Code, w.Body.String()
	}
	for _, c := range []struct{ method, path, theirs string }{
		{http.MethodGet, "/billing-profile/ID/restricted", "bpb"},
		{http.MethodGet, "/account-credit-transactions/ID", "theirs"},
		{http.MethodGet, "/collect-transactions/ID", "theirs"},
		{http.MethodGet, "/callbacks/payment/stripe/funds/confirm/ID", "theirs"},
		{http.MethodGet, "/callbacks/payment/stripe/card/confirm/ID", "theirs"},
		{http.MethodDelete, "/card/ID", "theirs"},
	} {
		code, body := call(sbxA, c.method, strings.Replace(c.path, "ID", c.theirs, 1))
		code2, body2 := call(sbxA, c.method, strings.Replace(c.path, "ID", "nothing", 1))
		if code != http.StatusNotFound || code2 != code || strings.ReplaceAll(body, c.theirs, "ID") != strings.ReplaceAll(body2, "nothing", "ID") {
			t.Errorf("%s %s: another organization's %d %s, a missing one %d %s", c.method, c.path, code, body, code2, body2)
		}
		if code, body := call(member, c.method, strings.Replace(c.path, "ID", c.theirs, 1)); code != http.StatusForbidden {
			t.Errorf("%s %s as a member without the permission: %d %s, want 403", c.method, c.path, code, body)
		}
	}
	code, body := f.do(sbxA, http.MethodPost, "/project/pa/billing/bpb", "")
	code2, body2 := f.do(sbxA, http.MethodPost, "/project/pa/billing/nothing", "")
	if code != http.StatusNotFound || code2 != code || body != body2 {
		t.Errorf("move of a project to another organization's profile: %d %s, to a missing one: %d %s", code, body, code2, body2)
	}
	if n, err := f.db.C("creditCard").Count(ctx, pgdoc.M{"_id": "theirs"}); err != nil || n != 1 {
		t.Fatalf("the card is gone: %d %v", n, err)
	}
}
