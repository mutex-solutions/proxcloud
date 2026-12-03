## 2026-12-02: tests for the password mask, the billing strip and unrated prices of the customer console (#619, tests only, no new element)

**What changed:** no container, component, relation or behaviour of the product. `web/client/e2e/server-create-preview.spec.ts`
(new) and `web/client/e2e/billing.spec.ts` test three guards of `web/client`: the masked password in Create server's
request preview and its Copy button (`CreateServerPage.tsx`), the postpaid case and the days of credit left of the
billing summary strip (`BillingLayout.tsx`: `creditLeft`, `dailyBurn`), and a zero price shown as no price
(`serverFields.ts`: `monthlyPrice`). The mock API (`src/mocks/handlers/billing.ts`, `cloud.ts`) takes the hooks
`__mockBillingSummary`, `__mockCostInfo` and `__mockPrices` for them.

**Why:** each guard could be removed with every client suite still passing; a password in the preview is one a
screen share or a pasted request shows.

**Diagrams updated:** none.
