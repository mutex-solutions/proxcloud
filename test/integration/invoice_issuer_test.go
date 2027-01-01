//go:build integration

package integration

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A billing configuration that its readers cannot decode is refused when it is saved.
func TestAdminBillingConfigRefusesUnreadableBlocks(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	id := mustInsertID(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "company": pgdoc.M{"businessName": "Before"}})
	const iss, cid = "test-iss", "test-cid"
	h := newAdminRouter(db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Email: "op@example.com", Issuer: iss, Azp: cid}
	for field, block := range map[string]string{
		"address.zipCode":                      `"address":{"zipCode":10115}`,
		"company.uen":                          `"company":{"uen":202312345}`,
		"company.uen has the wrong type (obj":  `"company":{"uen":{"number":"202312345A"}}`,
		"company.uen has the wrong type (arr":  `"company":{"uen":[]}`,
		"company.gstRegistered":                `"company":{"gstRegistered":"yes"}`,
		"company.financeEmail":                 `"company":{"financeEmail":["finance@example.com"]}`,
		"suspensionConfiguration.enabled":      `"suspensionConfiguration":{"enabled":"true"}`,
		"autoActivationFlow.paymentMethod":     `"autoActivationFlow":{"paymentMethod":true}`,
		"provisioningSettings.promotionals":    `"provisioningSettings":{"promotionals":{}}`,
		"savingsContractNotificationConfig.re": `"savingsContractNotificationConfig":{"reminderDaysBeforeExpiry":"30"}`,
	} {
		for _, to := range [][2]string{{http.MethodPut, "/admin/billing/configuration/" + id}, {http.MethodPost, "/admin/billing/configuration"}} {
			w := doAdmin(h, op, to[0], to[1], `{"baseCurrency":"USD",`+block+`}`)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), field) {
				t.Errorf("%s with %s: %d %s, want 400 that names %s", to[0], block, w.Code, w.Body, field)
			}
		}
	}
	if issuer, err := billing.NewRepo(db).IssuerInfo(ctx); err != nil || issuer.BusinessName != "Before" {
		t.Fatalf("after the refused writes: %+v %v", issuer, err)
	}
	if n, _ := db.C("billingConfiguration").Count(ctx, pgdoc.M{}); n != 1 {
		t.Fatalf("a refused create is stored: %d configurations", n)
	}
	w := doAdmin(h, op, http.MethodPut, "/admin/billing/configuration/"+id, `{"baseCurrency":"USD","defaultConfiguration":true,
		"company":{"businessName":"Example","uen":"202312345A","gstRegistered":true,"vatId":null,"own":{"kept":1}},"address":{"zipCode":"01067","country":"DE"},
		"suspensionConfiguration":{"enabled":true,"type":"BALANCE","suspendedAt":{"balance":-50},"notifications":[{"balance":-10}]},
		"autoActivationFlow":{"autoActivationEnabled":true,"paymentMethod":"REQUIRED","minimumDepositAmount":10.5},
		"provisioningSettings":{"promotionals":[{"amount":5,"daysValidity":30}]},
		"savingsContractNotificationConfig":{"sendExpiryNotification":false,"reminderDaysBeforeExpiry":[30,7]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("a configuration as the console saves it: %d %s", w.Code, w.Body)
	}
}

// A document without its seller is no tax invoice. What an older version stored as a number is read; where the seller
// cannot be read at all, no PDF is handed out or mailed, and the finance mailbox still gets its mails.
func TestDocumentsAreNotIssuedWithoutTheirSeller(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	finance := &captureNotifier{}
	client := newClientBillingRouter(t, db, finance)
	const iss, cid = "test-iss", "test-cid"
	admin := newAdminRouter(db, iss, cid, nil)
	op := &httpx.RequestContext{Sub: "op-1", Email: "op@example.com", Issuer: iss, Azp: cid}
	cust := &httpx.RequestContext{Sub: "cust-1", Email: "cust@example.com"}

	company := pgdoc.M{"businessName": "Example Cloud", "uen": 202312345, "gstRegistered": true, "gstRegistrationNumber": "M90312345A", "financeEmail": "finance@example.com"}
	config := mustInsertID(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD", "defaultConfiguration": true,
		"company": company, "address": pgdoc.M{"address": "10 Anson Road", "zipCode": 10115, "country": "SG"}})
	orgs := org.NewRepo(db)
	o, err := orgs.Insert(ctx, &org.Organization{Name: "Acme", BillingProfileID: "bp-1", CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orgs.AddMember(ctx, o.ID, "cust-1", rbac.RoleOwner); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	mustInsert(t, db, "billingProfile", pgdoc.M{"_id": "bp-1", "organizationId": o.ID, "currency": "USD", "email": "bea@example.com", "status": billing.StatusActive})
	mustInsert(t, db, "bill", pgdoc.M{"_id": "bill-1", "billingProfileId": "bp-1", "status": "SENT", "invoiceCurrency": "USD", "invoiceNumber": "INV-2026-000001", "sentAt": now,
		"billingCycle": pgdoc.M{"startDate": now.AddDate(0, -1, 0), "endDate": now}, "items": []any{pgdoc.M{"resourceType": "instance", "currency": "USD", "netAmount": decimalOf(t, "10")}}})
	mustInsert(t, db, "collectTransaction", pgdoc.M{"_id": "paid-1", "billingProfileId": "bp-1", "billId": "bill-1", "status": "SUCCESS", "currency": "USD", "amount": decimalOf(t, "10"), "createdAt": now})
	mustInsert(t, db, "accountCreditTransaction", pgdoc.M{"_id": "deposit-1", "billingProfileId": "bp-1", "status": "SUCCESS", "currency": "USD", "amount": decimalOf(t, "10"), "grossAmount": decimalOf(t, "10"), "createdAt": now})

	documents := []struct {
		name string
		get  func() (int, []byte)
	}{}
	for _, d := range []struct {
		h    http.Handler
		as   *httpx.RequestContext
		path string
	}{
		{client, cust, "/bill/bp-1/download/bill-1/statement"},
		{client, cust, "/account-credit-transactions/bp-1/download/deposit-1"},
		{client, cust, "/collect-transactions/bp-1/download/paid-1"},
		{admin, op, "/admin/bill/download/bill-1"},
		{admin, op, "/admin/collect-transactions/download/paid-1"},
	} {
		documents = append(documents, struct {
			name string
			get  func() (int, []byte)
		}{d.path, func() (int, []byte) {
			w := doAdmin(d.h, d.as, http.MethodGet, d.path, "")
			return w.Code, w.Body.Bytes()
		}})
	}
	repo := billing.NewRepo(db)
	mailed := func() []billing.Attachment {
		t.Helper()
		mails := &billMailCapture{}
		profile, err := repo.FindByID(ctx, "bp-1")
		if err != nil {
			t.Fatal(err)
		}
		bill, err := repo.BillByID(ctx, "bill-1")
		if err != nil {
			t.Fatal(err)
		}
		billing.NotifyBillPaid(ctx, mails, repo, pricing.NewRepo(db), nil, profile, bill)
		if len(mails.sent) != 1 {
			t.Fatalf("mails: %+v", mails.sent)
		}
		return mails.sent[0].atts
	}
	submit := func() {
		t.Helper()
		finance.calls = nil
		id := mustInsertID(t, db, "bankTransfer", pgdoc.M{"status": "PENDING", "referenceNumber": 482913, "billingProfileId": "bp-1", "grossAmount": decimalOf(t, "10.90"), "currency": "USD", "createdAt": now})
		if w := doAdmin(client, cust, http.MethodPost, "/payment/bp-1/bank-transfers/"+id+"/submit", `{"transferredAt":"2026-09-03T10:00:00Z","bankReference":"TRX-42"}`); w.Code != http.StatusOK {
			t.Fatalf("report a transfer: %d %s", w.Code, w.Body)
		}
	}

	// Stored as numbers by an older version.
	for _, d := range documents {
		code, pdf := d.get()
		if code != http.StatusOK || !bytes.Contains(invoiceFirstPage(t, pdf), []byte("Example Cloud")) {
			t.Errorf("%s with numbers in the configuration: %d, want a PDF with the seller", d.name, code)
		}
	}
	atts := mailed()
	if len(atts) != 1 {
		t.Fatalf("attachments: %d", len(atts))
	}
	page := invoiceFirstPage(t, atts[0].Data)
	for _, want := range []string{"TAX INVOICE", "Example Cloud", "202312345", "M90312345A", "10115"} {
		if !bytes.Contains(page, []byte(want)) {
			t.Errorf("the mailed invoice does not hold %q", want)
		}
	}

	// Not readable.
	if _, err := db.C("billingConfiguration").SetByID(ctx, config, pgdoc.M{"address": "10 Anson Road"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range documents {
		if code, body := d.get(); code != http.StatusInternalServerError || bytes.Contains(body, []byte("%PDF")) {
			t.Errorf("%s without a seller: %d, want 500 and no PDF", d.name, code)
		}
	}
	if atts := mailed(); len(atts) != 0 {
		t.Errorf("a PDF without its seller is mailed: %s", atts[0].Filename)
	}
	submit()
	if len(finance.calls) != 1 || finance.calls[0].key != "bank_transfer_submitted" || finance.calls[0].to[0] != "finance@example.com" {
		t.Errorf("mails to the finance mailbox: %+v", finance.calls)
	}

	// The seller is back, the customer cannot be read: the operator gets no document without them either.
	if _, err := db.C("billingConfiguration").SetByID(ctx, config, pgdoc.M{"address": pgdoc.M{"country": "SG"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("billingProfile").SetByID(ctx, "bp-1", pgdoc.M{"email": 5}, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range documents {
		if !strings.HasPrefix(d.name, "/admin/") {
			continue
		}
		if code, body := d.get(); code != http.StatusInternalServerError || bytes.Contains(body, []byte("%PDF")) {
			t.Errorf("%s without a customer: %d, want 500 and no PDF", d.name, code)
		}
	}
}
