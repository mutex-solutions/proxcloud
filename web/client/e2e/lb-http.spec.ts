import { expect, test, type Locator, type Page } from "@playwright/test"

const list = "/p/prj-aurora/load-balancers"
const resource = "/cloud/res-load-balancer-001"
const shop = "c0ffee00000000000000000000000001"
const api = "c0ffee00000000000000000000000002"
const serviceId = "svc-proxmox-1"
const location = { serviceId, provider: "proxmox", region: "RegionOne", resourceTypes: ["LOAD_BALANCER", "SERVER", "NETWORK"] }
const A = { pathPrefix: "/api", action: "forward", pool: "api" }
const B = { path: "/api/import", action: "fixed", status: 503 }
const C = { host: "shop.example.org", action: "fixed", status: 200 }
const pools = [
  { name: "fallback", protocol: "http", algorithm: "roundrobin", members: null },
  { name: "api", protocol: "http", algorithm: "roundrobin", sessionPersistence: { type: "cookie", timeout: 1800 },
    members: [{ serverId: "ext-res-server-001", port: 8080, weight: 1, stamp: "fixture-stamp", address: "192.0.2.11" }] },
]
const listeners = [
  { port: 443, protocol: "https", pool: "fallback", rules: [A, B, C], certificates: [shop, api], certFiles: ["shop.pem", "api.pem"], sourceRanges: null },
  { port: 8080, protocol: "http", pool: "fallback" },
]
type Hooks = {
  __mockLocations?: object[]
  __mockLB?: { serviceId: string; converged?: boolean; ha?: boolean; pools?: unknown[] | null }
  __mockListeners?: Array<Record<string, unknown>> | null
  __mockLBAfterSave?: { listeners?: unknown[]; pools?: unknown[] }
  __lbConfig?: { expected?: { listeners: unknown; pools: unknown }; listeners: Array<Record<string, unknown>>; pools: Array<Record<string, unknown>> }
  __mockFail?: (call: string) => number | undefined
  __mockFailMessage?: string
}
const request = (page: Page) => page.evaluate(() => (globalThis as Hooks).__lbConfig)
const save = (page: Page) => page.getByRole("button", { name: "Save configuration" })
const failAction = (page: Page, status: number, message: string) => page.evaluate(({ path, status, message }) => {
  const hooks = globalThis as Hooks
  hooks.__mockFail = (call) => call.endsWith(`${path}/action`) ? status : undefined
  hooks.__mockFailMessage = message
}, { path: resource, status, message })
const listener = (page: Page, i: number) => page.getByTestId(`listener-${i}`)
const pool = (page: Page, i: number) => page.getByTestId(`pool-${i}`)
const pick = async (page: Page, box: Locator, option: string | RegExp) => {
  await box.click()
  await page.getByRole("option", { name: option, exact: typeof option === "string" }).click()
}
const combo = (root: Page | Locator, name: string) => root.getByRole("combobox", { name, exact: true })
const rename = async (page: Page, i: number, name: string) => {
  const input = pool(page, i).getByLabel("Name", { exact: true })
  await input.fill(name)
  await input.press("Enter")
}
const reopen = async (page: Page) => {
  await page.getByRole("button", { name: "All", exact: true }).click()
  await page.getByRole("link", { name: "web-lb" }).click()
}
async function open(page: Page, offer: "edit" | "clear" | undefined, { empty = false, wrongLocation = false, pending = false } = {}) {
  await page.addInitScript(({ offers, lb, rules }) => {
    const hooks = globalThis as Hooks
    hooks.__mockLocations = offers
    hooks.__mockLB = lb
    hooks.__mockListeners = rules
  }, {
    offers: [{ ...location, lbHttpRouting: offer }],
    lb: { serviceId: wrongLocation ? "svc-other" : serviceId, ha: false, converged: !pending, pools: empty ? null : pools },
    rules: empty ? null : listeners,
  })
  await page.goto(list)
  await page.getByRole("link", { name: "web-lb" }).click()
  await expect(page.getByRole("heading", { name: "web-lb" })).toBeVisible()
}

test("build and apply ordered HTTP policy with a rule-only cookie pool and ordered SNI", async ({ page }) => {
  await open(page, "edit", { empty: true, pending: true })
  const addPool = page.getByRole("button", { name: "Add pool" })
  await addPool.click()
  await rename(page, 0, "fallback")
  await addPool.click()
  await rename(page, 1, "api")
  await rename(page, 1, "fallback") // rejected without moving references or leaving duplicate names
  await expect(pool(page, 1).getByLabel("Name", { exact: true })).toHaveValue("api")
  await pick(page, combo(pool(page, 1), "Health check"), "HTTP GET")
  await pool(page, 1).getByLabel("Path", { exact: true }).fill("/ready")
  await pool(page, 1).getByRole("button", { name: "Add server" }).click()
  await pick(page, combo(pool(page, 1), "Server"), "web-01")
  const addListener = page.getByRole("button", { name: "Add listener" })
  await addListener.click()
  await addListener.click()
  const http = listener(page, 0)
  const https = listener(page, 1)
  await https.getByRole("spinbutton", { name: "Listener port" }).fill("443")
  await pick(page, combo(https, "Listener protocol"), "HTTPS")
  await pick(page, combo(https, "Add a certificate"), /^shop-2027/)
  await pick(page, combo(https, "Add a certificate"), /^api-2026/)
  await expect(https.getByText("default", { exact: true }).locator("..")).toContainText("shop-2027")

  await https.getByRole("button", { name: "Add rule" }).click()
  const dialog = page.getByRole("dialog")
  await pick(page, combo(dialog, "Path condition"), "Path and everything below it")
  await dialog.getByLabel("Path", { exact: true }).fill("/api")
  await pick(page, combo(dialog, "Pool"), "api")
  await dialog.getByRole("button", { name: "Add rule" }).click()
  await https.getByRole("button", { name: "Add rule" }).click()
  await pick(page, combo(dialog, "Path condition"), "Exact path")
  await dialog.getByLabel("Path", { exact: true }).fill("/api/import")
  await pick(page, combo(dialog, "Action"), "Fixed answer")
  await dialog.getByRole("button", { name: "Add rule" }).click()
  await https.getByRole("button", { name: "Move rule 2 up" }).press("Enter")
  await https.getByRole("button", { name: "Edit rule 1" }).press("Enter")
  await pick(page, combo(dialog, "Answer"), "503 Maintenance")
  await dialog.getByRole("button", { name: "Change rule" }).press("Enter")

  await http.getByRole("button", { name: "Add rule" }).click()
  await dialog.getByLabel("Host", { exact: true }).fill("shop.example.org")
  await pick(page, combo(dialog, "Action"), "Redirect to HTTPS")
  await dialog.getByRole("button", { name: "Add rule" }).click()
  await https.getByRole("spinbutton", { name: "Listener port" }).fill("8443")
  await expect(https.getByRole("spinbutton", { name: "Listener port" })).toHaveValue("443")
  await expect(page.getByRole("alert")).toContainText("Remove HTTPS redirect rules")
  await expect(https.getByRole("button", { name: "Remove listener" })).toBeDisabled()

  await pick(page, combo(pool(page, 1), "Session persistence"), "Cookie")
  await pool(page, 1).getByLabel("Cookie idle (s)").fill("1800")
  await pick(page, combo(http, "Default pool"), "api")
  await expect(combo(http, "Default pool")).toHaveText("fallback")
  await expect(page.getByRole("alert")).toContainText("A cookie pool must receive only HTTP or only HTTPS")
  await rename(page, 1, "backend")
  await expect(https.getByRole("listitem").last()).toContainText("forward to pool backend")
  await expect(pool(page, 1).getByRole("button", { name: "Remove pool" })).toBeDisabled()

  await failAction(page, 400, "A redirect host needs a matching certificate SAN on HTTPS port 443.")
  await save(page).click()
  await expect(page.getByRole("alert")).toContainText("matching certificate SAN")
  await page.evaluate(() => { delete (globalThis as Hooks).__mockFail })
  await save(page).click()
  // The previous configuration can also be pending. Wait for this save to finish.
  await expect(page.getByText("Configuration saved", { exact: true })).toBeVisible()
  await expect(page.getByText("Configuration saved — pending on the load balancer")).toBeVisible()
  const sent = await request(page)
  expect(sent?.expected).toEqual({ listeners: null, pools: null })
  expect(sent?.listeners[0].rules).toEqual([{ host: "shop.example.org", action: "redirect_https" }])
  expect(sent?.listeners[1]).toMatchObject({ pool: "fallback", rules: [B, { ...A, pool: "backend" }], certificates: [shop, api] })
  expect(sent?.pools).toMatchObject([{ name: "fallback", members: [] }, {
    name: "backend", sessionPersistence: { type: "cookie", timeout: 1800 }, healthCheck: { type: "http", path: "/ready" },
  }])
  // An ACTIVE single still polls while a save is pending; rule-only member health is independent.
  await expect(pool(page, 1).getByText("up", { exact: true })).toBeVisible()
  await page.evaluate((desired) => {
    const hooks = globalThis as Hooks
    hooks.__mockListeners = desired!.map((l) => l.protocol === "https" ? { ...l, certFiles: ["shop.pem", "api.pem"] } : l)
    hooks.__mockLB!.converged = true
  }, sent?.listeners)
  await expect(page.getByText("Configuration applied")).toBeVisible({ timeout: 12_000 })
  await reopen(page)
  await expect(listener(page, 1).getByRole("listitem").first()).toContainText("503 Maintenance")
  await expect(listener(page, 1).getByTestId("listener-certificates-1")).toContainText("api-2026")
})

test("polls and retries keep the original baseline until the user reloads", async ({ page }) => {
  await open(page, "edit", { pending: true })
  const port = pool(page, 1).getByRole("spinbutton", { name: "Port", exact: true })
  await port.fill("8081")
  await page.evaluate((next) => {
    const hooks = globalThis as Hooks
    hooks.__mockListeners = next
    hooks.__mockLB!.converged = true
  }, [{ ...listeners[0], rules: [A, C] }, listeners[1]])
  await expect(page.getByText("Configuration applied")).toBeVisible({ timeout: 12_000 })
  await expect(listener(page, 0).getByRole("listitem")).toHaveCount(3)
  await save(page).click()
  await expect(page.getByRole("alert")).toContainText("Your draft is still here")
  expect((await request(page))?.expected).toEqual({ listeners, pools })
  await expect(port).toHaveValue("8081")
  await expect(save(page)).toBeEnabled()
  await port.fill("8082")
  await expect(page.getByRole("alert")).toHaveCount(0)
  await save(page).click()
  await expect(page.getByRole("alert")).toContainText("The load balancer configuration changed since it was read.")
  expect((await request(page))?.expected).toEqual({ listeners, pools })
  await expect(port).toHaveValue("8082")
  await page.getByRole("button", { name: "Reload and discard draft" }).press("Enter")
  await expect(port).toHaveValue("8080")
  await expect(listener(page, 0).getByRole("listitem")).toHaveCount(2)
  await expect(page.getByRole("alert")).toHaveCount(0)
})

test("a rule goes to the listener its dialog was opened on, whatever a poll brings meanwhile", async ({ page }) => {
  await open(page, "edit", { pending: true })
  const replaced = [listeners[0], { port: 9090, protocol: "http", pool: "fallback" }]
  const replace = () => page.evaluate((next) => {
    const hooks = globalThis as Hooks
    hooks.__mockListeners = next
    hooks.__mockLB!.converged = true
  }, replaced)
  const port = listener(page, 1).getByLabel("Listener port")
  await listener(page, 1).getByRole("button", { name: "Add rule" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Host", { exact: true }).fill("shop.example.org")
  await pick(page, combo(dialog, "Action"), "Fixed answer")
  await replace()
  await expect(page.getByText("Configuration applied")).toBeVisible({ timeout: 12_000 })
  await dialog.getByRole("button", { name: "Add rule" }).click()
  await expect(port).toHaveValue("8080")
  await save(page).click()
  await expect(page.getByRole("alert")).toContainText("The load balancer configuration changed since it was read.")
  const sent = await request(page)
  expect(sent?.expected).toEqual({ listeners, pools })
  expect(sent?.listeners[1]).toMatchObject({ port: 8080, rules: [{ host: "shop.example.org", action: "fixed", status: 404 }] })
  await page.getByRole("button", { name: "Reload and discard draft" }).click()
  await expect(port).toHaveValue("9090")
  await expect(listener(page, 1).getByRole("listitem")).toHaveCount(0)
  // A dialog that is closed without a change leaves no draft.
  await listener(page, 1).getByRole("button", { name: "Add rule" }).click()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(save(page)).toBeDisabled()
})

test("a save reads applied in the server's form of it, and changed when another writer came in between", async ({ page }) => {
  await open(page, "edit")
  const answer = (after: Hooks["__mockLBAfterSave"]) => page.evaluate((x) => { (globalThis as Hooks).__mockLBAfterSave = x }, after)
  const member = { serverId: "ext-res-server-001", port: 8081, weight: 1, stamp: "fixture-stamp", address: "192.0.2.11" }
  await listener(page, 1).getByLabel("Allowed sources").fill("203.0.113.9/24, 198.51.100.7, 203.0.113.0/24")
  await pool(page, 1).getByRole("spinbutton", { name: "Port", exact: true }).fill("8081")
  await pool(page, 1).getByLabel("Weight").fill("0")
  const kept = { port: 8080, protocol: "http", pool: "fallback", sourceRanges: ["198.51.100.7/32", "203.0.113.0/24"] }
  const { sourceRanges: _none, ...ruled } = listeners[0]
  await answer({ listeners: [ruled, kept], pools: [{ ...pools[0], members: null }, { ...pools[1], members: [member] }] })
  await save(page).click()
  await expect(save(page)).toBeDisabled() // the draft is gone: the answer is in
  await expect(save(page)).toHaveText("Save configuration")
  await expect(page.getByText("Configuration applied")).toBeVisible()
  expect((await request(page))?.listeners[1].sourceRanges).toEqual(["203.0.113.9/24", "198.51.100.7", "203.0.113.0/24"])

  await listener(page, 0).getByRole("button", { name: "Remove rule 3" }).click()
  await answer({ listeners: [{ ...ruled, rules: [A] }, kept] })
  await save(page).click()
  await expect(page.getByText("Configuration changed since your save")).toBeVisible()
  await expect(page.getByText("Configuration applied")).toHaveCount(0)
})

test("a closed offer permits middle and last removals but no edits or implicit cascade", async ({ page }) => {
  await open(page, "clear")
  const ruled = listener(page, 0)
  await expect(page.getByRole("button", { name: /^(Add rule|Edit rule|Move rule)/ })).toHaveCount(0)
  await expect(ruled.getByRole("spinbutton", { name: "Listener port" })).toBeDisabled()
  await expect(combo(ruled, "Listener protocol")).toBeDisabled()
  await expect(pool(page, 1).getByLabel("Cookie idle (s)")).toBeDisabled()
  await expect(pool(page, 1).getByLabel("Name", { exact: true })).toBeDisabled()
  await combo(pool(page, 0), "Session persistence").click()
  await expect(page.getByRole("option", { name: "Cookie" })).toHaveCount(0)
  await page.keyboard.press("Escape")
  await pick(page, combo(listener(page, 1), "Listener protocol"), "TCP")
  await expect(combo(listener(page, 1), "Listener protocol")).toHaveText("HTTP")
  await expect(ruled.getByRole("listitem")).toHaveCount(3)
  await expect(page.getByRole("alert")).toContainText("before changing their listener or target pool")

  await ruled.getByRole("button", { name: "Remove rule 2" }).press("Enter")
  await pool(page, 1).getByRole("spinbutton", { name: "Port", exact: true }).fill("8081")
  await save(page).click()
  await expect.poll(async () => (await request(page))?.listeners[0].rules).toEqual([A, C])
  const reduced = await request(page)
  expect(reduced?.expected).toEqual({ listeners, pools })
  expect(reduced?.listeners[0].rules).toEqual([A, C])
  expect(reduced?.pools[1].sessionPersistence).toEqual(pools[1].sessionPersistence)

  await ruled.getByRole("button", { name: "Remove rule 1" }).press("Enter")
  await expect(pool(page, 1).getByRole("alert")).toContainText("or remove its cookie persistence")
  await expect(save(page)).toBeDisabled()
  await ruled.getByRole("button", { name: "Remove rule 1" }).press("Enter")
  await pick(page, combo(pool(page, 1), "Session persistence"), "None")
  await page.evaluate(() => { (globalThis as Hooks).__mockLB!.converged = false })
  await save(page).click()
  await expect.poll(async () => (await request(page))?.pools[1].sessionPersistence).toBeNull()
  const cleared = await request(page)
  expect(cleared?.expected).toEqual({ listeners: reduced?.listeners, pools: reduced?.pools })
  expect(cleared?.listeners[0].rules).toBeUndefined()
  expect(cleared?.pools[1].sessionPersistence).toBeNull()

  // Reopening loses the save marker. An ACTIVE single still needs to poll for the removal.
  await reopen(page)
  await expect(page.getByRole("region", { name: "Routing rules" })).toHaveCount(0)
  await expect(page.getByText("Configuration saved — pending on the load balancer")).toBeVisible()
  await page.evaluate(() => { (globalThis as Hooks).__mockLB!.converged = true })
  await expect(page.getByText("Configuration applied")).toBeVisible({ timeout: 12_000 })
})

test("a retained balancer with a stored region uses its owned row, not a detached provider header", async ({ page }) => {
  await page.addInitScript((offer) => { (globalThis as Hooks).__mockLocations = [offer] }, location)
  await page.goto(list)
  await page.evaluate(async (resource) => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    const { setMockHandler, ApiError } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    const row = db.cloud.find((r: { id: string }) => resource.endsWith(`/${r.id}`))
    Object.assign(row, { serviceId: "detached", region: "RegionOne" })
    setMockHandler((path: string, opts: { cloud?: unknown }) => {
      if (path.includes(resource) && opts.cloud) throw new ApiError(400, 400, "Unexpected cloud scope")
      return dispatch(path, opts)
    })
  }, resource)
  await page.getByRole("link", { name: "web-lb" }).click()
  await expect(pool(page, 0).getByText("up", { exact: true })).toBeVisible()
  await listener(page, 0).getByLabel("Listener port").fill("8080")
  await save(page).click()
  await expect(page.getByText("Configuration saved", { exact: true })).toBeVisible()
  const dialog = page.getByRole("dialog")
  await page.getByRole("button", { name: "Replace appliances" }).click()
  await dialog.getByRole("button", { name: "Replace appliances" }).click()
  await expect(page.getByTestId("lb-replacing")).toBeVisible()
  await page.getByRole("button", { name: "Delete", exact: true }).click()
  await dialog.getByRole("button", { name: "Delete" }).click()
  await expect(page).toHaveURL(list)
})

test("a different location cannot enable editing and managed rows keep their Service view", async ({ page }) => {
  await open(page, "edit", { wrongLocation: true })
  await expect(page.getByRole("region", { name: "Routing rules" })).toBeVisible()
  await expect(page.getByRole("button", { name: /^(Add rule|Edit rule|Remove rule)/ })).toHaveCount(0)
  await expect(save(page)).toBeDisabled()
  await expect(page.getByText("HTTP routing and cookie persistence are read-only at this location.")).toBeVisible()
  await page.getByRole("button", { name: "All", exact: true }).click()
  await page.evaluate((id) => { (globalThis as Hooks).__mockLB!.serviceId = id }, serviceId)
  await page.getByRole("link", { name: "k8s-5e1f0a2b3c4d" }).click()
  await expect(page.getByTestId("lb-cluster")).toContainText("shop/web")
  await expect(page.getByRole("region", { name: "Routing rules" })).toHaveCount(0)
  await expect(save(page)).toHaveCount(0)
})

test("an unconfigured site keeps the legacy form and can retry a busy save", async ({ page }) => {
  await open(page, undefined, { empty: true })
  await expect(page.getByText("Configuration applied")).toHaveCount(0)
  await page.getByRole("button", { name: "Add pool" }).click()
  await page.getByRole("button", { name: "Add listener" }).click()
  await expect(page.getByRole("region", { name: "Routing rules" })).toHaveCount(0)
  await combo(pool(page, 0), "Session persistence").click()
  await expect(page.getByRole("option", { name: "Cookie" })).toHaveCount(0)
  await page.keyboard.press("Escape")

  await listener(page, 0).getByRole("spinbutton", { name: "Listener port" }).fill("8080")
  const busy = "This load balancer is being changed. Try again in a moment"
  await failAction(page, 409, busy)
  await save(page).click()
  await expect(page.getByRole("alert")).toContainText(busy)
  await expect(save(page)).toBeEnabled()
  await page.evaluate(() => { delete (globalThis as Hooks).__mockFail })
  await save(page).click()
  await expect(page.getByText("Configuration saved", { exact: true })).toBeVisible()
  const sent = await request(page)
  expect(sent?.listeners[0].port).toBe(8080)
  expect(sent?.expected).toEqual({ listeners: null, pools: null })
})

test("a failed legacy save shows the server reason as well as reload guidance", async ({ page }) => {
  await open(page, undefined, { empty: true })
  await page.getByRole("button", { name: "Add pool" }).click()
  const unavailable = "proxmox client not ready"
  await failAction(page, 503, unavailable)
  await save(page).click()
  const alert = page.getByRole("alert")
  await expect(alert).toContainText(unavailable)
  await expect(alert).toContainText("The save could not be confirmed. Reload before trying again")
})
