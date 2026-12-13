import { expect, test } from "@playwright/test"
import { navigate, recordCalls } from "./mock-calls.ts"

// The usage reads answer their amount in the base currency and name it; the dialogs print that currency's sign, and
// the rule's dialog says which amount it is (it can be above the bills' lines: it is taken before the monthly cap).
test("a rule's usage shows the base currency and what the total is", async ({ page }) => {
  await page.goto("/system/price-plans")
  await expect(page.getByRole("table")).toBeVisible()
  await recordCalls(page, {
    "GET /admin/price-plan/rule/rule-0001/usage": { openBillsCount: 2, totalAppliedAmount: 3.15, currency: "EUR" },
    "GET /admin/price-adjustment-rules/adj-0001/usage": { openBillsCount: 1, totalAdjustmentsAmount: -4.5, currency: "EUR" },
  })
  await navigate(page, "/system/price-plans/pp-0001")

  await page.getByRole("button", { name: "Actions for Compute vCPU + RAM" }).click()
  await page.getByRole("menuitem", { name: "Usage" }).click()
  const rule = page.getByRole("dialog")
  await expect(rule.getByText("€3.15")).toBeVisible()
  await expect(rule.getByText("On open bills, before monthly caps, adjustments, discounts and tax.")).toBeVisible()
  await page.keyboard.press("Escape")
  await expect(rule).toHaveCount(0)

  await page.getByRole("tab", { name: "Price adjustments" }).click()
  await page.getByRole("button", { name: "Actions for Volume discount" }).click()
  await page.getByRole("menuitem", { name: "Usage" }).click()
  await expect(page.getByRole("dialog").getByText("-€4.50")).toBeVisible()
})
