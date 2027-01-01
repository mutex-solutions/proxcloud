import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// A project on two Proxmox clusters, on the production build. Both number their VMs from 100, so the server 101 of one
// and the server 101 of the other are two servers: no page may join their rows by the number, or send it alone. The
// session and the API are answered here. Location a is the project's first one.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }

type Sent = { path: string; service: string; body: { type?: string; action?: string; data?: Record<string, unknown> } }

const row = (at: string, type: string, externalId: string, data: object) =>
  ({ id: `${type.toLowerCase()}-${at}-${externalId}`, type, externalId, serviceId: at, region: `r-${at}`, projectId: "p1", data })
const both = (make: (at: string) => object[]) => ["a", "b"].flatMap(make)
const volume = (at: string, slot: string, status: string) => row(at, "VOLUME", `z:vm-101-${slot}`, { volume: {
  name: `${slot}-of-${at}`, size: 5, status, vmid: 101, slot, attachments: status === "in-use" ? [{ server_id: "101", device: slot }] : [],
} })
const rows: Record<string, object[]> = {
  SERVER: both((at) => [row(at, "SERVER", "101", { server: { name: `web-${at}`, status: "ACTIVE" } })]),
  NETWORK: both((at) => [row(at, "NETWORK", "v1", { network: { name: `net-${at}` } })]),
  VOLUME: both((at) => [volume(at, "disk1", "in-use"), volume(at, "free1", "available")]),
  IMAGE: both((at) => [row(at, "IMAGE", "105", { image: { id: "105", name: `image-of-${at}`, status: "active" } })]),
  LOAD_BALANCER: [row("b", "LOAD_BALANCER", "lb-1", { loadbalancer: { id: "1", name: "lb-of-b", status: "ACTIVE", networkId: "v1", publicNetworkId: "vmbr1", listeners: [],
    pools: [{ name: "web", protocol: "tcp", algorithm: "roundrobin", members: [] }] } })],
}

// answers: what a test wants instead of, or on top of, the answers below, by path.
async function open(page: Page, path: string, answers: Record<string, unknown> = {}) {
  const sent: Sent[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), url = request.url().slice(API.length), service = request.headers()["x-service-id"] ?? ""
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const services = ["a", "b"].map((at) => ({ serviceId: at, region: `r-${at}` }))
    const project = { id: "p1", name: "p1", status: "ENABLED", services }
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (request.method() === "POST" && /^\/project\/p1\/(sandbox-|functions)/.test(url)) {
      sent.push({ path: url, service, body: {} })
      return ok({ id: "new", key: "e2b_new" })
    }
    if (request.method() === "POST" && url.startsWith("/project/p1/registry/")) {
      sent.push({ path: url, service, body: request.postDataJSON() })
      return ok({ token: "created" })
    }
    if (url.startsWith("/project/p1/registry/repositories?") && url.endsWith("&limit=1")) {
      const repos = answers[url.replace("&limit=1", "&limit=50")] as string[]
      return route.fulfill({ headers: CORS, json: { data: repos.slice(0, 1), paging: { total: repos.length } } })
    }
    if (url in answers) return ok(url === "/init/p1" ? { ...MAY_ALL, ...(answers[url] as object) } : answers[url])
    if (url === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (url === "/project") return ok([project])
    if (url === "/project/p1") return ok(project)
    if (url === "/project/p1/service") return ok(["a", "b"].map((id) => ({ id, type: "CLOUD", status: "PUBLIC", provider: "proxmox" })))
    if (url === "/project/p1/resource-types") return ok(services.map((s) => ({ ...s, provider: "proxmox", displayName: `City ${s.serviceId}`, resourceTypes: ["SERVER", "VOLUME"] })))
    if (url === "/init/p1") return ok({ ...MAY_ALL, features: { a: ["serverRebuild", "serverSnapshots"], b: ["serverRebuild", "serverSnapshots"] } })
    if (url.startsWith("/project/p1/quota-usage")) return ok({ serviceId: service, storage: {}, gpu: { limits: {}, usage: {} }, warnings: [] })
    if (url.startsWith("/project/p1/resource?")) {
      const params = new URL(request.url()).searchParams
      const at = params.get("location")
      return ok((rows[params.get("type") ?? ""] ?? []).filter((r) => !at || (r as { serviceId: string }).serviceId === at))
    }
    if (url === "/project/p1/public-networks") return ok([{ id: "uplink", name: `public-${service}` }])
    if (request.method() === "GET" && url.startsWith("/project/p1/cloud/")) return ok(Object.values(rows).flat().find((r) => url.endsWith(`/${(r as { id: string }).id}`)))
    if (request.method() === "POST" && url.startsWith("/project/p1/cloud")) {
      const body = request.postDataJSON()
      if (body.action === "LIST_FLAVORS") return ok({ result: [{ externalId: "small", data: { id: "small", name: `small-${service}`, vcpus: 1, ram: 1024 } }] })
      if (body.action === "LIST_VOLUME_TYPES") return ok({ result: [{ name: `type-of-${service}` }] })
      if (body.action === "PUBLIC_IMAGES") return ok({ result: [{ id: "os", name: `os-of-${service}` }] })
      if ((body.type && !body.action) || /TACH$/.test(body.action)) sent.push({ path: url, service, body })
      if (body.type === "NETWORK") return ok(row(service, "NETWORK", "v1", { network: body.data }))
      return ok({ result: [] })
    }
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto(path)
  return sent
}

test("a server's page shows and offers what is in its own location, and names the server by its id", async ({ page }) => {
  const sent = await open(page, "/p/p1/servers/server-b-101")
  await page.getByRole("tab", { name: "Volumes" }).click()
  await expect(page.getByRole("cell", { name: "disk1-of-b" })).toBeVisible()
  await expect(page.getByRole("cell", { name: "disk1-of-a" })).toHaveCount(0)
  await page.getByRole("combobox").click()
  await expect(page.getByRole("option")).toHaveText([/free1-of-b/])
  await page.getByRole("option").click()
  await page.getByRole("button", { name: "Attach volume" }).click()
  await expect.poll(() => sent.length).toBe(1)
  await page.getByRole("button", { name: "Detach" }).click()
  await expect.poll(() => sent).toEqual([
    { path: "/project/p1/cloud/volume-b-z:vm-101-free1/action", service: "b", body: { action: "ATTACH", data: { serverId: "server-b-101" } } },
    { path: "/project/p1/cloud/volume-b-z:vm-101-disk1/action", service: "b", body: { action: "DETACH", data: { serverId: "server-b-101" } } },
  ])
  // The image 105 of the other location is another image.
  await page.getByRole("button", { name: "More actions" }).click()
  await page.getByRole("menuitem", { name: "Rebuild" }).click()
  await page.getByRole("dialog").getByRole("combobox").click()
  await expect(page.getByRole("option")).toHaveText(["os-of-b", "image-of-b"])
})

test("the Volumes page names each volume's own server, and makes a volume where its server is", async ({ page }) => {
  const sent = await open(page, "/p/p1/volumes")
  for (const at of ["a", "b"]) await expect(page.getByRole("row", { name: new RegExp(`disk1-of-${at}`) })).toContainText(`web-${at}`)
  await page.getByRole("button", { name: "Create volume" }).first().click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByText("type-of-a")).toBeVisible()
  await dialog.getByRole("combobox", { name: "Server" }).click()
  await page.getByRole("option", { name: "web-b" }).click()
  await expect(dialog.getByText("type-of-b")).toBeVisible()
  await dialog.getByRole("button", { name: "Create volume" }).click()
  await expect.poll(() => sent).toEqual([
    { path: "/project/p1/cloud", service: "b", body: { type: "VOLUME", data: { size: 10, type: "type-of-b", serverId: "server-b-101" } } },
  ])
})

test("a load balancer offers the servers of its own location", async ({ page }) => {
  await open(page, "/p/p1/load-balancers/load_balancer-b-lb-1")
  await page.getByRole("button", { name: "Add server" }).click()
  await page.getByRole("combobox", { name: "Server", exact: true }).click()
  await expect(page.getByRole("option")).toHaveText(["web-b"])
})

test("a new server is offered the project's images of the chosen location", async ({ page }) => {
  await open(page, "/p/p1/servers/new")
  await expect(page.getByRole("button", { name: /image-of-a/ })).toBeVisible()
  await expect(page.getByRole("button", { name: /image-of-b/ })).toHaveCount(0)
  await page.getByRole("button", { name: /City b/ }).click()
  await expect(page.getByRole("button", { name: /image-of-b/ })).toBeVisible()
  await expect(page.getByRole("button", { name: /image-of-a/ })).toHaveCount(0)
})

test("an API key, an import and a function are made on the sandbox service that the page shows", async ({ page }) => {
  const functions = { domain: "sbx.example.com" }
  const answers = {
    "/project/p1/service": ["pve", "sbx-a", "sbx-b"].map((id) => id === "pve" ? { id, provider: "proxmox" } : { id, provider: "sandbox", sandboxE2B: true, functions }),
    "/project/p1/resource-types": ["pve", "sbx-a", "sbx-b"].map((id) => ({ serviceId: id, location: id === "sbx-b" ? "pve2" : "pve", region: `r-${id}`, provider: id === "pve" ? "proxmox" : "sandbox", displayName: id, resourceTypes: id === "pve" ? [] : ["SANDBOX"] })),
    "/project/p1/sandbox-templates?location=pve": [], "/project/p1/sandbox-api-keys?location=pve": [], "/project/p1/functions?location=pve": [],
    "/project/p1/sandbox-templates/capabilities": { importEnabled: true, runtime: { cpu: 2, memoryGiB: 2, maxCpu: 4, maxMemoryGiB: 8 }, build: {} },
  }
  const sent = await open(page, "/p/p1/sandboxes", answers)
  await page.getByRole("tab", { name: "API keys" }).click()
  await expect(placeButton(page)).toHaveAccessibleName("Location: pve")
  await page.getByRole("button", { name: "New API key" }).first().click()
  await page.getByRole("button", { name: "Create key" }).click()
  await page.getByRole("button", { name: "Done" }).click()
  await page.getByRole("tab", { name: "Templates" }).click()
  await page.getByRole("button", { name: /Import/ }).first().click()
  await page.getByRole("textbox", { name: "Image digest" }).fill(`ghcr.io/acme/app@sha256:${"a".repeat(64)}`)
  await page.getByLabel("Template name").fill("app")
  await page.getByRole("dialog").getByRole("button", { name: "Import image" }).click()
  await expect.poll(() => sent.length).toBe(2)
  await page.goto("/p/p1/functions")
  await page.getByRole("button", { name: "New function" }).first().click()
  await page.getByRole("dialog").getByLabel("Name", { exact: true }).fill("api")
  await page.getByRole("dialog").getByLabel("Image", { exact: true }).fill("ghcr.io/acme/api:1")
  await page.getByRole("dialog").getByRole("button", { name: "Create function" }).click()
  await expect.poll(() => sent).toEqual(["sandbox-api-keys", "sandbox-templates/import", "functions"].map((p) => ({ path: `/project/p1/${p}`, service: "sbx-a", body: {} })))
})

// A rolling upgrade can still answer without location (the cases above). Only a new API can filter the lists.
const places = ["a", "b"].map((id, i) => ({
  location: id, serviceId: id, region: `r-${id}`, displayName: `City ${id}`, country: "GB", order: 2 - i,
  provider: "proxmox", resourceTypes: ["SERVER", "VOLUME", "NETWORK"], counts: { SERVER: 1, VOLUME: 2, NETWORK: 1, LOAD_BALANCER: i, TOTAL: 4 + i },
}))
const two = { "/project/p1/resource-types": places }
const placeButton = (page: Page) => page.getByRole("button", { name: /^Location:/ })
async function choose(page: Page, id: string) {
  await placeButton(page).click()
  await page.getByRole("menuitem", { name: new RegExp(`City ${id}`) }).click()
}

test("one location adds no switch or parameter to any request", async ({ page }) => {
  const requests: URL[] = []
  page.on("request", (req) => { if (req.url().startsWith(API)) requests.push(new URL(req.url())) })
  await open(page, "/p/p1/servers", { "/project/p1/resource-types": [
    places[0], { ...places[0], provider: "kamaji", serviceId: "managed", resourceTypes: ["KUBERNETES_CLUSTER"] },
  ] })
  await expect(page.getByText("web-a").first()).toBeVisible()
  await expect(placeButton(page)).toHaveCount(0)
  await page.getByRole("link", { name: "Create server" }).click()
  await expect(page.getByRole("button", { name: /image-of-a/ })).toBeVisible()
  await expect(page.getByText("Location", { exact: true })).toHaveCount(0)
  await expect(page).toHaveURL(/servers\/new$/)
  expect(requests.some((url) => url.searchParams.has("location"))).toBe(false)
})

test("a DNS provider that stands first does not take the place of the one that makes servers", async ({ page }) => {
  await open(page, "/p/p1/servers", { "/project/p1/resource-types": [
    { ...places[0], provider: "powerdns", serviceId: "dns", resourceTypes: ["DNS_ZONE"] }, places[0],
  ] })
  await page.getByRole("link", { name: "Create server" }).click()
  await expect(page.getByRole("button", { name: /image-of-a/ })).toBeVisible()
})

test("the switch orders choices, keeps links and a changed form, and follows a server link", async ({ page }) => {
  await open(page, "/p/p1/servers", two)
  await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
  await expect(page.getByText("web-a").first()).toBeVisible()
  await expect(page.getByText("web-b")).toHaveCount(0)
  const audit = await new AxeBuilder({ page }).include('[aria-label^="Location:"]').analyze()
  expect(audit.violations).toEqual([])
  await placeButton(page).click()
  await expect(page.getByRole("menuitem")).toHaveText([/City b.*GB/, /City a.*GB/])
  await page.getByRole("menuitem", { name: /City b/ }).click()
  await expect(page).toHaveURL(/servers\?location=b$/)
  await expect(page.getByRole("link", { name: "Create server" })).toHaveAttribute("href", "/p/p1/servers/new?location=b")
  await expect(page.getByText("web-b").first()).toBeVisible()
  await expect(page.getByText("web-a")).toHaveCount(0)
  await page.getByRole("link", { name: "Create server" }).click()
  await expect(page).toHaveURL(/servers\/new\?location=b$/)
  const name = page.getByLabel("Server name", { exact: true })
  await name.fill("draft")
  const dismissed = page.waitForEvent("dialog").then((dialog) => dialog.dismiss())
  await choose(page, "a")
  await dismissed
  await expect(name).toHaveValue("draft")
  await expect(page).toHaveURL(/location=b$/)
  page.once("dialog", (dialog) => dialog.accept())
  await choose(page, "a")
  await expect(name).toHaveValue("")
  await expect(page).toHaveURL(/location=a$/)
  await page.goto("/p/p1/servers/server-b-101?location=a")
  await expect(page).toHaveURL(/server-b-101\?location=b$/)
  await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
  await choose(page, "a")
  await expect(page).toHaveURL(/servers\?location=a$/)
  await page.getByRole("link", { name: "Key pairs" }).click()
  await expect(placeButton(page)).toHaveCount(0)
})

test("Back asks before a location change discards a server draft", async ({ page }) => {
  await open(page, "/p/p1/servers/new?location=a", two)
  await choose(page, "b")
  await expect(page).toHaveURL(/location=b$/)
  const name = page.getByLabel("Server name", { exact: true })
  await name.fill("draft")
  // The value attribute changes on React's commit, when the form registers its guard.
  await expect(name).toHaveAttribute("value", "draft")
  const prompts: string[] = []
  page.on("dialog", (dialog) => {
    prompts.push(dialog.message())
    return prompts.length === 2 ? dialog.accept() : dialog.dismiss()
  })
  await page.goBack()
  await expect.poll(() => prompts).toEqual(["Discard your changes and switch location?"])
  await expect(page).toHaveURL(/servers\/new\?location=b$/)
  await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
  await expect(name).toHaveValue("draft")
  await page.goBack()
  await expect(name).toHaveValue("")
  await expect(page).toHaveURL(/servers\/new\?location=a$/)
  await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
  expect(prompts).toHaveLength(2)
  await name.fill("another-draft")
  await expect(name).toHaveAttribute("value", "another-draft")
  await page.goForward()
  await expect.poll(() => prompts).toHaveLength(3)
  await expect(page).toHaveURL(/servers\/new\?location=a$/)
  await expect(name).toHaveValue("another-draft")
})

test("typing immediately after a location change edits the new server draft", async ({ page }) => {
  await open(page, "/p/p1/servers/new?location=a", two)
  const name = page.getByLabel("Server name", { exact: true })
  await expect(name).toBeEditable()
  await placeButton(page).click()
  // Sample the URL and the location label in the click's task, without waiting for a render.
  const switched = await page.getByRole("menuitem", { name: /City b/ }).evaluate((item: HTMLElement) => {
    item.click()
    return [location.search, document.querySelector('button[aria-label^="Location:"]')?.getAttribute("aria-label")]
  })
  await name.fill("draft-b")
  expect(switched).toEqual(["?location=b", "Location: City b"])
  await expect(name).toHaveValue("draft-b")

  for (const [go, at] of [["goBack", "a"], ["goForward", "b"]] as const) {
    await name.clear()
    await page[go]()
    await expect(page).toHaveURL(new RegExp(`location=${at}$`))
    await name.fill(`history-${at}`)
    await expect(placeButton(page)).toHaveAccessibleName(`Location: City ${at}`)
    await expect(name).toHaveValue(`history-${at}`)
  }
})

test("Back protects a reopened volume draft, but not a fresh form after creation", async ({ page }) => {
  await open(page, "/p/p1/volumes?location=a", two)
  await choose(page, "b")
  await expect(page).toHaveURL(/volumes\?location=b$/)
  const create = page.getByRole("button", { name: "Create volume" }).first()
  const dialog = page.getByRole("dialog")
  const name = dialog.getByLabel("Name", { exact: true })
  await create.click()
  await name.fill("draft")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(dialog).toHaveCount(0)
  await create.click()
  await expect(name).toHaveValue("draft")
  const prompts: string[] = []
  page.on("dialog", (prompt) => { prompts.push(prompt.message()); return prompt.dismiss() })
  await page.goBack()
  await expect.poll(() => prompts).toEqual(["Discard your changes and switch location?"])
  await expect(page).toHaveURL(/volumes\?location=b$/)
  await expect(name).toHaveValue("draft")
  await dialog.getByRole("button", { name: "Create volume" }).click()
  await expect(dialog).toHaveCount(0)
  await create.click()
  await expect(name).toHaveValue("")
  await page.goBack()
  await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
  expect(prompts).toHaveLength(1)
})

test("search resolves the location before leaving a draft for a detail or list", async ({ page }) => {
  await open(page, "/p/p1/servers/new?location=a", {
    ...two,
    "/search/p1": [
      { type: "SERVER", data: { id: "server-b-101", name: "web-b", serviceId: "b", region: "r-a" } },
      { type: "VOLUME", data: { id: "volume-b-z:vm-101-free1", name: "free1-of-b", serviceId: "b" } },
    ],
  })
  const name = page.getByLabel("Server name", { exact: true })
  await name.fill("draft")
  const prompts: string[] = []
  page.on("dialog", (dialog) => {
    prompts.push(dialog.message())
    return prompts.length === 1 ? dialog.dismiss() : dialog.accept()
  })
  await page.keyboard.press("Control+k")
  await page.getByRole("option", { name: /web-b.*City b/ }).click()
  await expect.poll(() => prompts).toEqual(["Discard your changes and switch location?"])
  await expect(page).toHaveURL(/servers\/new\?location=a$/)
  await expect(name).toHaveValue("draft")
  // Wait for both exit animations to finish before opening a second one.
  await expect(page.locator('[data-slot="dialog-overlay"], [data-slot="dialog-content"]')).toHaveCount(0)
  await page.keyboard.press("Control+k")
  await page.getByRole("option", { name: /free1-of-b.*City b/ }).click()
  await expect(page).toHaveURL(/volumes\?location=b$/)
  await expect(page.getByText("free1-of-b")).toBeVisible()
  await expect(page.getByText("free1-of-a")).toHaveCount(0)
  expect(prompts).toHaveLength(2)
})

test("Forward keeps an edited subnet dialog when the switch is dismissed", async ({ page }) => {
  await open(page, "/p/p1/networks/network-b-v1?location=b", { ...two, "/init/p1": { features: { b: ["subnets"] } } })
  await choose(page, "a")
  await expect(page).toHaveURL(/networks\?location=a$/)
  await page.goBack()
  await page.getByRole("tab", { name: "Subnets" }).click()
  await expect(page.getByText("clean-up script on the site's Proxmox nodes")).toBeVisible()
  await page.getByRole("button", { name: "Add subnet" }).click()
  const cidr = page.getByLabel("CIDR (optional)")
  await cidr.fill("192.0.2.0/24")
  const prompts: string[] = []
  page.on("dialog", (dialog) => {
    prompts.push(dialog.message())
    return dialog.dismiss()
  })
  await page.goForward()
  await expect.poll(() => prompts).toEqual(["Discard your changes and switch location?"])
  await expect(page).toHaveURL(/network-b-v1\?location=b$/)
  await expect(cidr).toHaveValue("192.0.2.0/24")
  await page.getByRole("button", { name: "Cancel" }).click()
  await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
  await page.goForward()
  await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
  expect(prompts).toHaveLength(1)
})

test("a selection alone protects both a dialog and an inline server draft", async ({ page }) => {
  await open(page, "/p/p1/servers/server-b-101?location=b", two)
  await choose(page, "a")
  await expect(page).toHaveURL(/servers\?location=a$/)
  await page.goBack()
  const prompts: string[] = []
  page.on("dialog", (dialog) => {
    prompts.push(dialog.message())
    return dialog.dismiss()
  })
  await page.getByRole("button", { name: "More actions" }).click()
  await page.getByRole("menuitem", { name: "Rebuild" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "image-of-b" }).click()
  await page.goForward()
  await expect.poll(() => prompts).toHaveLength(1)
  await expect(dialog.getByRole("combobox")).toContainText("image-of-b")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("tab", { name: "Volumes" }).click()
  await page.getByRole("combobox").click()
  await page.getByRole("option", { name: /free1-of-b/ }).click()
  // Closing another edited dialog must release only its own draft.
  await page.getByRole("button", { name: "More actions" }).click()
  await page.getByRole("menuitem", { name: "Rename" }).click()
  await dialog.getByRole("textbox").fill("renamed")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await choose(page, "a")
  await expect.poll(() => prompts).toHaveLength(2)
  await expect(page.getByRole("combobox")).toContainText("free1-of-b")
})

for (const [path, name, role] of [["networks", "network", "checkbox"], ["load-balancers", "load balancer", "switch"]] as const) {
  test(`Back respects a changed ${name} toggle but not an untouched dialog`, async ({ page }) => {
    await open(page, `/p/p1/${path}?location=a`, two)
    await choose(page, "b")
    await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
    const create = page.getByRole("button", { name: `Create ${name}` }).first()
    await create.click()
    const toggle = page.getByRole("dialog").getByRole(role)
    await expect(toggle).toBeChecked()
    const messages: string[] = []
    page.on("dialog", (dialog) => { messages.push(dialog.message()); return dialog.dismiss() })
    await page.goBack()
    await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
    expect(messages).toHaveLength(0)
    await page.goForward()
    await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
    await create.click()
    await toggle.click()
    await page.goBack()
    await expect.poll(() => messages).toHaveLength(1)
    await expect(toggle).not.toBeChecked()
    await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
    await expect(page.getByRole("dialog")).toHaveCount(0)
    await create.click()
    await expect(toggle).not.toBeChecked()
    await page.goBack()
    await expect.poll(() => messages).toHaveLength(2)
    await expect(toggle).not.toBeChecked()
  })
}

test("new servers, networks, volumes and load balancers use the chosen provider", async ({ page }) => {
  const lists: URLSearchParams[] = []
  page.on("request", (req) => {
    if (req.method() === "POST" && req.url().includes("/resource?")) lists.push(new URL(req.url()).searchParams)
  })
  const sent = await open(page, "/p/p1/servers/new?location=b", two)
  await page.getByRole("button", { name: /image-of-b/ }).click()
  await page.getByRole("button", { name: /small-b/ }).click()
  await page.getByText("net-b", { exact: true }).click()
  await page.getByLabel("Server name", { exact: true }).fill("app")
  await page.getByRole("button", { name: "Create server" }).click()
  await expect(page).toHaveURL(/servers\?location=b$/)
  const dialog = page.getByRole("dialog")
  for (const [label, type] of [["Networks", "network"], ["Volumes", "volume"], ["Load balancers", "load balancer"]]) {
    await page.getByRole("link", { name: label, exact: true }).click()
    await page.getByRole("button", { name: `Create ${type}` }).first().click()
    if (type !== "volume") await dialog.getByLabel("Name", { exact: true }).fill("app")
    if (type === "load balancer") {
      for (const [name, value] of [["Network", "net-b"], ["Public network", "public-b"], ["Size", "small-b"]]) {
        await dialog.getByRole("combobox", { name, exact: true }).click()
        await expect(page.getByRole("option")).toHaveText([value])
        await page.getByRole("option").click()
      }
    }
    await dialog.getByRole("button", { name: `Create ${type}` }).click()
    await expect(dialog).toHaveCount(0)
  }
  expect(sent.map(({ service, body }) => [service, body.type])).toEqual(["SERVER", "NETWORK", "VOLUME", "LOAD_BALANCER"].map((t) => ["b", t]))
  expect(lists.some((params) => params.has("limit"))).toBe(true)
  for (const params of lists) expect(params.get("location"), params.toString()).toBe(params.get("type") === "KEYPAIR" ? null : "b")
})

test("a closed service still shows its rows, and an empty list links to the other location", async ({ page }) => {
  await open(page, "/p/p1/load-balancers", {
    "/project/p1/resource-types": [places[0], { ...places[1], resourceTypes: ["SERVER"] }],
  })
  await page.getByRole("button", { name: "1 in City b" }).click()
  await expect(page.getByRole("link", { name: "Load balancers", exact: true })).toBeVisible()
  await expect(page.getByRole("link", { name: "lb-of-b" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Create load balancer" })).toBeDisabled()
  await page.getByRole("link", { name: "lb-of-b" }).click()
  await page.getByRole("button", { name: "Add pool" }).click()
  const dismissed = page.waitForEvent("dialog").then((dialog) => dialog.dismiss())
  await choose(page, "a")
  await dismissed
  await expect(page.getByLabel("Name", { exact: true }).last()).toHaveValue("pool-2")
  await expect(page).toHaveURL(/location=b$/)
})

test("the dashboard remembers this tab's location and shows counts elsewhere", async ({ page }) => {
  const answers = { ...two }
  await open(page, "/p/p1/servers?location=b", answers)
  await expect(page.getByText("web-b").first()).toBeVisible()
  expect(await page.evaluate(() => localStorage.getItem("project-location:p1"))).toBe("b")
  await page.evaluate(() => { sessionStorage.removeItem("project-location:p1") })
  await page.goto("/p/p1/dashboard")
  await expect(page).toHaveURL(/dashboard\?location=b$/)
  await page.evaluate(() => { localStorage.setItem("project-location:p1", "a") })
  await page.goto("/p/p1/dashboard")
  await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
  await expect(page.getByRole("button", { name: "4 in City a" })).toBeVisible()
  await expect(page.getByText(/Limits apply to each location/)).toBeVisible()
  // Rows changed since the page opened. The other location's count should not wait for a reload.
  answers["/project/p1/resource-types"] = [places[0], { ...places[1], counts: { ...places[1].counts, TOTAL: 6 } }]
  await page.getByRole("button", { name: "4 in City a" }).click()
  await expect(page).toHaveURL(/dashboard\?location=a$/)
  await expect(page.getByRole("button", { name: "6 in City b" })).toBeVisible()
  await page.reload()
  await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
})

test("a first network can be made while building a server in that location", async ({ page }) => {
  const answers: Record<string, unknown> = { ...two, "/project/p1/resource?type=NETWORK&location=b": [] }
  const sent = await open(page, "/p/p1/servers/new?location=b", answers)
  await page.getByLabel("Network name").fill("private")
  answers["/project/p1/resource?type=NETWORK&location=b"] = [row("b", "NETWORK", "v1", { network: { name: "private" } })]
  await page.getByRole("button", { name: "Create network" }).click()
  await expect(page.getByRole("checkbox", { name: "private" })).toBeChecked()
  expect(sent).toEqual([{ path: "/project/p1/cloud", service: "b", body: { type: "NETWORK", data: { name: "private" } } }])
})

test("without a provider, project counts keep cached lists and details but not Create or hidden services", async ({ page }) => {
  const menu = { items: {}, hiddenServices: ["image"] }
  await open(page, "/p/p1/volumes", {
    "/init/p1": { menu },
    "/project/p1/resource-types": [],
    "/project/p1/service": [],
    "/project/p1/resources/counts?includeDefaultGroups=true": { VOLUME: 1, SERVER: 1, LOAD_BALANCER: 1, IMAGE: 1, TOTAL: 4 },
    "/project/p1/resource?type=VOLUME&limit=50": [volume("b", "disk1", "in-use")],
    "/project/p1/resource?type=SERVER": [rows.SERVER[1]],
    "/project/p1/resource?type=SERVER&limit=50": [rows.SERVER[1]],
  })
  await expect(page.getByRole("row", { name: /disk1-of-b/ })).toContainText("web-b")
  await expect(placeButton(page)).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Create volume" })).toBeDisabled()
  await expect(page.getByRole("link", { name: "Images", exact: true })).toHaveCount(0)
  await expect(page.getByRole("link", { name: "Networks", exact: true })).toHaveCount(0)
  await page.getByRole("link", { name: "Servers", exact: true }).click()
  await page.getByRole("link", { name: "web-b" }).click()
  await expect(page.getByRole("heading", { name: "web-b" })).toBeVisible()
  await page.getByRole("tab", { name: "Security" }).click()
  await expect(page.getByText("cannot be read while its location is switched off")).toBeVisible()
  await expect(page.getByText("No security groups attached")).toHaveCount(0)
  await page.getByRole("link", { name: "Load balancers", exact: true }).click()
  await page.getByRole("link", { name: "lb-of-b" }).click()
  await expect(page.getByRole("heading", { name: "lb-of-b" })).toBeVisible()
  await page.goto("/p/p1/images")
  await expect(page.getByText("Images is not available in this project")).toBeVisible()
})

for (const count of [1, 2]) {
  test(`a detached volume stays visible without an offering at ${count === 1 ? "one location" : "both locations"}`, async ({ page }) => {
    const retained = [volume("detached", "old", "available")]
    await open(page, "/p/p1/volumes", {
      "/project/p1/resource-types": places.slice(0, count).map((p, i) => ({
        ...p, resourceTypes: i ? [] : ["SERVER"], counts: { VOLUME: 1, TOTAL: 1 },
      })),
      "/init/p1": { menu: { items: { compute: { enabled: true }, image: { enabled: true } } } },
      "/project/p1/resource?type=VOLUME&limit=50": retained,
      "/project/p1/resource?type=VOLUME&location=a&limit=50": retained,
      "/project/p1/resource?type=VOLUME&location=b&limit=50": retained,
    })
    await expect(page.getByRole("link", { name: "Volumes", exact: true })).toBeVisible()
    await expect(page.getByText("old-of-detached")).toBeVisible()
    await expect(page.getByRole("button", { name: "Create volume" })).toBeDisabled()
    // A service offered elsewhere on the site has neither an offering nor rows here.
    await expect(page.getByRole("link", { name: "Images", exact: true })).toHaveCount(0)
    if (count === 1) return expect(placeButton(page)).toHaveCount(0)
    await choose(page, "b")
    await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
    await expect(page.getByText("old-of-detached")).toBeVisible()
    await expect(page.getByRole("button", { name: "Create volume" })).toBeDisabled()
  })
}

test("image import requires both the offering and import storage, even with retained images", async ({ page }) => {
  const offered = { ...places[0], resourceTypes: ["IMAGE"] }
  const answers = {
    "/project/p1/resource-types": [offered, { ...places[1], counts: { IMAGE: 1 } }],
    "/init/p1": { menu: { items: { image: { enabled: true } } }, features: { a: ["imageImport"], b: ["imageImport"] } },
  }
  await open(page, "/p/p1/images?location=b", answers)
  const start = page.getByRole("button", { name: "Import image" })
  await expect(page.getByRole("button", { name: "Actions for image-of-b" })).toBeVisible()
  await expect(start).toHaveCount(0)
  await choose(page, "a")
  await expect(start).toBeEnabled()
  answers["/init/p1"].features.a = []
  await page.reload()
  await expect(page.getByRole("button", { name: "Actions for image-of-a" })).toBeVisible()
  await expect(start).toHaveCount(0)
})

test("without location IDs, image import still needs both capabilities on the same provider", async ({ page }) => {
  await open(page, "/p/p1/images", {
    "/project/p1/resource-types": places.map((p, i) => ({ ...p, location: undefined, counts: undefined, resourceTypes: i ? ["IMAGE"] : ["SERVER"] })),
    "/init/p1": { features: { a: ["imageImport"] } },
  })
  await expect(page.getByRole("button", { name: "Actions for image-of-a" })).toBeVisible()
  await expect(placeButton(page)).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Import image" })).toHaveCount(0)
})

test("when the last offering closes, only locations with rows keep the list and detail", async ({ page }) => {
  await open(page, "/p/p1/volumes?location=b", {
    "/project/p1/resource-types": places.map((p) => ({ ...p, resourceTypes: ["SERVER"] })),
    "/init/p1": { menu: { items: { compute: { enabled: true } } } },
  })
  await expect(page.getByRole("link", { name: "Volumes", exact: true })).toBeVisible()
  await expect(page.getByRole("row", { name: /disk1-of-b/ })).toBeVisible()
  await expect(page.getByRole("button", { name: "Create volume" })).toBeDisabled()
  await page.getByRole("link", { name: "Load balancers", exact: true }).click()
  await page.getByRole("link", { name: "lb-of-b" }).click()
  await expect(page.getByRole("button", { name: "Add pool" })).toBeVisible()
  await choose(page, "a")
  await expect(page.getByText("Load balancers is not available in this project")).toBeVisible()
  await expect(page.getByRole("link", { name: "Load balancers", exact: true })).toHaveCount(0)
})

for (const menu of [{ items: {}, hiddenServices: ["compute"] }, { items: { compute: { enabled: false } } }]) {
  test(`a ${menu.hiddenServices ? "hidden" : "disabled"} service does not start a location lookup for its row`, async ({ page }) => {
    const reads: string[] = []
    page.on("request", (req) => { if (req.url().includes("/cloud/server-b-101")) reads.push(req.url()) })
    await open(page, "/p/p1/servers/server-b-101", { ...two, "/init/p1": { menu } })
    await expect(page.getByText("Servers is not available in this project")).toBeVisible()
    expect(reads).toEqual([])
  })
}

test("switching back to a location restarts its cursor", async ({ page }) => {
  await open(page, "/p/p1/volumes", two)
  await page.route(`${API}/project/p1/resource?type=SERVER*`, (route) => {
    const req = route.request()
    const params = new URL(req.url()).searchParams
    if (req.method() !== "POST" || !params.has("limit")) return route.fallback()
    const at = params.get("location")
    if (!at) return route.fallback()
    const next = params.has("after")
    const server = row(at, "SERVER", next ? "102" : "101", { server: { name: `${next ? "db" : "web"}-${at}` } })
    return route.fulfill({ headers: CORS, json: { data: [server], paging: next ? {} : { nextMarker: server.id } } })
  })
  await page.getByRole("link", { name: "Servers", exact: true }).click()
  await page.getByRole("button", { name: "Load more" }).click()
  await expect(page.getByText("db-a").first()).toBeVisible()
  await choose(page, "b")
  await expect(page.getByText("web-b").first()).toBeVisible()
  await choose(page, "a")
  await expect(page.getByText("web-a").first()).toBeVisible()
  await expect(page.getByText("db-a")).toHaveCount(0)
})

// Managed providers use the same region label in both places. Only their ids distinguish them.
const managed = (id: string) => [
  ["store", "rustfs", "BUCKET"], ["files", "truenas", "SHARE"], ["run", "sandbox", "SANDBOX"], ["reg", "registry", "REGISTRY"],
].map(([kind, provider, type]) => ({
  serviceId: `${kind}-${id}`, serviceName: `${kind}-${id}`, region: "common", location: id, provider, resourceTypes: [type],
}))
function managedAnswers(single = false): Record<string, unknown> {
  const entries = single ? [places[0], ...managed("a")] : [places[0], ...managed("a"),
    { ...places[1], counts: { BUCKET: 2, SHARE: 3, REGISTRY: 1, SANDBOX: 4, FUNCTION: 5 } }, ...managed("b")]
  const answers: Record<string, unknown> = {
    "/project/p1/resource-types": entries,
    "/project/p1/service": ["a", "b"].map((id) => ({ id: `run-${id}`, functions: { maxMemoryMi: id === "a" ? 512 : 1024 },
      sandboxTemplates: [{ name: `base-${id}` }], sandboxE2B: true })),
    "/init/p1": { menu: { items: Object.fromEntries(["object-store", "shares", "sandbox", "registry"].map((s) => [s, { enabled: true }])) } },
  }
  for (const at of single ? [""] : ["?location=a", "?location=b"]) {
    answers[`/project/p1/functions${at}`] = []
    answers[`/project/p1/registry${at}`] = { host: "images.example.org", prefix: "p1", state: "READY", quotaGiB: 10 }
    answers[`/project/p1/registry/repositories${at}${at ? "&" : "?"}limit=50`] = at.endsWith("b") ? ["app", "worker"] : []
    answers[`/project/p1/registry/tokens${at}`] = []
    answers[`/project/p1/sandbox-api-keys${at}`] = []
  }
  return answers
}

const managedPages = [
  ["object-storage", "Create bucket", "store", "resource?type=BUCKET&limit=50", "a", 2],
  ["file-shares", "Create share", "files", "resource?type=SHARE", "a", 3],
  ["sandboxes", "New sandbox", "run", "resource?type=SANDBOX", "run-a", 4],
  ["functions", "New function", "run", "functions", "", 5],
  ["registry", "New access token", "reg", "registry/repositories?limit=50", "", 2],
] as const

for (const [path, button, provider, request, originalService, count] of managedPages) {
  for (const single of [false, true]) test(`${path}: ${single ? "one location preserves requests" : "list and create follow the location"}`, async ({ page }) => {
    const seen: string[] = []
    const writes: string[] = []
    page.on("request", (r) => {
      if (r.method() !== "OPTIONS" && r.url().startsWith(`${API}/project/p1/`)) {
        const url = r.url().slice(`${API}/project/p1/`.length)
        seen.push(`${url}:${r.headers()["x-service-id"] ?? ""}`)
        if (r.method() === "POST" && ["cloud", "functions", "registry/tokens"].includes(url)) {
          writes.push([url, r.headers()["x-service-id"], r.headers()["x-region-id"]].join(":"))
        }
      }
    })
    const sent = await open(page, `/p/p1/${path}`, managedAnswers(single))
    const id = single ? "a" : "b"
    if (!single) {
      await page.getByRole("button", { name: `${count} in City b` }).click()
      await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
    }
    if (path === "registry") {
      await expect(page.getByText(single ? "No repositories yet" : "app", { exact: true })).toBeVisible()
      await page.getByRole("tab", { name: "Access tokens" }).click()
      await expect(page.getByText("No access tokens", { exact: true })).toBeVisible()
    }
    await page.getByRole("button", { name: button }).first().click()
    const dialog = page.getByRole("dialog")
    await expect(dialog).toBeVisible()
    await page.evaluate(() => localStorage.setItem("project-location:p1", "a"))
    if (path === "sandboxes") {
      await dialog.getByRole("combobox", { name: "Template" }).click()
      await expect(page.getByRole("option")).toHaveText([`base-${id}`])
      await page.getByRole("option").click()
    } else {
      await dialog.getByLabel(path === "object-storage" ? "Bucket name" : "Name", { exact: true }).fill("testapp")
      if (path === "functions") {
        await expect(dialog).toContainText(`${single ? 512 : 1024} MiB;`)
        await dialog.getByLabel("Image", { exact: true }).fill("images.example.org/app:1")
      }
      if (path === "object-storage") await expect(dialog.getByRole("combobox")).toHaveCount(0)
    }
    await dialog.getByRole("button", { name: /^(Create( bucket| token| function)?|Start sandbox)$/ }).click()
    await expect.poll(() => sent.length).toBe(1)
    expect(sent[0].service).toBe(single && path === "registry" ? "" : `${provider}-${id}`)
    if (single) {
      await expect(placeButton(page)).toHaveCount(0)
      expect(seen).toContain(`${request}:${originalService}`)
      expect(writes).toEqual([path === "registry" ? "registry/tokens::" : path === "functions" ? "functions:run-a:" : `cloud:${provider}-a:common`])
      expect(seen.filter((url) => url.includes("location="))).toEqual([])
      if (path === "registry") expect(seen).toEqual(expect.arrayContaining(["registry:", "registry/tokens:"]))
    } else {
      const lists = seen.filter((url) => url.startsWith(request.split("?")[0] + "?") || url === `${request}:${originalService}`)
      expect(lists.some((url) => url.includes("location=b"))).toBe(true)
      expect(lists.every((url) => url.includes("location="))).toBe(true)
      if (path === "registry") expect(seen).toEqual(expect.arrayContaining(["registry?location=b:reg-b", "registry/tokens?location=b:"]))
    }
  })
}

test("two stores in the same location stay distinct, including on a bucket link", async ({ page }) => {
  const answers = managedAnswers()
  const second = { ...managed("b")[0], serviceId: "second", serviceName: "Backup" }
  answers["/project/p1/resource-types"] = [...answers["/project/p1/resource-types"] as object[], second]
  answers["/project/p1/cloud/archive"] = { ...row("second", "BUCKET", "archive", { bucketName: "archive" }), region: "common" }
  const sent = await open(page, "/p/p1/object-storage", answers)
  await choose(page, "b")
  await page.getByRole("button", { name: "Create bucket" }).first().click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox").click()
  await expect(page.getByRole("option")).toHaveText([/store-b/, /Backup/])
  await page.getByRole("option", { name: /Backup/ }).click()
  await dialog.getByLabel("Bucket name").fill("archive")
  const dismissed = page.waitForEvent("dialog").then((prompt) => prompt.dismiss())
  await page.goBack()
  await dismissed
  await dialog.getByRole("button", { name: "Create bucket" }).click()
  await expect.poll(() => sent[0]?.service).toBe("second")
  const action = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith("/cloud/archive/action"))
  await page.goto("/p/p1/object-storage/archive?location=a")
  await expect(placeButton(page)).toHaveAccessibleName("Location: City b")
  expect((await action).headers()["x-service-id"]).toBe("second")
})

test("without new offerings, sandbox and function rows are still listed", async ({ page }) => {
  const answers = managedAnswers()
  answers["/project/p1/resource-types"] = [places[0], { ...places[1], counts: { SANDBOX: 1, FUNCTION: 1 } }]
  answers["/project/p1/service"] = []
  answers["/project/p1/resource?type=SANDBOX&location=b"] = [row("off", "SANDBOX", "box", { name: "retained-box", status: "RUNNING" })]
  answers["/project/p1/functions?location=b"] = [{ id: "f", name: "retained-app", serviceId: "off", status: "IDLE" }]
  await open(page, "/p/p1/sandboxes?location=b", answers)
  await expect(page.getByText("retained-box")).toBeVisible()
  await expect(page.getByRole("button", { name: "New sandbox" })).toBeDisabled()
  await page.getByRole("link", { name: "Functions", exact: true }).click()
  await expect(page.getByText("retained-app", { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "New function" })).toBeDisabled()
  await choose(page, "a")
  await expect(page.getByRole("link", { name: "Functions", exact: true })).toHaveCount(0)
})

test("a second sandbox provider supplies its own limits and actions even when it is not the default", async ({ page }) => {
  const answers = managedAnswers()
  const other = { ...managed("b")[2], serviceId: "other", serviceName: "Other" }
  answers["/project/p1/resource-types"] = [...answers["/project/p1/resource-types"] as object[], other]
  answers["/project/p1/service"] = [...answers["/project/p1/service"] as object[], {
    id: "other", sandboxLimits: { maxTimeoutSeconds: 120 }, functions: { maxMemoryMi: 2048 }, sandboxTemplates: [{ name: "base-other" }],
  }]
  const box = row("other", "SANDBOX", "box", { name: "my-box", status: "RUNNING" })
  answers["/project/p1/resource?type=SANDBOX&location=b"] = [box]
  answers["/project/p1/functions?location=b"] = [{ id: "f", name: "app", serviceId: "other", status: "IDLE", image: "images.example.org/app:1" }]
  const sent = await open(page, "/p/p1/sandboxes?location=b", answers)
  await page.getByRole("button", { name: "Actions for my-box" }).click()
  const extend = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith(`/${box.id}/action`))
  await page.getByRole("menuitem", { name: "Extend by 1 hour" }).click()
  expect((await extend).headers()["x-service-id"]).toBe("other")
  expect((await extend).postDataJSON().data.timeoutSeconds).toBe(120)
  await page.getByRole("link", { name: "Functions", exact: true }).click()
  await page.getByRole("button", { name: "Actions for app" }).click()
  await page.getByRole("menuitem", { name: "Deploy new version" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("2048 MiB;")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("combobox", { name: "Provider" }).click()
  await expect(page.getByRole("option")).toHaveText([/run-b/, /Other/])
  await page.getByRole("option", { name: /Other/ }).click()
  await page.getByRole("button", { name: "New function" }).click()
  await dialog.getByLabel("Name", { exact: true }).fill("testapp")
  await dialog.getByLabel("Image", { exact: true }).fill("images.example.org/app:1")
  await dialog.getByRole("button", { name: "Create function" }).click()
  await expect.poll(() => sent[0]?.service).toBe("other")
})

test("repository totals include both registries elsewhere before billing has counted them", async ({ page }) => {
  const answers = managedAnswers()
  answers["/project/p1/resource-types"] = [...places, ...managed("a"), ...managed("b"), { ...managed("b")[3], serviceId: "other" }]
  const services: string[] = []
  page.on("request", (r) => {
    if (r.method() === "GET" && r.url().includes("/registry/repositories?location=b")) services.push(r.headers()["x-service-id"])
  })
  await open(page, "/p/p1/registry?location=a", answers)
  await expect(page.getByRole("button", { name: "4 in City b" })).toBeVisible()
  expect(services.sort()).toEqual(["other", "reg-b"])
})

for (const disabled of [false, true]) test(`two registries without a location switch: ${disabled ? "name the only enabled one" : "choose the second"}`, async ({ page }) => {
  const answers = managedAnswers(true)
  const other = { ...managed("a")[3], serviceId: "other", serviceName: "Other" }
  if (!disabled) answers["/project/p1/resource-types"] = [places[0], ...managed("a"), other]
  answers["/project/p1/service"] = [{ id: "reg-a", provider: "registry" }, { id: "other", provider: "registry", status: disabled ? "DISABLED" : "PUBLIC" }]
  const sent = await open(page, "/p/p1/registry", answers)
  await expect(page.getByText("No repositories yet")).toBeVisible()
  await expect(placeButton(page)).toHaveCount(0)
  const picker = page.getByRole("combobox", { name: "Provider" })
  if (disabled) await expect(picker).toHaveCount(0)
  else {
    await picker.click()
    const info = page.waitForRequest((r) => r.method() === "GET" && r.url().endsWith("/registry"))
    await page.getByRole("option", { name: /Other/ }).click()
    expect((await info).headers()["x-service-id"]).toBe("other")
  }
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await page.getByRole("button", { name: "New access token" }).click()
  await page.getByLabel("Name", { exact: true }).fill("testapp")
  await page.getByRole("button", { name: "Create token" }).click()
  await expect.poll(() => sent[0]?.service).toBe(disabled ? "reg-a" : "other")
})

test("a token issued before its registry was disabled can still be revoked", async ({ page }) => {
  const answers = managedAnswers(true)
  answers["/project/p1/service"] = [
    { id: "reg-a", name: "Main", provider: "registry" },
    { id: "other", name: "Archive", provider: "registry", status: "DISABLED" },
  ]
  const path = "/project/p1/registry/tokens"
  const current = { id: "new", registryId: "reg-a", name: "runner", hint: "new", push: false, createdAt: "2026-01-01T00:00:00Z" }
  const detached = { ...current, id: "previous", registryId: "former-registry", hint: "previous" }
  answers[path] = [current, detached, { ...current, id: "old", registryId: "other", hint: "old" }]
  answers[`${path}/old?serviceId=other`] = {}
  await open(page, "/p/p1/registry", answers)
  await expect(page.getByText("No repositories yet")).toBeVisible()
  const list = page.waitForRequest((r) => r.method() === "GET" && r.url().endsWith(path))
  await page.getByRole("tab", { name: "Access tokens" }).click()
  expect((await list).headers()["x-service-id"]).toBeUndefined()
  const old = page.getByRole("row").filter({ hasText: "Archive" })
  await old.getByRole("button", { name: /Revoke/ }).click()
  await expect(page.getByRole("dialog")).toContainText("Archive")
  answers[path] = [current, detached]
  const revoked = page.waitForRequest((r) => r.method() === "DELETE")
  await page.getByRole("button", { name: "Revoke", exact: true }).click()
  expect((await revoked).url()).toBe(`${API}${path}/old?serviceId=other`)
  await expect(old).toHaveCount(0)
  await expect(page.getByRole("row").filter({ hasText: "Main" })).toBeVisible()
  await expect(page.getByRole("row").filter({ hasText: "former-registry" })).toBeVisible()
})

test("a detached registry still has a storage row: a 404 for its images does not hide its tokens", async ({ page }) => {
  const answers = managedAnswers()
  answers["/init/p1"] = { menu: { items: { registry: { enabled: true } }, retainedRegistryTokens: true } }
  answers["/project/p1/resource-types"] = [places[0], ...managed("a"), { ...places[1], counts: { REGISTRY: 1 } }]
  delete answers["/project/p1/registry?location=b"]
  answers["/project/p1/registry/tokens?location=b"] = [
    { id: "old", registryId: "former-registry", name: "runner", hint: "old", push: false, createdAt: "2026-01-01T00:00:00Z" },
  ]
  const info = page.waitForResponse((r) => r.url().endsWith("/registry?location=b") && r.status() === 404)
  await open(page, "/p/p1/registry?location=b", answers)
  await info
  await expect(page.getByRole("button", { name: /Revoke access token runner/ })).toBeVisible()
  await expect(page.getByRole("button", { name: /New access token|Use in cluster/ })).toHaveCount(0)
  await choose(page, "a")
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByRole("button", { name: "New access token" })).toBeVisible()
})

test("registry lists, tags and cluster access use the chosen provider, not the first registry", async ({ page }) => {
  const answers = managedAnswers()
  const other = { ...managed("b")[3], serviceId: "other", serviceName: "Other" }
  const providers = places.map(({ location }) => ({ serviceId: `k8s-${location}`, location, provider: "kamaji", resourceTypes: ["KUBERNETES_CLUSTER"] }))
  answers["/project/p1/resource-types"] = [...answers["/project/p1/resource-types"] as object[], other, ...providers]
  answers["/project/p1/registry/tags?repository=app&location=b"] = [{ name: "v1", digest: "one" }]
  const clusters = providers.map(({ serviceId }) => row(serviceId, "KUBERNETES_CLUSTER", "pc-1", { cluster: { name: "prod" } }))
  // A closed provider is still attached but no longer appears in resource-types.
  answers["/project/p1/service"] = [...answers["/project/p1/service"] as object[], { id: "closed", provider: "kamaji", location: "b" }]
  answers["/project/p1/resource?type=KUBERNETES_CLUSTER"] = [...clusters,
    { ...row("closed", "KUBERNETES_CLUSTER", "pc-2", { cluster: { name: "existing" } }), region: "common" }]
  const sent = await open(page, "/p/p1/registry?location=b", answers)
  await page.getByRole("combobox", { name: "Provider" }).click()
  const otherList = page.waitForRequest((r) => r.url().includes("/repositories?location=b") && r.headers()["x-service-id"] === "other")
  await page.getByRole("option", { name: /Other/ }).click()
  await otherList
  const tags = page.waitForRequest((r) => r.method() === "GET" && r.url().includes("/registry/tags"))
  await page.getByRole("button", { name: "app", exact: true }).click()
  await expect(page.getByRole("heading", { name: "v1" })).toBeVisible()
  expect((await tags).headers()["x-service-id"]).toBe("other")
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await page.getByRole("button", { name: "Use in cluster" }).click()
  await page.getByRole("button", { name: "Other ways: a pull Secret in a namespace" }).click()
  const picker = page.getByLabel("Cluster", { exact: true })
  await expect(picker).toBeEnabled()
  await picker.click()
  await expect(page.getByRole("option", { name: /prod .*City b/ })).toBeVisible()
  await expect(page.getByRole("option", { name: /existing .*City b/ })).toBeVisible()
  await page.getByRole("option", { name: /prod .*City a/ }).click()
  await page.getByRole("button", { name: "Give access" }).click()
  await expect.poll(() => sent[0]).toEqual({ path: "/project/p1/registry/cluster-access", service: "other", body: { clusterId: clusters[0].id, namespace: "default" } })
})

test("a registry with retained rows but no offering cannot create an access token elsewhere", async ({ page }) => {
  const answers = managedAnswers()
  answers["/project/p1/resource-types"] = [places[0], ...managed("a"), { ...places[1], counts: { REGISTRY: 1 } }]
  const total = page.waitForRequest((r) => r.method() === "GET" && r.url().includes("/registry/repositories?location=b&limit=1"))
  await open(page, "/p/p1/registry?location=a", answers)
  expect((await total).headers()["x-service-id"]).toBeUndefined()
  await page.getByRole("button", { name: "2 in City b" }).click()
  await expect(page.getByRole("button", { name: "app", exact: true })).toBeVisible()
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByText("No access tokens", { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "New access token" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Use in cluster" })).toHaveCount(0)
})

test("a location search result opens the bucket's own store", async ({ page }) => {
  const answers = managedAnswers()
  answers["/search/p1"] = [{ type: "BUCKET", data: { id: "archive", name: "archive", serviceId: "store-b" } }]
  answers["/project/p1/cloud/archive"] = { ...row("store-b", "BUCKET", "archive", { bucketName: "archive" }), region: "common" }
  await open(page, "/p/p1/file-shares?location=a", answers)
  await expect(placeButton(page)).toHaveAccessibleName("Location: City a")
  await page.keyboard.press("Control+k")
  await page.getByRole("option", { name: /archive.*City b/ }).click()
  await expect(page).toHaveURL(/object-storage\/archive\?location=b$/)
  await expect(page.getByText("This bucket is empty")).toBeVisible()
})

test("a function's image picker reads repositories and tags from its own location", async ({ page }) => {
  const answers = managedAnswers()
  answers["/project/p1/registry?location=b"] = { host: "images.example.org", prefix: "p1", functions: true }
  answers["/project/p1/registry/tags?repository=app&location=b"] = [{ name: "v1", digest: "one" }]
  await open(page, "/p/p1/functions?location=b", answers)
  await page.getByRole("button", { name: "New function" }).first().click()
  await page.getByRole("combobox", { name: "Repository" }).click()
  await page.getByRole("option", { name: "app" }).click()
  await page.getByRole("combobox", { name: "Tag" }).click()
  await page.getByRole("option", { name: "v1" }).click()
  await expect(page.getByLabel("Image", { exact: true })).toHaveValue("images.example.org/p1/app:v1")
})

test("listing registries does not change a storage-only project's default scope", async ({ page }) => {
  const [store, , , registry] = managed("a")
  const request = page.waitForRequest((r) => r.method() === "POST" && r.url().includes("/resource?type=BUCKET"))
  await open(page, "/p/p1/object-storage", { "/project/p1/resource-types": [registry, store] })
  expect((await request).headers()["x-service-id"]).toBe("store-a")
})

for (const retained of [true, false]) {
  test(`disabled sandbox provider keeps template history and reasons (retained sandbox: ${retained})`, async ({ page }) => {
    const answers = managedAnswers()
    answers["/project/p1/resource-types"] = [places[0], ...managed("a"), { ...places[1], counts: { SANDBOX: retained ? 1 : 0 } }]
    answers["/project/p1/service"] = [
      { id: "run-a", location: "a", sandboxE2B: true },
      { id: "run-b", location: "b", status: "DISABLED", sandboxE2B: true, sandboxTemplates: [{ name: "base" }] },
    ]
    if (retained) answers["/project/p1/resource?type=SANDBOX&location=b"] = [row("run-b", "SANDBOX", "box", { name: "retained-box", status: "RUNNING" })]
    answers["/project/p1/sandbox-templates?location=b"] = [{ id: "tpl", name: "sample", serviceId: "run-b", builds: [], ready: true }]
    const reason = { code: "provider_disabled", message: "This location takes no new work now." }
    answers["/project/p1/sandbox-templates/capabilities"] = {
      importEnabled: false, importReason: reason, buildEnabled: false, buildReason: reason, snapshotCaptureEnabled: false, snapshotCaptureReason: reason,
    }
    await open(page, "/p/p1/sandboxes?location=b", answers)
    if (retained) await expect(page.getByText("retained-box")).toBeVisible()
    await expect(page.getByRole("button", { name: "New sandbox" })).toBeDisabled()
    const caps = page.waitForRequest((r) => r.method() === "GET" && r.url().endsWith("/sandbox-templates/capabilities"))
    await page.getByRole("tab", { name: "Templates" }).click({ timeout: 5000 })
    expect((await caps).headers()["x-service-id"]).toBe("run-b")
    await expect(page.getByText(reason.message, { exact: false })).toHaveText(`Build, Import, Snapshot: ${reason.message}`)
    await expect(page.getByRole("button", { name: "Import image digest" })).toBeDisabled()
    await page.getByRole("button", { name: "Actions for sample" }).click()
    await expect(page.getByRole("menuitem", { name: "New build" })).toBeDisabled()
    await expect(page.getByRole("menuitem", { name: "Builds and logs" })).toBeEnabled()
  })
}

test("a disabled template does not borrow a live provider's build settings without a location switch", async ({ page }) => {
  const answers = managedAnswers(true)
  answers["/project/p1/service"] = [{ id: "run-a", sandboxE2B: true }, { id: "off", status: "DISABLED", sandboxE2B: true }]
  answers["/project/p1/sandbox-templates"] = [{ id: "tpl", name: "sample", serviceId: "off", builds: [], ready: true }]
  await open(page, "/p/p1/sandboxes", answers)
  await page.route(`${API}/project/p1/sandbox-templates/capabilities`, (route) => {
    const live = route.request().headers()["x-service-id"] === "run-a"
    return route.fulfill({ headers: CORS, json: { data: {
      importEnabled: live, buildEnabled: live, runtime: { cpu: 1, memoryGiB: 2 }, build: { cpu: 2 },
      buildReason: live ? undefined : { code: "provider_disabled", message: "This location takes no new work now." },
    } } })
  })
  await page.getByRole("tab", { name: "Templates" }).click()
  await expect(page.getByRole("button", { name: "Import image digest" })).toBeEnabled()
  await page.getByRole("button", { name: "Actions for sample" }).click()
  await page.getByRole("menuitem", { name: "New build" }).click()
  await expect(page.getByRole("dialog")).toContainText("This location takes no new work now.")
  await expect(page.getByLabel("New template name", { exact: true })).toBeDisabled()
})

test("templates stay visible when only the second sandbox provider supports E2B", async ({ page }) => {
  const answers = managedAnswers()
  const other = { ...managed("b")[2], serviceId: "other", serviceName: "Other" }
  answers["/project/p1/resource-types"] = [...answers["/project/p1/resource-types"] as object[], other]
  answers["/project/p1/service"] = [{ id: "run-b" }, { id: "other", sandboxE2B: true }]
  answers["/project/p1/sandbox-templates?location=b"] = [{ id: "tpl", name: "sample", serviceId: "other", builds: [], ready: true }]
  const sent = await open(page, "/p/p1/sandboxes?location=b", answers)
  await page.route(`${API}/project/p1/sandbox-templates/capabilities`, (route) => route.fulfill({
    headers: CORS, json: { data: { importEnabled: true, runtime: { cpu: 1, memoryGiB: 2, maxCpu: 4, maxMemoryGiB: 8 }, build: { cpu: 2 } } },
  }))
  await page.getByRole("tab", { name: "Templates" }).click()
  const importButton = page.getByRole("button", { name: "Import image digest" })
  await page.getByRole("button", { name: "Actions for sample" }).click()
  const caps = page.waitForRequest((r) => r.method() === "GET" && r.url().endsWith("/sandbox-templates/capabilities"))
  await page.getByRole("menuitem", { name: "New build" }).click()
  expect((await caps).headers()["x-service-id"]).toBe("other")
  await expect(page.getByLabel("Builder vCPU")).toHaveValue("2")
  await page.getByRole("button", { name: "Cancel" }).click()
  await expect(importButton).toBeDisabled()
  await expect(page.getByText("Choose a provider that supports E2B to import an image.")).toBeVisible()
  await page.getByRole("combobox", { name: "Provider" }).click()
  await page.getByRole("option", { name: /Other/ }).click()
  await importButton.click()
  await page.getByLabel("Image digest", { exact: true }).fill(`ghcr.io/acme/app@sha256:${"a".repeat(64)}`)
  await page.getByLabel("Template name").fill("app")
  await page.getByRole("dialog").getByRole("button", { name: "Import image" }).click()
  await expect.poll(() => sent[0]?.service).toBe("other")
})

test("a template takes preparation settings from the provider of the row", async ({ page }) => {
  const answers = managedAnswers()
  const other = { ...managed("b")[2], serviceId: "other" }
  answers["/project/p1/resource-types"] = [...answers["/project/p1/resource-types"] as object[], other]
  answers["/project/p1/sandbox-templates?location=b"] = [{ id: "tpl", name: "sample", serviceId: "other", builds: [], ready: true }]
  answers["/project/p1/sandbox-templates/tpl/prepare"] = { enabled: true, pulled: 1, total: 2 }
  await open(page, "/p/p1/sandboxes?location=b", answers)
  await page.route(`${API}/project/p1/sandbox-templates/capabilities`, (route) => route.fulfill({
    headers: CORS, json: { data: { warmingEnabled: route.request().headers()["x-service-id"] === "other" } },
  }))
  await page.getByRole("tab", { name: "Templates" }).click()
  await page.getByRole("button", { name: "Actions for sample" }).click()
  await page.getByRole("menuitem", { name: "Prepare" }).click()
  await expect(page.getByText("Coverage: 1/2 nodes")).toBeVisible()
})

test("a load balancer refresh does not replace a draft's original null lists", async ({ page }) => {
  await page.clock.install()
  const path = "/project/p1/cloud/load_balancer-b-lb-1"
  const before = { listeners: null, pools: [{ name: "web", protocol: "tcp", algorithm: "roundrobin", members: null }] }
  const lb = { name: "edge", ha: true, status: "ACTIVE", privateIp: "192.0.2.12", ...before }
  const answers = { [path]: row("b", "LOAD_BALANCER", "lb-1", { loadbalancer: lb }) }
  await open(page, "/p/p1/load-balancers/load_balancer-b-lb-1", answers)
  await expect(page.getByRole("heading", { name: "edge" })).toBeVisible()
  await page.getByRole("button", { name: "Add listener" }).click()
  const port = page.getByLabel("Listener port")
  await port.fill("8080")
  Object.assign(lb, { statusMessage: "Refreshed", listeners: [{ port: 443, pool: "web" }], pools: [{ name: "web", protocol: "tcp", members: [] }] })
  await page.clock.fastForward(16_000)
  await expect(page.getByTestId("lb-status-message")).toHaveText("Refreshed")
  const message = "The load balancer configuration changed."
  const writes: unknown[] = []
  await page.route(`${API}${path}/action`, (route) => {
    const r = route.request()
    if (r.method() !== "POST" || r.postDataJSON().action !== "UPDATE_CONFIG") return route.fallback()
    writes.push(r.postDataJSON().data.expected)
    return route.fulfill({ status: 409, headers: CORS, json: { errors: { code: 409, message } } })
  })
  await page.getByRole("button", { name: "Save configuration" }).click()
  await expect(page.getByText(message)).toBeVisible()
  await expect(port).toHaveValue("8080")
  expect(writes).toEqual([before])
})
