import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// Lists are tables of fixed columns: nothing in a cell may be drawn over the next one, at the narrowest width that
// shows the table (narrower windows get cards). On the production build; the session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }

test.use({ viewport: { width: 1280, height: 800 } })

async function open(page: Page, path: string, provider: string, answers: Record<string, unknown>) {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  const lists: Record<string, unknown> = {
    "/user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "/project": [{ id: "p1", name: "p1", status: "ENABLED", services: [at] }],
    "/project/p1": { id: "p1", name: "p1", status: "ENABLED", services: [at] },
    "/init/p1": MAY_ALL,
    "/project/p1/service": [{ id: "svc", type: "CLOUD", status: "PUBLIC", provider, kubernetesVersions: ["1.35.11"] }],
    "/project/p1/resource-types": [{ ...at, provider, resourceTypes: ["SERVER", "KUBERNETES_CLUSTER", "SHARE", "DNS_ZONE"] }],
    ...answers,
  }
  await page.route(`${API}/**`, (route) => {
    const url = route.request().url().slice(API.length)
    const data = lists[url] ?? lists[/[?&]type=(\w+)/.exec(url)?.[1] ?? url.split("?")[0]]
    if (route.request().method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    return data ? route.fulfill({ headers: CORS, json: { data } }) : route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto(path)
}

// The cells of the table that draw outside of themselves, or whose text leaves its button or badge, on any side.
async function outside(page: Page, row: RegExp) {
  const table = page.locator('[data-slot="data-table-desktop"]')
  await expect(table.getByRole("row", { name: row })).toBeVisible()
  await page.evaluate(() => document.fonts.ready)
  return table.locator("th, td").evaluateAll((all) => all.flatMap((cell) => {
    const leaves = (r: DOMRect, box: DOMRect) => r.left < box.left - 1 || r.right > box.right + 1 || r.top < box.top - 1 || r.bottom > box.bottom + 1
    const edge = cell.getBoundingClientRect(), marks = [...cell.querySelectorAll("button, a, svg, [data-slot=badge]")]
    const found = marks.some((e) => leaves(e.getBoundingClientRect(), edge)), nodes = document.createTreeWalker(cell, NodeFilter.SHOW_TEXT)
    for (let n = nodes.nextNode(); n; n = nodes.nextNode()) {
      let cut = n.parentElement!
      if (cut.closest(".sr-only")) continue
      while (cut !== cell && getComputedStyle(cut).textOverflow !== "ellipsis") cut = cut.parentElement!
      const text = document.createRange()
      text.selectNodeContents(n)
      const box = n.parentElement!.closest("button, [data-slot=badge], td, th")!.getBoundingClientRect()
      // Text that ends in dots takes the room of the element that cuts it.
      if ((cut === cell ? [...text.getClientRects()] : [cut.getBoundingClientRect()]).some((r) => leaves(r, box))) return [cell.textContent]
    }
    return found ? [cell.textContent] : []
  }))
}

const resource = (type: string, data: object) => [{ id: "x1", ...at, projectId: "p1", externalId: "pc-x-1", type, createdAt: "2026-01-01T00:00:00Z", data }]

test("servers: a long flavor and every address stay in their columns", async ({ page }) => {
  await open(page, "/p/p1/servers", "proxmox", { SERVER: resource("SERVER", { server: {
    name: "orders", status: "ACTIVE", flavor: { name: "memory-optimized-extra-large-32", vcpus: 32, ram: 262144 },
    addresses: { public: [{ addr: "203.0.113.200" }, { addr: "2001:db8:1111:2222:3333:4444:5555:6666" }], "vm-network": [{ addr: "192.168.100.200" }] },
  } }) })
  expect(await outside(page, /orders/)).toEqual([])
  // An IPv4 address is not cut in two to make room for the mark beside it.
  const address = page.getByRole("cell", { name: /203\.0\.113\.200/ }).locator("span").filter({ hasText: "203.0.113.200" }).first()
  expect(await address.evaluate((e) => {
    const r = document.createRange()
    r.selectNodeContents(e.firstChild!)
    return r.getClientRects().length
  })).toBe(1)
})

test("Kubernetes: the version and its upgrade mark stay in their column", async ({ page }) => {
  await open(page, "/p/p1/kubernetes", "kamaji", { KUBERNETES_CLUSTER: resource("KUBERNETES_CLUSTER", { cluster: {
    id: "pc-x-1", name: "prod", version: "1.35.10", status: "READY", sync_status: "Synced", endpoint: "10.0.0.5:6443", node_groups: [], attention: { reason: "x" },
  } }) })
  await expect(page.getByRole("cell", { name: "1.35.10 Upgrade available" })).toBeVisible()
  expect(await outside(page, /prod/)).toEqual([])
})

test("the buttons at the end of a row stay in their column", async ({ page }) => {
  const cert = { id: "c1", name: "shop", subject: "CN=shop.example.com", issuer: "CN=ca", dnsNames: ["shop.example.com"], notBefore: "2026-01-01T00:00:00Z", notAfter: "2036-01-01T00:00:00Z", fingerprint: "ab".repeat(32), keyType: "ECDSA P-256", chainLength: 1, usedBy: [] }
  await open(page, "/p/p1/certificates", "proxmox", {
    "/project/p1/certificates": [cert],
    SHARE: resource("SHARE", { share: { name: "media", protocol: "NFS", sizeBytes: 2 ** 40, usedBytes: 2 ** 30 } }),
    DNS_ZONE: resource("DNS_ZONE", { zone: { name: "shop.example.com.", nameservers: ["ns1.example.com.", "ns2.example.com."] } }),
  })
  expect(await outside(page, /shop/)).toEqual([])
  await page.goto("/p/p1/file-shares")
  expect(await outside(page, /media/)).toEqual([])
  await page.goto("/p/p1/dns")
  expect(await outside(page, /shop/)).toEqual([])
})

const shown = (page: Page) => page.locator('[data-slot="data-table-desktop"]')

// The VMs of load balancers are not in the list, and a page of the API can hold nothing else. The older servers are behind it.
test("servers: a first page of load balancers alone leads on to the older servers", async ({ page }) => {
  const vm = (id: string, server: object) => ({ id, ...at, projectId: "p1", externalId: id, type: "SERVER", createdAt: "2026-01-01T00:00:00Z", data: { server: { status: "ACTIVE", ...server } } })
  await open(page, "/", "proxmox", {})
  await page.route(`${API}/project/p1/resource?type=SERVER*`, (route) => {
    if (route.request().method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    return route.fulfill({ headers: CORS, json: route.request().url().includes("after=m1")
      ? { data: [vm("v1", { name: "orders" })], paging: {} }
      : { data: Array.from({ length: 50 }, (_, i) => vm(`lb${i}`, { name: `lb-${i}`, loadBalancerId: "l1" })), paging: { nextMarker: "m1" } } })
  })
  await page.goto("/p/p1/servers")
  const more = page.getByRole("button", { name: "Load more" })
  await expect(more).toBeVisible()
  await expect(page.getByText("No servers yet")).toHaveCount(0)
  await more.click()
  await expect(shown(page).getByRole("row", { name: /orders/ })).toBeVisible()
  await expect(page.getByText("1 server loaded · end")).toBeVisible()
})

// The menu has every kind of resource of the site. A project that none of its providers makes one for says whom to ask.
for (const [path, button] of [["object-storage", "Create bucket"], ["file-shares", "Create share"]]) {
  test(`${path}: a project without a provider for it says whom to ask`, async ({ page }) => {
    await open(page, `/p/p1/${path}`, "proxmox", {
      "/project/p1/resource-types": [{ ...at, provider: "proxmox", resourceTypes: ["SERVER"] }], BUCKET: [], SHARE: [],
    })
    await expect(page.getByText("This project has no provider for this yet. Ask your platform operator to attach one.")).toBeVisible()
    await expect(page.getByRole("button", { name: button })).toHaveCount(1) // the one of the page's head
    await expect(page.getByRole("button", { name: button })).toBeDisabled()
  })
}

test("a project whose deletion waits for uploads says so in its row", async ({ page }) => {
  const wait = { reason: "REGISTRY_UPLOADS", message: "Waits for images that may still be being uploaded to the container registry: up to half an hour.", until: new Date(Date.now() + 1500e3).toISOString() }
  await open(page, "/p/p1/org/projects", "proxmox", {
    "/project": [{ id: "p1", name: "p1", status: "ENABLED", services: [at] }, { id: "p2", name: "leaving", status: "DELETE_IN_PROGRESS", services: [at], deletionWait: wait }],
  })
  const row = page.locator('[data-slot="data-table-desktop"]').getByRole("row", { name: /leaving/ })
  await expect(row).toContainText("up to half an hour. Nothing is charged meanwhile.")
  await expect(row.locator('[lang="vi"]')).toContainText("nửa giờ")
  expect(await outside(page, /leaving/)).toEqual([])
})
