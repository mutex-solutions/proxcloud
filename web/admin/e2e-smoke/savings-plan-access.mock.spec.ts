import { expect, test, type Page } from "@playwright/test"
import { calls, recordCalls } from "../e2e/mock-calls.ts"

const PLANS = "/admin/savings-plans"

async function open(page: Page) {
  await page.goto("/system/savings-plans")
  await expect(page.getByRole("heading", { name: "Savings plans", exact: true })).toBeVisible()
  await recordCalls(page)
}
const scope = async (page: Page, mode: RegExp) => {
  await page.getByLabel("Access mode").click()
  await page.getByRole("option", { name: mode }).click()
}

test("a SCOPED savings plan is created with the billing profiles it is offered to", async ({ page }) => {
  await open(page)
  await page.getByRole("button", { name: "Create savings plan" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Name", { exact: true }).fill("For one customer")
  await dialog.getByText("SERVER", { exact: true }).click()
  await dialog.getByLabel("Tier 1 start amount").fill("100")
  await dialog.getByLabel("Tier 1 discount percent").fill("5")
  const create = dialog.getByRole("button", { name: "Create savings plan" })
  await expect(create).toBeEnabled()
  await scope(page, /^SCOPED/)
  await expect(create).toBeDisabled() // offered to nobody
  await dialog.getByRole("checkbox", { name: /bp-0001/ }).click()
  await create.click()
  await expect(page.getByText("Savings plan created")).toBeVisible()
  expect((await calls(page, "POST", PLANS)).map((c) => c.body)).toEqual([expect.objectContaining({
    name: "For one customer", accessMode: "SCOPED", billingProfiles: [{ billingProfileId: "bp-0001" }],
  })])
})

test("a plan that is offered to nobody says so and is repaired, the rest of it unchanged", async ({ page }) => {
  await open(page)
  const row = page.getByRole("row").filter({ hasText: "Storage savings 24m" })
  await expect(row).toContainText("offered to nobody")
  await row.click()
  await expect(page.getByText(/^Nobody\. Choose billing profiles/)).toBeVisible()
  await page.getByRole("button", { name: "Change access" }).click()
  const dialog = page.getByRole("dialog", { name: "Change access" })
  const save = dialog.getByRole("button", { name: "Save changes" })
  await expect(save).toBeDisabled()
  await dialog.getByRole("checkbox", { name: /bp-0001/ }).click()
  await save.click()
  await expect(page.getByText("1 billing profile", { exact: true })).toBeVisible()

  await page.getByRole("button", { name: "Change access" }).click()
  await expect(dialog.getByRole("checkbox", { name: /bp-0001/ })).toBeChecked()
  await scope(page, /^PUBLIC/)
  await save.click()
  await expect(page.getByText("Every billing profile", { exact: true })).toBeVisible()

  const plan = {
    id: "sp-0002", name: "Storage savings 24m", available: false, description: "Long-term object storage commitment.",
    targets: [{ resourceType: "OBJECT_STORAGE" }],
    savingSchedule: [{
      durationMonths: 24, maxAmount: 5000,
      noUpfrontTiers: [{ startAmount: 50, discount: 10 }], upfrontTiers: [{ startAmount: 50, discount: 15 }],
    }],
  }
  expect((await calls(page, "PUT", `${PLANS}/sp-0002`)).map((c) => c.body)).toEqual([
    { ...plan, accessMode: "SCOPED", billingProfiles: [{ billingProfileId: "bp-0001" }] },
    { ...plan, accessMode: "PUBLIC", billingProfiles: [] },
  ])
})

test("an operator cannot create a contract above the monthly maximum", async ({ page }) => {
  await open(page)
  await page.getByRole("tab", { name: "Contracts" }).click()
  await page.getByRole("button", { name: "Create contract" }).first().click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Billing profile").click()
  await page.getByRole("option").first().click()
  await dialog.getByLabel("Savings plan").click()
  await page.getByRole("option", { name: "Compute savings 12m" }).click()
  await dialog.getByLabel("Duration").click()
  await page.getByRole("option", { name: "12 months" }).click()
  const create = dialog.getByRole("button", { name: "Create contract" })
  await dialog.getByLabel("Committed / month").fill("10000")
  await expect(create).toBeEnabled()
  await dialog.getByLabel("Committed / month").fill("10000.01")
  await expect(create).toBeDisabled()
  await expect(dialog.getByRole("alert")).toContainText(/10,?000/)
})
