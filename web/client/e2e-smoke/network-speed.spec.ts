import { expect, test, type Page } from "@playwright/test"
import { fmtMbps } from "../src/lib/format.ts"

// The network speed the operator set, where a customer chooses a flavor and on their server, on the production build; and the
// same pages of a site that has none, which say nothing of it. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const k8s = { serviceId: "svc", region: "r1" }, compute = { serviceId: "pve", region: "r1" }
const metric = { used: 0, reserved: 0, limit: -1 }

// limited: whether the operator has given the flavors a speed.
async function serve(page: Page, limited: boolean) {
  const speed = (networkMbps: number) => (limited ? { networkMbps } : {})
  const flavors = [["small", 100], ["big", 2500]].map(([id, mbps]) => ({ externalId: id, data: { id, name: id, vcpus: 2, ram: 4096, disk: 20, ...speed(mbps as number) } }))
  // data.pveNetworkSpeed is for the platform: no page shows it.
  const server = { id: "s1", type: "SERVER", ...compute, projectId: "p1", externalId: "101", data: { pveNetworkSpeed: "mixed", server: { name: "web", status: "ACTIVE", flavor: { original_name: "small", vcpus: 2, ram: 4096, extra_specs: {} }, ...speed(1000) } } }
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [k8s, compute], publicNetworksVisible: true }
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), url = request.url().slice(API.length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (url === "/groups/images") return ok({ imageGroups: [], imageCategories: [] })
    if (url === "/flavor-categories") return ok([])
    if (url === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (url === "/project") return ok([project])
    if (url === "/project/p1") return ok(project)
    if (url === "/init/p1") return ok({ features: {}, currentUserPermissions: ["project:cloud_resource:read", "project:cloud_resource:manage"] })
    if (url === "/project/p1/service") {
      return ok([
        { id: "svc", type: "CLOUD", provider: "kamaji", status: "PUBLIC", kubernetesVersions: ["1.36.3"] },
        { id: "pve", type: "CLOUD", provider: "proxmox", status: "PUBLIC" },
      ])
    }
    if (url === "/project/p1/resource-types") {
      return ok([{ ...k8s, provider: "kamaji", resourceTypes: ["KUBERNETES_CLUSTER"] }, { ...compute, provider: "proxmox", resourceTypes: ["SERVER", "NETWORK", "LOAD_BALANCER"] }])
    }
    if (url === "/project/p1/quota-usage") return ok({ ...compute, compute: { instances: metric, cores: metric, ramMb: metric }, storage: { gigabytes: metric, volumes: metric }, gpu: { limits: {}, usage: {}, usageAvailable: true }, warnings: [] })
    if (url === "/project/p1/public-networks") return ok([{ id: "inet", name: "Internet" }])
    if (url.split("&")[0] === "/project/p1/resource?type=SERVER") return ok([server])
    if (url.startsWith("/project/p1/resource?")) return ok([])
    if (url === "/project/p1/cloud/s1") return ok(server)
    if (url === "/project/p1/cloud/action") {
      const { action } = request.postDataJSON()
      return ok({ result: action === "LIST_FLAVORS" ? flavors : action === "LIST_VOLUME_TYPES" ? [{ name: "std", default: true }] : [] })
    }
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
}

test("a speed is written in Mbps, and from 1000 on in Gbps", () => {
  expect([1, 100, 999, 1000, 1500, 2500, 100000].map(fmtMbps)).toEqual(["1 Mbps", "100 Mbps", "999 Mbps", "1 Gbps", "1.5 Gbps", "2.5 Gbps", "100 Gbps"])
})

for (const limited of [true, false]) {
  test(`${limited ? "the speed is" : "without a speed nothing is"} shown where a flavor is chosen and on the server`, async ({ page }) => {
    await serve(page, limited)
    // Every text of the page, with what a dialog or an open list adds.
    const silent = async () => { if (!limited) await expect(page.locator("body")).not.toContainText(/[MG]bps|network speed|network up to/i) }
    const options = page.getByRole("option")

    await page.goto("/p/p1/servers/new")
    const small = page.getByRole("button", { name: /^small/ })
    await expect(small).toContainText("20 GiB root volume")
    if (limited) {
      await expect(small).toContainText("Network up to 100 Mbps")
      await expect(page.getByRole("button", { name: /^big/ })).toContainText("Network up to 2.5 Gbps")
    }
    await silent()

    await page.goto("/p/p1/servers/s1")
    await expect(page.getByText("VM ID")).toBeVisible()
    if (limited) {
      await expect(page.getByText("Network speed", { exact: true })).toBeVisible()
      await expect(page.getByText("Up to 1 Gbps in each direction")).toBeVisible()
    }
    await silent()
    await page.getByRole("button", { name: "More actions" }).click()
    await page.getByRole("menuitem", { name: "Resize" }).click()
    await page.getByRole("dialog").getByRole("combobox").click()
    await expect(options).toHaveText(limited ? ["small · 2 vCPU · 4 GiB · 100 Mbps", "big · 2 vCPU · 4 GiB · 2.5 Gbps"] : ["small · 2 vCPU · 4 GiB", "big · 2 vCPU · 4 GiB"])
    await silent()

    await page.goto("/p/p1/load-balancers")
    await page.getByRole("button", { name: "Create load balancer" }).first().click()
    await page.getByRole("dialog").getByRole("combobox", { name: "Size" }).click()
    await expect(options).toHaveText(limited ? ["small · 100 Mbps", "big · 2.5 Gbps"] : ["small", "big"])
    await silent()

    await page.goto("/p/p1/kubernetes")
    await page.getByRole("button", { name: "Create cluster" }).first().click()
    await page.getByRole("dialog").getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
    await expect(options).toHaveText(limited ? ["small 2 vCPU · 4 GiB RAM · 100 Mbps", "big 2 vCPU · 4 GiB RAM · 2.5 Gbps"] : ["small 2 vCPU · 4 GiB RAM", "big 2 vCPU · 4 GiB RAM"])
    await silent()
  })
}
