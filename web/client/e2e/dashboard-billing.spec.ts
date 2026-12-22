import { expect, test } from "@playwright/test"

test("dashboard shows the billing profile's outstanding amount", async ({ page }) => {
  await page.goto("/p/prj-aurora/dashboard")

  const cards = page.locator('[data-slot="card"]')
  const card = (label: string) => cards.filter({ has: page.getByText(label, { exact: true }) })
  // The animated amount renders a reel of digits; only the current characters are active.
  const displayedAmount = async (label: string) => (await card(label)
    .locator("number-flow-react :is(.digit__num, .symbol__value):not([inert])")
    .allTextContents()).join("")

  await expect.poll(() => displayedAmount("Outstanding")).toBe("$0.13")
  await expect(card("Outstanding").getByText("Billing profile · open and issued bills")).toBeVisible()
  await expect.poll(() => displayedAmount("This month")).toBe("$342.18")
  await expect(page.getByRole("row", { name: /gpu-trainer/ })).toBeVisible()
  await expect(page.getByRole("row", { name: /staging-worker/ })).toHaveCount(0)
})
