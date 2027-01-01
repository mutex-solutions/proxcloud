import { expect, test, type Page } from "@playwright/test"

const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const path = "/project/p1/access-tokens"
const headers = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const day = 86_400_000
const secret = `pct_${"ab".repeat(20)}`
const tab = (page: Page) => page.getByRole("tab", { name: "Access tokens" })
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })

async function open(page: Page, listStatus = () => 200, overrides: Record<string, unknown> = {}) {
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
    ...overrides,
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

test("an API address with a slash at its end: the requests and the Prometheus job have the right path", async ({ page }) => {
  await page.route("**/config.js", (route) => route.fulfill({
    contentType: "text/javascript", body: `window.__PROXCLOUD__ = ${JSON.stringify({ apiUrl: `${api}/` })}`,
  }))
  const calls = await open(page, undefined, {
    "/init/p1": { menu: { items: {} }, projectMetrics: true }, "/platform-configuration/default": { id: "default", projectMetrics: true },
  })
  await start(page, "prometheus")
  await page.getByRole("radio", { name: /^Metrics/ }).check()
  expect((await create(page)).level).toBe("metrics")
  await expect(page.getByRole("region", { name: "Prometheus job" })).toContainText("metrics_path: /api/v1/project/p1/metrics")
  await expect(page.getByRole("dialog")).toContainText("add only the job under that key")
  expect(calls).toContain("GET /init/p1")
  expect(calls.filter((c) => c.includes("//"))).toEqual([])
  // The guide opens in a tab of its own, which has no session: it asks the public configuration whether the site has metrics.
  await page.context().route(`${api}/platform-configuration/default`, (route) => {
    expect(route.request().headers().authorization).toBeUndefined()
    return route.fulfill({ headers, json: { redirectUrl: "/onboarding", data: { projectMetrics: true } } })
  })
  const [guide] = await Promise.all([page.waitForEvent("popup"), page.getByRole("link", { name: "Project metrics guide" }).click()])
  await expect(guide.getByRole("heading", { level: 1, name: "Project metrics for Prometheus" })).toBeVisible()
  expect(await guide.evaluate(() => sessionStorage.length)).toBe(0)
  await guide.close()
  await button(page, "Done").click()
  await closed(page)
})

for (const [site, status, body] of [
  ["with project metrics off", 200, { data: { id: "default" } }],
  ["without a stored configuration", 200, { redirectUrl: "/onboarding" }],
  ["whose API does not answer", 503, {}],
] as const) {
  test(`the guides of a site ${site} do not mention project metrics`, async ({ page }) => {
    await page.route(`${api}/**`, (route) => route.fulfill({ status, headers, json: body }))
    const main = page.getByRole("main")
    await page.goto("/docs/guides/project-metrics")
    await expect(main.getByText("Page not found")).toBeVisible()
    await expect(page.getByText("Project metrics for Prometheus")).toHaveCount(0)
    await page.goto("/docs/guides/project-access-tokens")
    await expect(main.getByText("can list and inspect cloud resources")).toBeVisible()
    await expect(main.getByText("Both send the token as a bearer")).toBeVisible()
    await page.waitForLoadState("networkidle")
    await expect(page.getByText(/metrics|Prometheus/i)).toHaveCount(0)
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

const servicePath = "/project/p1/service-accounts"
const account = { id: "sa_one", name: "deployer", madeBy: "u1", level: "read", disabled: false }
const member = { sub: "former+member", email: "former@example.com", role: "MEMBER" }
const serviceTab = (page: Page) => page.getByRole("tab", { name: "Service accounts" })

function access(permissions: string[], role = "MEMBER") {
  return {
    "/project": [
      { id: "p1", name: "Shop", organizationId: "org", memberships: [{ sub: "u1", role }] },
      { id: "p2", name: "Store", organizationId: "org" },
      { id: "p3", name: "Elsewhere", organizationId: "other" },
    ],
    "/organizations": [{ id: "other", currentUserPermissions: ["*"] }, { id: "org", currentUserPermissions: permissions }],
    "/organizations/org/members": [member], "/project/p1/members": [member],
    [servicePath]: [account, { ...account, id: "sa_two", name: "unrelated", madeBy: member.sub }],
    [`${servicePath}?tokenMadeBy=former%2Bmember`]: [account],
    "/project/p2/service-accounts?tokenMadeBy=former%2Bmember": [{ ...account, id: "sa_three", name: "warehouse" }],
    [`${servicePath}/sa_one/access-tokens`]: [{ id: "token", name: "deploy", hint: "hint", madeBy: member.sub, level: "read", expiresAt: "2030-12-01T00:00:00Z" }],
  }
}

async function startRemoval(page: Page, project: boolean) {
  const actions = button(page, `Actions for ${member.email}`)
  await expect(actions).toHaveCount(2)
  await actions.nth(project ? 1 : 0).click()
  await page.getByRole("menuitem", { name: "Remove" }).click()
  return page.getByRole("dialog")
}

test("project:* and another organization's wildcard do not open service accounts or probe their routes", async ({ page }) => {
  const calls = await open(page, undefined, access(["project:*"]))
  await page.getByRole("tab", { name: "Members" }).click()
  for (const project of [true, false]) {
    const dialog = await startRemoval(page, project)
    await expect(dialog).not.toContainText(/service account/i)
    await button(page, "Cancel").click()
  }
  await expect(serviceTab(page)).toHaveCount(0)
  expect(calls.filter((c) => c.includes("service-accounts"))).toEqual([])
})

for (const permission of ["iam:manage", "iam:*", "*", "project owner"]) {
  test(`${permission}: removal links only accounts with live tokens this member saw`, async ({ page }) => {
    const owner = permission === "project owner"
    const calls = await open(page, undefined, owner ? access([], "OWNER") : access([permission]))
    await expect(serviceTab(page)).toBeVisible()
    await page.getByRole("tab", { name: "Members" }).click()
    const project = await startRemoval(page, true)
    await expect(project.getByRole("link", { name: /deployer/ })).toBeVisible()
    await expect(project).not.toContainText(/warehouse|unrelated/)
    expect(calls.filter((c) => c.includes("tokenMadeBy"))).toEqual([`GET ${servicePath}?tokenMadeBy=former%2Bmember`])
    await button(page, "Cancel").click()
    const org = await startRemoval(page, false)
    if (!owner) await expect(org.getByRole("link", { name: /warehouse/ })).toHaveAttribute("href", /\/p\/p2\/org\/members.*sa_three/)
    await expect(org).not.toContainText("unrelated")
    await expect(button(page, "Remove member")).toBeEnabled()
    await org.getByRole("link", { name: /deployer/ }).click()
    await expect(page.getByRole("button", { name: /Revoke deploy/ })).toBeVisible()
    await expect(page.getByText(member.email, { exact: true })).toBeVisible()
    expect(calls.some((c) => c.includes("/project/p3/service-accounts"))).toBe(false)
    if (owner) expect(calls.some((c) => c.includes("/project/p2/service-accounts"))).toBe(false)
    expect(calls.some((c) => c.startsWith("DELETE"))).toBe(false)
  })
}

test("giving up the project owner role hides service accounts without another probe", async ({ page }) => {
  const data = access([], "OWNER")
  const self = { sub: "u1", email: "me@example.com", role: "OWNER" }
  data["/project/p1/members"] = [self, { sub: "boss", email: "boss@example.com", role: "OWNER" }, member]
  data["/project"][0].memberships = data["/project/p1/members"]
  const calls = await open(page, undefined, data)
  await expect(serviceTab(page)).toBeVisible()
  await page.getByRole("tab", { name: "Members" }).click()
  await page.getByLabel(`Project role for ${self.email}`).click()
  self.role = "MEMBER"
  await page.getByRole("option", { name: "Member" }).click()
  await expect(page.getByText("Project role updated", { exact: true })).toBeVisible()
  await expect(serviceTab(page)).toHaveCount(0, { timeout: 5000 })
  const dialog = await startRemoval(page, true)
  await expect(dialog).not.toContainText(/service account/i)
  expect(calls.filter((c) => c.includes("service-accounts"))).toEqual([`GET ${servicePath}`])
})

// The organization role ADMIN as GET /organizations/{id}/roles expands it.
const adminHolds = ["read", "update", "manage_members", "manage_roles", "audit"].map((k) => `organization:${k}`).concat(
  ["create", "update", "delete", "manage_members", "cloud_resource:read", "cloud_resource:manage", "cloud_resource:api_access"].map((k) => `project:${k}`),
  ["read", "create", "update", "delete", "read_invoices", "download_invoices", "manage_payment_methods", "add_funds", "read_transactions"].map((k) => `billing_profile:${k}`),
  "iam:manage")
for (const { name, permissions, role, may } of [
  { name: "project:manage_members alone", permissions: ["organization:read", "project:manage_members"], role: "MEMBER", may: false },
  { name: "project:*", permissions: ["project:*"], role: "MEMBER", may: false },
  { name: "all but one permission", permissions: adminHolds.filter((p) => p !== "billing_profile:add_funds"), role: "MEMBER", may: false },
  { name: "each permission by its name", permissions: adminHolds, role: "MEMBER", may: true },
  { name: "families of permissions", permissions: ["organization:*", "project:*", "billing_profile:*", "iam:*"], role: "MEMBER", may: true },
  { name: "the project role OWNER", permissions: [], role: "OWNER", may: true },
]) {
  test(`${name}: the project role Owner is ${may ? "" : "not "}offered`, async ({ page }) => {
    const data: Record<string, unknown> = access(permissions, role)
    const boss = { sub: "boss", email: "boss@example.com", role: "OWNER" }
    const left = { sub: "left", email: "left@example.com", role: "OWNER" }
    data["/project/p1/members"] = [boss, left, member]
    data["/organizations/org/members"] = [boss, member, { sub: "new", email: "new@example.com", role: "MEMBER" }]
    data["/organizations/org/roles"] = [{ id: "ADMIN", name: "ADMIN", builtIn: true, permissions: adminHolds, expandedPermissions: adminHolds }]
    await open(page, undefined, data)
    await page.getByRole("tab", { name: "Members" }).click()
    const owner = page.getByRole("option", { name: "Owner" })
    await expect(page.getByLabel(`Project role for ${boss.email}`)).toBeEnabled({ enabled: may })
    await page.getByLabel(`Project role for ${member.email}`).click()
    await expect(page.getByRole("option", { name: "Member" })).toBeVisible()
    await expect(owner).toHaveCount(may ? 1 : 0)
    await page.keyboard.press("Escape")
    // An owner in the organization is made a member first; one who left it is removed by whoever may give the role.
    for (const { email, enabled } of [{ email: boss.email, enabled: false }, { email: left.email, enabled: may }]) {
      await button(page, `Actions for ${email}`).last().click()
      const remove = page.getByRole("menuitem", { name: "Remove" })
      await expect(remove).toHaveText(may && email === boss.email ? "Remove (set the role to Member first)" : "Remove")
      await expect(remove).toBeEnabled({ enabled })
      await page.keyboard.press("Escape")
    }
    await button(page, "Add to project").click()
    await page.getByRole("dialog").getByLabel("Role").click()
    await expect(owner).toHaveCount(may ? 1 : 0)
  })
}

for (const [role, permissions, shown] of [
  ["MEMBER", ["organization:read", "project:create"], 0],
  ["ADMIN", ["organization:read", "organization:audit"], 1],
  ["OWNER", ["organization:*"], 1],
] as const) {
  test(`the menu offers the audit log to whom the API lets read it: ${role}`, async ({ page }) => {
    await open(page, undefined, { "/organizations": [{ id: "o1", name: "Example Ltd", currentUserPermissions: permissions }] })
    await page.getByRole("tab", { name: "Members" }).click()
    await expect(page.getByText("People in the Example Ltd organization.")).toBeVisible()
    await expect(page.getByRole("link", { name: "Audit log" })).toHaveCount(shown)
  })
}
