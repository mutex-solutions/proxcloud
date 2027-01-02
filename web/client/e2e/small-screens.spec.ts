import { expect, test, type Locator, type Page } from "@playwright/test"
import { MAY_ALL } from "../e2e-smoke/may-all.ts"

// Long names and narrow screens: nothing runs out of its dialog, its card or the page.
const project = "/p/prj-aurora"

// Opens a page of the project with answers of its own in front of the mock API ("METHOD /path" without the query).
async function open(page: Page, width: number, path: string, answers: Record<string, unknown> = {}) {
  await page.setViewportSize({ width, height: 900 })
  await page.goto("/p/prj-staging/databases")
  await expect(page.getByRole("heading", { name: "Databases", exact: true })).toBeVisible()
  await page.evaluate(async ({ path, answers }) => {
    const apiPath = "/src/lib/api.ts", routerPath = "/src/mocks/router.ts"
    const { setMockHandler } = await import(/* @vite-ignore */ apiPath)
    const { dispatch } = await import(/* @vite-ignore */ routerPath)
    setMockHandler(async (call: string, options: { method?: string }) => {
      const own = answers[`${options.method ?? "GET"} ${call.split("?")[0]}`]
      return own === undefined ? dispatch(call, options) : { data: structuredClone(own) }
    })
    history.pushState({}, "", path)
    dispatchEvent(new PopStateEvent("popstate"))
  }, { path, answers })
}
const overflow = (box: Locator) => box.evaluate((el) => el.scrollWidth - el.clientWidth)
const noPageOverflow = (page: Page) => expect.poll(() => overflow(page.locator("html"))).toBe(0)
const within = async (inner: Locator, outer: Locator) => {
  const [a, b] = [(await inner.boundingBox())!, (await outer.boundingBox())!]
  expect(a.x).toBeGreaterThanOrEqual(b.x)
  expect(a.x + a.width).toBeLessThanOrEqual(b.x + b.width)
}

const source = { linkId: "12", repositoryId: 45, repository: "acme/a-repository-with-quite-a-long-name-for-the-dialog", branch: "feature/a-long-branch-name-with-slashes/and-much-more-behind-it", rootDir: "", dockerfile: "Dockerfile", autoDeploy: true, paused: false }
const fn = {
  id: "fn-1", name: "hello-api", serviceId: "svc-sandbox-1", status: "READY", image: "registry.example.com/acme/hello-api:1.1", source, port: 8080, cpuMillis: 250, memoryMi: 256, env: { LOG_LEVEL: "info" },
  minInstances: 0, idleSeconds: 300, maxInstances: 1, concurrency: 50, host: "hello-api-3fa9c1.sbx.example.com", url: "https://hello-api-3fa9c1.sbx.example.com", instances: 0, createdAt: "2026-12-30T12:00:00Z",
}
const functions = {
  "GET /project/prj-aurora/functions": [fn],
  "GET /project/prj-aurora/functions/fn-1": fn,
  "GET /project/prj-aurora/functions/fn-1/builds": [],
  "GET /project/prj-aurora/functions/fn-1/deployments": [],
  "GET /project/prj-aurora/functions/fn-1/logs": { logs: "" },
  "GET /project/prj-aurora/github/branches": { branches: ["main", source.branch] },
  "GET /project/prj-aurora/github": { purpose: "builds", buildsEnabled: true, installations: [{ id: 12, account: "acme", repositories: [{ id: 45, full_name: source.repository, default_branch: source.branch }] }] },
}

for (const width of [390, 1024]) {
  test(`function dialogs hold long repository names at ${width}px`, async ({ page }) => {
    await open(page, width, `${project}/functions`, functions)
    await page.getByRole("button", { name: "New function" }).click()
    const create = page.getByRole("dialog", { name: "New function" })
    await create.getByLabel("Build from a GitHub repository").click()
    await create.getByLabel("Connected repository").click()
    await page.getByRole("option", { name: /^acme/ }).click()
    await expect(create.getByLabel("Branch", { exact: true })).toContainText(source.branch)
    expect(await overflow(create)).toBe(0)
    await within(create.getByRole("switch", { name: "Build and deploy future branch changes" }), create)
    await create.getByRole("button", { name: "Cancel" }).click()

    await page.getByRole("button", { name: "Actions for hello-api" }).click()
    await page.getByRole("menuitem", { name: /Details and deployments/ }).click()
    const details = page.getByRole("dialog", { name: "hello-api" })
    for (const tab of ["Overview", "Secrets", "Deployments", "Logs", "Builds"]) {
      await details.getByRole("tab", { name: tab }).click()
      await expect(details.getByRole("tabpanel", { name: tab })).toBeVisible()
      expect(await overflow(details), tab).toBe(0)
    }
    await details.getByRole("button", { name: "Edit source" }).click()
    await expect(details.getByLabel("Branch", { exact: true })).toContainText(source.branch)
    expect(await overflow(details)).toBe(0)
  })
}

test("the way into a server fits its panel at 1024px", async ({ page }) => {
  await open(page, 1024, `${project}/servers/res-server-001`)
  const panel = page.getByTestId("server-access")
  await within(panel.getByRole("button", { name: "Copy command" }), panel)
  for (const text of await panel.locator("p").all()) await within(text, panel)
})

test("the storage types of a new server stay in their card at 1024px", async ({ page }) => {
  await open(page, 1024, `${project}/servers/new`, {
    "GET /init/prj-aurora": { ...MAY_ALL, features: { "svc-proxmox-1": ["createDataVolumes"] } },
  })
  const boot = page.getByRole("combobox", { name: "Boot volume storage type" })
  const card = page.locator('[data-slot="card"]').filter({ has: boot })
  await within(boot, card)
  await page.getByRole("button", { name: "Add data volume" }).click()
  await within(page.getByRole("combobox", { name: "Data volume 1 storage type" }), card)
})

test("the ISO library does not widen a phone's page", async ({ page }) => {
  await open(page, 390, `${project}/iso-media`, {
    "GET /project/prj-aurora/service": [{ id: "svc-proxmox-1", name: "ProxCloud Compute", type: "CLOUD", status: "ACTIVE", provider: "proxmox" }],
    "GET /project/prj-aurora/media": [{ id: "r", name: "rescue-system-2026-12-amd64-netinst.iso", state: "ready", catalog: false, sizeBytes: 7e8, sha256: "a".repeat(64) }],
    "GET /project/prj-aurora/media/capabilities": { serviceId: "svc-proxmox-1", installEnabled: true, importEnabled: true, uploadEnabled: true, uploadChunkBytes: 8388608, canManage: true, maxGiB: 10, maxPerProject: 5, urlMaxHours: 6, projectCount: 1 },
  })
  await expect(page.getByRole("table", { name: "Project ISOs" })).toBeVisible()
  await noPageOverflow(page)
})

test("HTTP rules and a refused save of a load balancer can be read on a phone", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, {
    __mockLocations: [{ serviceId: "svc-proxmox-1", provider: "proxmox", region: "RegionOne", resourceTypes: ["LOAD_BALANCER", "SERVER", "NETWORK"], lbHttpRouting: "edit" }],
    __mockLB: { serviceId: "svc-proxmox-1", ha: false, converged: true, pools: [{ name: "fallback", protocol: "http", algorithm: "roundrobin", members: null }] },
    __mockListeners: [{ port: 8080, protocol: "http", pool: "fallback", rules: [{ host: "shop.example.org", action: "fixed", status: 200 }, { pathPrefix: "/api", action: "fixed", status: 503 }] }],
    __mockFail: (call: string) => call.startsWith("POST ") && call.endsWith("/action") ? 400 : undefined,
    __mockFailMessage: `Quota exceeded for projects/prj-aurora/locations/RegionOne/networks/${"3f9a1c2b7d4e-".repeat(4)}`,
  }))
  await open(page, 390, `${project}/load-balancers/res-load-balancer-001`)
  const rule = page.getByText(/^If .*shop\.example\.org/)
  await expect(rule).toBeVisible()
  expect((await rule.boundingBox())!.width).toBeGreaterThan(200)
  await page.getByRole("button", { name: "Remove rule 2" }).click()
  await page.getByRole("button", { name: "Save configuration" }).click()
  await expect(page.getByRole("alert").filter({ hasText: "Quota exceeded" })).toBeVisible()
  await noPageOverflow(page)
})
