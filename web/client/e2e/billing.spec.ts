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
