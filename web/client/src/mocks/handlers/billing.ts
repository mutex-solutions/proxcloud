// Billing: summary, cost info, bills, transactions, cards, funds, savings, credits.
import { ApiError } from "@/lib/api"
import type { Bill, BillingSummary, CostInfo, Gateway, ProjectCostResponse } from "@/lib/types"
import { on } from "../router"
import { db } from "../db"
import {
  accountCreditTransactions, billingSummary, bills, collectTransactions,
  costInfo, countries, orgCostInfo, paymentGateways, projectCostResponse, savingsPlans,
} from "../fixtures/billing"

// For e2e specs: __mockBillingSummary stands in another profile (a postpaid one), __mockCostInfo another month of
// the profile's spend; each is laid over its fixture.
const hooks = globalThis as {
  __mockBill?: Bill
  __mockBillingSummary?: Partial<BillingSummary>
  __mockCostInfo?: Partial<CostInfo>
  __mockBankTransfers?: unknown[]
  __mockDeposits?: unknown[]
  __mockGateways?: Gateway[]
  __mockSavingsContracts?: unknown[]
  __mockOmitDueAmount?: boolean
  __mockOmitOpenBills?: boolean
}

on("GET /project/:pid/billing", () => {
  if (new URLSearchParams(window.location.search).has("no-payer")) throw new ApiError(404, 404, "Billing profile not found")
  return { data: { ...billingSummary, ...hooks.__mockBillingSummary } }
})
on("GET /project/:pid/cost-info", ({ params }) => {
  const data: ProjectCostResponse = { ...projectCostResponse, projects: { [params.pid]: costInfo } }
  if (hooks.__mockOmitDueAmount) delete data.dueAmount
  return { data }
})
on("GET /bill/:bp/cost-info", () => ({
  data: { ...orgCostInfo, billingProfileCostInfo: { ...costInfo, ...hooks.__mockCostInfo } },
}))

on("GET /bill/:bp", () => ({ data: hooks.__mockOmitOpenBills ? bills.filter((b) => b.status !== "OPEN") : bills }))
on("GET /bill/:bp/:billId", ({ params }) => ({ data: hooks.__mockBill ?? bills.find((b) => b.id === params.billId) }))
on("GET /bill/:bp/download/:billId/statement", () => ({ data: new Response(new Blob(["%PDF-1.4 mock"], { type: "application/pdf" })) }))

on("GET /collect-transactions", () => ({ data: collectTransactions }))
on("GET /collect-transactions/:bp/bill/:billId", ({ params }) => ({
  data: collectTransactions.filter((t) => t.billId === params.billId),
}))
on("GET /collect-transactions/:bp/download/:txnId", () => ({ data: new Response(new Blob(["%PDF-1.4 mock"], { type: "application/pdf" })) }))
on("GET /account-credit-transactions", () => ({ data: hooks.__mockDeposits ?? accountCreditTransactions }))

on("POST /payment/:bp/bill/:billId/pay", ({ params }) => {
  const bill = bills.find((b) => b.id === params.billId)
  if (bill) {
    bill.status = "PAID"
    bill.unpaidGrossAmount = 0
  }
  return { data: {} }
})

// Cards + funds (Stripe flows return canned intents and confirmations)
on("GET /card/:bp", () => ({ data: db.cards }))
on("POST /card/:bp/add", () => ({ data: { transactionId: "txn-mock-add", externalPaymentId: "pi_mock", metadata: { client_secret: "seti_mock_secret" } } }))
on("POST /card/:bp/:cardId/default", () => ({ data: {} }))
on("DELETE /card/:cardId", ({ params }) => {
  db.cards = db.cards.filter((c) => c.id !== params.cardId)
  return { data: {} }
})
on("GET /payment/:bp/gateway", () => ({ data: hooks.__mockGateways ?? paymentGateways }))
const bankTransfers: unknown[] = hooks.__mockBankTransfers ?? []
on("GET /payment/:bp/bank-transfers", () => ({ data: [...bankTransfers] }))
on("POST /payment/deposit/:bp/card", ({ opts }) => ({
  data: { status: "SUCCESS", grossAmount: (opts.body as { amount?: number })?.amount ?? 0 },
}))
on("POST /payment/deposit/:bp", ({ opts }) => {
  const body = opts.body as { amount?: number; paymentGatewayId?: string; billId?: string; savingsContractId?: string }
  if (hooks.__mockGateways?.find((g) => g.id === body.paymentGatewayId)?.thirdParty === "BankTransfer") {
    const t = { id: db.nextId("bt"), status: "PENDING", referenceNumber: 7001 + bankTransfers.length, grossAmount: body.amount, currency: "USD",
      paymentGatewayId: body.paymentGatewayId, savingsContractId: body.savingsContractId, savingsPlanName: body.savingsContractId && "Compute savings plan" }
    bankTransfers.push(t)
    return { data: { externalPaymentId: t.id, grossAmount: t.grossAmount, invoiceCurrency: t.currency, metadata: { referenceNumber: t.referenceNumber } } }
  }
  // 10% tax on top; the unpaid amount of a bill has it already.
  const grossAmount = Math.round((body.amount ?? 0) * (body.billId ? 100 : 110)) / 100
  return { data: { transactionId: "txn-mock-deposit", externalPaymentId: "pi_mock", metadata: "pi_mock_client_secret", grossAmount, invoiceCurrency: "USD" } }
})
on("GET /callbacks/payment/stripe/card/confirm/:txnId", () => ({ data: { status: "SUCCESS", message: "Card added." } }))
on("GET /callbacks/payment/stripe/funds/confirm/:txnId", () => ({ data: { status: "SUCCESS", message: "Payment received." } }))

on("GET /billing-profile", () => ({ data: [billingSummary] }))
on("GET /billing-profile/countries", () => ({ data: countries }))
on("PUT /billing-profile/:bp", () => ({ data: {} }))

// Savings plans + contracts
on("GET /savings-plans", () => ({ data: savingsPlans }))
on("GET /savings-contracts/:bp", () => ({ data: hooks.__mockSavingsContracts ?? db.savingsContracts }))
on("GET /savings-contracts/:bp/:planId/eligible", () => ({ data: true }))
on("POST /savings-contracts/:bp", ({ opts }) => {
  const body = opts.body as Record<string, any>
  db.savingsContracts.push({
    id: db.nextId("sc"),
    savingsPlanId: body.savingsPlanId,
    savingsPlanName: "Compute savings plan",
    status: "ACTIVE",
    durationMonths: body.durationMonths,
    monthlyCommittedAmount: body.monthlyCommittedAmount,
    discountRate: 0.2,
    paidUpfront: body.paidUpfront,
    startDate: "2026-08-01",
    endDate: "2027-07-31",
  })
  return { data: {} }
})
on("DELETE /savings-contracts/:bp/:id", ({ params }) => {
  db.savingsContracts = db.savingsContracts.filter((c) => c.id !== params.id)
  return { data: {} }
})
on("POST /savings-contracts/:bp/:id/extend", () => ({ data: {} }))

// Promotional credits
on("GET /promotional-credits/:bp", () => ({ data: db.promoCredits }))
on("POST /promotion/:bp/code", ({ query }) => {
  db.promoCredits.push({
    id: db.nextId("pc"),
    code: query.get("code") ?? "MOCK-CODE",
    initialAmount: 20,
    remainingAmount: 20,
    expirationDate: "2026-12-31T23:59:59Z",
    createdAt: new Date().toISOString(),
  })
  return { data: {} }
})
