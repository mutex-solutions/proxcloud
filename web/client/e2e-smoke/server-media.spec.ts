import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// The installation media of a server on the production build. The session and the API are answered here. The project's
// first location is "a"; the servers are of "b", so a page that asks its default provider is caught.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const services = ["a", "b"].map((serviceId) => ({ serviceId, region: `r-${serviceId}` }))

const yes = { available: true }, no = (reason: string) => ({ available: false, reason })
const eject = no("Eject the installation media first")
const attached = { mediaAttached: true, capabilities: { ejectMedia: yes, resetPassword: yes, rebuild: eject, protect: eject, migrate: eject, createImage: eject } }

type Sent = { service: string; body: { action: string; data?: object } }

async function open(page: Page, server: object, { offered = true, refusal = "", canManage = true } = {}) {
  const sent: Sent[] = [], libraries: string[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), path = request.url().slice(API.length), service = request.headers()["x-service-id"] ?? ""
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const refuse = (status: number, message: string) => route.fulfill({ status, headers: CORS, json: { errors: { code: status, message } } })
    const project = { id: "p1", name: "p1", status: "ENABLED", services }
    const row = { id: "s1", serviceId: "b", region: "r-b", type: "SERVER", projectId: "p1", externalId: "101", data: { server: { name: "web", ...server } } }
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/init/p1") return ok({ ...MAY_ALL, id: "p1", menu: { items: { compute: { enabled: true } } }, features: { a: ["serverRebuild"], b: ["serverRebuild"] } })
    if (path === "/project/p1/resource-types") return ok(services.map((s) => ({ ...s, provider: "proxmox", resourceTypes: ["SERVER"] })))
    if (path === "/project/p1/media/capabilities") {
      return ok({ serviceId: service, installEnabled: offered, canManage, installHardware: offered ? [{ profile: "bios", compatible: false }] : [] })
    }
    if (path === "/project/p1/media") {
      libraries.push(service)
      return ok([
        { id: `rescue-${service}`, name: `rescue-of-${service}`, state: "ready", catalog: false, sizeBytes: 1 },
        { id: `drivers-${service}`, name: `drivers-of-${service}`, state: "ready", catalog: true, sizeBytes: 1 },
        { id: "half", name: "half-copied", state: "checking", catalog: false, sizeBytes: 1 },
      ])
    }
    if (path === "/project/p1/cloud/s1/action") {
      const body = request.postDataJSON()
      if (!/MEDIA|AGENT/.test(body.action)) return ok({ result: [] })
      sent.push({ service, body })
      return refusal ? refuse(409, refusal) : ok({ result: row })
    }
    if (path === "/project/p1/cloud/s1") return ok(row)
    return path.startsWith("/project/p1/resource?") ? ok([]) : refuse(404, "Resource not found")
  })
  await page.goto("/p/p1/servers/s1")
  return { sent, libraries, panel: page.getByRole("region", { name: "Installation media" }) }
}

async function pick(page: Page, label: string, option: string) {
  await page.getByRole("combobox", { name: label, exact: true }).click()
  await page.getByRole("option", { name: option }).click()
}

test("a stopped template server attaches a ready ISO of its own provider, as boot or drivers disc", async ({ page }) => {
  const { sent, libraries, panel } = await open(page, { status: "SHUTOFF" })
  const attach = panel.getByRole("button", { name: "Attach ISO" })
  await expect(attach).toBeDisabled()
  await expect(panel.getByRole("button", { name: "Boot from ISO" })).toHaveCount(0)
  await expect(panel.getByRole("button", { name: "Eject ISO" })).toHaveCount(0)
  await expect(panel.getByRole("switch")).toHaveCount(0) // the agent setting is of ISO-installed servers only
  await page.getByRole("combobox", { name: "ISO", exact: true }).click()
  await expect(page.getByRole("option")).toHaveText(["rescue-of-b", "drivers-of-b (catalog)"])
  await page.getByRole("option", { name: "rescue-of-b" }).click()
  await expect(attach).toBeEnabled() // the page is hidden from assistive technology until the list has closed
  expect((await new AxeBuilder({ page }).include('[aria-label="Installation media"]').analyze()).violations).toEqual([])
  await attach.click()
  await expect(page.getByText("ISO attached", { exact: true })).toBeVisible()
  await pick(page, "ISO", "drivers-of-b")
  await pick(page, "Use as", "Drivers disc")
  await attach.click()
  await expect.poll(() => sent).toEqual([
    { service: "b", body: { action: "ATTACH_MEDIA", data: { mediaId: "rescue-b", slot: "sata4" } } },
    { service: "b", body: { action: "ATTACH_MEDIA", data: { mediaId: "drivers-b", slot: "sata5" } } },
  ])
  expect(new Set(libraries)).toEqual(new Set(["b"]))
})

test("a stopped template server boots from its rescue disc and ejects it", async ({ page }) => {
  const { sent, panel } = await open(page, { status: "SHUTOFF", ...attached })
  await expect(panel).toContainText("Rebuild: Eject the installation media first")
  await panel.getByRole("button", { name: "Boot from ISO" }).click()
  await expect(page.getByText("The next start boots from the ISO")).toBeVisible()
  await panel.getByRole("button", { name: "Eject ISO" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Eject ISO" }).click()
  await expect.poll(() => sent.map((s) => s.body)).toEqual([{ action: "BOOT_FROM_MEDIA", data: {} }, { action: "EJECT_MEDIA", data: {} }])
})

test("an attach that was not confirmed can be ejected although no ISO shows as attached", async ({ page }) => {
  const { sent, panel } = await open(page, { status: "SHUTOFF", capabilities: { ejectMedia: yes } }, { offered: false })
  await expect(panel).toContainText("An ISO stays reserved for this server")
  await panel.getByRole("button", { name: "Eject ISO" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Eject ISO" }).click()
  await expect.poll(() => sent.map((s) => s.body)).toEqual([{ action: "EJECT_MEDIA", data: {} }])
})

test("a closed offer leaves only the eject of a rescue disc, and shows nothing on other servers", async ({ page }) => {
  const { panel } = await open(page, { status: "SHUTOFF", ...attached }, { offered: false })
  await expect(panel.getByRole("button", { name: "Eject ISO" })).toBeEnabled()
  await expect(panel.getByRole("button", { name: /Attach|Boot/ })).toHaveCount(0)
  await page.unrouteAll()
  const other = await open(page, { status: "SHUTOFF" }, { offered: false })
  await expect(page.getByRole("tab", { name: "Overview" })).toBeVisible()
  await expect(other.panel).toHaveCount(0)
})

test("the agent switch of an ISO-installed server sends its new state once and shows a refusal", async ({ page }) => {
  const refusal = "The server has an active or unverified task"
  const installed = (agent: object) => ({ status: "SHUTOFF", mediaAttached: false, source: { type: "media", attached: false }, addressMode: "reserved", capabilities: { resetPassword: agent } })
  const { sent, panel } = await open(page, installed(no("Install and enable the guest agent or use the console")), { refusal })
  const agent = panel.getByRole("switch", { name: "Guest agent installed" })
  await expect(agent).not.toBeChecked()
  await expect(panel.getByRole("button", { name: "Eject ISO" })).toHaveCount(0)
  await agent.click()
  await expect(page.getByText(refusal)).toBeVisible()
  await expect(page.getByText("The state on this page updates with the next check of the server.")).toBeVisible()
  await expect(agent).toBeEnabled()
  await expect(agent).not.toBeChecked()
  expect(sent.map((s) => s.body)).toEqual([{ action: "SET_GUEST_AGENT", data: { installed: true } }])
  // An enabled agent of a stopped server reports no address: its addresses stay reserved, the switch is on.
  await page.unrouteAll()
  const enabled = await open(page, installed(yes))
  await enabled.panel.getByRole("switch", { name: "Guest agent installed", checked: true }).click()
  await expect.poll(() => enabled.sent.map((s) => s.body)).toEqual([{ action: "SET_GUEST_AGENT", data: { installed: false } }])
})

test("a running server says to stop it first", async ({ page }) => {
  const { panel } = await open(page, { status: "ACTIVE", ...attached, source: { type: "media", attached: true } })
  await expect(panel).toContainText("Stop the server before changing its installation media or guest agent.")
  for (const name of ["Attach ISO", "Boot from ISO", "Eject ISO"]) await expect(panel.getByRole("button", { name })).toBeDisabled()
  await expect(panel.getByRole("switch")).toBeDisabled()
})

test("a reader of the project cannot eject or switch the agent, and reads why", async ({ page }) => {
  const { sent, panel } = await open(page, { status: "SHUTOFF", ...attached, source: { type: "media", attached: true } }, { offered: false, canManage: false })
  await expect(panel.getByText("You need permission to manage this project’s cloud resources").first()).toBeVisible()
  await expect(panel.getByRole("button", { name: "Eject ISO" })).toBeDisabled()
  await expect(panel.getByRole("switch", { name: "Guest agent installed" })).toBeDisabled()
  await expect(panel.getByRole("button", { name: /Attach|Boot/ })).toHaveCount(0)
  expect(sent).toEqual([])
})
