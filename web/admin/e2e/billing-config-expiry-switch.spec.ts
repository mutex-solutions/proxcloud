import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

// The expiry reminder jobs count a switch that was never saved as on; the page shows it the same way, so a save that
// does not touch the switch keeps what the site had.
async function saveNameOnly(page: Page, savings: Record<string, unknown>) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  // The shell has already read the configuration: change the stored block in place, which its copy shares.
  const id = await page.evaluate(async (s) => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    const block = db.billingConfiguration.savingsContractNotificationConfig
    for (const k of Object.keys(block)) delete block[k]
    Object.assign(block, s)
    return db.billingConfiguration.id as string
  }, savings)
  await recordCalls(page)
  await navigate(page, "/system/billing-configuration")
  await page.getByLabel("Configuration name").fill("Acme")
  await page.getByRole("tab", { name: "Settings" }).click()
  const shown = page.getByRole("switch", { name: "Savings contract expiry notifications" })
  await expect(shown).toBeVisible()
  const checked = (await shown.getAttribute("aria-checked")) === "true"
  await page.getByRole("button", { name: "Save configuration" }).click()
  await expect.poll(() => calls(page, "PUT", `/admin/billing/configuration/${id}`)).toHaveLength(1)
  const [put] = await calls(page, "PUT", `/admin/billing/configuration/${id}`)
  return { checked, saved: put.body.savingsContractNotificationConfig }
}

test("a switch never saved shows on and a save of the name keeps it on", async ({ page }) => {
  const { checked, saved } = await saveNameOnly(page, { reminderDaysBeforeExpiry: [30] })
  expect(checked).toBe(true)
  expect(saved).toEqual({ sendExpiryNotification: true, reminderDaysBeforeExpiry: [30] })
})

test("a switch saved off shows off and a save of the name keeps it off", async ({ page }) => {
  const { checked, saved } = await saveNameOnly(page, { sendExpiryNotification: false, reminderDaysBeforeExpiry: [30] })
  expect(checked).toBe(false)
  expect(saved).toEqual({ sendExpiryNotification: false, reminderDaysBeforeExpiry: [30] })
})
