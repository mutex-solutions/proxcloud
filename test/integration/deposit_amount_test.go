//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// depositAmountConsoleCall is creditConsoleCall with the deposit settle and the billing repo wired, and the server's
// panic recoverer, so a crash in a route is a 500 for the test to assert on.
func depositAmountConsoleCall(t *testing.T, db *pgdoc.DB, method, path, body string) (int, string) {
	t.Helper()
	const iss, cid = "test-iss", "test-cid"
	repo := billing.NewRepo(db)
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, payment.NewAddFundsService(repo, pricing.NewRepo(db), nil), nil, repo,
		nil, nil, nil, nil, "r1", iss, cid)
	router := chi.NewRouter()
	router.Use(middleware.Recoverer)
	h.Routes(router)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// depositAmountState reads back, through the operator routes, what the profile and the deposit hold.
func depositAmountState(t *testing.T, db *pgdoc.DB) (credits, balance, deposit, transfer string) {
	t.Helper()
	_, credits = creditAdminAPICall(t, db, http.MethodGet, "/account_credits?billing_profile_id=bp-1", "")
	bal, err := billing.NewBalanceService(billing.NewRepo(db)).CurrentBalance(context.Background(), "bp-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, deposit = depositAmountConsoleCall(t, db, http.MethodGet, "/admin/account-credit-transactions/txn-1", "")
	_, transfer = creditConsoleCall(t, db, http.MethodGet, "/admin/bank-transfer/bt-1", "")
	return credits, bal.String(), deposit, transfer
}

// depositAmountEdit is the operator's record edit of deposit txn-1; amountJSON "" leaves the amount out.
func depositAmountEdit(t *testing.T, db *pgdoc.DB, amountJSON string) {
	t.Helper()
	body := `{"status":"PENDING","billingProfileId":"bp-1","paymentGatewayId":"gw-bank","currency":"USD"`
	if amountJSON != "" {
		body += `,"amount":` + amountJSON
	}
	if code, out := creditConsoleCall(t, db, http.MethodPut, "/admin/account-credit-transactions/txn-1", body+`}`); code != http.StatusOK {
		t.Fatalf("edit to %q: %d %s", amountJSON, code, out)
	}
}

// depositAmountSeed stores deposit txn-1 of 10 and its bank transfer bt-1, in the transfer status given.
func depositAmountSeed(t *testing.T, transferStatus string) *pgdoc.DB {
	t.Helper()
	db := creditAmountProfile(t)
	mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-bank", "name": "Bank", "thirdParty": "BankTransfer"})
	mustInsert(t, db, "accountCreditTransaction", pgdoc.M{
		"_id": "txn-1", "status": "PENDING", "billingProfileId": "bp-1", "paymentGatewayId": "gw-bank", "externalId": "bt-1",
		"currency": "USD", "amount": decimalOf(t, "10"), "grossAmount": decimalOf(t, "10"),
	})
	mustInsert(t, db, "bankTransfer", pgdoc.M{
		"_id": "bt-1", "status": transferStatus, "paymentGatewayId": "gw-bank", "accountCreditTransactionId": "txn-1",
		"billingProfileId": "bp-1", "grossAmount": decimalOf(t, "10"), "currency": "USD",
	})
	return db
}

const depositAmountRefusal = "Amount is required and must be positive."

// TestBankTransferApproveCustomerDepositRoundedToZero: a customer's bank transfer request for 0.004 is accepted and
// stored as 0; its approval is refused and the transfer stays pending, to be rejected.
func TestBankTransferApproveCustomerDepositRoundedToZero(t *testing.T) {
	ctx := context.Background()
	db := creditAmountProfile(t)
	mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-bank", "name": "Bank", "thirdParty": "BankTransfer"})
	repo := billing.NewRepo(db)
	amt := decimalOf(t, "0.004")
	resp, err := payment.NewAddFundsService(repo, pricing.NewRepo(db), nil).AddFunds(ctx,
		&billing.BillingProfile{ID: "bp-1", Currency: "USD"}, payment.AddFundsRequest{PaymentGatewayID: "gw-bank", Amount: &amt})
	if err != nil || resp.NetAmount != "0" {
		t.Fatalf("customer request of 0.004: %+v, %v; want accepted with an amount of 0", resp, err)
	}
	code, out := depositAmountConsoleCall(t, db, http.MethodPost, "/admin/bank-transfer/"+resp.ExternalPaymentID+"/approve", "")
	_, transfer := creditConsoleCall(t, db, http.MethodGet, "/admin/bank-transfer/"+resp.ExternalPaymentID, "")
	credits, _ := repo.AccountCreditsByProfile(ctx, "bp-1")
	if code != http.StatusBadRequest || !strings.Contains(out, depositAmountRefusal) || len(credits) != 0 ||
		!strings.Contains(transfer, `"status":"PENDING"`) {
		t.Errorf("approve: %d %s; credits %d, transfer %s; want 400 %q, no credit, PENDING",
			code, out, len(credits), transfer, depositAmountRefusal)
	}
}

// TestBankTransferApproveDepositAmountAboveZero: approving a bank transfer whose pending deposit was edited to an
// amount not above zero (zero, below zero or none) is refused and writes nothing; the operator corrects the amount and approves
// again.
func TestBankTransferApproveDepositAmountAboveZero(t *testing.T) {
	for _, c := range []struct {
		name, amountJSON string // amountJSON "" sends the edit without an amount
		refused          bool
	}{
		{"negative", "-100", true},
		{"zero", "0", true},
		{"minus zero", "-0", true},
		{"no amount", "", true},
		{"small", "0.0001", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := depositAmountSeed(t, "PENDING")
			depositAmountEdit(t, db, c.amountJSON)

			code, out := depositAmountConsoleCall(t, db, http.MethodPost, "/admin/bank-transfer/bt-1/approve", "")
			credits, bal, deposit, transfer := depositAmountState(t, db)
			if !c.refused {
				if code != http.StatusOK || !strings.Contains(credits, `"amount":0.0001,`) || bal != "0.0001" {
					t.Errorf("approve: %d %s; credits %s, balance %s; want 200 and a credit of 0.0001", code, out, credits, bal)
				}
				return
			}
			if code != http.StatusBadRequest || !strings.Contains(out, depositAmountRefusal) {
				t.Errorf("approve: %d %s, want 400 %q", code, out, depositAmountRefusal)
			}
			if strings.Contains(credits, `"id"`) || bal != "0" || !strings.Contains(deposit, `"status":"PENDING"`) ||
				!strings.Contains(transfer, `"status":"PENDING"`) {
				t.Errorf("after the refused approval: credits %s, balance %s, deposit %s, transfer %s; "+
					"want no credit, 0, both PENDING", credits, bal, deposit, transfer)
			}

			depositAmountEdit(t, db, "10")
			code, out = depositAmountConsoleCall(t, db, http.MethodPost, "/admin/bank-transfer/bt-1/approve", "")
			credits, bal, deposit, _ = depositAmountState(t, db)
			if code != http.StatusOK || !strings.Contains(credits, `"amount":10,`) || bal != "10" ||
				!strings.Contains(deposit, `"status":"SUCCESS"`) {
				t.Errorf("approve after correcting: %d %s; credits %s, balance %s, deposit %s; want 200, a credit of 10, SUCCESS",
					code, out, credits, bal, deposit)
			}

			code, out = depositAmountConsoleCall(t, db, http.MethodPost, "/admin/bank-transfer/bt-1/approve", "")
			credits, bal, _, _ = depositAmountState(t, db)
			if code != http.StatusConflict || !strings.Contains(out, "Bank transfer is already APPROVED") || bal != "10" ||
				strings.Count(credits, `"id"`) != 1 {
				t.Errorf("second approval: %d %s; credits %s, balance %s; want 409 and still one credit of 10", code, out, credits, bal)
			}
		})
	}
}
