import { expect, test, type Page } from "@playwright/test"

// The application logins of the Managed Vault page on the production build. The session and the API are answered here. The
// page talks to an HTTPS API only, so the console is told of one.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "https://api.example.test/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const VAULT = { serviceId: "vault-a", location: "pve-a" }

async function open(page: Page, permissions: string[], missing = "") {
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
