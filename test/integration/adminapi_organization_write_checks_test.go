//go:build integration

package integration

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// orgWriteCheckWant fails t unless the Admin API answers method path body with code and answer.
func orgWriteCheckWant(t *testing.T, db *pgdoc.DB, method, path, body string, code int, answer string) {
	t.Helper()
	if c, b := adminAPICall(t, db, method, path, body); c != code || b != answer+"\n" {
		t.Errorf("%s %s %s: %d %s, want %d %s", method, path, body, c, b, code, answer)
	}
}

// An organization create without a name is refused, and nothing is stored: no organization, no owner.
func TestAdminAPIOrganizationCreateNeedsAName(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "users", user.User{Sub: "owner-sub", Email: "owner@example.com"})
	for _, body := range []string{
		`{"owner_sub":"owner-sub"}`,
		`{"name":"","owner_sub":"owner-sub"}`,
		`{"name":"   ","owner_sub":"owner-sub"}`,
	} {
		orgWriteCheckWant(t, db, http.MethodPost, "/organizations", body,
			http.StatusBadRequest, `{"error":{"code":"BAD_REQUEST","message":"name is required"}}`)
	}
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations", "", http.StatusOK, `{"data":[]}`)
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations?member_sub=owner-sub", "", http.StatusOK, `{"data":[]}`)
}

// An organization update cannot blank the name; the stored name stays.
func TestAdminAPIOrganizationUpdateKeepsAName(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-1", "name": "Org"})
	for _, body := range []string{`{"name":""}`, `{"name":"   "}`} {
		orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1", body,
			http.StatusBadRequest, `{"error":{"code":"BAD_REQUEST","message":"name is required"}}`)
	}
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations?name=Org", "", http.StatusOK,
		`{"data":[{"id":"org-1","name":"Org","members":[]}]}`)
}

// An organization create with a billing profile no one has is refused, and nothing is stored; one that exists is attached.
func TestAdminAPIOrganizationCreateNeedsAKnownBillingProfile(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "users", user.User{Sub: "owner-sub", Email: "owner@example.com"})
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "status": "ACTIVE"})
	orgWriteCheckWant(t, db, http.MethodPost, "/organizations", `{"name":"o","owner_sub":"owner-sub","billing_profile_id":"no-such-bp"}`,
		http.StatusNotFound, `{"error":{"code":"NOT_FOUND","message":"Billing profile not found"}}`)
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations", "", http.StatusOK, `{"data":[]}`)
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations?member_sub=owner-sub", "", http.StatusOK, `{"data":[]}`)

	if c, b := adminAPICall(t, db, http.MethodPost, "/organizations", `{"name":"o","owner_sub":"owner-sub","billing_profile_id":"bp-1"}`); c != http.StatusOK ||
		!strings.Contains(b, `"name":"o","billing_profile_id":"bp-1","members":[{"sub":"owner-sub","email":"owner@example.com","role":"OWNER"}]`) {
		t.Errorf("create with a billing profile that exists: %d %s", c, b)
	}
}

// An organization update cannot point at a billing profile no one has; an empty one still detaches the profile.
func TestAdminAPIOrganizationUpdateNeedsAKnownBillingProfile(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "status": "ACTIVE"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-1", "name": "Org", "billingProfileId": "bp-1"})
	orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1", `{"billing_profile_id":"no-such-bp"}`,
		http.StatusNotFound, `{"error":{"code":"NOT_FOUND","message":"Billing profile not found"}}`)
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations?billing_profile_id=bp-1", "", http.StatusOK,
		`{"data":[{"id":"org-1","name":"Org","billing_profile_id":"bp-1","members":[]}]}`)

	if c, b := adminAPICall(t, db, http.MethodPut, "/organizations/org-1", `{"billing_profile_id":""}`); c != http.StatusOK ||
		strings.Contains(b, "billing_profile_id") {
		t.Errorf("update with an empty billing profile: %d %s, want 200 without one", c, b)
	}
}

// orgWriteCheckMembers stores org-1 owned by owner-sub with the custom role SUPPORT, org-2 with the custom role AUDITOR,
// and the user new-sub, a member of neither.
func orgWriteCheckMembers(t *testing.T) *pgdoc.DB {
	t.Helper()
	db, ctx := freshPG(t), context.Background()
	repo := org.NewRepo(db)
	mustInsert(t, db, "users", user.User{Sub: "owner-sub", Email: "owner@example.com"})
	mustInsert(t, db, "users", user.User{Sub: "new-sub", Email: "new@example.com"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-1", "name": "Org"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-2", "name": "Other"})
	if _, err := repo.AddMember(ctx, "org-1", "owner-sub", "OWNER"); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*org.Role{{OrganizationID: "org-1", Name: "SUPPORT"}, {OrganizationID: "org-2", Name: "AUDITOR"}} {
		if _, err := repo.InsertRole(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

const orgWriteCheckOwnerOnly = `[{"sub":"owner-sub","email":"owner@example.com","role":"OWNER"}]`

// A member add without a role, or with a role that is neither built in nor a custom role of this organization, is
// refused and adds no one; a built-in role and a custom role of the organization are added.
func TestAdminAPIOrganizationMemberAddNeedsAKnownRole(t *testing.T) {
	db := orgWriteCheckMembers(t)
	for body, msg := range map[string]string{
		`{"sub":"new-sub"}`:                     "role is required",
		`{"sub":"new-sub","role":""}`:           "role is required",
		`{"sub":"new-sub","role":"NOT_A_ROLE"}`: "No role named 'NOT_A_ROLE' in this organization",
		`{"sub":"new-sub","role":"AUDITOR"}`:    "No role named 'AUDITOR' in this organization",
	} {
		orgWriteCheckWant(t, db, http.MethodPost, "/organizations/org-1/members", body,
			http.StatusBadRequest, `{"error":{"code":"BAD_REQUEST","message":"`+msg+`"}}`)
	}
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations/org-1/members", "", http.StatusOK, orgWriteCheckOwnerOnly)

	orgWriteCheckWant(t, db, http.MethodPost, "/organizations/org-1/members", `{"sub":"new-sub","role":"SUPPORT"}`,
		http.StatusCreated, `{"data":{"sub":"new-sub","email":"new@example.com","role":"SUPPORT"}}`)
	orgWriteCheckWant(t, db, http.MethodPost, "/organizations/org-2/members", `{"sub":"new-sub","role":"MEMBER"}`,
		http.StatusCreated, `{"data":{"sub":"new-sub","email":"new@example.com","role":"MEMBER"}}`)
}

// A member role change to no role, or to a role that is neither built in nor a custom role of this organization, is
// refused and keeps the role; a custom role of the organization is set, and the last owner stays the owner.
func TestAdminAPIOrganizationMemberRoleNeedsAKnownRole(t *testing.T) {
	db := orgWriteCheckMembers(t)
	orgWriteCheckWant(t, db, http.MethodPost, "/organizations/org-1/members", `{"sub":"new-sub","role":"MEMBER"}`,
		http.StatusCreated, `{"data":{"sub":"new-sub","email":"new@example.com","role":"MEMBER"}}`)
	for body, msg := range map[string]string{
		`{}`:                    "role is required",
		`{"role":"NOT_A_ROLE"}`: "No role named 'NOT_A_ROLE' in this organization",
		`{"role":"AUDITOR"}`:    "No role named 'AUDITOR' in this organization",
	} {
		orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1/members/new-sub/role", body,
			http.StatusBadRequest, `{"error":{"code":"BAD_REQUEST","message":"`+msg+`"}}`)
	}
	orgWriteCheckWant(t, db, http.MethodGet, "/organizations/org-1/members", "", http.StatusOK,
		`[{"sub":"owner-sub","email":"owner@example.com","role":"OWNER"},{"sub":"new-sub","email":"new@example.com","role":"MEMBER"}]`)

	orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1/members/new-sub/role", `{"role":"SUPPORT"}`,
		http.StatusOK, `{"data":{"sub":"new-sub","email":"new@example.com","role":"SUPPORT"}}`)
	orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1/members/owner-sub/role", `{"role":"MEMBER"}`,
		http.StatusConflict, `{"error":{"code":"CONFLICT","message":"Cannot change role of the last owner"}}`)
}

// A member write that was refused for its user or member keeps that refusal when its role is bad as well.
func TestAdminAPIOrganizationMemberWriteKeepsItsEarlierRefusal(t *testing.T) {
	db := orgWriteCheckMembers(t)
	orgWriteCheckWant(t, db, http.MethodPost, "/organizations/org-1/members", `{"sub":"nobody","role":"NOT_A_ROLE"}`,
		http.StatusNotFound, `{"error":{"code":"NOT_FOUND","message":"User not found"}}`)
	orgWriteCheckWant(t, db, http.MethodPost, "/organizations/org-1/members", `{"sub":"owner-sub","role":"owner"}`,
		http.StatusConflict, `{"error":{"code":"CONFLICT","message":"User is already a member of this organization"}}`)
	orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1/members/nobody/role", `{"role":"NOT_A_ROLE"}`,
		http.StatusNotFound, `{"error":{"code":"NOT_FOUND","message":"Member not found"}}`)
	orgWriteCheckWant(t, db, http.MethodPut, "/organizations/org-1/members/owner-sub/role", `{"role":"NOT_A_ROLE"}`,
		http.StatusConflict, `{"error":{"code":"CONFLICT","message":"Cannot change role of the last owner"}}`)
}

// When the database cannot answer the billing profile check, the create does not say that the profile it was given,
// which exists, is not found.
func TestAdminAPIOrganizationProfileCheckFailureIsNotNotFound(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "status": "ACTIVE"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-0", "name": "Warm"})
	ctx := context.Background()
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE "billingProfile" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	c, b := orgWriteCheckCallWithin(t, db, http.MethodPost, "/organizations", `{"name":"o","billing_profile_id":"bp-1"}`, 300*time.Millisecond)
	if c != http.StatusBadRequest || b != `{"error":{"code":"BAD_REQUEST","message":"The billing profile could not be read. Send the request again."}}`+"\n" {
		t.Errorf("create with an existing profile while the check fails: %d %s, want 400 asking to send it again", c, b)
	}
}

// orgWriteCheckCallWithin is adminAPICall with a request that gives up after d.
func orgWriteCheckCallWithin(t *testing.T, db *pgdoc.DB, method, path, body string, d time.Duration) (int, string) {
	t.Helper()
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil,
		audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	r := chi.NewRouter()
	h.Routes(r)
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "pk-test"}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}
