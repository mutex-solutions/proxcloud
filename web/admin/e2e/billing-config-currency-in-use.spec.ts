import { expect, test } from "@playwright/test"
import { navigate, recordCalls } from "./mock-calls.ts"

// The refusal of a base currency that is in use stays on the page, and so does the choice that was refused.
test("a refused change of the base currency says why", async ({ page }) => {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  const id = await page.evaluate(async () => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    db.billingConfiguration.baseCurrency = "USD"
    return db.billingConfiguration.id as string
  })
  const message = "The base currency USD is in use and cannot be changed or removed"
  await recordCalls(page, { [`PUT /admin/billing/configuration/${id}`]: { apiError: { status: 409, message } } })
  await navigate(page, "/system/billing-configuration")
  await page.getByLabel("Base currency").click()
  await page.getByRole("option", { name: /^EUR/ }).click()
  await expect(page.getByText("The save is refused once there are active customers")).toBeVisible()
  await page.getByRole("button", { name: "Save configuration" }).click()
  await expect(page.getByRole("alert").filter({ hasText: `The configuration was not saved: ${message}` })).toBeVisible()
  await expect(page.getByLabel("Base currency")).toContainText("EUR")
})
