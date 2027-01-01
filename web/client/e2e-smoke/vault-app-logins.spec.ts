import { expect, test, type Page } from "@playwright/test"

// The application logins of the Managed Vault page on the production build. The session and the API are answered here. The
// page talks to an HTTPS API only, so the console is told of one.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "https://api.example.test/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const VAULT = { serviceId: "vault-a", location: "pve-a" }

const stored = (page: Page) => page.evaluate((key) => JSON.parse(sessionStorage.getItem(key)!).access_token as string, `oidc.user:${ISSUER}:proxcloud-ui`)

// session: replaces the session and the sign-in service of this tab.
async function open(page: Page, permissions: string[], missing = "", session?: () => Promise<void>) {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route("**/config.js", (route) => route.fulfill({ contentType: "text/javascript", body: `window.__PROXCLOUD__ = ${JSON.stringify({ apiUrl: API })}` }))
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), path = new URL(request.url()).pathname.slice("/api/v1".length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const gone = () => route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "Resource not found" } } })
    const project = { id: "p1", name: "p1", status: "ENABLED", organizationId: "org", services: [{ serviceId: "pve-a", region: "r" }] }
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (`${request.method()} ${path}` === missing) return gone()
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/organizations") return ok([{ id: "org", name: "Org", currentUserPermissions: permissions }])
    if (path === "/init/p1") return ok({ id: "p1", menu: { items: {} }, features: {} })
    if (path === "/project/p1/service") {
      return ok([{ id: "pve-a", name: "Site A", provider: "proxmox" }, { id: VAULT.serviceId, name: "Vault", provider: "vault", location: VAULT.location }])
    }
    if (path === "/project/p1/vault") {
      return ok({ ...VAULT, state: "ready", canRead: true, canWrite: true, canAdmin: true, secretCount: 1, secretLimit: 10, keyCount: 0, keyLimit: 10 })
    }
    if (path === "/project/p1/vault/approles/preview") return ok({ policy: 'path "secret/data/shop/db" { capabilities = ["read"] }' })
    if (path === "/project/p1/vault/approles") return ok({ logins: [], canCreateApp: true })
    if (path === "/project/p1/vault/secrets") return ok({ paths: ["shop/db"] })
    return path.startsWith("/project/p1/resource") ? ok([]) : gone()
  })
  await session?.()
  await page.goto("/p/p1/vault")
  await page.getByRole("button", { name: "Application logins", exact: true }).click()
  await page.getByRole("button", { name: "List application logins" }).click()
}

const signIn = (page: Page) => page.getByRole("combobox", { name: "The workload signs in with" })
const why = "A Kubernetes service account needs the right to manage"

test("the Kubernetes service account is off, with the reason, for a Vault administrator who cannot manage cloud resources", async ({ page }) => {
  await open(page, ["vault:admin", "project:cloud_resource:read"])
  await page.getByRole("button", { name: "New application login…" }).click()
  await expect(signIn(page)).toHaveAccessibleDescription(new RegExp(why))
  await expect(signIn(page).getByRole("option", { name: "Kubernetes service account" })).toBeDisabled()
  await expect(signIn(page)).toHaveValue("approle")
})

test("a manager chooses the Kubernetes service account", async ({ page }) => {
  await open(page, ["vault:admin", "project:cloud_resource:manage"])
  await page.getByRole("button", { name: "New application login…" }).click()
  await signIn(page).selectOption("kubernetes")
  await expect(page.getByRole("textbox", { name: "Service account" })).toBeVisible()
  await expect(page.getByText(why)).toHaveCount(0)
})

test("only the 404 of a new login keeps the panel open", async ({ page }) => {
  await open(page, ["*"], "POST /project/p1/vault/approles")
  await page.getByRole("button", { name: "New application login…" }).click()
  await page.getByRole("textbox", { name: "Login name" }).fill("checkout")
  await page.getByRole("combobox", { name: "Exact secret path" }).selectOption("shop/db")
  await page.getByRole("button", { name: "Review grant" }).click()
  await expect(page.getByLabel("Generated Vault policy")).toContainText('secret/data/shop/db')
  await page.getByRole("button", { name: "Confirm and issue credential" }).click()
  await expect(page.getByText("Not found. Check the names")).toBeVisible()
  await expect(page.getByRole("button", { name: "List application logins" })).toBeVisible()

  await page.unrouteAll()
  await open(page, ["*"], "GET /project/p1/vault/approles")
  await expect(page.getByText("The operation could not be confirmed.")).toBeVisible()
  await expect(page.getByRole("button", { name: "Check Vault status" })).toBeVisible()
  await expect(page.getByRole("button", { name: "List application logins" })).toHaveCount(0)
})

test("a Vault without room says so and keeps what is typed", async ({ page }) => {
  await open(page, ["*"])
  const message = "This Vault takes no new data at the moment. What it holds can still be read. Try again later or ask your platform operator"
  await page.route(`${API}/project/p1/vault/secrets?**`, (route) => route.request().method() === "PUT"
    ? route.fulfill({ status: 503, headers: CORS, json: { errors: { code: 503, message } } }) : route.fallback())
  await page.getByRole("button", { name: "Secrets", exact: true }).click()
  await page.getByRole("textbox", { name: "New path" }).fill("shop/new")
  const fields = page.getByRole("textbox", { name: "All fields" })
  await fields.fill('{"user":"demo"}')
  await page.getByRole("button", { name: "Create secret" }).click()
  await expect(page.getByText(`${message}.`)).toBeVisible()
  await expect(fields).toHaveValue('{"user":"demo"}')

  // The same for a project that is enabled just when the room has run out.
  await page.route(`${API}/project/p1/vault?**`, (route) => route.request().method() === "GET" ? route.fulfill({ headers: CORS, json: { data: {
    ...VAULT, state: "disabled", canEnable: true, canRead: false, canWrite: false, canAdmin: false, secretCount: 0, secretLimit: 10, keyCount: 0, keyLimit: 10 } } }) : route.fallback())
  await page.route(`${API}/project/p1/vault/enable?**`, (route) => route.request().method() === "POST"
    ? route.fulfill({ status: 503, headers: CORS, json: { errors: { code: 503, message } } }) : route.fallback())
  await page.getByRole("button", { name: "Close Vault" }).click()
  await page.getByRole("button", { name: "Check Vault status" }).click()
  await page.getByRole("button", { name: /^Enable for project/ }).click()
  await page.getByRole("button", { name: "Confirm enable" }).click()
  await expect(page.getByText(`${message}.`)).toBeVisible()
})

// The sign-in service renews the access token two seconds from now. sid: the session that it answers for.
async function renews(page: Page, sid: string) {
  const now = Math.floor(Date.now() / 1000), part = (value: object) => Buffer.from(JSON.stringify(value)).toString("base64url")
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", refresh_token: "rt", token_type: "Bearer", scope: "openid", expires_at: now + 65, profile: { sub: "u-1", sid: "s-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/.well-known/openid-configuration`, (route) => route.fulfill({ headers: CORS, json: { issuer: ISSUER, token_endpoint: `${ISSUER}/token` } }))
  await page.route(`${ISSUER}/token`, (route) => route.request().method() === "OPTIONS" ? route.fulfill({ status: 204, headers: CORS }) : route.fulfill({ headers: CORS, json: {
    access_token: "at-2", refresh_token: "rt-2", token_type: "Bearer", expires_in: 3600, scope: "openid",
    id_token: [part({ alg: "RS256" }), part({ iss: ISSUER, aud: "proxcloud-ui", sub: "u-1", sid, email: "pat@example.com", iat: now, exp: now + 3600 }), "x"].join("."),
  } }))
}

test("a renewed access token keeps what is typed and is used for the next call", async ({ page }) => {
  await open(page, ["*"], "", () => renews(page, "s-1"))
  await page.getByRole("button", { name: "New application login…" }).click()
  await page.getByRole("textbox", { name: "Login name" }).fill("checkout")
  await page.getByRole("combobox", { name: "Exact secret path" }).selectOption("shop/db")
  await expect.poll(() => stored(page)).toBe("at-2")
  await expect(page.getByRole("textbox", { name: "Login name" })).toHaveValue("checkout")
  const preview = page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname.endsWith("/approles/preview"))
  await page.getByRole("button", { name: "Review grant" }).click()
  expect((await preview).headers().authorization).toBe("Bearer at-2")
})

test("another session clears what is typed", async ({ page }) => {
  await open(page, ["*"], "", () => renews(page, "s-2"))
  await page.getByRole("button", { name: "New application login…" }).click()
  await page.getByRole("textbox", { name: "Login name" }).fill("checkout")
  await expect.poll(() => stored(page)).toBe("at-2")
  await expect(page.getByRole("textbox", { name: "Login name" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Secrets", exact: true })).toHaveAttribute("aria-pressed", "true")
})
