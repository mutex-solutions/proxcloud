import { expect, test, type Page } from "@playwright/test"

const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const path = "/project/p1/access-tokens"
const headers = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const day = 86_400_000
const secret = `pct_${"ab".repeat(20)}`
const tab = (page: Page) => page.getByRole("tab", { name: "Access tokens" })
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })

async function open(page: Page, listStatus = () => 200) {
  await page.addInitScript(([key, user]) => sessionStorage.setItem(key, user), [
    `oidc.user:${issuer}:proxcloud-ui`, JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid",
      expires_at: Date.now() / 1000 + 3600, profile: { sub: "u1" } }),
  ])
  const token = { id: "first", name: "inventory", hint: "pct_aaaa…bbbb", level: "read", createdAt: "2025-06-20T10:00:00Z", expiresAt: new Date(Date.now() + day).toISOString() }
  let rows = [token, { ...token, id: "second", name: "old job", hint: "pct_cccc…dddd", level: "manage", lastUsedAt: "2025-06-21T10:00:00Z", expiresAt: "2025-06-22T10:00:00Z" }]
  const calls: string[] = []
  const answers: Record<string, unknown> = {
    "/user": { sub: "u1" }, "/project": [{ id: "p1", name: "Shop" }], "/init/p1": { menu: { items: {} } },
    "/project/p1/init": {}, "/project-invites/project/p1": { invites: [], mailConfigured: true },
  }
  await page.route(`${issuer}/**`, (route) => route.fulfill({ status: 404, headers }))
  await page.route(`${api}/**`, (route) => {
    const request = route.request()
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers })
    const url = request.url().slice(api.length)
    const call = `${request.method()} ${url}`
    calls.push(call)
    const ok = (data: unknown) => route.fulfill({ headers, json: { data } })
    const fail = (code: number, message: string, details?: object) => route.fulfill({ status: code, headers, json: { errors: { code, message, details } } })
    if (call === `GET ${path}`) return listStatus() === 200 ? ok(rows) : fail(listStatus(), "Not available")
    if (call === `POST ${path}`) {
      const body = request.postDataJSON()
      if (body.name === "off") return fail(403, "The operator has disabled new project tokens.")
      if (body.name === "limited" && body.level === "full") return fail(403, "You cannot give a project token a permission you do not hold.", {
        code: "permission_missing", role: "VIEWER", project: { id: "p1", name: "Shop" }, roleIn: "project", permission: "project:cloud_resource:api_access",
      })
      if (body.name === "limited" && Date.parse(body.expiresAt) > Date.now() + 7 * day) return fail(400, "expiresAt must be in the future and within 7 days.")
      const row = { ...body, id: "new", hint: "pct_abab…abab", createdAt: new Date().toISOString() }
      rows = [row, ...rows]
      return ok({ ...row, token: secret })
    }
    if (call === `DELETE ${path}/first`) {
      rows = rows.filter((row) => row.id !== "first")
      return ok({})
    }
    return ok(answers[url] ?? [])
  })
  await page.goto("/p/p1/org/members")
  await expect(page.getByRole("heading", { name: "Members", exact: true })).toBeVisible()
  if (listStatus() === 200) await tab(page).click()
  return calls
}

async function start(page: Page, name: string) {
  await button(page, "New access token").click()
  await page.getByLabel("Name", { exact: true }).fill(name)
}

async function create(page: Page) {
  const sent = page.waitForRequest((r) => r.method() === "POST" && r.url() === api + path)
  await button(page, "Create token").click()
  return (await sent).postDataJSON()
}

async function closed(page: Page) {
  await expect(page.getByRole("dialog")).toHaveCount(0)
  expect(await page.content()).not.toContain(secret)
  expect(await page.evaluate(() => [JSON.stringify(localStorage), JSON.stringify(sessionStorage), ...Array.from(document.querySelectorAll("input, textarea"), (el) => (el as HTMLInputElement).value)].join("\n"))).not.toContain(secret)
}

for (const narrow of [false, true]) {
  test(`project tokens: list, create once and forget the secret (${narrow ? "phone" : "desktop"})`, async ({ page, context }) => {
    if (narrow) await page.setViewportSize({ width: 360, height: 640 })
    await context.grantPermissions(["clipboard-read", "clipboard-write"])
    const calls = await open(page)
    for (const text of ["inventory", "pct_aaaa…bbbb", "Never", "Expires soon", "Expired", "old job"]) {
      await expect(page.getByText(text, { exact: true })).toBeVisible()
    }
    await expect(page.getByText(/20 Jun 2025/).first()).toBeVisible()
    await expect(page.getByText(/21 Jun 2025/)).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await start(page, "  nightly  ")
    const dialog = page.getByRole("dialog")
    await expect(dialog.getByRole("radio", { name: /^Read/ })).toBeChecked()
    await expect(dialog).toContainText(/account.*organization.*another project/)
    await expect(dialog.getByRole("radio", { name: /^Manage/ })).toHaveAccessibleName(/cluster logins.*not S3 keys/)
    await expect(dialog.getByRole("radio", { name: /^Full/ })).toHaveAccessibleName(/S3 keys/)
    await expect(dialog).toContainText(/after.*expires.*revoked/)
    if (narrow) {
      await dialog.getByRole("radio", { name: /^Manage/ }).check()
      await page.getByLabel("Expires after").click()
      await page.getByRole("option", { name: "90 days" }).click()
    }
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    const body = await create(page)
    expect(body).toEqual({ name: "nightly", level: narrow ? "manage" : "read", expiresAt: expect.any(String) })
    expect(Math.abs(Date.parse(body.expiresAt) - Date.now() - (narrow ? 90 : 30) * day)).toBeLessThan(30_000)
    await expect(page.getByLabel("Access token", { exact: true })).toHaveValue(secret)
    await button(page, "Copy access token").click()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(secret)
    await expect(dialog.getByRole("region", { name: "curl example" })).toContainText(`${api}/project/p1/resources/counts`)
    await expect(dialog.getByRole("region", { name: "MCP example" })).toContainText("http://localhost:8080/mcp")
    for (const snippet of await dialog.getByRole("region").allTextContents()) {
      expect(snippet).toContain("Bearer ")
      expect(snippet).not.toContain(secret)
    }
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    if (narrow) await page.keyboard.press("Escape")
    else await button(page, "Done").click()
    await closed(page)
    await expect(page.getByText("nightly", { exact: true })).toBeVisible()
    await button(page, "New access token").click()
    await expect(page.getByLabel("Name", { exact: true })).toHaveValue("")
    expect(await page.content()).not.toContain(secret)
    expect(calls.filter((c) => c.includes("api-keys"))).toEqual([])
  })
}

test("a missing permission is not an operator switch; retry with a shorter date", async ({ page }) => {
  await open(page)
  await start(page, "limited")
  await page.getByRole("radio", { name: /^Full/ }).check()
  expect((await create(page)).level).toBe("full")
  await expect(page.getByRole("dialog")).toContainText("project:cloud_resource:api_access")
  await page.getByRole("radio", { name: /^Read/ }).check()
  await create(page)
  await expect(page.getByRole("dialog")).toContainText("within 7 days")
  await page.getByLabel("Expires after").click()
  await page.getByRole("option", { name: "Choose a date" }).click()
  const date = new Date(Date.now() + 2 * day).toISOString().slice(0, 10)
  await page.getByLabel("Expiry date", { exact: false }).fill(date)
  expect((await create(page)).expiresAt).toBe(`${date}T23:59:59Z`)
  await expect(page.getByLabel("Access token", { exact: true })).toHaveValue(secret)
  await button(page, "Close").click()
  await closed(page)
})

test("operator disables creation only: existing tokens can still be revoked by id after confirmation", async ({ page }) => {
  const calls = await open(page)
  await start(page, "off")
  await create(page)
  await expect(page.getByText(/operator has disabled new project tokens/)).toBeVisible()
  await expect(button(page, "New access token")).toBeDisabled()
  const revoke = page.getByRole("button", { name: /Revoke.*inventory/ })
  await revoke.click()
  await expect(page.getByRole("dialog")).toContainText("pct_aaaa…bbbb")
  await button(page, "Cancel").click()
  expect(calls.filter((c) => c.startsWith("DELETE"))).toEqual([])
  await revoke.click()
  await button(page, "Revoke").click()
  await expect(revoke).toHaveCount(0)
  expect(calls.filter((c) => c.startsWith("DELETE"))).toEqual([`DELETE ${path}/first`])
  await expect(page.getByText("old job", { exact: true })).toBeVisible()
})

test("retry a failed list, then hide even cached rows if the next read is refused", async ({ page }) => {
  let status = 503
  await open(page, () => status)
  await expect(page.getByText(/Could not load access tokens/)).toBeVisible()
  status = 200
  await button(page, "Retry").click()
  await tab(page).click()
  await expect(page.getByText("old job", { exact: true })).toBeVisible()
  status = 403
  await page.getByRole("button", { name: /Revoke.*inventory/ }).click()
  await button(page, "Revoke").click()
  await expect(page.getByRole("heading", { name: "Project members" })).toBeVisible()
  await expect(tab(page)).toHaveCount(0)
  await expect(page.getByText("old job", { exact: true })).toHaveCount(0)
})

for (const status of [403, 404]) {
  test(`no tab when the signed-in session cannot list tokens (${status})`, async ({ page }) => {
    const response = page.waitForResponse((r) => r.url() === api + path && r.status() === status)
    await open(page, () => status)
    await response
    await expect(page.getByRole("heading", { name: "Project members" })).toBeVisible()
    await expect(tab(page)).toHaveCount(0)
    await expect(button(page, "New access token")).toHaveCount(0)
  })
}
