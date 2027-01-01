// Billing is one page: a layout route with a summary strip and a tab per child route. The tabs are
// links, so the URL is the tab state — deep links, refresh and the back button must all agree.
import { expect, test } from "@playwright/test"
import { routes } from "./routes.ts"

const base = routes.find((r) => r.name === "billing-funds")!.path.replace(/\/funds$/, "")

test("billing tabs are routes, with one sidebar entry", async ({ page }) => {
  await page.goto(base)
  await expect(page).toHaveURL(new RegExp(`${base}/funds$`))
  const tabs = page.getByRole("navigation", { name: "Billing sections" })
  await expect(tabs.getByRole("link", { name: "Funds" })).toHaveAttribute("aria-current", "page")
  await expect(page.getByText("Days of credit left")).toBeVisible()
  // The header's "Add funds" leads to the Funds tab, so it is not offered there.
  await expect(page.getByRole("link", { name: "Add funds" })).toHaveCount(0)

  await tabs.getByRole("link", { name: "History" }).click()
  await expect(page).toHaveURL(new RegExp(`${base}/history$`))
  await expect(tabs.getByRole("link", { name: "History" })).toHaveAttribute("aria-current", "page")
  await expect(tabs.getByRole("link", { name: "Funds" })).not.toHaveAttribute("aria-current", "page")

  // A bill is a sub-page outside the tabs; its breadcrumb leads back to History.
  await page.getByRole("cell", { name: /\$/ }).first().click()
  await expect(page).toHaveURL(/\/billing\/history\/bills\//)
  await expect(tabs).toHaveCount(0)
  await page.getByRole("navigation", { name: /breadcrumb/i }).getByRole("link", { name: "History" }).click()
  await expect(page).toHaveURL(new RegExp(`${base}/history$`))

  // Back walks the tabs; the /billing redirect left no entry of its own behind.
  await page.goBack()
  await page.goBack()
  await page.goBack()
  await expect(page).toHaveURL(new RegExp(`${base}/funds$`))

  // A deep link survives a refresh, and the single sidebar entry stays current on every tab.
  await page.goto(`${base}/savings`)
  await page.reload()
  await expect(tabs.getByRole("link", { name: "Savings plans" })).toHaveAttribute("aria-current", "page")
  const entry = page.locator(`a[href="${base}"]`)
  await expect(entry).toHaveCount(1)
  await expect(entry).toHaveAttribute("aria-current", "page")

  // A tab keeps its own actions and dialogs.
  await tabs.getByRole("link", { name: "Cards" }).click()
  await page.getByRole("button", { name: "Add card" }).first().click()
  await expect(page.getByRole("dialog")).toBeVisible()
  await page.keyboard.press("Escape")
  await page.getByRole("link", { name: "Add funds" }).click()
  await expect(page).toHaveURL(new RegExp(`${base}/funds$`))
})

// The strip above the tabs on 2026-06-11 00:00 UTC: 20 days of June are left, so the day's rate is
// (estimate − so far) / 20 = (120 − 30) / 20 = $4.50, and a $125 balance lasts floor(125 / 4.5) = 27 days.
// The month-to-date average (30 / 10 days = $3.00, 41 days) gives other figures, so the strip must use the forecast.
// A postpaid profile charges its bills to the card, so its balance gives no days.
for (const paymentMode of ["PREPAID", "POSTPAID"] as const) {
  test(`the summary strip of a ${paymentMode.toLowerCase()} profile`, async ({ page }) => {
    await page.clock.setFixedTime(new Date("2026-06-11T00:00:00Z"))
    await page.addInitScript((mode) => {
      Object.assign(globalThis, {
        __mockBillingSummary: { paymentMode: mode, balance: 125, accountCredit: 100, promotionalCredit: 25 },
        __mockCostInfo: {
          currentMonthCosts: 30, forecastedMonthEndCosts: 120, lastMonthCosts: 75,
          forecastApproximate: false, forecastApproximateReasons: [],
        },
      })
    }, paymentMode)
    await page.goto(`${base}/funds`)

    const cell = (label: string) =>
      page.locator("dl > div").filter({ has: page.locator("dt", { hasText: new RegExp(`^${label}$`) }) }).locator("dd > div")
    await expect(cell("Balance")).toHaveText(["$125.00", "$100.00 account credit · $25.00 promotional"])
    await expect(cell("June so far")).toHaveText(["$30.00", "Last month $75.00"])
    await expect(cell("Month-end estimate")).toHaveText(["$120.00", "If nothing changes"])
    await expect(cell("Days of credit left")).toHaveText(
      paymentMode === "POSTPAID" ? ["—", "Bills are charged to your card"] : ["~27", "At $4.50 a day"],
    )
  })
}

// The API leaves out a figure it could not read: the strip says so instead of showing $0.00.
test("the summary strip shows a dash for figures that could not be read", async ({ page }) => {
  await page.addInitScript(() => {
    Object.assign(globalThis, {
      __mockBillingSummary: { balance: undefined, accountCredit: undefined, currentMonthUsage: undefined },
      __mockFail: (call: string) => (/^GET \/bill\/[^/]+\/cost-info$/.test(call) ? 500 : undefined),
    })
  })
  await page.goto(`${base}/funds`)
  const cell = (label: RegExp) =>
    page.locator("dl > div").filter({ has: page.locator("dt", { hasText: label }) }).locator("dd > div")
  await expect(cell(/^Balance$/)).toHaveText(["—", "Could not be read. Reload the page to try again."])
  await expect(cell(/ so far$/)).toHaveText(["—", "Could not be read. Reload the page to try again."], { timeout: 15_000 })
  await expect(cell(/^Days of credit left$/)).toHaveText(["—", "The balance could not be read"])
  // The form to add funds does not need the figures.
  await expect(page.getByRole("button", { name: "Deposit", exact: true })).toBeVisible()
})

for (const [currency, net, gross, taxAmount, tax, rounding] of [
  ["USD", 9.405, 10.25, 0.85, "$0.85", "-$0.005"],
  ["USD", -9.405, -10.26, -0.85, "-$0.85", "-$0.005"],
  ["USD", 9.405, 9.41, 0, "$0.00", "$0.005"],
  ["USD", 100.055, 109.07, 9.01, "$9.01", "$0.005"],
  // A currency without cents: the total is whole, the rest of it is rounding and no tax.
  ["JPY", 100.4, 100, 0, "¥0", "-¥0.40"],
  ["JPY", 100.6, 101, 0, "¥0", "¥0.40"],
] as const) {
  test(`bill tax and rounding match the PDF for ${net} net and ${gross} gross ${currency}`, async ({ page }) => {
    await page.addInitScript((bill) => { Object.assign(globalThis, { __mockBill: bill }) }, {
      id: "discounted", status: "SENT", invoiceCurrency: currency, netAmount: net, grossAmount: gross, taxAmount,
      items: [{ name: "Server", netAmount: 10.45 }], adjustments: [{ amount: net - 10.45 }],
    })
    await page.goto(`${base}/history/bills/discounted`)
    await expect(page.getByText("Tax", { exact: true }).locator("..")).toHaveText(`Tax${tax}`)
    await expect(page.getByText("Rounding", { exact: true }).locator("..")).toHaveText(`Rounding${rounding}`)
  })
}

test("the card dialog says what the card is charged before Pay", async ({ page }) => {
  await page.goto(`${base}/funds`)
  await page.getByLabel("Amount", { exact: true }).fill("100")
  await page.getByRole("button", { name: "Deposit with new card" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByText("Your card is charged $110.00 (incl. tax). $100.00 of it becomes account credit.")).toBeVisible()
  await expect(dialog.getByRole("button", { name: "Pay $110.00" })).toBeVisible()

  // The unpaid amount of a bill has its tax already.
  await page.goto(`${base}/history/bills/bill-2026-05`)
  await page.getByRole("button", { name: "Pay with new card" }).click()
  await expect(dialog.getByText("Your card is charged $563.20 (incl. tax).", { exact: true })).toBeVisible()
  await expect(dialog.getByRole("button", { name: "Pay $563.20" })).toBeVisible()
})

test("a refunded deposit offers its credit note once the refund is confirmed", async ({ page }) => {
  await page.addInitScript(() => {
    const row = { status: "REFUNDED", amount: 25, grossAmount: 25, currency: "USD", createdAt: "2026-07-01T00:00:00Z" }
    Object.assign(globalThis, { __mockDeposits: [
      { ...row, id: "d-pending", externalId: "pi_pending", metadata: { refund: { status: "PENDING" } } },
      { ...row, id: "d-done", externalId: "pi_done", metadata: { refund: { status: "SUCCEEDED" } } },
      { ...row, id: "d-older", externalId: "pi_older" }] })
  })
  await page.goto(`${base}/history`)
  await page.getByRole("tab", { name: "Account credits" }).click()
  const note = (externalId: string) => page.getByRole("row", { name: externalId }).getByRole("button", { name: "Download credit note" })
  await expect(note("pi_done")).toBeVisible()
  await expect(note("pi_older")).toBeVisible()
  await expect(page.getByRole("row", { name: "pi_pending" })).toBeVisible()
  await expect(note("pi_pending")).toHaveCount(0)
})

// The issue and due dates are UTC days, as on the bill's PDF: the fixtures send at 00:30 UTC and are due at 00:00 UTC,
// still the day before in Los Angeles, and create the bill on another day.
test.describe("the dates of a bill, west of UTC", () => {
  test.use({ timezoneId: "America/Los_Angeles" })

  for (const [id, what, issued, due] of [
    ["bill-2026-05", "a SENT bill", "02 Jun 2026", "15 Jun 2026"],
    ["bill-2026-06", "a PAID bill", "02 Jul 2026", "15 Jul 2026"],
    ["bill-2026-04", "a bill paid as it was sent", "02 May 2026", ""],
  ]) {
    test(`${what} shows the days it was sent and is due`, async ({ page }) => {
      await page.goto(`${base}/history/bills/${id}`)
      await expect(page.getByText("Issued", { exact: true }).locator("..")).toHaveText(`Issued${issued}`)
      const field = page.getByText("Due", { exact: true })
      if (due) await expect(field.locator("..")).toHaveText(`Due${due}`)
      else await expect(field).toHaveCount(0)
    })
  }

  test("an OPEN bill shows neither", async ({ page }) => {
    await page.goto(`${base}/history/bills/bill-2026-07`)
    await expect(page.getByText("Accrued so far")).toBeVisible()
    await expect(page.getByText("Issued", { exact: true })).toHaveCount(0)
    await expect(page.getByText("Due", { exact: true })).toHaveCount(0)
  })
})

// A site that takes money by bank only, and that may have no mail relay: what to transfer and where stands on the page. A
// top-up of the same amount, registered with the other bank, is not taken for the payment of the contract.
test("an upfront savings contract paid by bank transfer shows the transfer", async ({ page }) => {
  await page.addInitScript(() => {
    Object.assign(globalThis, {
      __mockGateways: [{ id: "gw-bank", thirdParty: "BankTransfer", addFunds: true, metadata: { instructions: "Example Bank, account 12345" } },
        { id: "gw-old", thirdParty: "BankTransfer", addFunds: true, metadata: { instructions: "Other Bank, account 67890" } }],
      __mockBankTransfers: [
        { id: "bt-top-up", status: "PENDING", referenceNumber: 5001, grossAmount: 960, currency: "USD", paymentGatewayId: "gw-old" },
        { id: "bt-earlier", status: "PENDING", referenceNumber: 5002, grossAmount: 960, currency: "USD", paymentGatewayId: "gw-old", savingsContractId: "sc-up", savingsPlanName: "Compute savings plan" }],
      __mockSavingsContracts: [{ id: "sc-up", savingsPlanName: "Compute savings plan", status: "PENDING_PAYMENT", durationMonths: 12,
        monthlyCommittedAmount: 100, discountRate: 20, paidUpfront: true, upfrontAmount: 960, startDate: "2026-06-01", endDate: "2027-06-01" }],
    })
  })
  await page.goto(`${base}/savings`)
  // The gateways come after the contracts, and the table that is drawn again with them closes an open menu.
  await expect(async () => {
    await page.keyboard.press("Escape")
    await page.getByRole("button", { name: "Actions for Compute savings plan" }).click({ timeout: 1_000 })
    await page.getByRole("menuitem", { name: /by bank transfer/ }).click({ timeout: 1_000 })
  }).toPass()
  const sent = (reference: string) => page.locator("dl", { hasText: reference }).locator("xpath=..")
  await expect(sent("7003")).toContainText("Compute savings plan")
  await expect(sent("7003")).toContainText("$960.00")
  await expect(sent("7003")).toContainText("Example Bank, account 12345")
  await expect(sent("5002")).toContainText("Other Bank, account 67890")
  await expect(sent("5001")).toHaveCount(0)
  await expect(page.getByText(/email/i)).toHaveCount(0)

  await page.getByRole("navigation", { name: "Billing sections" }).getByRole("link", { name: "Funds" }).click()
  await expect(sent("5001")).toContainText("Other Bank, account 67890")
  await expect(sent("5001")).not.toContainText("Compute savings plan")
})
