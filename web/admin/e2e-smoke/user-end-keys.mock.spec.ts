import { expect, test } from "@playwright/test"
import { calls, recordCalls } from "../e2e/mock-calls.ts"

test("end all keys of a user only after confirming", async ({ page }) => {
  const path = "/admin/user/usr-0001/credentials"
  await page.goto("/clients/users/usr-0001")
  await expect(page.getByRole("button", { name: "End all keys" })).toBeEnabled()
  await recordCalls(page)
  await page.getByRole("button", { name: "End all keys" }).click()
  const dialog = page.getByRole("dialog", { name: "End all keys" })
  await expect(dialog).toContainText("Service accounts belong to their project and keep working.")
  expect(await calls(page, "DELETE", path)).toHaveLength(0)
  await dialog.getByRole("button", { name: "End all keys" }).click()
  await expect(page.getByText("Keys and tokens ended: 2")).toBeVisible()
  await expect(dialog).toHaveCount(0)
  expect(await calls(page, "DELETE", path)).toHaveLength(1)
})
