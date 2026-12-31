import { expect, test, type Page } from "@playwright/test"

// The GitHub runners page on the production build. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }
const pool = {
  id: "r1", name: "build", organization: "acme", group: "private", serviceId: "svc", flavorId: "small", minIdle: 0, max: 3, longestMinutes: 60, runsOn: "runs-on: build",
  assignedWaiting: 0, size: { vcpus: 2, ramMb: 4096, diskGb: 40 }, vms: { starting: 0, idle: 0, busy: 0, removing: 0 },
}

async function open(page: Page, organization: string) {
  const sent: string[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [at] }
  const answers: Record<string, unknown> = {
    "GET /user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "GET /project": [project],
    "GET /project/p1": project,
    "GET /project/p1/service": [{ id: "svc", type: "CLOUD", status: "PUBLIC", provider: "proxmox" }],
    "GET /project/p1/resource-types": [{ ...at, provider: "proxmox", resourceTypes: ["SERVER"] }],
    "GET /init/p1": { id: "p1", menu: { items: { compute: { enabled: true, newMenuItem: false } } }, features: { svc: ["runnerPreview"] } },
    "GET /project/p1/github": { purpose: "runners", organization, networkModes: {} },
    "GET /project/p1/runner-pools": [{ ...pool, state: "ACTIVE" }, { ...pool, id: "r2", name: "old", state: "PAUSED" }],
    "GET /project/p1/resource": [],
    "POST /project/p1/cloud/action": { result: [] },
  }
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), call = `${request.method()} ${request.url().slice(API.length).split("?")[0]}`
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (/^(POST|DELETE) .*runner-pools\//.test(call)) {
      sent.push(call)
      return route.fulfill({ status: 202, headers: CORS })
    }
    return answers[call] ? route.fulfill({ headers: CORS, json: { data: answers[call] } }) : route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto("/p/p1/runners")
  const card = (name: string) => page.getByRole("region", { name: `Runner pool ${name}` })
  return { sent, card, form: page.getByRole("heading", { name: "Check capacity" }) }
}

test("pools stay in reach when the organization is no longer connected", async ({ page }) => {
  page.on("dialog", (dialog) => void dialog.accept())
  const { sent, card, form } = await open(page, "")
  await card("build").getByRole("button", { name: "Drain pool" }).click()
  await card("old").getByRole("button", { name: "Delete pool" }).click()
  await expect.poll(() => sent).toEqual(["POST /project/p1/runner-pools/r1/drain", "DELETE /project/p1/runner-pools/r2"])
  await expect(card("old").getByRole("button", { name: /Request resume|Resize pool/ })).toHaveCount(0)
  await expect(form).toHaveCount(0)
})

test("a connected organization offers new pools and resume", async ({ page }) => {
  const { card, form } = await open(page, "acme")
  await expect(form).toBeVisible()
  await expect(card("old").getByRole("button", { name: "Request resume" })).toBeVisible()
})
