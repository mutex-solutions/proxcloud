//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func adminAPICall(t *testing.T, db *pgdoc.DB, method, path, body string) (int, string) {
	t.Helper()
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil,
		audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	r := chi.NewRouter()
	h.Routes(r)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// putStoredProfile stores an ACTIVE profile with contact and company fields and the settings the console and the
// activation set, PUTs body to it and answers the stored document and the answer's data.
func putStoredProfile(t *testing.T, body string) (stored, answer pgdoc.M) {
	t.Helper()
	db := freshPG(t)
	mustInsert(t, db, "users", user.User{Sub: "member-sub"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "org-1", "name": "Org", "billingProfileId": "bp-1"})
	mustInsert(t, db, "billingProfile", pgdoc.M{
		"_id": "bp-1", "organizationId": "org-1", "sub": "member-sub", "status": billing.StatusActive,
		"email": "old@example.test", "firstName": "Old", "lastName": "Name", "currency": "USD",
		"company": true, "companyName": "Old Co", "vatCode": "XX123", "address": "1 Old Street", "city": "Oldtown",
		"zipCode": "00001", "county": "Old Region", "country": "XX", "phone": "+000",
		"paymentMode": billing.PaymentModePostpaid, "taxPayer": true,
		"createdAt":               "2026-01-01T00:00:00Z",
		"activatedAt":             "2026-01-02T03:04:05Z",
		"activationConstraints":   []pgdoc.M{{"source": "ADMIN_API", "passedAt": "2026-01-02T03:04:05Z"}},
		"overwriteSuspension":     true,
		"suspensionConfiguration": pgdoc.M{"enabled": true},
		"taxConfiguration":        pgdoc.M{"reverseCharge": true},
		"contacts":                []pgdoc.M{{"email": "old@example.test", "name": "Old Name"}, {"email": "accounts@example.test", "name": "Accounts"}},
	})
	code, out := adminAPICall(t, db, http.MethodPut, "/billing_profiles/bp-1", body)
	if code != http.StatusOK {
		t.Fatalf("PUT: %d %s", code, out)
	}
	var env struct{ Data pgdoc.M }
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("billingProfile").Get(context.Background(), "bp-1", &stored); err != nil {
		t.Fatal(err)
	}
	return stored, env.Data
}

const contactOnlyPut = `{"members":[{"sub":"member-sub"}],"first_name":"New","last_name":"Name","email":"new@example.test"}`

// A PUT replaces the contact and company fields; what it does not write stays as stored.
func TestAdminAPIProfilePutKeepsWhatItDoesNotWrite(t *testing.T) {
	got, _ := putStoredProfile(t, contactOnlyPut)
	if got["email"] != "new@example.test" {
		t.Errorf("email = %v, want new@example.test", got["email"])
	}
	want := pgdoc.M{
		"organizationId": "org-1", "currency": "USD", "paymentMode": billing.PaymentModePostpaid, "taxPayer": true,
		"activatedAt": "2026-01-02T03:04:05Z", "createdAt": "2026-01-01T00:00:00Z", "overwriteSuspension": true,
		"activationConstraints":   []any{map[string]any{"source": "ADMIN_API", "passedAt": "2026-01-02T03:04:05Z"}},
		"suspensionConfiguration": map[string]any{"enabled": true},
		"taxConfiguration":        map[string]any{"reverseCharge": true},
	}
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("after a PUT that did not carry it, %s = %v, want %v", k, got[k], v)
		}
	}
}

// The invoice recipients the customer or the console set are not the PUT's to change.
func TestAdminAPIProfilePutKeepsInvoiceRecipients(t *testing.T) {
	got, _ := putStoredProfile(t, contactOnlyPut)
	want := []any{map[string]any{"email": "old@example.test", "name": "Old Name"},
		map[string]any{"email": "accounts@example.test", "name": "Accounts"}}
	if !reflect.DeepEqual(got["contacts"], want) {
		t.Errorf("invoice recipients after a PUT = %v, want %v", got["contacts"], want)
	}
}

// The contact and company fields are replaced as a set: one the body leaves out is cleared.
func TestAdminAPIProfilePutClearsContactFieldsLeftOut(t *testing.T) {
	got, answer := putStoredProfile(t, contactOnlyPut)
	for _, k := range []string{"companyName", "vatCode", "address", "city", "zipCode", "county", "country", "phone"} {
		if v, ok := got[k]; ok {
			t.Errorf("stored %s = %v, want it cleared", k, v)
		}
	}
	if got["company"] != false {
		t.Errorf("stored company = %v, want false", got["company"])
	}
	for _, k := range []string{"company_name", "tax_number", "address", "city", "zip_code", "region", "country", "phone"} {
		if v, ok := answer[k]; ok {
			t.Errorf("answered %s = %v, want it cleared", k, v)
		}
	}
}

// organization_id and currency are written when the body carries them.
func TestAdminAPIProfilePutWritesOrganizationAndCurrencyWhenSent(t *testing.T) {
	got, _ := putStoredProfile(t, `{"members":[{"sub":"member-sub"}],"organization_id":"org-2","currency":"EUR",
		"first_name":"New","last_name":"Name","email":"new@example.test"}`)
	if got["organizationId"] != "org-2" || got["currency"] != "EUR" {
		t.Errorf("organizationId, currency = %v, %v, want org-2, EUR", got["organizationId"], got["currency"])
	}
}

// status is not a field of the PUT: one in the body changes nothing.
func TestAdminAPIProfilePutKeepsStatus(t *testing.T) {
	got, answer := putStoredProfile(t, `{"members":[{"sub":"member-sub"}],"status":"SUSPENDED",
		"first_name":"New","last_name":"Name","email":"new@example.test"}`)
	if got["status"] != billing.StatusActive || answer["status"] != billing.StatusActive {
		t.Errorf("status stored %v, answered %v, want %s", got["status"], answer["status"], billing.StatusActive)
	}
}

// The answer is the profile as the GET shows it.
func TestAdminAPIProfilePutAnswer(t *testing.T) {
	_, answer := putStoredProfile(t, `{"members":[{"sub":"member-sub"}],"first_name":"New","last_name":"Name",
		"email":"new@example.test","company":true,"company_name":"New Co","tax_number":"YY456","address":"2 New Street",
		"city":"Newtown","zip_code":"00002","region":"New Region","country":"YY","phone":"+111"}`)
	if _, ok := answer["updated_at"].(string); !ok {
		t.Errorf("updated_at = %v, want a time", answer["updated_at"])
	}
	delete(answer, "updated_at")
	want := pgdoc.M{
		"id": "bp-1", "organization_id": "org-1", "status": billing.StatusActive,
		"members":    []any{map[string]any{"sub": "member-sub"}},
		"first_name": "New", "last_name": "Name", "email": "new@example.test", "company": true, "company_name": "New Co",
		"tax_number": "YY456", "address": "2 New Street", "city": "Newtown", "zip_code": "00002", "region": "New Region",
		"country": "YY", "phone": "+111", "currency": "USD", "created_at": "2026-01-01T00:00:00Z",
	}
	if !reflect.DeepEqual(answer, want) {
		t.Errorf("answer = %v\nwant %v", answer, want)
	}
}
