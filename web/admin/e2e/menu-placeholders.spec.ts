// System > Custom menu shows the URL placeholders as an operator types them, {{group.field}}, and the mock answers
// the list the API answers (the client portal's file, which internal/platform/admin/custommenu_test.go holds the API
// to).
import { readFileSync } from "node:fs"
import { expect, test } from "@playwright/test"

const names = Object.keys(
  JSON.parse(readFileSync(new URL("../../client/src/lib/menu-url-placeholders.json", import.meta.url), "utf8")),
)

test("the custom menu page lists each URL placeholder as it is typed", async ({ page }) => {
  await page.goto("/system/menu")
  const card = page.locator('[data-slot="card"]').filter({ hasText: "URL variables you can use" })
  await expect(card.locator("code")).toHaveText(names.map((n) => `{{${n}}}`))

  await page.getByRole("button", { name: "Create menu item" }).first().click()
  await expect(page.getByRole("dialog").getByLabel("URL")).toHaveAttribute("placeholder", /\{\{project\.id\}\}/)
})
