package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func checkOpenAPISchemaProperties(t *testing.T, doc map[string]any, name string, filled any, wantRequired []string) {
	t.Helper()
	schema := openAPISchemaAt(t, doc, name)
	props, _ := schema["properties"].(map[string]any)
	gotProps := slices.Sorted(maps.Keys(props))
	wantProps := sortedJSONKeys(t, filled)
	if !slices.Equal(gotProps, wantProps) {
		t.Errorf("%s: documented properties %v, serialized %v", name, gotProps, wantProps)
	}
	var gotRequired []string
	if raw, ok := schema["required"].([]any); ok {
		for _, v := range raw {
			gotRequired = append(gotRequired, fmt.Sprint(v))
		}
	}
	slices.Sort(gotRequired)
	wantReq := slices.Clone(wantRequired)
	slices.Sort(wantReq)
	if !slices.Equal(gotRequired, wantReq) {
		t.Errorf("%s: documented required %v, want %v", name, gotRequired, wantReq)
	}
}

// TestOpenAPIMoneyShapes: the account, transaction, credit, card and payment schemas are the
// shapes their handlers and DTOs serialize, with money fields typed as the runtime emits them.
func TestOpenAPIMoneyShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	dec := decimal.NewFromInt(7)
	methodZero := map[string]any{"provider": "", "userId": ""}
	methodFilled := map[string]any{"provider": "google", "userId": "u1", "userName": "ada@example.org", "attachedAt": now}
	proofZero := map[string]any{"fileName": "", "contentType": "", "size": 0}
	proofFilled := map[string]any{"fileName": "slip.pdf", "contentType": "application/pdf", "size": 42}
	transferZero := map[string]any{"id": ""}
	transferFilled := map[string]any{
		"id": "bt1", "status": "PENDING", "paymentGatewayId": "gw1", "referenceNumber": 123456,
		"accountCreditTransactionId": "tx1", "billingProfileId": "bp1", "fullName": "Ada Lovelace",
		"grossAmount": "12.00", "currency": "EUR", "createdAt": now, "billId": "bill1",
		"invoiceNumber": "INV-2026-1", "submittedAt": now, "transferredAt": now,
		"savingsContractId": "sc1", "savingsPlanName": "Compute",
		"bankReference": "REF", "note": "note", "proof": proofFilled, "cancelledAt": now,
	}
	updateFilled := map[string]any{
		"firstName": "Ada", "lastName": "Lovelace", "currency": "EUR", "company": true,
		"companyName": "Acme", "vatCode": "RO1", "address": "1 Main St", "city": "Bucharest",
		"county": "Ilfov", "country": "RO", "zipCode": "010101", "phone": "+40123456789",
		"contacts":    []billing.Contact{{Name: "Ada", Email: "ada@example.org"}},
		"paymentMode": "POSTPAID", "paymentGatewayId": "gw1",
	}
	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{"AccountDetails", account.AccountDetailsDTO{}, account.AccountDetailsDTO{
			ID: "u1", Sub: "sub1", CreatedAt: &now, Consent: []string{"tos"}, CustomInfo: map[string]any{"lang": "ro-ro"},
			FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.org", EmailConfirmedAt: &now, CanConfirmEmail: true,
			Tags: []string{"t1"}, Identities: []user.Identity{{Sub: "sub1", Issuer: "issuer", Claims: map[string]any{"email": "ada@example.org"}}},
			Language: "RO", GravatarURL: "https://www.gravatar.com/avatar/x?d=mp", GuestSignInPath: "/sso/org-abc",
		}},
		{"AccountSignInMethod", methodZero, methodFilled},
		{"AccountUpdatedUser", user.User{}, user.User{
			ID: "u1", Sub: "sub1", ModelVersion: 2, Consent: []string{"tos"}, CustomInfo: map[string]any{"lang": "en-us"},
			FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.org", EmailConfirmedAt: &now, EmailClaimAt: &now,
			SSOAlias: "org-abc", Tags: []string{"t1"}, Identities: []user.Identity{{Sub: "sub1", Issuer: "issuer"}},
			Guest:    &httpx.Guest{OrganizationID: "abc", TenantID: "tenant", ObjectID: "object", HomeTenantID: "home", Email: "ada@example.org"},
			Metadata: map[string]any{"k": "v"}, CreatedAt: &now, UpdatedAt: &now,
		}},
		{"PromotionalCredit", billing.PromotionalCreditDto{}, billing.PromotionalCreditDto{
			ID: "pc1", Code: "WELCOME", BillingProfileID: "bp1", InitialAmount: json.Number("20"),
			RemainingAmount: json.Number("15"), ExpirationDate: &now, CreatedAt: &now, UpdatedAt: &now,
		}},
		{"CollectTransaction", billing.CollectTransactionDto{}, billing.CollectTransactionDto{
			ID: "tx1", BillID: "bill1", OrderID: "o1", BillingProfileID: "bp1", CreditCardID: "c1",
			PaymentGatewayID: "gw1", InvoiceGatewayID: "gw1", ExternalID: "pi_1", ExternalInvoiceID: "pi_1",
			ErrorMessage: "declined", Currency: "EUR", Status: "FAILED", Amount: json.Number("10"),
			GrossAmount: json.Number("12"), ExchangeRate: json.Number("1"), Metadata: map[string]any{"k": "v"},
			CreatedAt: &now, UpdatedAt: &now,
		}},
		{"AccountCreditTransaction", billing.AccountCreditTransactionDto{}, billing.AccountCreditTransactionDto{
			ID: "tx1", Currency: "EUR", OrderID: "o1", ExternalID: "pi_1", BillID: "bill1",
			Amount: json.Number("10"), GrossAmount: json.Number("12"), InvoiceGatewayID: "gw1",
			PaymentGatewayID: "gw1", BillingProfileID: "bp1", ExternalInvoiceID: "pi_1",
			ExchangeRate: json.Number("1"), Status: "SUCCESS", GatewayMessage: "ok",
			InvoiceDetails: map[string]any{"k": "v"}, Metadata: map[string]any{"k": "v"},
			AccountCredit: map[string]any{"k": "v"}, CreatedAt: &now, UpdatedAt: &now,
		}},
		// The list route leaves TokenID and Metadata out.
		{"CreditCard", billing.CreditCard{}, billing.CreditCard{
			ID: "c1", BillingProfileID: "bp1", TokenExpirationDate: &now,
			PanMasked: "**** 4242", PaymentGatewayID: "gw1",
			CreatedAt: &now, UpdatedAt: &now,
		}},
		{"CreditCardTransaction", billing.CreditCardTransaction{}, billing.CreditCardTransaction{
			ID: "tx1", BillingProfileID: "bp1", Status: "SUCCESS", ExternalID: "pi_1",
			PaymentGatewayID: "gw1", InvoiceGatewayID: "gw1", Currency: "EUR",
			Amount: &dec, ExchangeRate: &dec, ErrorMessage: "declined", CreatedAt: &now, UpdatedAt: &now,
		}},
		{"PaymentGateway", billing.PaymentGatewayDTO{}, billing.PaymentGatewayDTO{
			ID: "gw1", Name: "Stripe", AddCard: true, AddFunds: true, ThirdParty: "Stripe",
			Metadata: map[string]any{"k": "v"}, MinDeposit: json.Number("5"),
		}},
		{"AddFundsResponse", payment.AddFundsResponse{}, payment.AddFundsResponse{
			TransactionID: "tx1", ExternalPaymentID: "pi_1", ExternalInvoiceID: "inv1", ThirdParty: "Stripe",
			PaymentFormURL: "https://pay.example.org", Metadata: map[string]any{"k": "v"},
			NetAmount: json.Number("10"), GrossAmount: json.Number("12"), InvoiceCurrency: "EUR",
			IsNeededToBeHandled: true,
		}},
		{"RegisterCardResponse", payment.RegisterCardResponse{}, payment.RegisterCardResponse{
			TransactionID: "tx1", ExternalPaymentID: "pi_1", ThirdParty: "Stripe", Metadata: map[string]any{"client_secret": "s"},
		}},
		{"BankTransferProofInput", payment.BankTransferProof{}, payment.BankTransferProof{
			FileName: "slip.pdf", ContentType: "application/pdf", DataBase64: "Zm9v",
		}},
		{"BankTransferProof", proofZero, proofFilled},
		{"BankTransfer", transferZero, transferFilled},
		{"BillingProfileUpdateRequest", map[string]any{}, updateFilled},
	} {
		checkOpenAPISchemaShape(t, doc, tc.schema, tc.zero, tc.filled)
	}

	// Request schemas whose required set is a subset of the decoded fields.
	for _, tc := range []struct {
		schema       string
		filled       any
		wantRequired []string
	}{
		{"AddFundsRequest", payment.AddFundsRequest{}, []string{"amount", "paymentGatewayId"}},
		{"RegisterCardRequest", payment.RegisterCardRequest{}, []string{"paymentGatewayId"}},
		{"CollectRequest", payment.CollectRequest{}, []string{"cardId"}},
		{"CollectBillRequest", payment.CollectBillRequest{}, nil},
		{"BankTransferSubmitRequest", payment.BankTransferSubmitRequest{}, nil},
	} {
		checkOpenAPISchemaProperties(t, doc, tc.schema, tc.filled, tc.wantRequired)
	}
	// CreditCardTransaction money is a quoted decimal string in the raw handler response.
	b, _ := json.Marshal(billing.CreditCardTransaction{Amount: &dec})
	if !strings.Contains(string(b), `"amount":"7"`) {
		t.Fatalf("expected raw CreditCardTransaction amount to serialize as a quoted string, got %s", b)
	}
}

type moneyOpCase struct {
	method, path string
	status       string
	kind         string
	dataRef      string
	pagingRef    string
	contentTypes []string
	query        []string
	bodyRef      string
	bodyProps    []string
	bodyRequired []string
}

func TestOpenAPIMoneyOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	cases := []moneyOpCase{
		{method: "GET", path: "/api/v1/account/audit", status: "200", kind: "list", dataRef: "#/components/schemas/AuditEvent", pagingRef: "#/components/schemas/Paging", contentTypes: []string{"application/json"}, query: []string{"limit", "after", "before", "resourceType", "action", "outcome", "search", "from", "to"}},
		{method: "GET", path: "/api/v1/account/details", status: "200", kind: "raw", dataRef: "#/components/schemas/AccountDetails", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/account/name", status: "200", kind: "raw", dataRef: "#/components/schemas/AccountUpdatedUser", contentTypes: []string{"application/json"}, bodyProps: []string{"firstName", "lastName"}},
		{method: "GET", path: "/api/v1/account/sign-in-methods", status: "200", kind: "data-array", dataRef: "#/components/schemas/AccountSignInMethod", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/account-credit-transactions", status: "200", kind: "list", dataRef: "#/components/schemas/AccountCreditTransaction", pagingRef: "#/components/schemas/Paging", contentTypes: []string{"application/json"}, query: []string{"billingProfileId", "limit", "offset", "after", "before"}},
		{method: "GET", path: "/api/v1/account-credit-transactions/{transactionId}", status: "200", kind: "data", dataRef: "#/components/schemas/AccountCreditTransaction", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/account-credit-transactions/{transactionId}/download/{downloadTxnId}", status: "200", kind: "binary", contentTypes: []string{"application/pdf"}},
		{method: "GET", path: "/api/v1/collect-transactions", status: "200", kind: "list", dataRef: "#/components/schemas/CollectTransaction", pagingRef: "#/components/schemas/Paging", contentTypes: []string{"application/json"}, query: []string{"billingProfileId", "limit", "offset", "after", "before"}},
		{method: "GET", path: "/api/v1/collect-transactions/{billingProfileId}", status: "200", kind: "data", dataRef: "#/components/schemas/CollectTransaction", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/collect-transactions/{billingProfileId}/bill/{billId}", status: "200", kind: "list", dataRef: "#/components/schemas/CollectTransaction", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"limit", "offset"}},
		{method: "GET", path: "/api/v1/collect-transactions/{billingProfileId}/download/{transactionId}", status: "200", kind: "binary", contentTypes: []string{"application/pdf"}},
		{method: "GET", path: "/api/v1/promotional-credits/{billingProfileId}", status: "200", kind: "list", dataRef: "#/components/schemas/PromotionalCredit", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"limit", "offset"}},
		{method: "POST", path: "/api/v1/billing-profile", status: "200", kind: "data", dataRef: "#/components/schemas/BillingSummary", contentTypes: []string{"application/json"}, bodyProps: []string{"organizationId"}, bodyRequired: []string{"organizationId"}},
		{method: "DELETE", path: "/api/v1/billing-profile/{billingProfileId}", status: "202", kind: "no-content"},
		{method: "PUT", path: "/api/v1/billing-profile/{billingProfileId}", status: "200", kind: "data", dataRef: "#/components/schemas/BillingSummary", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/BillingProfileUpdateRequest"},
		{method: "POST", path: "/api/v1/billing-profile/{billingProfileId}/validation", status: "501", kind: "error-envelope", contentTypes: []string{"application/json"}},
		{method: "DELETE", path: "/api/v1/card/{billingProfileId}", status: "204", kind: "no-content"},
		{method: "GET", path: "/api/v1/card/{billingProfileId}", status: "200", kind: "list", dataRef: "#/components/schemas/CreditCard", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"limit", "offset"}},
		{method: "POST", path: "/api/v1/card/{billingProfileId}/add", status: "200", kind: "data", dataRef: "#/components/schemas/RegisterCardResponse", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/RegisterCardRequest"},
		{method: "GET", path: "/api/v1/card/{billingProfileId}/transactions/{transactionId}", status: "200", kind: "data", dataRef: "#/components/schemas/CreditCardTransaction", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/card/{billingProfileId}/{cardId}/default", status: "200", kind: "data", dataRef: "#/components/schemas/BillingSummary", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/payment/deposit/{billingProfileId}", status: "200", kind: "data", dataRef: "#/components/schemas/AddFundsResponse", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/AddFundsRequest"},
		{method: "POST", path: "/api/v1/payment/deposit/{billingProfileId}/card", status: "200", kind: "data", dataRef: "#/components/schemas/CollectTransaction", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/CollectRequest"},
		{method: "GET", path: "/api/v1/payment/{billingProfileId}/bank-transfers", status: "200", kind: "list", dataRef: "#/components/schemas/BankTransfer", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"limit", "offset"}},
		{method: "POST", path: "/api/v1/payment/{billingProfileId}/bank-transfers/{transferId}/cancel", status: "200", kind: "data", dataRef: "#/components/schemas/BankTransfer", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/payment/{billingProfileId}/bank-transfers/{transferId}/proof", status: "200", kind: "binary", contentTypes: []string{"application/pdf", "image/png", "image/jpeg"}},
		{method: "POST", path: "/api/v1/payment/{billingProfileId}/bank-transfers/{transferId}/submit", status: "200", kind: "data", dataRef: "#/components/schemas/BankTransfer", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/BankTransferSubmitRequest"},
		{method: "POST", path: "/api/v1/payment/{billingProfileId}/bill/{billId}/collect", status: "200", kind: "data", dataRef: "#/components/schemas/CollectTransaction", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/CollectBillRequest"},
		{method: "POST", path: "/api/v1/payment/{billingProfileId}/bill/{billId}/pay", status: "200", kind: "data", dataRef: "#/components/schemas/Bill", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/payment/{billingProfileId}/gateway", status: "200", kind: "list", dataRef: "#/components/schemas/PaymentGateway", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"limit", "offset"}},
	}
	if len(cases) != 30 {
		t.Fatalf("increment 1 operation table = %d, want 30", len(cases))
	}
	checkMoneyOpCases(t, doc, paths, cases)
}

// TestOpenAPIMoneySavingsPromotionPricingShapes: savings, promotion, order and pricing shapes are
// closed monetary/request shapes matching their DTOs and raw decimal serialization.
func TestOpenAPIMoneySavingsPromotionPricingShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	dec := decimal.NewFromInt(3)
	promoDepositZero := map[string]any{"enabled": false}
	promoDepositFilled := map[string]any{"enabled": true, "ratio": 0.1, "daysValid": 30}
	cycleZero := map[string]any{"type": "", "value": json.Number("0")}
	cycleFilled := map[string]any{"type": "month", "value": json.Number("12.5")}
	pricingZero := map[string]any{"billingCycles": []any{}}
	pricingFilled := map[string]any{"resourceId": "r1", "currency": "EUR", "billingCycles": []any{cycleFilled}, "error": "cannot rate"}
	savingsTargetFilled := billing.SavingsPlanTarget{
		ResourceType: "server",
		Filters:      []pricing.PricePlanRuleFilter{{AttributeName: "flavor", Operator: "eq", Value: "small", Values: []any{"a", "b"}}},
	}
	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{"PricePlanRuleFilter", pricing.PricePlanRuleFilter{}, pricing.PricePlanRuleFilter{AttributeName: "flavor", Operator: "eq", Value: "small", Values: []any{"a", "b"}}},
		{"SavingsPlanTarget", billing.SavingsPlanTarget{}, savingsTargetFilled},
		{"SavingsPlanTier", billing.SavingsPlanTierDto{}, billing.SavingsPlanTierDto{StartAmount: json.Number("100"), Discount: json.Number("10")}},
		{"SavingsPlanSchedule", billing.SavingsPlanScheduleDto{}, billing.SavingsPlanScheduleDto{
			DurationMonths: 12, MaxAmount: json.Number("5000"),
			NoUpfrontTiers: []billing.SavingsPlanTierDto{{StartAmount: json.Number("100"), Discount: json.Number("10")}},
			UpfrontTiers:   []billing.SavingsPlanTierDto{{StartAmount: json.Number("100"), Discount: json.Number("15")}},
		}},
		{"SavingsPlan", billing.SavingsPlanDto{}, billing.SavingsPlanDto{
			ID: "sp1", Name: "Compute", Available: true, Description: "desc",
			Targets:        []billing.SavingsPlanTarget{savingsTargetFilled},
			SavingSchedule: []billing.SavingsPlanScheduleDto{{DurationMonths: 12, MaxAmount: json.Number("5000")}},
			AccessMode:     "PUBLIC",
			CreatedAt:      &now, UpdatedAt: &now,
		}},
		{"SavingsContract", billing.SavingsContractDto{}, billing.SavingsContractDto{
			ID: "sc1", BillingProfileID: "bp1", Status: billing.SavingsStatusActive, SavingsPlanID: "sp1",
			SavingsPlanName: "Compute", DurationMonths: 12, StartDate: &now, EndDate: &now,
			DiscountRate: json.Number("10"), Targets: []billing.SavingsPlanTarget{savingsTargetFilled},
			MonthlyCommittedAmount: json.Number("100"), PaidUpfront: true, UpfrontAmount: json.Number("1080"),
			OrderID: "o1", CreatedAt: &now, UpdatedAt: &now,
		}},
		{"PromotionDeposit", promoDepositZero, promoDepositFilled},
		{"PromotionalCreditRedeemResult", pricing.PromotionalCredit{}, pricing.PromotionalCredit{
			ID: "pc1", CreatedAt: &now, UpdatedAt: &now, ExpirationDate: &now, BillingProfileID: "bp1",
			Code: "WELCOME", InitialAmount: &dec, RemainingAmount: &dec,
		}},
		{"OrderItem", order.OrderItem{}, order.OrderItem{
			Name: "vm", Type: "server", NetAmount: &dec, TaxAmount: &dec, ResourceID: "r1", Metadata: map[string]any{"k": "v"},
		}},
		{"Order", order.Order{}, order.Order{
			ID: "o1", BillingProfileID: "bp1", NetAmount: &dec, TaxAmount: &dec,
			Items:  []order.OrderItem{{Name: "vm", NetAmount: &dec, TaxAmount: &dec}},
			Status: order.OrderStatusPaid, PaidByTransactionID: "tx1", CreatedAt: &now, UpdatedAt: &now,
		}},
		{"PricingCycle", cycleZero, cycleFilled},
		{"PricingResource", pricingZero, pricingFilled},
		{"PublicBillingConfiguration", billing.PublicBillingConfiguration{}, billing.PublicBillingConfiguration{BaseCurrency: "EUR", PromotionCodesEnabled: true}},
	} {
		checkOpenAPISchemaShape(t, doc, tc.schema, tc.zero, tc.filled)
	}
	checkOpenAPISchemaProperties(t, doc, "PricingResourceRequest", map[string]any{
		"resourceId": "r1", "resourceType": "server", "values": map[string]any{"flavor": "small"},
	}, []string{"resourceId", "resourceType"})
	checkOpenAPISchemaProperties(t, doc, "PricingTypesRequest", map[string]any{
		"billingResources": []any{map[string]any{"resourceId": "r1", "resourceType": "server"}},
	}, []string{"billingResources"})
	checkOpenAPISchemaProperties(t, doc, "SavingsContractCreateRequest", map[string]any{
		"savingsPlanId": "sp1", "durationMonths": 12, "monthlyCommittedAmount": 100.0,
		"paidUpfront": true, "startDate": "NEXT_MONTH",
	}, []string{"savingsPlanId", "durationMonths", "monthlyCommittedAmount"})
	checkOpenAPISchemaProperties(t, doc, "OrderRequest", map[string]any{
		"items": []any{map[string]any{"name": "vm", "type": "server", "netAmount": 10.0, "resourceId": "r1", "metadata": map[string]any{}}},
	}, []string{"items"})
}

func TestOpenAPIMoneyOperationsIncrement2(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	cases := []moneyOpCase{
		{method: "GET", path: "/api/v1/savings-contracts/{billingProfileId}", status: "200", kind: "data-array", dataRef: "#/components/schemas/SavingsContract", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/savings-contracts/{billingProfileId}", status: "200", kind: "data", dataRef: "#/components/schemas/SavingsContract", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/SavingsContractCreateRequest"},
		{method: "DELETE", path: "/api/v1/savings-contracts/{billingProfileId}/{savingsContractId}", status: "200", kind: "data", dataRef: "#/components/schemas/SavingsContract", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/savings-contracts/{billingProfileId}/{savingsContractId}/cancel-non-upfront", status: "200", kind: "data", dataRef: "#/components/schemas/SavingsContract", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/savings-contracts/{billingProfileId}/{savingsContractId}/eligible", status: "200", kind: "bool", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/savings-contracts/{billingProfileId}/{savingsContractId}/extend", status: "200", kind: "data", dataRef: "#/components/schemas/SavingsContract", contentTypes: []string{"application/json"}},
		{method: "GET", path: "/api/v1/savings-plans", status: "200", kind: "list", dataRef: "#/components/schemas/SavingsPlan", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"billingProfileId", "limit", "offset"}},
		{method: "GET", path: "/api/v1/promotion/deposit", status: "200", kind: "data", dataRef: "#/components/schemas/PromotionDeposit", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/promotion/{billingProfileId}/code", status: "200", kind: "data", dataRef: "#/components/schemas/PromotionalCreditRedeemResult", contentTypes: []string{"application/json"}, query: []string{"code"}},
		{method: "POST", path: "/api/v1/pricing/{projectId}/service/{externalServiceId}", status: "200", kind: "data", dataRef: "#/components/schemas/PricingResource", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/PricingResourceRequest"},
		{method: "POST", path: "/api/v1/pricing/{projectId}/service/{externalServiceId}/types", status: "200", kind: "list", dataRef: "#/components/schemas/PricingResource", pagingRef: "#/components/schemas/OffsetPaging", contentTypes: []string{"application/json"}, query: []string{"limit", "offset"}, bodyRef: "#/components/schemas/PricingTypesRequest"},
		{method: "GET", path: "/api/v1/orders/{id}", status: "200", kind: "data", dataRef: "#/components/schemas/Order", contentTypes: []string{"application/json"}},
		{method: "POST", path: "/api/v1/orders/{id}", status: "200", kind: "data", dataRef: "#/components/schemas/Order", contentTypes: []string{"application/json"}, bodyRef: "#/components/schemas/OrderRequest"},
		{method: "GET", path: "/api/v1/billing-configuration/default", status: "200", kind: "data", dataRef: "#/components/schemas/PublicBillingConfiguration", contentTypes: []string{"application/json"}},
	}
	if len(cases) != 14 {
		t.Fatalf("increment 2 operation table = %d, want 14", len(cases))
	}
	checkMoneyOpCases(t, doc, paths, cases)
}

func checkMoneyOpCases(t *testing.T, doc, paths map[string]any, cases []moneyOpCase) {
	t.Helper()
	for _, tc := range cases {
		pathItem, ok := paths[tc.path].(map[string]any)
		if !ok {
			t.Errorf("%s %s: path is not documented", tc.method, tc.path)
			continue
		}
		op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
		if !ok {
			t.Errorf("%s %s: operation is not documented", tc.method, tc.path)
			continue
		}
		if _, ok := op["security"]; ok {
			t.Errorf("%s %s: must inherit the bearer security requirement", tc.method, tc.path)
		}
		responses := op["responses"].(map[string]any)
		for _, status := range []string{"401", "default"} {
			if _, ok := responses[status]; !ok {
				t.Errorf("%s %s: response %s is not documented", tc.method, tc.path, status)
			}
		}
		resp, ok := responses[tc.status].(map[string]any)
		if !ok {
			t.Errorf("%s %s: response %s is not documented", tc.method, tc.path, tc.status)
			continue
		}
		for status, raw := range responses {
			if r, ok := raw.(map[string]any); ok && r["$ref"] == "#/components/responses/Success" {
				t.Errorf("%s %s: response %s still references generic Success", tc.method, tc.path, status)
			}
		}
		headers, _ := resp["headers"].(map[string]any)
		if header, ok := headers["X-Proxcloud-Api-Level"].(map[string]any); !ok || header["$ref"] != "#/components/headers/ApiLevel" {
			t.Errorf("%s %s: %s does not declare X-Proxcloud-Api-Level", tc.method, tc.path, tc.status)
		}
		content, _ := resp["content"].(map[string]any)
		if tc.kind == "no-content" {
			if len(content) != 0 {
				t.Errorf("%s %s: %s must not document a body", tc.method, tc.path, tc.status)
			}
		} else if len(content) != len(tc.contentTypes) {
			t.Errorf("%s %s: content types = %v, want %v", tc.method, tc.path, slices.Sorted(maps.Keys(content)), tc.contentTypes)
		} else {
			for _, ct := range tc.contentTypes {
				media, ok := content[ct].(map[string]any)
				if !ok {
					t.Errorf("%s %s: content type %s is not documented", tc.method, tc.path, ct)
					continue
				}
				if tc.kind == "binary" && media["schema"].(map[string]any)["format"] != "binary" {
					t.Errorf("%s %s: %s schema is not binary", tc.method, tc.path, ct)
				}
			}
			schema := content[tc.contentTypes[0]].(map[string]any)["schema"].(map[string]any)
			switch tc.kind {
			case "raw":
				if schema["$ref"] != tc.dataRef {
					t.Errorf("%s %s: raw schema = %v, want %s", tc.method, tc.path, schema, tc.dataRef)
				}
			case "error-envelope":
				if schema["$ref"] != "#/components/schemas/ErrorEnvelope" {
					t.Errorf("%s %s: error schema = %v, want ErrorEnvelope", tc.method, tc.path, schema)
				}
			case "list":
				props := schema["properties"].(map[string]any)
				if props["data"].(map[string]any)["items"].(map[string]any)["$ref"] != tc.dataRef {
					t.Errorf("%s %s: list data schema does not reference %s", tc.method, tc.path, tc.dataRef)
				}
				if props["paging"].(map[string]any)["$ref"] != tc.pagingRef {
					t.Errorf("%s %s: paging schema = %v, want %s", tc.method, tc.path, props["paging"], tc.pagingRef)
				}
			case "data":
				data := schema["properties"].(map[string]any)["data"].(map[string]any)
				if data["$ref"] != tc.dataRef {
					t.Errorf("%s %s: data schema = %v, want %s", tc.method, tc.path, data, tc.dataRef)
				}
			case "data-array":
				data := schema["properties"].(map[string]any)["data"].(map[string]any)
				if data["type"] != "array" || data["items"].(map[string]any)["$ref"] != tc.dataRef {
					t.Errorf("%s %s: data schema = %v, want array of %s", tc.method, tc.path, data, tc.dataRef)
				}
			case "bool":
				data := schema["properties"].(map[string]any)["data"].(map[string]any)
				if data["type"] != "boolean" {
					t.Errorf("%s %s: data schema = %v, want boolean", tc.method, tc.path, data)
				}
			}
		}
		if tc.method == "POST" && tc.bodyRef == "" && tc.bodyProps == nil {
			checkOpenAPINoRequestBody(t, tc.method, tc.path, op["requestBody"])
		} else if tc.bodyRef != "" || tc.bodyProps != nil {
			rb, ok := op["requestBody"].(map[string]any)
			if !ok {
				t.Errorf("%s %s: requestBody is not documented", tc.method, tc.path)
				continue
			}
			bodySchema := rb["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			if tc.bodyRef != "" {
				if bodySchema["$ref"] != tc.bodyRef {
					t.Errorf("%s %s: request schema = %v, want %s", tc.method, tc.path, bodySchema, tc.bodyRef)
				}
			} else {
				gotProps := slices.Sorted(maps.Keys(bodySchema["properties"].(map[string]any)))
				wantProps := slices.Clone(tc.bodyProps)
				slices.Sort(wantProps)
				if !slices.Equal(gotProps, wantProps) {
					t.Errorf("%s %s: request properties %v, want %v", tc.method, tc.path, gotProps, wantProps)
				}
				var gotRequired []string
				if raw, ok := bodySchema["required"].([]any); ok {
					for _, v := range raw {
						gotRequired = append(gotRequired, fmt.Sprint(v))
					}
				}
				slices.Sort(gotRequired)
				wantRequired := slices.Clone(tc.bodyRequired)
				slices.Sort(wantRequired)
				if !slices.Equal(gotRequired, wantRequired) {
					t.Errorf("%s %s: required request properties %v, want %v", tc.method, tc.path, gotRequired, wantRequired)
				}
			}
		}
		var gotQuery []string
		if params, ok := op["parameters"].([]any); ok {
			for _, raw := range params {
				pm, _ := raw.(map[string]any)
				if ref, ok := pm["$ref"].(string); ok {
					parts := strings.Split(ref, "/")
					components := doc["components"].(map[string]any)
					parameters := components["parameters"].(map[string]any)
					pm, _ = parameters[parts[len(parts)-1]].(map[string]any)
				}
				if pm["in"] == "query" {
					gotQuery = append(gotQuery, fmt.Sprint(pm["name"]))
				}
			}
		}
		slices.Sort(gotQuery)
		wantQuery := slices.Clone(tc.query)
		slices.Sort(wantQuery)
		if !slices.Equal(gotQuery, wantQuery) {
			t.Errorf("%s %s: query parameters %v, want %v", tc.method, tc.path, gotQuery, wantQuery)
		}
	}
}
