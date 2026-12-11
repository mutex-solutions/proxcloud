//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type creditAmountCase struct {
	amountJSON string // the raw JSON value of "amount"
	wantCode   int
	wantMsg    string
}

// creditAmountCases: an amount of zero or below is refused like an amount that is not a number.
var creditAmountCases = []creditAmountCase{
	{"0", http.StatusBadRequest, "Invalid amount"},
	{"-100", http.StatusBadRequest, "Invalid amount"},
	{"-0", http.StatusBadRequest, "Invalid amount"},
	{"0.0001", http.StatusOK, ""},
}

func creditAmountProfile(t *testing.T) *pgdoc.DB {
	t.Helper()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "status": billing.StatusActive, "currency": "USD"})
	return db
}

// assertCreditGrantOutcome checks what the profile holds after one grant: no credit and a zero balance when it was refused.
func assertCreditGrantOutcome(t *testing.T, db *pgdoc.DB, accepted bool) {
	t.Helper()
	code, list := creditAdminAPICall(t, db, http.MethodGet, "/account_credits?billing_profile_id=bp-1", "")
	if code != http.StatusOK {
		t.Fatalf("list credits: %d %s", code, list)
	}
	var page struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(list), &page); err != nil {
		t.Fatal(err)
	}
	bal, err := billing.NewBalanceService(billing.NewRepo(db)).CurrentBalance(context.Background(), "bp-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if accepted {
		if len(page.Data) != 1 || !bal.IsPositive() {
			t.Errorf("after an accepted grant: credits %s, balance %s, want 1 credit and a balance above zero", list, bal)
		}
		return
	}
	if len(page.Data) != 0 || !bal.IsZero() {
		t.Errorf("after a refused grant: credits %s, balance %s, want none and 0", list, bal)
	}
}

func creditAdminAPICall(t *testing.T, db *pgdoc.DB, method, path, body string) (int, string) {
	t.Helper()
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("dev-key")),
		audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	r := chi.NewRouter()
	h.Routes(r)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// TestAdminAPIAccountCreditAmountAboveZero: POST /admin-api/v1/account_credits grants only an amount above zero.
func TestAdminAPIAccountCreditAmountAboveZero(t *testing.T) {
	cases := append(creditAmountCases, creditAmountCase{`"ten"`, http.StatusBadRequest, "Malformed request body"})
	for _, c := range cases {
		t.Run(c.amountJSON, func(t *testing.T) {
			db := creditAmountProfile(t)
			code, out := creditAdminAPICall(t, db, http.MethodPost, "/account_credits", `{"billing_profile_id":"bp-1","amount":`+c.amountJSON+`}`)
			if code != c.wantCode || !strings.Contains(out, c.wantMsg) {
				t.Errorf("credit of %s: %d %s, want %d %q", c.amountJSON, code, out, c.wantCode, c.wantMsg)
			}
			assertCreditGrantOutcome(t, db, c.wantCode == http.StatusOK)
		})
	}
}

func creditConsoleCall(t *testing.T, db *pgdoc.DB, method, path, body string) (int, string) {
	t.Helper()
	const iss, cid = "test-iss", "test-cid"
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "r1", iss, cid)
	router := chi.NewRouter()
	h.Routes(router)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// TestAdminConsoleAccountCreditAmountAboveZero: the console's grant (POST /admin/account-credit/{billingProfileId})
// grants only an amount above zero.
func TestAdminConsoleAccountCreditAmountAboveZero(t *testing.T) {
	cases := append(creditAmountCases, creditAmountCase{`"ten"`, http.StatusBadRequest, "Invalid request body"})
	for _, c := range cases {
		t.Run(c.amountJSON, func(t *testing.T) {
			db := creditAmountProfile(t)
			code, out := creditConsoleCall(t, db, http.MethodPost, "/admin/account-credit/bp-1", `{"amount":`+c.amountJSON+`}`)
			if code != c.wantCode || !strings.Contains(out, c.wantMsg) {
				t.Errorf("credit of %s: %d %s, want %d %q", c.amountJSON, code, out, c.wantCode, c.wantMsg)
			}
			assertCreditGrantOutcome(t, db, c.wantCode == http.StatusOK)
		})
	}
}

// TestAdminConsoleAccountCreditUpdateAmountNotBelowZero: the console's update (PUT /admin/account-credit/{accountId})
// refuses an amount below zero and leaves the stored credit as it was. 0 is what is left of a used-up credit and is
// accepted; an update without an amount removes the stored amount, which the list shows as 0.
func TestAdminConsoleAccountCreditUpdateAmountNotBelowZero(t *testing.T) {
	const fields = `"currency":"USD","invoiceCurrency":"USD","initialAmount":50`
	for _, c := range []struct {
		name, body string
		wantCode   int
		wantMsg    string
		wantStored string // the amount in the Admin API's list of the profile's credits afterwards
	}{
		{"zero", `{` + fields + `,"amount":0}`, http.StatusOK, `"amount":"0"`, `"amount":0,`},
		{"negative", `{` + fields + `,"amount":-100}`, http.StatusBadRequest, "Invalid amount", `"amount":50,`},
		{"one cent below zero", `{` + fields + `,"amount":-0.01}`, http.StatusBadRequest, "Invalid amount", `"amount":50,`},
		{"positive", `{` + fields + `,"amount":20}`, http.StatusOK, `"amount":"20"`, `"amount":20,`},
		{"no amount", `{` + fields + `}`, http.StatusOK, `"initialAmount":"50"`, `"amount":0,`},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := creditAmountProfile(t)
			code, out := creditConsoleCall(t, db, http.MethodPost, "/admin/account-credit/bp-1", `{"amount":50}`)
			var created struct {
				Data struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(out), &created); code != http.StatusOK || err != nil {
				t.Fatalf("grant of 50: %d %s", code, out)
			}
			code, out = creditConsoleCall(t, db, http.MethodPut, "/admin/account-credit/"+created.Data.ID, c.body)
			if code != c.wantCode || !strings.Contains(out, c.wantMsg) {
				t.Errorf("update %s: %d %s, want %d %q", c.body, code, out, c.wantCode, c.wantMsg)
			}
			if _, list := creditAdminAPICall(t, db, http.MethodGet, "/account_credits?billing_profile_id=bp-1", ""); !strings.Contains(list, c.wantStored) {
				t.Errorf("after update %s: credits %s, want %s", c.body, list, c.wantStored)
			}
		})
	}
}
