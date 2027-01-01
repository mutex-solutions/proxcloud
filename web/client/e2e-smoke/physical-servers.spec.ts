import { expect, test, type Page } from "@playwright/test"

// The physical servers page on the production build: order, installation, delivery, power off and return. The session and
// the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const DELIVERED = {
  id: "bm-1", name: "db-01", state: "delivered", power: "on", class: "metal-m", image: "ubuntu", networkId: "net-1",
  keyName: "laptop", ip: "10.0.0.40", gateway: "10.0.0.1", cidr: "10.0.0.0/24", createdAt: "2026-12-01T10:00:00Z", deliveredAt: "2026-12-01T10:30:00Z",
}
const OFFERS = {
  classes: [
    { id: "metal-m", name: "Metal M", vcpus: 32, ramMb: 131072, diskGb: 1920, gpuModel: "nvidia-h100", gpuCount: 8, available: true, currency: "EUR", monthlyPrice: 249 },
    { id: "metal-l", name: "Metal L", vcpus: 64, ramMb: 262144, diskGb: 3840, available: false, currency: "EUR", monthlyPrice: 459 },
  ],
  images: [{ id: "ubuntu", name: "Ubuntu 24.04", gpu: true }, { id: "debian", name: "Debian 13" }, { id: "rocky", name: "Rocky 10", gpu: true }],
  networks: [{ id: "net-1", name: "private", cidr: "10.0.0.0/24" }],
  limit: 2,
  used: 0,
}
type Site = { servers: Record<string, unknown>[]; offers?: typeof OFFERS; refuse?: string; lose?: () => void; permissions?: string[] }
type Sent = { method: string; url: string; body: unknown; key?: string }

async function open(page: Page, site: Site, path: string) {
  const sent: Sent[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), method = request.method(), url = new URL(request.url())
    const at = url.pathname.slice("/api/v1".length)
    const ok = (data: unknown, status = 200) => route.fulfill({ status, headers: CORS, json: { data } })
    const no = (code: number, message: string) => route.fulfill({ status: code, headers: CORS, json: { errors: { code, message } } })
    if (method === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (at === "/project/p1/media/capabilities") return ok({ serviceId: "pve-a", importEnabled: true, canManage: true, maxGiB: 8, maxPerProject: 5, urlMaxHours: 1, projectCount: 0 })
    if (at === "/project/p1/media") return ok([])
    if (at.startsWith("/project/p1/baremetal")) {
      if (method !== "GET") sent.push({ method, url: at + url.search, body: request.postDataJSON(), key: request.headers()["idempotency-key"] })
      if (at.endsWith("/offers")) return site.offers ? ok(site.offers) : no(404, "Physical servers cannot be ordered here now")
      const server = site.servers.find((s) => at.startsWith(`/project/p1/baremetal/${s.id}`))
      if (method === "GET" && at === "/project/p1/baremetal") return ok(site.servers)
      if (method === "GET" && at.endsWith("/iso")) return ok({ finishUrl: `${API}/metal/installed/tok`, ip: "10.0.0.40", gateway: "10.0.0.1", cidr: "10.0.0.0/24", dns: ["192.0.2.53"], mtu: 1450, serviceId: "pve-a", deadline: "2026-12-02T10:00:00Z" })
      if (method === "GET") return server ? ok(server) : no(404, "The physical server was not found")
      if (method === "POST" && at === "/project/p1/baremetal") {
        if (site.refuse) return no(409, site.refuse)
        if (site.lose) {
          site.lose()
          site.lose = undefined
          return no(504, "Gateway Timeout")
        }
        const image = (request.postDataJSON() as { image: string }).image
        site.servers = [{ ...DELIVERED, image, state: "installing", step: image === "iso" ? "waiting_for_iso" : "writing_image", power: undefined, deliveredAt: undefined }]
        return ok(site.servers[0], 202)
      }
      if (at.endsWith("/iso")) Object.assign(server!, { step: "running_installer" })
      else if (at.endsWith("/installed")) Object.assign(server!, { step: "starting" })
      else if (at.endsWith("/power")) Object.assign(server!, { operation: (request.postDataJSON() as { action: string }).action })
      else Object.assign(server!, { state: "returning", step: "erasing", returnedAt: "2026-12-02T10:00:00Z" })
      return ok(server, 202)
    }
    const project = { id: "p1", name: "p1", status: "ENABLED", organizationId: "org", services: [{ serviceId: "pve-a", region: "r" }] }
    if (at === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (at === "/project") return ok([project])
    if (at === "/project/p1") return ok(project)
    if (at === "/organizations") return ok([{ id: "org", name: "Org", currentUserPermissions: site.permissions ?? ["*"] }])
    if (at === "/init/p1") return ok({ id: "p1", menu: { items: {} }, features: {} })
    if (at === "/project/p1/service") return ok([{ id: "pve-a", name: "Site A", provider: "proxmox" }])
    if (at === "/project/p1/resource") return ok(url.searchParams.get("type") === "KEYPAIR" ? [{ id: "k1", type: "KEYPAIR", data: { keypair: { name: "laptop" } } }] : [])
    return no(404, "Resource not found")
  })
  await page.goto(path)
  return sent
}
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })

test("order, delivery, power off, and a return that needs the name", async ({ page }) => {
  const site: Site = { servers: [], offers: OFFERS, refuse: "No server of this class is free now" }
  const sent = await open(page, site, "/p/p1/dashboard")
  await page.getByRole("link", { name: "Physical servers" }).click()
  await page.getByRole("link", { name: "Order server" }).first().click()

  await expect(page.getByRole("radio", { name: /Metal L/ })).toBeDisabled()
  await expect(page.getByText("€459.00 /mo")).toBeVisible()
  await expect(page.getByRole("radio", { name: /Metal L/ })).not.toHaveAccessibleName(/×/)
  await page.getByRole("radio", { name: /Metal M.*8 × nvidia-h100/ }).check()
  await expect(page.getByText("€249.00 a month")).toBeVisible()
  await page.getByRole("combobox", { name: "Image" }).click()
  await expect(page.getByRole("option")).toHaveText(["Ubuntu 24.04", "Rocky 10"]) // what is approved for GPUs
  await page.getByRole("option", { name: "Ubuntu 24.04" }).click()
  await expect(page.getByRole("combobox", { name: "Network" })).toHaveText("private (10.0.0.0/24)")
  await page.getByRole("combobox", { name: "SSH key" }).click()
  await page.getByRole("option", { name: "laptop" }).click()
  await page.getByRole("textbox", { name: "Host name" }).fill("DB_01")
  await expect(button(page, "Order server")).toBeDisabled()
  await page.getByRole("textbox", { name: "Host name" }).fill("db-01")
  await button(page, "Order server").click()
  await expect(page.getByRole("alert")).toHaveText("No server of this class is free now")
  site.refuse = undefined
  await button(page, "Order server").click()

  // The same order again carries the same key, so that it can never take a second machine.
  await expect(page.getByRole("heading", { name: "db-01" })).toBeVisible()
  expect(sent.map((s) => s.body)).toEqual(Array(2).fill({ name: "db-01", class: "metal-m", image: "ubuntu", networkId: "net-1", keyName: "laptop" }))
  expect(sent[0].key).toBeTruthy()
  expect(sent[1].key).toBe(sent[0].key)

  await expect(page.locator("[aria-current=step]")).toContainText("Writing the image")
  await expect(button(page, "Switch off")).toBeDisabled()
  site.servers = [{ ...DELIVERED }]
  await expect(page.getByText("Delivered", { exact: true }).first()).toBeVisible()
  await expect(page.getByRole("list", { name: "Installation" })).toHaveCount(0)
  await expect(page.getByText("10.0.0.40")).toBeVisible()
  await expect(page.getByText("8 × nvidia-h100")).toBeVisible()

  await expect(button(page, "Switch on")).toBeDisabled()
  await button(page, "Switch off").click()
  await expect(page.getByRole("dialog")).toContainText("still charged")
  await page.getByRole("dialog").getByRole("button", { name: "Switch off" }).click()
  await expect(page.getByText("Switching off…")).toBeVisible()
  expect(sent.at(-1)).toMatchObject({ method: "POST", url: "/project/p1/baremetal/bm-1/power", body: { action: "off" } })
  site.servers = [{ ...DELIVERED, power: "off" }]
  await expect(button(page, "Switch on")).toBeEnabled()

  await button(page, "Return server").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("All disks of this server are erased")
  const name = dialog.getByRole("textbox", { name: "Type db-01 to confirm" })
  await name.fill("db-02")
  await expect(dialog.getByRole("button", { name: "Erase and return" })).toBeDisabled()
  await name.press("Enter")
  expect(sent.filter((s) => s.method === "DELETE")).toEqual([])
  await name.fill("db-01")
  await dialog.getByRole("button", { name: "Erase and return" }).click()
  await expect(page.locator("[aria-current=step]")).toContainText("Erasing every disk")
  expect(sent.at(-1)).toMatchObject({ method: "DELETE", url: "/project/p1/baremetal/bm-1?name=db-01" })
  await expect(button(page, "Return server")).toHaveCount(0)

  await page.getByRole("navigation", { name: "breadcrumb" }).getByRole("link", { name: "Physical servers" }).click()
  await expect(page.getByText("Metal M", { exact: true })).toBeVisible()
})

test("an order without an answer can be sent again when it took the last machine", async ({ page }) => {
  const site: Site = { servers: [], offers: OFFERS }
  site.lose = () => { site.offers = { ...OFFERS, used: OFFERS.limit, classes: OFFERS.classes.map((c) => ({ ...c, available: false })) } }
  const sent = await open(page, site, "/p/p1/physical-servers/new")
  await page.getByRole("radio", { name: /Metal M/ }).check()
  await page.getByRole("combobox", { name: "Image" }).click()
  await page.getByRole("option", { name: "Ubuntu 24.04" }).click()
  await page.getByRole("combobox", { name: "SSH key" }).click()
  await page.getByRole("option", { name: "laptop" }).click()
  await page.getByRole("textbox", { name: "Host name" }).fill("db-01")
  await button(page, "Order server").click()
  await expect(page.getByRole("alert")).toHaveText("Gateway Timeout")
  await expect(page.getByText("This project rents 2 of the 2 physical servers")).toBeVisible()
  await button(page, "Order server").click()
  await expect(page.getByRole("heading", { name: "db-01" })).toBeVisible()
  expect(sent).toHaveLength(2)
  expect(sent[1]).toEqual(sent[0])
})

test("a member who may only read gets no button that the API refuses", async ({ page }) => {
  await open(page, { servers: [{ ...DELIVERED }], offers: OFFERS, permissions: ["project:cloud_resource:read"] }, "/p/p1/physical-servers")
  await expect(page.getByText("Metal M", { exact: true })).toBeVisible()
  await expect(page.getByRole("link", { name: "Order server" })).toHaveCount(0)
  await page.getByRole("link", { name: "db-01" }).click()
  await expect(page.getByText("10.0.0.40")).toBeVisible()
  for (const name of ["Switch on", "Switch off", "Reboot", "Return server"]) await expect(button(page, name)).toHaveCount(0)
})

test("the list names the class when the offers arrive after the servers", async ({ page }) => {
  const site: Site = { servers: [{ ...DELIVERED }], offers: OFFERS }
  await page.addInitScript(() => {
    const real = window.fetch
    window.fetch = async (...args) => {
      if (String(args[0]).endsWith("/offers")) await new Promise((r) => setTimeout(r, 1000))
      return real(...args)
    }
  })
  await open(page, site, "/p/p1/physical-servers")
  await expect(page.getByText("metal-m", { exact: true })).toBeVisible()
  await expect(page.getByText("Metal M", { exact: true })).toBeVisible()
})

test("a suspended server can only be switched off or returned", async ({ page }) => {
  await open(page, { servers: [{ ...DELIVERED, state: "suspended", fault: "The server has no network now" }] }, "/p/p1/physical-servers/bm-1")
  await expect(page.getByText("The server has no network now")).toBeVisible()
  await expect(button(page, "Reboot")).toBeDisabled()
  await expect(button(page, "Switch off")).toBeEnabled()
  await expect(button(page, "Return server")).toBeEnabled()
})

test("the entry needs an offer or a rented server", async ({ page }) => {
  const site: Site = { servers: [] }
  await open(page, site, "/p/p1/physical-servers")
  await expect(page.getByText("Physical servers is not available in this project")).toBeVisible()
  await expect(page.getByRole("link", { name: "Physical servers" })).toHaveCount(0)
  // Orders are off, but the server that is still charged can be found and returned.
  site.servers = [{ ...DELIVERED }]
  await page.reload()
  await expect(page.getByRole("link", { name: "db-01" })).toBeVisible()
  await expect(page.getByText("No new orders: Physical servers cannot be ordered here now")).toBeVisible()
  await expect(page.getByRole("link", { name: "Order server" })).toHaveCount(0)
})

test("an order from the customer's own ISO, its finish and its delivery", async ({ page }) => {
  const offers = {
    ...OFFERS,
    classes: [{ ...OFFERS.classes[0], gpuModel: undefined, gpuCount: undefined }, { ...OFFERS.classes[0], id: "metal-g", name: "Metal G", gpuCount: 4 }],
    images: [...OFFERS.images, { id: "iso", name: "Your own unattended ISO" }],
  }
  const site: Site = { servers: [], offers }
  const sent = await open(page, site, "/p/p1/physical-servers/new")

  await page.getByRole("radio", { name: /Metal G/ }).check()
  await page.getByRole("combobox", { name: "Image" }).click()
  await expect(page.getByRole("option", { name: "Ubuntu 24.04" })).toBeVisible()
  await expect(page.getByRole("option", { name: "Your own unattended ISO" })).toHaveCount(0)
  await page.keyboard.press("Escape")
  await page.getByRole("radio", { name: /Metal M/ }).check()
  await page.getByRole("combobox", { name: "Image" }).click()
  await page.getByRole("option", { name: "Your own unattended ISO" }).click()
  await expect(page.getByRole("combobox", { name: "SSH key" })).toHaveCount(0)
  await page.getByRole("textbox", { name: "Host name" }).fill("db-01")
  await button(page, "Order server").click()

  const panel = page.getByRole("region", { name: "Install from your ISO" })
  await expect(panel).toContainText("10.0.0.40")
  await expect(panel).toContainText("/24")
  await expect(panel).toContainText("192.0.2.53")
  await expect(panel).toContainText("1450")
  await expect(panel).toContainText(`${API}/metal/installed/tok`)
  await expect(panel).toContainText("Send the ISO before")
  expect(sent[0].body).toEqual({ name: "db-01", class: "metal-m", image: "iso", networkId: "net-1" })

  await expect(button(page, "Send ISO")).toBeDisabled()
  await page.getByRole("textbox", { name: "ISO URL" }).fill("https://files.example.com/my.iso")
  await page.getByRole("textbox", { name: "SHA-256" }).fill("a".repeat(64))
  await button(page, "Send ISO").click()
  await expect(page.locator("[aria-current=step]")).toContainText("Running your installer")
  expect(sent.at(-1)).toMatchObject({ method: "POST", url: "/project/p1/baremetal/bm-1/iso", body: { url: "https://files.example.com/my.iso", sha256: "a".repeat(64) } })
  await expect(panel).toContainText("The installer has until")

  await button(page, "Installation finished").click()
  await page.getByRole("dialog").getByRole("button", { name: "It is finished" }).click()
  await expect(page.locator("[aria-current=step]")).toContainText("Starting it")
  expect(sent.at(-1)).toMatchObject({ method: "POST", url: "/project/p1/baremetal/bm-1/installed" })
  site.servers = [{ ...DELIVERED, image: "iso", keyName: undefined }]
  await expect(page.getByText("Delivered", { exact: true }).first()).toBeVisible()
  await expect(panel).toHaveCount(0)
})
