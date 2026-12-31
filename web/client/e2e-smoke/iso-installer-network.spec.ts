import { expect, test, type Page } from "@playwright/test"

const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const cors = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const location = { serviceId: "svc", region: "r1" }
const detail = "/p/p1/servers/s1"
const tenantNIC = { slot: "net0", role: "private", mac: "02:00:00:00:00:01", mode: "static", address: "192.0.2.12", prefix: 24, mtu: 1450, dns: ["203.0.113.53"] }
const publicNIC = { slot: "net1", role: "public", mac: "02:00:00:00:00:02", mode: "static", address: "198.51.100.21", prefix: 27, gateway: "198.51.100.1" }

async function serve(page: Page, kind: "static" | "dhcp" | "image") {
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [location] }
  let publicAttached = kind === "static"
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${issuer}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u1", email: "pat@example.com" } }),
  ])
  await page.route(`${issuer}/**`, (route) => route.fulfill({ status: 404, headers: cors }))
  await page.route(`${api}/**`, (route) => {
    const req = route.request(), path = new URL(req.url()).pathname.slice("/api/v1".length)
    const ok = (data: unknown) => route.fulfill({ headers: cors, json: { data } })
    if (req.method() === "OPTIONS") return route.fulfill({ status: 204, headers: cors })
    if (path === "/user") return ok({ id: "u1", sub: "u1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/init/p1") return ok({ features: { svc: ["publicIp"] } })
    if (path === "/project/p1/resource-types") return ok([{ ...location, provider: "proxmox", resourceTypes: ["SERVER"] }])
    if (path === "/project/p1/public-networks") return ok([{ id: "wan", name: "WAN" }])
    if (path === "/project/p1/cloud/s1") {
      const isISO = kind !== "image"
      const nics = kind === "dhcp"
        ? [{ slot: "net0", role: "private", mac: "02:00:00:00:00:03", mode: "dhcp" }]
        : [tenantNIC, ...(publicAttached ? [publicNIC] : [])]
      return ok({ id: "s1", ...location, type: "SERVER", projectId: "p1", externalId: "101", data: { server: {
        name: "installer", status: "ACTIVE",
        ...(isISO && { source: { type: "media", attached: false }, guestInstallNetwork: nics }),
        addresses: {
          private: kind === "dhcp" ? [] : [{ addr: tenantNIC.address, version: 4, ...(isISO && { source: "guest" }) }],
          public: publicAttached ? [{ addr: publicNIC.address, version: 4, ...(isISO && { source: "reserved" }) }] : [],
        },
      } } })
    }
    if (path === "/project/p1/cloud/s1/action") {
      const { action } = req.postDataJSON()
      if (action === "ATTACH_PUBLIC_NETWORK" || action === "DETACH_PUBLIC_NETWORK") {
        publicAttached = action === "ATTACH_PUBLIC_NETWORK"
        return ok({ result: { rebootRequired: kind === "image" } })
      }
      return ok({ result: action === "GET_CONSOLE_STATE" ? { status: "running" } : [] })
    }
    return ok([])
  })
}

for (const kind of ["static", "dhcp"] as const) {
  test(`ISO ${kind} settings remain on the server page and console`, async ({ page }) => {
    await serve(page, kind)
    for (const path of [detail, `${detail}/console`]) {
      await page.goto(path)
      const setup = page.getByRole("region", { name: "Guest network setup" })
      const privateNIC = setup.getByRole("listitem").filter({ hasText: "Private adapter net0" })
      if (kind === "dhcp") {
        await expect(privateNIC).toContainText("02:00:00:00:00:03")
        await expect(privateNIC.getByText("DHCP", { exact: true })).toBeVisible()
        await expect(privateNIC.getByText("Gateway", { exact: true })).toHaveCount(0)
      } else {
        await expect(privateNIC).toContainText("02:00:00:00:00:01")
        await expect(privateNIC).toContainText("192.0.2.12/24")
        await expect(privateNIC).toContainText("None configured")
        await expect(privateNIC).toContainText("203.0.113.53")
        await expect(privateNIC).toContainText("1450")
        const publicNIC = setup.getByRole("listitem").filter({ hasText: "Public adapter net1" })
        await expect(publicNIC).toContainText("02:00:00:00:00:02")
        await expect(publicNIC).toContainText("198.51.100.21/27")
        await expect(publicNIC).toContainText("198.51.100.1")
      }
    }
  })
}

test("public NIC actions use the reboot result and keep mixed origins separate", async ({ page }) => {
  await serve(page, "static")
  await page.goto(detail)
  await page.getByRole("tab", { name: "Network" }).click()
  const network = page.getByRole("tabpanel", { name: "Network" })
  await expect(network.getByRole("listitem").filter({ hasText: "192.0.2.12" })).toContainText("Reported by guest")
  await expect(network.getByRole("listitem").filter({ hasText: "198.51.100.21" })).toContainText("Reserved")
  await page.getByRole("button", { name: "Detach", exact: true }).click()
  await expect(page.getByRole("link", { name: "guest network setup" })).toHaveAttribute("href", "#guest-install-network")
  await expect(page.getByText("Reboot the server for the guest")).toHaveCount(0)
  await expect(page.getByRole("heading", { name: "Public adapter net1" })).toHaveCount(0)
  await page.getByRole("combobox", { name: "Public network" }).click()
  await page.getByRole("option", { name: "WAN" }).click()
  await page.getByRole("button", { name: "Attach public IP" }).click()
  await expect(page.getByRole("heading", { name: "Public adapter net1" })).toBeVisible()
  await expect(page.getByText("Reboot the server for the guest")).toHaveCount(0)
})

test("a cloud image still gets a reboot notice when the action requires it", async ({ page }) => {
  await serve(page, "image")
  await page.goto(detail)
  await page.getByRole("tab", { name: "Network" }).click()
  await page.getByRole("combobox", { name: "Public network" }).click()
  await page.getByRole("option", { name: "WAN" }).click()
  await page.getByRole("button", { name: "Attach public IP" }).click()
  await expect(page.getByText("Reboot the server for the guest to pick up the change.")).toBeVisible()
  await expect(page.getByRole("region", { name: "Guest network setup" })).toHaveCount(0)
})
