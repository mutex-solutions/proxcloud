//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// What a customer changes in billing is in the organization's audit log, once, with who did it. A refused call is not.
func TestCustomerBillingChangesAreInTheAuditLog(t *testing.T) {
	f := newAuthzFixture(t)
	prices := pricing.NewRepo(f.db)
	gw := func(*billing.Gateway) payment.Gateway { return &fakeGW{} }
	h := org.NewBillingHandler(f.orgSvc, f.orgPolicy, f.billing, prices, billing.NewPayService(f.billing, prices),
		payment.NewAddFundsService(f.billing, prices, gw), payment.NewRegisterCardService(f.billing, gw), nil, "", user.NewRepo(f.db), nil)
	h.SetAudit(audit.NewService(audit.NewRepo(f.db), slog.New(slog.NewTextHandler(io.Discard, nil))))
	h.Routes(f.router)

	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember})
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true})
	mustInsert(t, f.db, "thirdPartyIntegration", pgdoc.M{"_id": "gw1", "name": "Stripe", "thirdParty": "Stripe",
		"config": pgdoc.M{"publicKey": "pk_x"}, "secret": pgdoc.M{"privateKey": "sk_x"}})
	const bp = "bp-1"
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": bp, "organizationId": orgID, "currency": "USD", "status": "ACTIVE"})
	planID := mustInsertID(t, f.db, "savingsPlan", savingsPlanDoc(t))

	call := func(method, path, body string) map[string]any {
		t.Helper()
		status, answer := f.do("owner", method, path, body)
		if status/100 != 2 {
			t.Fatalf("%s %s: %d %s", method, path, status, answer)
		}
		var env struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal([]byte(answer), &env) // some answers have no body
		return env.Data
	}
	one := func(action, resource, id string) audit.AuditEvent {
		t.Helper()
		ev := orgEvents(t, f.db, orgID, action, resource, 1)[0]
		if ev.Actor == nil || ev.Actor.ID != "owner" || ev.ResourceID != id || ev.Outcome != audit.OutcomeSuccess {
			t.Errorf("%s %s: actor %+v, resource %q (want %q), outcome %s", action, resource, ev.Actor, ev.ResourceID, id, ev.Outcome)
		}
		return ev
	}

	// Savings contracts.
	create := `{"savingsPlanId":"` + planID + `","durationMonths":12,"monthlyCommittedAmount":100,"startDate":"CURRENT_MONTH"}`
	f.want("mia", http.MethodPost, "/savings-contracts/"+bp, create, http.StatusForbidden)
	made := call(http.MethodPost, "/savings-contracts/"+bp, create)
	id := fmt.Sprint(made["id"])
	f.want("owner", http.MethodPost, "/savings-contracts/"+bp, create, http.StatusBadRequest)
	contract := "/savings-contracts/" + bp + "/" + id
	call(http.MethodPost, contract+"/extend", "")
	ev := one(audit.ActionCreate, "SAVINGS_CONTRACT", id)
	wantMeta(t, ev, map[string]any{"durationMonths": 12, "monthlyCommittedAmount": "100", "paidUpfront": false})
	if ev.ResourceDisplayName != "Saver" {
		t.Errorf("plan name %q", ev.ResourceDisplayName)
	}
	now := time.Now().UTC()
	end := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(1, 0, 0)
	wantChange(t, one(audit.ActionUpdate, "SAVINGS_CONTRACT", id), "endDate", end.Format("2006-01-02"), end.AddDate(1, 0, 0).Format("2006-01-02"))
	call(http.MethodPost, contract+"/cancel-non-upfront", "")
	f.want("owner", http.MethodDelete, contract, "", http.StatusBadRequest) // cancelled already
	paid := mustInsertID(t, f.db, "savingsContract", pgdoc.M{"billingProfileId": bp, "status": "ACTIVE", "paidUpfront": true, "paymentRecordedBy": "op"})
	f.want("owner", http.MethodDelete, "/savings-contracts/"+bp+"/"+paid, "", http.StatusBadRequest)
	for _, ev := range orgEvents(t, f.db, orgID, audit.ActionUpdate, "SAVINGS_CONTRACT", 2) { // extend and cancel, and none of the refused
		if ev.ResourceID != id {
			t.Errorf("event of a refused cancel: %+v", ev)
		}
		if len(ev.Changes) == 1 && ev.Changes[0].Field == "status" {
			wantChange(t, ev, "status", "ACTIVE", "CANCELLED")
		}
	}

	// Cards. A repeated confirm saves nothing and is no event.
	txn := fmt.Sprint(call(http.MethodPost, "/card/"+bp+"/add", `{"paymentGatewayId":"gw1"}`)["transactionId"])
	call(http.MethodGet, "/callbacks/payment/stripe/card/confirm/"+txn, "")
	call(http.MethodGet, "/callbacks/payment/stripe/card/confirm/"+txn, "")
	var card struct {
		ID string `json:"id"`
	}
	if found, err := f.db.C("creditCard").FindOne(t.Context(), pgdoc.M{"billingProfileId": bp}, &card); !found || err != nil {
		t.Fatal(found, err)
	}
	call(http.MethodPost, "/card/"+bp+"/"+card.ID+"/default", "")
	call(http.MethodDelete, "/card/"+card.ID, "")
	for _, ev := range []audit.AuditEvent{one(audit.ActionCreate, "CREDIT_CARD", ""), one(audit.ActionUpdate, "CREDIT_CARD", card.ID),
		one(audit.ActionDelete, "CREDIT_CARD", card.ID)} {
		if strings.Contains(fmt.Sprintf("%+v", ev), "4242") {
			t.Errorf("card number in the audit log: %+v", ev)
		}
	}

	// Bank transfers and bills.
	reported := mustInsertID(t, f.db, "bankTransfer", pgdoc.M{"status": "PENDING", "billingProfileId": bp, "referenceNumber": 7})
	call(http.MethodPost, "/payment/"+bp+"/bank-transfers/"+reported+"/submit", `{}`)
	f.want("owner", http.MethodPost, "/payment/"+bp+"/bank-transfers/"+reported+"/cancel", "", http.StatusConflict)
	wantMeta(t, one(audit.ActionUpdate, "BANK_TRANSFER", reported), map[string]any{"reported": true})
	cancelled := mustInsertID(t, f.db, "bankTransfer", pgdoc.M{"status": "PENDING", "billingProfileId": bp, "referenceNumber": 8})
	call(http.MethodPost, "/payment/"+bp+"/bank-transfers/"+cancelled+"/cancel", "")
	orgEvents(t, f.db, orgID, audit.ActionUpdate, "BANK_TRANSFER", 2)
	bill := mustInsertID(t, f.db, "bill", pgdoc.M{"billingProfileId": bp, "status": "SENT", "invoiceCurrency": "USD", "invoiceNumber": "INV-1", "items": []any{}})
	call(http.MethodPost, "/payment/"+bp+"/bill/"+bill+"/pay", "")
	wantMeta(t, one(audit.ActionUpdate, "BILL", bill), map[string]any{"status": "PAID"})

	// The billing profile itself.
	call(http.MethodPut, "/billing-profile/"+bp, `{"paymentMode":"POSTPAID"}`)
	wantMeta(t, one(audit.ActionUpdate, "BILLING_PROFILE", bp), map[string]any{"updated": "payment settings"})
	call(http.MethodPut, "/billing-profile/"+bp, `{"contacts":[]}`)
	f.want("owner", http.MethodPut, "/billing-profile/"+bp, `{"firstName":"Ada"}`, http.StatusBadRequest)
	call(http.MethodPut, "/billing-profile/"+bp, `{"firstName":"Ada","lastName":"Ng","address":"Road 1","city":"Oslo","country":"US","phone":"+14155552671"}`)
	orgEvents(t, f.db, orgID, audit.ActionUpdate, "BILLING_PROFILE", 3)
	other := fmt.Sprint(call(http.MethodPost, "/billing-profile", `{"organizationId":"`+orgID+`"}`)["id"])
	one(audit.ActionCreate, "BILLING_PROFILE", other)
	call(http.MethodDelete, "/billing-profile/"+other, "")
	one(audit.ActionDelete, "BILLING_PROFILE", other)
}

func wantChange(t *testing.T, ev audit.AuditEvent, field, from, to string) {
	t.Helper()
	if len(ev.Changes) != 1 || ev.Changes[0].Field != field || !strings.HasPrefix(fmt.Sprint(ev.Changes[0].OldValue), from) ||
		!strings.HasPrefix(fmt.Sprint(ev.Changes[0].NewValue), to) {
		t.Errorf("%s %s: changes %+v, want %s from %s to %s", ev.Action, ev.ResourceType, ev.Changes, field, from, to)
	}
}
