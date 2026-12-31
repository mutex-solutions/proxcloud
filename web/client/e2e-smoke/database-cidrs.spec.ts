import { expect, test, type Page } from "@playwright/test"

// The maintenance addresses in a database's Allowed CIDRs dialog are those that a save would add: the setting of the
// database's own location, also while the database is open and its row names none. Answered here, like the backups smoke spec.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const access = (cidr: string) => ({ cidrs: [cidr], reason: "Configured for updates and checks." })
const A = { id: "a", region: "r1", platform_access: access("198.51.100.0/24") }
const B = { id: "b", region: "r2", platform_access: access("203.0.113.0/24") }

type Site = { id: string; region: string; platform_access?: object }

// Opens the dialog for a database that has these row fields, in a project with these locations.
async function open(page: Page, sites: Site[], row: object, db: object = {}) {
  const writes: unknown[] = []
  const database = {
    id: "db", type: "DATABASE_CLUSTER", projectId: "p1", externalId: "pc-d-1", ...row,
    data: { database: { id: "pc-d-1", name: "open", engine: "postgresql", version: "17", replicas: 1, status: "READY", ...db } },
  }
  const project = { id: "p1", name: "p1", status: "ENABLED", services: sites.map((s) => ({ serviceId: s.id, region: s.region })) }
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), path = request.url().slice(API.length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/project/p1/service") return ok(sites.map((s) => ({ ...s, region: undefined, type: "CLOUD", provider: "dbaas", status: "PUBLIC" })))
    if (path === "/project/p1/resource-types") return ok(sites.map((s) => ({ serviceId: s.id, region: s.region, provider: "dbaas", resourceTypes: ["DATABASE_CLUSTER"] })))
    if (path === "/project/p1/resource?type=DATABASE_CLUSTER") return ok([database])
    if (path.startsWith("/project/p1/resource?")) return ok([])
    if (path === "/project/p1/cloud/db/action") {
      const { "x-service-id": service, "x-region-id": region } = request.headers()
      writes.push({ service, region, ...request.postDataJSON() })
      return ok({ result: "UPDATING" })
    }
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto("/p/p1/databases/db")
  await page.getByRole("tab", { name: "Connection" }).click()
  await page.getByRole("button", { name: "Allowed CIDRs" }).click()
  const dialog = page.getByRole("dialog", { name: "Allowed CIDRs" })
  await expect(dialog).toBeVisible()
  return { dialog, notice: dialog.getByText("ProxCloud maintenance access"), writes }
}

test("the maintenance address is shown before the first customer CIDR and only the customer CIDR is sent", async ({ page }) => {
  const { dialog, notice, writes } = await open(page, [A], { serviceId: "a", region: "r1" })
  await expect(notice).toContainText("198.51.100.0/24")
  await dialog.getByLabel("Allowed CIDRs").fill("10.1.0.0/24")
  await expect(notice).toBeVisible()
  expect(writes).toEqual([])
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect.poll(() => writes).toEqual([{ service: "a", region: "r1", action: "SET_ALLOWED_CIDRS", data: { allowedCidrs: ["10.1.0.0/24"] } }])
})

for (const [name, sites, row, db, shown, saved] of [
  ["a row names the second provider", [A, B], { serviceId: "b", region: "r2" }, {}, "203.0.113.0/24", { service: "b", region: "r2" }],
  ["an old row without a service has the region of the second provider", [A, B], { region: "r2" }, {}, "203.0.113.0/24", { service: "b", region: "r2" }],
  ["an old row fits both providers", [A, { ...B, region: "r1" }], { region: "r1" }, {}, undefined],
  ["an old row fits both providers and reports its own addresses", [A, { ...B, region: "r1" }], { region: "r1" }, { platform_access: access("192.0.2.0/24") }, "192.0.2.0/24"],
  ["the location has no maintenance addresses any more", [{ id: "a", region: "r1" }], { serviceId: "a", region: "r1" }, { platform_access: access("192.0.2.0/24") }, undefined, { service: "a", region: "r1" }],
] as [string, Site[], object, object, string | undefined, object?][]) {
  test(`maintenance addresses: ${name}`, async ({ page }) => {
    const { dialog, notice, writes } = await open(page, sites, row, db)
    if (shown) await expect(notice).toContainText(`access: ${shown}.`)
    else await expect(notice).toHaveCount(0)
    await dialog.getByLabel("Allowed CIDRs").fill("10.1.0.0/24")
    const apply = dialog.getByRole("button", { name: "Apply" })
    if (!saved) {
      await expect(dialog.getByRole("alert")).toContainText("could not be determined")
      await expect(apply).toBeDisabled()
      return
    }
    await apply.click()
    await expect.poll(() => writes).toEqual([{ ...saved, action: "SET_ALLOWED_CIDRS", data: { allowedCidrs: ["10.1.0.0/24"] } }])
  })
}
