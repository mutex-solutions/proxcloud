import { expect, test, type Page } from "@playwright/test"

// The overview and the Connect panel of the Managed Vault page on the production build, with two locations that differ.
// The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "https://api.example.test/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const PID = "1".repeat(24)
const TOKEN = "synthetic-cli-token"
const place = (n: string) => ({
  a: { serviceId: "vault-a", location: "pve-a", secretCount: 1, voters: 1, price: { secretHour: "0.000547945", keyHour: "0.001369863", currency: "USD" }, backupAt: "2026-01-02T03:04:05Z", backupStale: true },
  b: { serviceId: "vault-b", location: "pve-b", secretCount: 7, voters: 3, price: { secretHour: "0.01", keyHour: "0.02", currency: "USD" }, backupAt: "2026-02-03T04:05:06Z" },
}[n]!)
const connection = (n: string) => ({ address: `https://vault-${n}.example.test`, namespace: `p-${PID}-${n.repeat(24)}`, region: `az-${n}`, kvMount: "secret", transitMount: "transit",
  ...(n === "a" && { consoleUrl: `https://vault-a.example.test/ui/vault/auth?namespace=p-${PID}-${n.repeat(24)}&with=oidc%2F` }) })

async function open(page: Page, eligible: boolean) {
  const asked: string[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route("**/config.js", (route) => route.fulfill({ contentType: "text/javascript", body: `window.__PROXCLOUD__ = ${JSON.stringify({ apiUrl: API })}` }))
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname.slice("/api/v1".length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const project = { id: PID, name: "p1", status: "ENABLED", organizationId: "org", services: [{ serviceId: "pve-a", region: "r" }] }
    const n = url.searchParams.get("serviceId")?.slice(-1) ?? ""
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === `/project/${PID}`) return ok(project)
    if (path === "/organizations") return ok([{ id: "org", name: "Org", currentUserPermissions: ["*"] }])
    if (path === `/init/${PID}`) return ok({ id: PID, menu: { items: {} }, features: {} })
    if (path === `/project/${PID}/service`) {
      return ok(["a", "b"].flatMap((x) => [{ id: `pve-${x}`, name: `Site ${x}`, provider: "proxmox" }, { id: `vault-${x}`, name: "Vault", provider: "vault", location: `pve-${x}` }]))
    }
    if (path === `/project/${PID}/vault`) {
      return ok({ state: "ready", canRead: eligible, canWrite: eligible, canAdmin: false, secretLimit: 100, keyCount: 0, keyLimit: 10, ...place(n), ...(eligible && { connection: connection(n) }) })
    }
    if (path === `/project/${PID}/vault/token`) {
      asked.push(`${n} ${request.postData()}`)
      return ok({ token: TOKEN, namespace: connection(n).namespace, expiresAt: "2030-01-02T03:04:05Z", write: false, sessionId: "4".repeat(24) })
    }
    return path.startsWith(`/project/${PID}/resource`) ? ok([]) : route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "Resource not found" } } })
  })
  await page.goto(`/p/${PID}/vault`)
  await page.getByRole("combobox", { name: "Vault location" }).selectOption("vault-a")
  await expect(page.getByText("Vault ready")).toBeVisible()
  return asked
}
const facts = (page: Page) => page.getByRole("region", { name: "Vault overview" })

test("each location shows its own numbers, and an overview-only user sees no connection details", async ({ page }) => {
  await open(page, false)
  await expect(facts(page)).toContainText("$0.40 per secret path and $1.00 per Transit key")
  await expect(facts(page)).toContainText("One server.")
  await expect(facts(page)).toContainText("The next backup is late.")
  await expect(page.getByRole("button", { name: "Connect", exact: true })).toHaveCount(0)
  await page.getByRole("combobox", { name: "Vault location" }).selectOption("vault-b")
  await expect(facts(page)).toContainText("$7.30 per secret path and $14.60 per Transit key")
  await expect(page.getByText("7 / 100 secret paths")).toBeVisible()
  await expect(facts(page)).not.toContainText("One server.")
  await expect(facts(page)).not.toContainText("late")
  await expect(page.getByText("vault-b.example.test")).toHaveCount(0)
})

test("a CLI token is asked for on request and gone after a switch of the section, the location or the tab", async ({ page }) => {
  const asked = await open(page, true)
  const connect = async () => {
    await page.getByRole("button", { name: "Connect", exact: true }).click()
    await page.getByRole("button", { name: "Get a CLI token" }).click()
    await expect(page.getByText(TOKEN)).toBeVisible()
  }
  const kept = () => page.evaluate((token) => [localStorage, sessionStorage].some((s) => JSON.stringify(s).includes(token)) || location.href.includes(token), TOKEN)
  await page.getByRole("button", { name: "Connect", exact: true }).click()
  await expect(page.getByRole("region", { name: "Connect" })).toContainText(`export BAO_NAMESPACE=${connection("a").namespace}`)
  // Only where the location serves it, and without anything secret in the address.
  const console_ = page.getByRole("link", { name: "Open in OpenBao" })
  await expect(console_).toHaveAttribute("href", connection("a").consoleUrl!)
  await expect(console_).toHaveAttribute("rel", "noreferrer noopener")
  expect(asked).toEqual([])

  await connect()
  expect(await kept()).toBe(false)
  await page.getByRole("button", { name: "Hide token now" }).click()
  await expect(page.getByText(TOKEN)).toHaveCount(0)

  await connect()
  await page.getByRole("button", { name: "Secrets", exact: true }).click()
  await expect(page.getByText(TOKEN)).toHaveCount(0)
  await page.getByRole("button", { name: "Connect", exact: true }).click()
  await expect(page.getByText(TOKEN)).toHaveCount(0)

  await connect()
  await page.getByRole("combobox", { name: "Vault location" }).selectOption("vault-b")
  await expect(page.getByText(TOKEN)).toHaveCount(0)
  await connect()
  await expect(page.getByRole("region", { name: "Connect" })).toContainText("https://vault-b.example.test")

  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", { value: true, configurable: true })
    document.dispatchEvent(new Event("visibilitychange"))
  })
  await expect(page.getByText(TOKEN)).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Check Vault status" })).toBeVisible()
  expect(asked).toEqual(["a {}", "a {}", "a {}", "b {}"])
})
