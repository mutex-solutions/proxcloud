import { expect, test } from "@playwright/test"

test("the user page says whether the address is confirmed", async ({ page }) => {
  await page.goto("/clients/users/usr-0001")
  await expect(page.getByText("Email confirmed", { exact: true })).toBeVisible()
  await expect(page.getByText("cannot accept invitations")).toHaveCount(0)
  await page.goto("/clients/users/usr-0002")
  await expect(page.getByText("No, so this person cannot accept invitations")).toBeVisible()
})
