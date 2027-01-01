import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const cors = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const projectPath = "/p/p1"
const at = { serviceId: "svc", region: "r1" }
const k8s = { serviceId: "k8s", region: "r1", computeServiceId: at.serviceId }
const project = { id: "p1", name: "Project", status: "ENABLED", services: [at, k8s] }
const mediaId = "firewall-iso"
const privateNIC = { role: "private", slot: "net0", mode: "static", address: "192.0.2.1", prefix: 24 }
const publicNIC = { role: "public", slot: "net1", mode: "static", address: "198.51.100.2", prefix: 24 }

function network(name: string, own = false) {
  const externalId = own ? "xfwabcde" : "vabcde"
  return { id: name, ...at, projectId: project.id, type: "NETWORK", externalId, data: { network: {
    id: externalId, name, gateway: own ? "192.0.2.1" : "203.0.113.1", subnets: [own ? "192.0.2.0/24" : "203.0.113.0/24"],
    ...(own ? { gatewayMode: "customer" } : {}),
  } } }
}

async function serve(page: Page, { enabled = true, existing = false } = {}) {
  const networks = [network("platform-net"), ...(existing ? [network("firewall-net", true)] : [])]
  const creates: unknown[] = []
  let serverCreated = false, publicAttached = false, isoAttached = true, status = "ACTIVE"
  const server = () => ({ id: "gateway-server", ...at, type: "SERVER", projectId: project.id, externalId: "101", data: { server: {
    name: "firewall", status, gateway: true, source: { type: "media", attached: isoAttached },
    networkIds: { net0: "xfwabcde" }, guestInstallNetwork: [privateNIC, ...(publicAttached ? [publicNIC] : [])],
    addresses: { private: [{ addr: privateNIC.address }], public: publicAttached ? [{ addr: publicNIC.address }] : [] },
    capabilities: isoAttached ? { ejectMedia: { available: true } } : {},
  } } })
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${issuer}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u1", email: "user@example.com" } }),
  ])
  await page.route(`${issuer}/**`, (route) => route.fulfill({ status: 404, headers: cors }))
  await page.route(`${api}/**`, (route) => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname.slice("/api/v1".length)
    const ok = (data: unknown) => route.fulfill({ headers: cors, json: { data } })
    if (req.method() === "OPTIONS") return route.fulfill({ status: 204, headers: cors })
    if (path === "/user") return ok({ id: "u1", sub: "u1", email: "user@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/init/p1") return ok({ ...MAY_ALL, id: "p1", menu: {
      items: { compute: { enabled: true }, network: { enabled: true }, kubernetes: { enabled: true } },
    }, features: { svc: ["publicIp", "serverImport", "runnerPreview", "subnets", ...(enabled ? ["customerGateway"] : [])] } })
    if (path === "/project/p1/service") return ok([
      { id: at.serviceId, type: "CLOUD", status: "PUBLIC", provider: "proxmox" },
      { id: k8s.serviceId, type: "CLOUD", status: "PUBLIC", provider: "kamaji", kubernetesVersions: ["1.32"] },
    ])
    if (path === "/project/p1/resource-types") return ok([
      { ...at, provider: "proxmox", resourceTypes: ["SERVER", "NETWORK", "LOAD_BALANCER"] },
      { ...k8s, provider: "kamaji", resourceTypes: ["KUBERNETES_CLUSTER"] },
    ])
    if (path === "/project/p1/resource") {
      const type = url.searchParams.get("type")
      return ok(type === "NETWORK" ? networks : type === "SERVER" && serverCreated ? [server()] : [])
    }
    if (path === "/project/p1/runner-pools") return ok([])
    if (path === "/project/p1/github") return ok({ purpose: "runners", organization: "example", networkModes: { svc: ["project-static"] } })
    if (path === "/project/p1/public-networks") return ok([{ id: "wan", name: "WAN" }])
    if (path === "/project/p1/media/capabilities") return ok({ serviceId: at.serviceId, installEnabled: true, canManage: true, installHardware: [{ profile: "bios", compatible: false }] })
    if (path === "/project/p1/media") return ok([{ id: mediaId, name: "OPNsense", state: "ready", catalog: true }])
    if (path === "/project/p1/quota-usage") return ok({ compute: {}, storage: {}, warnings: [] })
    if (path === "/project/p1/cloud/action") {
      const { action } = req.postDataJSON()
      const flavors = [{ externalId: "small", data: { id: "small", name: "small", vcpus: 2, ram: 2048, disk: 16 } }]
      return ok({ result: action === "LIST_FLAVORS" ? flavors : action === "LIST_VOLUME_TYPES" ? [{ name: "standard", default: true }] : [] })
    }
    if (path === "/project/p1/cloud") {
      const body = req.postDataJSON()
      creates.push(body)
      if (body.type === "NETWORK") {
        const n = network(body.data.name, body.data.gatewayMode === "customer")
        networks.push(n)
        return ok(n)
      }
      if (body.data.gateway && serverCreated) {
        return route.fulfill({ status: 409, headers: cors, json: { errors: { code: 409, message: "This network already has a gateway server" } } })
      }
      serverCreated = true
      return ok(server())
    }
    if (path === "/project/p1/cloud/gateway-server") return ok(server())
    if (path === "/project/p1/cloud/gateway-server/action") {
      const { action } = req.postDataJSON()
      if (action === "ATTACH_PUBLIC_NETWORK") publicAttached = true
      if (action === "STOP") status = "SHUTOFF"
      if (action === "EJECT_MEDIA") isoAttached = false
      if (action === "START") status = "ACTIVE"
      return ok({ result: action === "ATTACH_PUBLIC_NETWORK" ? { rebootRequired: false } : [] })
    }
    if (path.endsWith("/action")) return ok({ result: serverCreated ? [server()] : [] })
    if (path.startsWith("/project/p1/cloud/")) return ok(networks.find((n) => path.endsWith(`/${n.id}`)))
    return ok([])
  })
  return creates
}

const pick = async (page: Page, label: string, option: string) => {
  await page.getByRole("combobox", { name: label, exact: true }).click()
  await page.getByRole("option", { name: option, exact: true }).click()
}
const openCreate = async (page: Page, name: string) => {
  await page.getByRole("button", { name, exact: true }).first().click()
  return page.getByRole("dialog")
}
const gatewayCheckbox = (page: Page) => page.getByRole("checkbox", { name: "This server is the network's gateway" })
async function fillISOForm(page: Page, name: string) {
  await pick(page, "Installation ISO", "OPNsense (catalog)")
  await page.getByRole("button", { name: /^small / }).click()
  await page.getByRole("textbox", { name: "Server name" }).fill(name)
}
const serverBody = (name: string, uuid: string) => ({ type: "SERVER", data: {
  name, flavorId: "small", rootVolume: { sizeGiB: 16, type: "standard" },
  source: { type: "media", mediaId }, hardware: { profile: "bios" }, networkInterfaces: [{ uuid }],
} })

async function checkAccessible(page: Page, selector: string) {
  const result = await new AxeBuilder({ page }).include(selector).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(result.violations.map(({ id, nodes }) => [id, nodes.map((n) => n.target)])).toEqual([])
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(376)
}

test("create a private network and install its gateway server", async ({ page }, info) => {
  await page.setViewportSize({ width: 375, height: 840 })
  const creates = await serve(page)
  await page.goto(`${projectPath}/networks`)
  const dialog = await openCreate(page, "Create network")
  await dialog.getByRole("textbox", { name: "Name", exact: true }).fill("firewall-net")
  const platform = dialog.getByRole("radio", { name: "Provided by the platform" })
  await expect(platform).toBeChecked()
  await page.keyboard.press("Tab") // CIDR
  await page.keyboard.press("Tab") // selected gateway choice
  await expect(platform).toBeFocused()
  await page.keyboard.press("ArrowDown")
  await expect(dialog.getByRole("radio", { name: "My own server (OPNsense, pfSense)" })).toBeChecked()
  await expect(dialog.getByText(/Outbound internet access/)).toHaveCount(0)
  await expect(dialog).toContainText("Load balancers, Kubernetes, runners and file shares cannot use this network.")
  await checkAccessible(page, '[role="dialog"]')
  await dialog.screenshot({ path: info.outputPath("create-network-375.png") })
  await dialog.getByRole("button", { name: "Create network" }).click()
  await page.getByRole("link", { name: "firewall-net", exact: true }).click()
  expect(creates).toEqual([{ type: "NETWORK", data: { name: "firewall-net", gatewayMode: "customer" } }])
  await expect(page.getByText("Your own server, 192.0.2.1")).toBeVisible()
  await expect(page.getByRole("tab", { name: "Subnets" })).toHaveCount(0)
  await expect(page.getByText(/project router/i)).toHaveCount(0)
  const createGateway = page.getByRole("link", { name: "Create gateway server" })
  await expect(createGateway).toBeVisible()
  await checkAccessible(page, "main")
  await page.screenshot({ path: info.outputPath("network-detail-375.png"), fullPage: true })
  await createGateway.click()
  await expect(page.getByRole("button", { name: "From an ISO" })).toHaveAttribute("aria-pressed", "true")
  await expect(page.getByRole("checkbox", { name: /firewall-net/ })).toBeChecked()
  await expect(gatewayCheckbox(page)).toBeChecked()
  await gatewayCheckbox(page).click()
  await expect(page.getByText(/This network has no gateway server yet/)).toBeVisible()
  await gatewayCheckbox(page).click()
  await fillISOForm(page, "firewall")
  await page.getByRole("button", { name: "Create server", exact: true }).click()
  await expect(page).toHaveURL(`${projectPath}/servers/gateway-server`)
  const body = serverBody("firewall", "xfwabcde")
  expect(creates[1]).toEqual({ ...body, data: { ...body.data, gateway: true } })
  await expect(page.getByText("Gateway of firewall-net")).toBeVisible()
  const setup = page.getByRole("region", { name: "Set up your gateway server" })
  await expect(setup).toContainText("Attach a public address")
  await expect(setup).toContainText("stop the server and eject the ISO")
  await checkAccessible(page, "main")
  await page.screenshot({ path: info.outputPath("gateway-server-375.png"), fullPage: true })

  await page.getByRole("tab", { name: "Network", exact: true }).click()
  await pick(page, "Public network", "WAN")
  await page.getByRole("button", { name: "Attach public IP" }).click()
  await expect(setup).not.toContainText("Attach a public address")
  await expect(page.getByRole("region", { name: "Guest network setup" })).toContainText(publicNIC.address)
  for (const [button, confirmation] of [["Stop", "Stop server"], ["Eject ISO", "Eject ISO"], ["Start", "Start server"]]) {
    await page.getByRole("button", { name: button, exact: true }).click()
    await page.getByRole("dialog").getByRole("button", { name: confirmation, exact: true }).click()
    if (button === "Stop") await expect(setup).toContainText("After installation, eject the ISO.")
    if (button === "Eject ISO") await expect(setup).not.toContainText("eject the ISO")
  }
  await expect(setup).not.toContainText("Start the server from disk")
  await expect(setup).toContainText("both the security group and your firewall software")
  await expect(setup).toContainText("only to the public adapter")
  await page.getByRole("tab", { name: "Security", exact: true }).click()
  await expect(page.getByText("Manage outbound filtering in your gateway's firewall software.")).toBeVisible()
  await expect(page.getByRole("switch", { name: "Filter outbound traffic" })).toHaveCount(0)
  await page.goto(`${projectPath}/networks/firewall-net`)
  await page.getByRole("tab", { name: "Servers", exact: true }).click()
  await expect(page.getByRole("listitem").filter({ has: page.getByRole("link", { name: "firewall", exact: true }) })).toContainText("Gateway server")
  await expect(page.getByRole("link", { name: "Create gateway server" })).toHaveCount(0)

  await page.goto(`${projectPath}/servers/new`)
  await page.getByRole("button", { name: "From an ISO" }).click()
  await page.getByRole("checkbox", { name: /firewall-net/ }).click()
  await expect(gatewayCheckbox(page)).not.toBeChecked()
  await gatewayCheckbox(page).click()
  await fillISOForm(page, "second")
  await page.getByRole("button", { name: "Create server", exact: true }).click()
  await expect(page.getByText("This network already has a gateway server", { exact: true })).toBeVisible()
})

test("without the flag, keep existing gateway networks readable and request bodies unchanged", async ({ page }) => {
  const creates = await serve(page, { enabled: false, existing: true })
  await page.goto(`${projectPath}/networks`)
  await page.getByRole("link", { name: "firewall-net", exact: true }).click()
  await expect(page.getByText("Your own server, 192.0.2.1")).toBeVisible()
  await expect(page.getByRole("link", { name: "Create gateway server" })).toHaveCount(0)
  await page.getByRole("link", { name: "Networks", exact: true }).last().click()
  const dialog = await openCreate(page, "Create network")
  await expect(dialog.getByRole("radio")).toHaveCount(0)
  await dialog.getByLabel("Name", { exact: true }).fill("another-net")
  await dialog.getByRole("checkbox", { name: "Outbound internet access (SNAT)" }).click()
  await dialog.getByRole("button", { name: "Create network" }).click()
  await expect(dialog).not.toBeVisible()
  await page.goto(`${projectPath}/servers/new?gatewayNetwork=firewall-net`)
  await expect(page.getByRole("button", { name: "From an image" })).toHaveAttribute("aria-pressed", "true")
  await page.getByRole("button", { name: "From an ISO" }).click()
  await page.getByRole("checkbox", { name: /platform-net/ }).click()
  await expect(gatewayCheckbox(page)).toHaveCount(0)
  await fillISOForm(page, "installer")
  await page.getByRole("button", { name: "Create server", exact: true }).click()
  await expect(page).toHaveURL(`${projectPath}/servers`)
  expect(creates).toEqual([{ type: "NETWORK", data: { name: "another-net", snat: false } }, serverBody("installer", "vabcde")])
})

test("unsupported services omit own-gateway networks even after the flag is off", async ({ page }) => {
  await serve(page, { enabled: false, existing: true })
  for (const [path, action] of [["load-balancers", "Create load balancer"], ["kubernetes", "Create cluster"]]) {
    await page.goto(`${projectPath}/${path}`)
    const dialog = await openCreate(page, action)
    await dialog.getByRole("combobox", { name: "Network", exact: true }).click()
    await expect(page.getByRole("option", { name: /platform-net/ })).toBeVisible()
    await expect(page.getByRole("option", { name: /firewall-net/ })).toHaveCount(0)
  }
  await page.goto(`${projectPath}/runners`)
  await expect(page.getByLabel("Network", { exact: true }).getByRole("option")).toHaveText(["Isolated runner network", "Project network platform-net"])
  await page.goto(`${projectPath}/servers/new`)
  await page.getByRole("checkbox", { name: /firewall-net/ }).click()
  await page.getByRole("button", { name: "From a disk file" }).click()
  await expect(page.getByRole("checkbox", { name: /platform-net/ })).not.toBeChecked()
  await expect(page.getByRole("checkbox", { name: /firewall-net/ })).toHaveCount(0)
})
