package billing

import (
	"bytes"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func dec(s string) *decimal.Decimal {
	d := decimal.RequireFromString(s)
	return &d
}

// A refunded credit is voided in place: zero balance + refundedAt, initialAmount kept — and every
// balance reader excludes it exactly as a deletion did.
func TestMarkAccountCreditRefundedExcludesFromBalances(t *testing.T) {
	now := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	refunded := &pricing.AccountCredit{ID: "ac-refunded", InitialAmount: dec("100"), Amount: dec("70"), Currency: "USD", InvoiceCurrency: "USD"}
	live := &pricing.AccountCredit{ID: "ac-live", InitialAmount: dec("30"), Amount: dec("30"), Currency: "USD", InvoiceCurrency: "USD"}

	MarkAccountCreditRefunded(refunded, now)

	if !refunded.Amount.IsZero() || refunded.RefundedAt == nil || !refunded.RefundedAt.Equal(now) {
		t.Fatalf("void: amount=%v refundedAt=%v", refunded.Amount, refunded.RefundedAt)
	}
	if !refunded.InitialAmount.Equal(decimal.RequireFromString("100")) {
		t.Fatalf("initialAmount must survive the void: %v", refunded.InitialAmount)
	}
	// pay-a-bill balance check sums Amount → only the live credit counts.
	if got := creditBalance(nil, []*pricing.AccountCredit{refunded, live}); !got.Equal(decimal.RequireFromString("30")) {
		t.Fatalf("creditBalance = %v, want 30", got)
	}
	// settle path skips the zero credit — nothing is taken from it.
	settlements, err := pricing.SettleAccountCredits([]*pricing.AccountCredit{refunded, live}, decimal.RequireFromString("20"), "USD", pricing.NewExchanger(nil), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(settlements) != 1 || settlements[0].AccountCredit.ID != "ac-live" || !settlements[0].Settled.Equal(decimal.RequireFromString("20")) {
		t.Fatalf("settlements = %+v", settlements)
	}
	if !refunded.Amount.IsZero() {
		t.Fatalf("refunded credit was consumed: %v", refunded.Amount)
	}
}

func TestCreditNoteNumber(t *testing.T) {
	if got := CreditNoteNumber("6a37e2f547f3b4378ba78549"); got != "CN-8BA78549" {
		t.Fatalf("got %s", got)
	}
	if got := CreditNoteNumber("abc"); got != "CN-ABC" {
		t.Fatalf("short id: got %s", got)
	}
}

func TestCreditNoteAndReceiptPDFs(t *testing.T) {
	now := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	bp := &BillingProfile{FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.com", Country: "SG", Address: "1 Marina Blvd"}
	txn := &AccountCreditTransaction{
		ID: "6a37e2f547f3b4378ba78549", Status: "REFUNDED", Currency: "SGD",
		Amount: dec("100"), GrossAmount: dec("109"), BillID: "bill-1", CreatedAt: &now, UpdatedAt: &now,
	}
	issuer := IssuerInfo{BusinessName: "Example Cloud Pte. Ltd.", Address: "1 Raffles Place", City: "Singapore", ZipCode: "048616", Country: "SG", UEN: "201234567A", GSTRegistered: true, GSTRegistrationNumber: "M9-1234567-8"}

	data, name, err := CreditNotePDF(txn, bp, issuer)
	if err != nil || !bytes.HasPrefix(data, []byte("%PDF")) || name != "CreditNote-CN-8BA78549.pdf" {
		t.Fatalf("credit note: err=%v name=%s len=%d", err, name, len(data))
	}
	txn.Status = "SUCCESS"
	data, name, err = DepositReceiptPDF(txn, bp, IssuerInfo{})
	if err != nil || !bytes.HasPrefix(data, []byte("%PDF")) || name != "Receipt-6a37e2f547f3b4378ba78549.pdf" {
		t.Fatalf("receipt: err=%v name=%s len=%d", err, name, len(data))
	}
	if got := refersTo(txn); got != "Transaction 6a37e2f547f3b4378ba78549 / bill bill-1" {
		t.Fatalf("refersTo = %q", got)
	}
}

// The daily refund check saves the row, which moves updatedAt: the note keeps the day the refund settled.
func TestCreditNoteDateStays(t *testing.T) {
	settled, asked, checked := time.Date(2026, 8, 31, 23, 0, 0, 0, time.UTC), time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC), time.Date(2026, 9, 20, 8, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		refund map[string]any
		want   time.Time
	}{
		"settled":             {map[string]any{"status": "SUCCEEDED", "requestedAt": asked, "settledAt": settled, "checkedAt": checked}, settled},
		"read from the store": {map[string]any{"requestedAt": asked.Format(time.RFC3339Nano), "settledAt": settled.Format(time.RFC3339Nano)}, settled},
		"asked for only":      {map[string]any{"status": "SUCCEEDED", "requestedAt": asked}, asked},
		"before both":         {nil, checked},
	} {
		txn := &AccountCreditTransaction{Status: "REFUNDED", UpdatedAt: &checked, CreatedAt: &asked}
		if c.refund != nil {
			txn.Metadata = map[string]any{"refund": c.refund}
		}
		if got := creditNoteDate(txn); got == nil || !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestReceiptFootnote(t *testing.T) {
	credit, contract := map[string]any{"id": "ac-1"}, map[string]any{"savingsContractId": "sc-1"}
	const credited = "The net amount was credited to your account balance."
	for name, c := range map[string]struct {
		txn  AccountCreditTransaction
		want string
	}{
		"deposit":                          {AccountCreditTransaction{AccountCredit: credit}, credited},
		"contract":                         {AccountCreditTransaction{Metadata: contract}, "This payment paid your savings contract."},
		"contract that no longer wants it": {AccountCreditTransaction{Metadata: contract, AccountCredit: credit}, credited},
		"order":                            {AccountCreditTransaction{OrderID: "ord-1"}, "This payment paid your order."},
		"order that did not take it":       {AccountCreditTransaction{OrderID: "ord-1", AccountCredit: credit}, credited},
		"unknown":                          {AccountCreditTransaction{}, "We received this payment."},
	} {
		if got := receiptFootnote(&c.txn); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
