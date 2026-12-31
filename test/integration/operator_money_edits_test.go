//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func storedDoc(t *testing.T, db *pgdoc.DB, table, id string) pgdoc.M {
	t.Helper()
	var doc pgdoc.M
	if found, err := db.C(table).Get(context.Background(), id, &doc); err != nil || !found {
		t.Fatalf("%s %s: found %v, %v", table, id, found, err)
	}
	return doc
}

// An edit of a deposit keeps the link to the credit it made: the refund finds the credit by it, and refuses a spent one.
func TestTransactionEditKeepsTheCreditLink(t *testing.T) {
	db := creditAmountProfile(t)
	mustInsert(t, db, "thirdPartyIntegration", pgdoc.M{"_id": "gw-card", "name": "Stripe", "thirdParty": "Stripe"})
	mustInsert(t, db, "accountCredit", pgdoc.M{"_id": "txn-1", "billingProfileId": "bp-1", "initialAmount": decimalOf(t, "10"), "amount": decimalOf(t, "4"), "currency": "USD"})
	mustInsert(t, db, "accountCreditTransaction", pgdoc.M{"_id": "txn-1", "status": "SUCCESS", "billingProfileId": "bp-1", "paymentGatewayId": "gw-card",
		"externalId": "pi_fake", "currency": "USD", "amount": decimalOf(t, "10"), "exchangeRate": decimalOf(t, "1"),
		"accountCredit": pgdoc.M{"id": "txn-1", "billingProfileId": "bp-1", "amount": "10", "currency": "USD"}})

	_, out := depositAmountConsoleCall(t, db, http.MethodGet, "/admin/account-credit-transactions/txn-1", "")
	var own struct{ Data json.RawMessage }
	if err := json.Unmarshal([]byte(out), &own); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{string(own.Data),
		`{"status":"SUCCESS","billingProfileId":"bp-1","paymentGatewayId":"gw-card","externalId":"pi_fake","currency":"USD","amount":10,"accountCredit":{"id":"other"}}`} {
		if code, out := creditConsoleCall(t, db, http.MethodPut, "/admin/account-credit-transactions/txn-1", body); code != http.StatusOK {
			t.Fatalf("edit with %s: %d %s", body, code, out)
		}
		if link, _ := storedDoc(t, db, "accountCreditTransaction", "txn-1")["accountCredit"].(map[string]any); link["id"] != "txn-1" {
			t.Errorf("after the edit with %s the credit link is %v, want txn-1", body, link)
		}
	}
	if code, out := depositAmountConsoleCall(t, db, http.MethodPost, "/admin/account-credit-transactions/refund/txn-1", ""); code != http.StatusBadRequest ||
		!strings.Contains(out, "already been spent") {
		t.Errorf("refund of the spent deposit after the edit: %d %s, want 400", code, out)
	}
}

// A value that is no amount, rate or status is refused on the three kinds of transaction, and nothing is written.
func TestTransactionEditRefusesBadValues(t *testing.T) {
	db := freshPG(t)
	for path, table := range map[string]string{
		"account-credit-transactions": "accountCreditTransaction", "collect-transactions": "collectTransaction", "credit-card-transaction": "creditCardTransaction",
	} {
		mustInsert(t, db, table, pgdoc.M{"_id": "txn-1", "status": "PENDING", "currency": "USD", "amount": decimalOf(t, "10"), "exchangeRate": decimalOf(t, "1")})
		for _, bad := range []string{`"amount":"abc"`, `"amount":{}`, `"amount":-1`, `"amount":10,"exchangeRate":"x"`, `"amount":10,"exchangeRate":0`, `"amount":10,"status":"DONE"`} {
			if code, out := creditConsoleCall(t, db, http.MethodPut, "/admin/"+path+"/txn-1", `{`+bad+`}`); code != http.StatusBadRequest {
				t.Errorf("PUT %s {%s}: %d %s, want 400", path, bad, code, out)
			}
		}
		if got := storedDoc(t, db, table, "txn-1"); got["amount"] != "10" || got["status"] != "PENDING" || got["currency"] != "USD" {
			t.Errorf("%s after the refused edits: %v", table, got)
		}
		want := http.StatusBadRequest
		if table == "creditCardTransaction" { // the verification of a card is one of 0
			want = http.StatusOK
		}
		if code, out := creditConsoleCall(t, db, http.MethodPut, "/admin/"+path+"/txn-1", `{"status":"PENDING","amount":0}`); code != want {
			t.Errorf("PUT %s with 0: %d %s, want %d", path, code, out, want)
		}
	}
}

// A user keeps an email of their own, and a new one is not confirmed until the identity provider says so.
func TestAdminUserEditEmail(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "users", pgdoc.M{"_id": "a", "sub": "sub-a", "email": "a@example.invalid", "emailConfirmedAt": "2026-01-02T03:04:05Z"})
	mustInsert(t, db, "users", pgdoc.M{"_id": "b", "sub": "sub-b", "email": "b@example.invalid", "emailConfirmedAt": "2026-01-02T03:04:05Z"})
	put := func(email string) (int, string) {
		return creditConsoleCall(t, db, http.MethodPut, "/admin/user/a", `{"sub":"sub-a","email":"`+email+`"}`)
	}
	if code, out := put("B@example.invalid"); code != http.StatusBadRequest || !strings.Contains(out, "User with this email already exists") {
		t.Errorf("the email of another user: %d %s, want 400", code, out)
	}
	if code, out := put("a@example.invalid"); code != http.StatusOK {
		t.Errorf("the same email: %d %s", code, out)
	}
	if got := storedDoc(t, db, "users", "a"); got["email"] != "a@example.invalid" || got["emailConfirmedAt"] == nil {
		t.Errorf("after an edit that keeps the email: %v", got)
	}
	if code, out := put("new@example.invalid"); code != http.StatusOK {
		t.Errorf("a new email: %d %s", code, out)
	}
	if got := storedDoc(t, db, "users", "a"); got["email"] != "new@example.invalid" || got["emailConfirmedAt"] != nil {
		t.Errorf("after a new email: %v, want it unconfirmed", got)
	}
}

// movedBill runs write while the bill moves from bp-a to bp-b: write has read it and waits for the lock of bp-a.
func movedBill(t *testing.T, status string, write func(db *pgdoc.DB)) *pgdoc.DB {
	t.Helper()
	db := freshPG(t)
	mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	for _, id := range []string{"bp-a", "bp-b"} {
		mustInsert(t, db, "billingProfile", pgdoc.M{"_id": id, "status": billing.StatusActive, "currency": "USD"})
	}
	mustInsert(t, db, "bill", pgdoc.M{"_id": "bill-1", "billingProfileId": "bp-a", "status": status, "invoiceCurrency": "USD",
		"billingCycle": pgdoc.M{"startDate": "2026-08-01T00:00:00Z", "endDate": "2026-08-31T23:59:59Z"},
		"items":        []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "100")}}})
	done := make(chan struct{})
	if err := billing.NewRepo(db).WithProfileLock(t.Context(), "bp-a", func(ctx context.Context) error {
		go func() { defer close(done); write(db) }()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			var waiting bool
			if err := db.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_database d ON d.oid=l.database
				WHERE l.locktype='advisory' AND NOT l.granted AND d.datname=current_database())`).Scan(&waiting); err != nil {
				return err
			}
			if waiting {
				break
			}
			if time.Now().After(deadline) {
				return errors.New("the write never waited for the lock")
			}
		}
		_, err := db.C("bill").SetByID(ctx, "bill-1", pgdoc.M{"billingProfileId": "bp-b"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	return db
}

// A bill that moved to another customer after it was read is neither paid nor deleted under the lock of the previous one.
func TestBillMovedWhileItsWriterWaits(t *testing.T) {
	const iss, cid = "test-iss", "test-cid"
	op := &httpx.RequestContext{Sub: "op-1", Issuer: iss, Azp: cid}
	for name, call := range map[string][3]string{
		"record a payment": {http.MethodPost, "/admin/bill/bill-1/record-payment", `{"method":"OTHER","amount":150}`},
		"delete":           {http.MethodDelete, "/admin/bill/bill-1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			db := movedBill(t, "SENT", func(db *pgdoc.DB) {
				if w := doAdmin(newAdminRouter(db, iss, cid, nil), op, call[0], call[1], call[2]); w.Code != http.StatusConflict ||
					!strings.Contains(w.Body.String(), "moved to another customer") {
					t.Errorf("%d %s, want 409", w.Code, w.Body)
				}
			})
			if got := storedDoc(t, db, "bill", "bill-1"); got["billingProfileId"] != "bp-b" || got["status"] != "SENT" {
				t.Errorf("the bill is %v, want it SENT with bp-b", got)
			}
			for _, table := range []string{"collectTransaction", "accountCredit"} {
				if n, err := db.C(table).Count(t.Context(), nil); err != nil || n != 0 {
					t.Errorf("%d rows in %s, %v; want none", n, table, err)
				}
			}
		})
	}
	t.Run("send", func(t *testing.T) {
		db := movedBill(t, "OPEN", func(db *pgdoc.DB) {
			repo := billing.NewRepo(db)
			bp, err := repo.FindByID(t.Context(), "bp-a")
			if err != nil {
				t.Error(err)
				return
			}
			if sent, err := billing.NewBillSendService(repo, pricing.NewRepo(db)).SendBillForProfile(t.Context(), bp, time.Now().UTC()); err != nil || sent {
				t.Errorf("send: %v, %v; want nothing sent", sent, err)
			}
		})
		if got := storedDoc(t, db, "bill", "bill-1"); got["status"] != "OPEN" {
			t.Errorf("the bill is %v, want it OPEN: the new customer's send issues it", got)
		}
	})
}

// An edit of a promotional credit takes no negative amount or validity; one that names no credit is no change.
func TestPromotionalCreditEditChecks(t *testing.T) {
	db := freshPG(t)
	l := newOperatorLog(t, db, nil)
	mustInsert(t, db, "promotionalCredit", pgdoc.M{"_id": "pc-1", "billingProfileId": "bp-1", "initialAmount": decimalOf(t, "5"), "remainingAmount": decimalOf(t, "5"), "expirationDate": "2030-01-01T00:00:00Z"})
	for _, bad := range []string{`"amount":-1`, `"amount":"abc"`, `"daysValidity":-3`} {
		l.call(http.MethodPut, "/admin/promotional-credits/pc-1", `{"billingProfileId":"bp-1",`+bad+`}`, http.StatusBadRequest)
	}
	if got := storedDoc(t, db, "promotionalCredit", "pc-1"); got["remainingAmount"] != "5" || got["expirationDate"] != "2030-01-01T00:00:00Z" {
		t.Errorf("after the refused edits: %v", got)
	}
	l.call(http.MethodPut, "/admin/promotional-credits/unknown", `{"billingProfileId":"bp-1","amount":1}`, http.StatusOK)
	l.call(http.MethodPut, "/admin/promotional-credits/pc-1", `{"billingProfileId":"bp-1","amount":0}`, http.StatusOK)
	if got := storedDoc(t, db, "promotionalCredit", "pc-1"); got["remainingAmount"] != "0" {
		t.Errorf("after the edit to 0: %v", got)
	}
	time.Sleep(300 * time.Millisecond) // the log is written in the background
	if n, err := db.C("auditEvent").Count(t.Context(), pgdoc.M{"action": "UPDATE", "outcome": "SUCCESS"}); err != nil || n != 1 {
		t.Errorf("%d UPDATE events, %v; want the one of the edit that changed something", n, err)
	}
}

// The code of a promotion is compared as it is stored, without the spaces around it.
func TestPromotionCodeEditDuplicateWithSpaces(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "promotionCode", pgdoc.M{"_id": "pc-a", "code": "SPRING", "amount": decimalOf(t, "5"), "status": "ACTIVE"})
	mustInsert(t, db, "promotionCode", pgdoc.M{"_id": "pc-b", "code": "AUTUMN", "amount": decimalOf(t, "5"), "status": "ACTIVE"})
	if code, out := creditConsoleCall(t, db, http.MethodPut, "/admin/promotion-codes/pc-b", `{"code":" spring ","amount":5}`); code != http.StatusBadRequest ||
		!strings.Contains(out, "already exists") {
		t.Errorf("a code another promotion has: %d %s, want 400", code, out)
	}
	if code, out := creditConsoleCall(t, db, http.MethodPut, "/admin/promotion-codes/pc-b", `{"code":" AUTUMN ","amount":6}`); code != http.StatusOK {
		t.Errorf("its own code: %d %s", code, out)
	}
	if got := storedDoc(t, db, "promotionCode", "pc-b"); got["code"] != "AUTUMN" || got["amount"] != "6" {
		t.Errorf("stored %v", got)
	}
}

// Somebody who is no operator gets one answer to a replay, whatever job the id names.
func TestDurableReplayRefusalDoesNotDependOnTheJob(t *testing.T) {
	db := freshPG(t)
	jobs := durablejobs.New(db)
	if err := jobs.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	id, err := jobs.Enqueue(t.Context(), durablejobs.TemplateUpdateVM, "k", []byte(`{}`), 3)
	if err != nil {
		t.Fatal(err)
	}
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", operatorRealm, operatorClient)
	h.SetDurableJobs(jobs, nil, func(*durablejobs.Job) error { return nil })
	r := chi.NewRouter()
	h.Routes(r)
	replay := func(id string) *httptest.ResponseRecorder {
		return doAdmin(r, &httpx.RequestContext{Sub: "customer", Issuer: "customers"}, http.MethodPost, "/admin/durable-jobs/"+id+"/replay", `{"reason":"because it is dead"}`)
	}
	known, unknown := replay(id), replay("00000000-0000-4000-8000-000000000000")
	if known.Code != http.StatusForbidden || unknown.Code != http.StatusForbidden || known.Body.String() != unknown.Body.String() {
		t.Errorf("a job: %d %s; no job: %d %s; want the same 403", known.Code, known.Body, unknown.Code, unknown.Body)
	}
}
