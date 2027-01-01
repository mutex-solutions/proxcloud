import { expect, test, type Page } from "@playwright/test"

// Billing -> Funds of a profile that is not active yet, on the production build. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }

async function openFunds(page: Page, summary: { status: string; [k: string]: unknown }, at = "billing/funds", answers: Record<string, unknown> = {}) {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), path = request.url().slice(API.length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path in answers) return ok(answers[path])
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([{ id: "p1", name: "p1", status: "DISABLED", services: [] }])
    if (path === "/project/p1") return ok({ id: "p1", name: "p1", status: "DISABLED", services: [] })
    if (path === "/project/p1/billing") return ok({ id: "bp", currency: "USD", ...("hasBillingDetails" in summary ? { balance: 0, accountCredit: 0, promotionalCredit: 0 } : {}), ...summary })
    if (path === "/bill/bp/b1") return ok({ id: "b1", status: "OPEN", invoiceCurrency: "USD", items: [{ name: "Compute instance", resourceType: "SERVER" }] })
    if (path === "/payment/bp/gateway" || path === "/card/bp" || path === "/collect-transactions/bp/bill/b1") return ok([])
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto(`/p/p1/${at}`)
}

test("bill line items scroll by keyboard only while wider than the page", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await openFunds(page, { status: "ACTIVE" }, "billing/history/bills/b1")
  const items = page.getByRole("region", { name: "Line items" })
  await expect(items).toHaveAttribute("tabindex", "0")
  await items.press("ArrowRight")
  await expect.poll(() => items.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0)
  await page.setViewportSize({ width: 1280, height: 844 })
  await expect(items).toHaveCount(0)
  await expect(page.getByRole("table", { name: "Line items" })).toBeVisible()
})

const amount = (page: Page) => page.getByLabel("Amount", { exact: false })

test("a new profile fills in its billing details before it can deposit", async ({ page }) => {
  await openFunds(page, { status: "NEW", hasBillingDetails: false })
  await expect(page.getByText("Fill in your billing address to activate this billing profile")).toBeVisible({ timeout: 15_000 })
  await expect(amount(page)).toHaveCount(0)
})

test("a new profile with its details saved can deposit and correct them", async ({ page }) => {
  await openFunds(page, {
    status: "NEW", hasBillingDetails: true, firstName: "Pat", lastName: "Lee", phone: "+14155552671", address: "1 Main St",
    city: "Austin", zipCode: "78701", country: "US", county: "Travis", company: true, companyName: "Example Ltd", vatCode: "X1",
  })
  await expect(page.getByText("your billing profile is not active yet")).toBeVisible({ timeout: 15_000 })
  await expect(amount(page)).toBeVisible()
  // The form starts with what is saved, and the company, which it does not show, is not lost.
  await page.getByLabel("Street address").fill("2 Main St")
  const put = page.waitForRequest((r) => r.method() === "PUT" && r.url() === `${API}/billing-profile/bp`)
  await page.getByRole("button", { name: "Save billing details" }).click()
  expect((await put).postDataJSON()).toEqual({
    firstName: "Pat", lastName: "Lee", phone: "+14155552671", address: "2 Main St", city: "Austin", zipCode: "78701",
    country: "US", county: "Travis", company: true, companyName: "Example Ltd", vatCode: "X1",
  })
})

// Who may not read the paying profile of another organization gets its id, status and currency only.
for (const at of ["billing/funds", "billing/history", "org/billing"]) {
  for (const status of ["NEW", "SUSPENDED"]) {
    test(`${at} of a project that another organization pays for, ${status}`, async ({ page }) => {
      await openFunds(page, { status }, at)
      await expect(page.getByText("Another organization pays for this project")).toBeVisible({ timeout: 15_000 })
      await expect(page.getByText(/Could not be read|Fill in your billing address|Payment settings/)).toHaveCount(0)
      await expect(amount(page)).toHaveCount(0)
    })
  }
}

const gateway = { id: "gw", thirdParty: "Stripe", metadata: { publicKey: "fixture" }, addCard: true, addFunds: true }

// The hosted form accepts the card. Only the portal knows if it was saved or the deposit settled.
for (const kind of ["card", "funds"] as const) {
  test(`${kind}: a successful browser authorization is not a successful transaction`, async ({ page }) => {
    await page.route("https://js.stripe.com/**", (route) => route.fulfill({ contentType: "application/javascript", body: `
      window.Stripe = () => ({
        elements: () => ({ create: () => ({ mount() {}, unmount() {} }) }),
        confirmCardSetup: async () => ({}), confirmCardPayment: async () => ({}),
      })
    ` }))
    const card = kind === "card"
    const message = card ? "The card could not be saved for future payments." : "Payment is pending."
    await openFunds(page, { status: "ACTIVE", hasBillingDetails: true }, card ? "billing/cards" : "billing/funds", {
      "/payment/bp/gateway": [gateway],
      "/card/bp/add": { transactionId: "txn", metadata: { client_secret: "seti_fixture" } },
      "/payment/deposit/bp": { transactionId: "txn", metadata: "fixture" },
      [`/callbacks/payment/stripe/${kind}/confirm/txn`]: { status: card ? "FAILED" : "PENDING", message },
    })
    await page.getByRole("button", { name: card ? "Add card" : "Deposit with new card" }).first().click()
    const dialog = page.getByRole("dialog")
    await dialog.getByRole("button", { name: card ? "Save card" : /^Pay / }).click()
    await expect((card ? dialog : page).getByText(message)).toBeVisible()
    await expect(page.getByText(/Card added|Deposit succeeded/)).toHaveCount(0)
  })
}

test("savings purchase enforces the maximum of the selected duration", async ({ page }) => {
  const tiers = [{ startAmount: 1, discount: 10 }]
  await openFunds(page, { status: "ACTIVE", hasBillingDetails: true }, "billing/savings", {
    "/savings-plans?billingProfileId=bp": [{ id: "plan", name: "Compute", savingSchedule: [
      { durationMonths: 12, maxAmount: 100, noUpfrontTiers: tiers }, { durationMonths: 24, noUpfrontTiers: tiers },
    ] }],
    "/savings-contracts/bp": [], "/savings-contracts/bp/plan/eligible": true,
  })
  await page.getByRole("button", { name: "Purchase" }).click()
  const dialog = page.getByRole("dialog"), purchase = dialog.getByRole("button", { name: "Purchase" })
  const input = dialog.getByLabel("Monthly committed amount")
  await input.fill("100")
  await expect(purchase).toBeEnabled()
  await input.fill("100.01")
  await expect(purchase).toBeDisabled()
  await expect(dialog.getByRole("alert")).toContainText("100")
  await expect(dialog.getByText(/Qualifies for/)).toHaveCount(0)
  await dialog.getByRole("combobox").first().click()
  await page.getByRole("option", { name: "24 months" }).click()
  await expect(purchase).toBeEnabled()
})
