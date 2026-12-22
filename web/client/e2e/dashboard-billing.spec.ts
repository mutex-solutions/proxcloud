import { expect, test, type Page } from "@playwright/test"

const projectId = "prj-aurora"
const dashboard = `/p/${projectId}/dashboard`
const card = (page: Page, label: string) =>
  page.locator('[data-slot="card"]').filter({ has: page.getByText(label, { exact: true }) })

test("dashboard shows the billing profile's outstanding amount", async ({ page }) => {
  await page.goto(dashboard)

  const displayedAmount = (label: string, amount: string) => {
    const stat = card(page, label)
    return stat.getByRole("img", { name: amount, exact: true }).or(stat.getByText(amount, { exact: true }))
  }

  await expect(displayedAmount("Outstanding", "$0.13")).toBeVisible()
  await expect(displayedAmount("This month", "$342.18")).toBeVisible()
  await expect(page.getByRole("row", { name: /gpu-trainer/ })).toBeVisible()
  await expect(page.getByRole("row", { name: /staging-worker/ })).toHaveCount(0)
  await expect(card(page, "Outstanding").getByText("Billing profile · open and issued bills, before tax", { exact: true })).toBeVisible()
})

test("dashboard shows an unavailable outstanding amount if the cost request fails", async ({ page }) => {
  await page.addInitScript((pid) => {
    const hooks = globalThis as { __mockFail?: (call: string) => number | undefined }
    hooks.__mockFail = (call) => call === `GET /project/${pid}/cost-info` ? 500 : undefined
  }, projectId)
  await page.goto(dashboard)

  await expect(card(page, "Outstanding").getByText("—", { exact: true })).toBeVisible({ timeout: 15_000 })
})
