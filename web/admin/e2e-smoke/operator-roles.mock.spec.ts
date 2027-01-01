import { expect, test, type Page } from "@playwright/test"
import { recordCalls } from "../e2e/mock-calls.ts"

// The answer of GET /admin/me for another role.
async function signInAs(page: Page, change: string) {
  await page.route("**/src/mocks/fixtures/dashboard.ts*", async (route) => {
    const res = await route.fetch()
    await route.fulfill({ response: res, body: `${await res.text()}\n${change}\n` })
  })
}
const viewer = `Object.assign(adminMe, { role: "VIEWER", permissions: ["admin:user:read", "admin:bill:read", "admin:permission:read", "admin:role:read", "admin:audit:read"] })`

test("a super admin gives, changes and revokes operator roles", async ({ page }) => {
  await page.goto("/system/roles")
  const row = (name: string) => page.getByRole("row").filter({ hasText: name })
  await expect(row("admin@example.com")).toContainText("You")
  await expect(row("admin@example.com").getByRole("button")).toHaveCount(0) // nobody changes their own role
  await expect(row("new.colleague@example.com")).toContainText("Not signed in yet")
  await recordCalls(page)

  await page.getByRole("button", { name: "Give a role" }).click()
  const person = page.getByLabel("E-mail address or account ID")
  await person.fill("support")
  await expect(page.getByText(/not a username or display name/)).toBeVisible()
  await person.fill(" support@example.com ")
  await expect(page.getByText(/not a username or display name/)).toBeHidden()
  await page.getByLabel("Role", { exact: true }).click()
  await page.getByRole("option", { name: "Support" }).click()
  await page.getByRole("button", { name: "Save role" }).click()
  await expect(row("support@example.com")).toContainText("Support")

  await page.getByRole("button", { name: "Change the role of support@example.com" }).click()
  await page.getByLabel("Role", { exact: true }).click()
  await page.getByRole("option", { name: "Viewer" }).click()
  await page.getByRole("button", { name: "Save role" }).click()
  await expect(row("support@example.com")).toContainText("Viewer")

  await page.getByRole("button", { name: "Revoke the access of support@example.com" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Revoke access" }).click()
  await expect(row("support@example.com")).toContainText("No access") // the row stays

  const calls = await page.evaluate(() => (window as any).__calls.filter((c: any) => c.method !== "GET").map((c: any) => [c.method, c.path, c.body]))
  expect(calls).toEqual([
    ["POST", "/admin/admin-permissions", { sub: "support@example.com", role: "SUPPORT" }],
    ["PUT", "/admin/admin-permissions/support%40example.com", { role: "VIEWER" }],
    ["DELETE", "/admin/admin-permissions/support%40example.com", undefined],
  ])
})

test("a viewer sees only the pages of the role and no buttons that change roles", async ({ page }) => {
  await signInAs(page, viewer)
  await page.goto("/system/roles")
  await expect(page.getByRole("row").filter({ hasText: "billing@example.com" })).toBeVisible()
  await expect(page.getByRole("button", { name: /Give a role|Create role|Change the role|Revoke the access/ })).toHaveCount(0)
  await page.getByRole("tab", { name: "Roles" }).click()
  await expect(page.getByText("NOC_OPERATOR")).toBeVisible()
  await expect(page.getByRole("button", { name: /Edit role|Delete role/ })).toHaveCount(0)
  await expect(page.getByRole("link", { name: "Users", exact: true })).toBeVisible()
  for (const hidden of ["API keys", "Integrations", "Price plans"]) {
    await expect(page.getByRole("link", { name: hidden, exact: true })).toHaveCount(0)
  }
})

test("an account whose role gives nothing is told so", async ({ page }) => {
  await page.route("**/src/mocks/handlers/dashboard.ts*", async (route) => {
    const res = await route.fetch()
    const refused = `on("GET /admin/me", () => { throw new __refusal.ApiError(403, 403, "User does not have admin access") });`
    await route.fulfill({ response: res, body: `import * as __refusal from "/src/lib/api.ts";\n${(await res.text()).replace('on("GET /admin/me"', `${refused}\non("GET /admin/me"`)}` })
  })
  await page.goto("/")
  await expect(page.getByText("This account has no access")).toBeVisible()
  await expect(page.getByRole("button", { name: "Sign out" })).toBeVisible()
  await expect(page.getByRole("link", { name: "Users", exact: true })).toHaveCount(0)
})
