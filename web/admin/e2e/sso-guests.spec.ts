import { expect, test } from "@playwright/test"

test("the organization SSO list shows each guest access setting", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  await page.goto("/system/sso?guest-sso")
  await expect(page.getByRole("columnheader", { name: "Guests" })).toBeVisible()
  for (const [i, label] of ["Off", "Invited", "All"].entries()) {
    const row = page.getByRole("row").filter({ hasText: `Organization ${i}` })
    await expect(row.getByRole("cell", { name: label, exact: true })).toBeVisible()
  }
})
