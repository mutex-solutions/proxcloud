import { expect, test, type Locator } from "@playwright/test"

const project = "/p/prj-aurora"
const history = `${project}/billing/history`
const roundingGuide = "/docs/concepts/billing-and-metering/invoice-rounding"
const disclosure = "When your invoice is issued, each item is rounded to the nearest cent, so the total can differ from your running total."

async function expectDisclosure(scope: Locator, placement: string) {
  const note = scope.getByText(disclosure, { exact: true })
  await expect.soft(note, placement).toBeVisible({ timeout: 2_000 })
  if (await note.count()) {
    await expect.soft(note.getByRole("link", { name: "rounded to the nearest cent" }), placement)
      .toHaveAttribute("href", roundingGuide)
  }
}

test("running cost totals explain invoice rounding and issued bill totals do not", async ({ page }) => {
  test.setTimeout(90_000)
  const card = (label: string) => page.locator('[data-slot="card"]')
    .filter({ has: page.getByText(label, { exact: true }) })

  await page.goto(`${project}/dashboard`)
  const month = card("This month")
  await expect(month.getByRole("img", { name: "$342.18", exact: true })).toBeVisible()
  await expect(month.getByText(/Est\. month end \$941\.00/)).toBeVisible()
  await expectDisclosure(month, "Dashboard month-to-date and forecast")
  await expectDisclosure(card("Cost by service"), "Dashboard cost breakdown total")

  await page.goto(`${project}/billing/funds`)
  const billingTotals = page.getByRole("region", { name: "Billing profile totals" })
  await expect(billingTotals.getByText("Month-end estimate", { exact: true })).toBeVisible()
  await expectDisclosure(billingTotals, "Billing profile month-to-date and forecast")

  await page.goto(`${project}/org/billing`)
  await expect(card("Org this month").getByRole("img", { name: "$342.18", exact: true })).toBeVisible()
  await expectDisclosure(page.getByRole("main"), "Organization month-to-date and forecast")

  await page.goto(history)
  const openRow = page.getByRole("row", { name: /not due yet/ })
  await expect(openRow.getByText("$46.75", { exact: true })).toBeVisible()
  await expectDisclosure(openRow, "History open bill")
  const issuedRow = page.getByRole("row", { name: /\$563\.20/ })
  await expect(issuedRow).toBeVisible()
  await expect.soft(issuedRow.getByText(disclosure, { exact: true })).toHaveCount(0)
  await openRow.getByRole("link", { name: "rounded to the nearest cent" }).click()
  await expect.soft(page.getByRole("heading", { name: "Invoice rounding", exact: true })).toBeVisible({ timeout: 2_000 })
  await expect.soft(page.getByText(disclosure, { exact: true })).toBeVisible({ timeout: 2_000 })

  await page.goto(`${history}/bills/bill-2026-07`)
  await expect(page.getByText("Accrued so far", { exact: true })).toBeVisible()
  await expectDisclosure(card("Accrued so far"), "Open bill detail")

  await page.goto(`${history}/bills/bill-2026-05`)
  await expect(page.getByText("Amount due", { exact: true })).toBeVisible()
  await expect.soft(page.getByText(disclosure, { exact: true })).toHaveCount(0)

  await page.addInitScript(() => {
    const hooks = globalThis as { __mockFail?: (call: string) => number | undefined }
    hooks.__mockFail = (call) => call === "GET /project/prj-aurora/cost-info" ? 500 : undefined
  })
  await page.goto(`${project}/dashboard`)
  await expect(month.getByText("—", { exact: true })).toBeVisible({ timeout: 15_000 })
  await expect.soft(month.getByText(disclosure, { exact: true }), "No disclosure for unavailable spend").toHaveCount(0)
  await expect.soft(card("Cost by service").getByText(disclosure, { exact: true }), "No disclosure for an empty breakdown").toHaveCount(0)
})
