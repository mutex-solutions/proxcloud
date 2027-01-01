import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// Several replicas of a control plane and of a database, on the production build: what the console says before the
// click (price, no way back, what they do not protect from), and that nothing is sent until then. The session and the
// API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }

type Sent = { action: string; data: unknown }

// serve answers the console's calls for one resource and one service; answer decides each action.
async function serve(page: Page, service: object, row: { type: string; data: object }, answer: (sent: Sent) => { status?: number; message?: string; warning?: string; details?: unknown; result?: unknown } = () => ({})) {
  const sent: Sent[] = [], priced: unknown[] = []
  const pricing: { answer: "rated" | "no price" | "unratable" | "failed" | Promise<void> } = { answer: "rated" }
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), path = request.url().slice(API.length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const refuse = (status: number, message: string, details?: unknown) => route.fulfill({ status, headers: CORS, json: { errors: { code: status, message, details } } })
    const resource = { id: "x1", ...at, projectId: "p1", externalId: "pc-x-1", ...row }
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([{ id: "p1", name: "p1", status: "ENABLED", services: [at] }])
    if (path === "/init/p1") return ok(MAY_ALL)
    if (path === "/project/p1") return ok({ id: "p1", name: "p1", status: "ENABLED", services: [at] })
    if (path === "/project/p1/service") return ok([{ id: "svc", type: "CLOUD", status: "PUBLIC", ...service }])
    if (path === "/project/p1/resource-types") return ok([{ ...at, provider: (service as { provider: string }).provider, resourceTypes: [row.type] }])
    if (path === `/project/p1/resource?type=${row.type}`) return ok([resource])
    if (path.startsWith("/project/p1/resource?")) return ok([])
    if (path === "/project/p1/cloud/x1") return ok(resource)
    if (path === "/pricing/p1/service/svc/types") {
      const { billingResources } = request.postDataJSON()
      priced.push(...billingResources)
      if (pricing.answer === "failed") return refuse(500, "internal error")
      if (pricing.answer === "no price") return ok([])
      await pricing.answer
      return ok(billingResources.map((r: { resourceId: string; values: { cp_replicas: number } }) => pricing.answer === "unratable" && r.values.cp_replicas === 3 ? {
        resourceId: r.resourceId, billingCycles: [], error: "The price plan cannot rate this resource",
      } : ({
        resourceId: r.resourceId, currency: "USD", billingCycles: [{ type: "month", value: r.values.cp_replicas * 10 }],
      })))
    }
    if (path === "/project/p1/cloud/x1/action") {
      const body = request.postDataJSON() as Sent
      if (!["SET_HA", "SCALE_REPLICAS", "UPGRADE", "UPDATE_SYSTEM_IMAGE", "GET_INDEX_DEFINITIONS", "RETRY_INDEX_REBUILD", "LEAVE_INDEX_OUT", "REBUILD_INSTANCE", "SET_AUTOSCALE", "RESIZE_STORAGE"].includes(body.action)) return ok({ result: null })
      sent.push(body)
      const { status, message, warning, details, result } = answer(body)
      return status ? refuse(status, message ?? "", details) : ok({ result: result ?? "UPDATING", warning })
    }
    return refuse(404, "not found")
  })
  return { sent, priced, pricing }
}

const cluster = (kubernetesHA: object | undefined, cp_replicas = 1) => [
  { provider: "kamaji", kubernetesVersions: ["1.35.10"], kubernetesPlatformVersion: "0.2.0", ...(kubernetesHA ? { kubernetesHA } : {}) },
  { type: "KUBERNETES_CLUSTER", data: { cluster: { id: "pc-x-1", name: "prod", version: "1.35.10", chart_version: "0.2.0", status: "READY", sync_status: "Synced", endpoint: "10.0.0.5:6443", cp_replicas, cp_replicas_live: cp_replicas, node_groups: [], storage_classes: ["std"] } } },
] as const
const turnOn = (page: Page) => page.getByRole("button", { name: "Turn on high availability" })
const NOT_HERE = "High availability is not offered at this location yet: the store that its Kubernetes clusters share (etcd) does not have three members in service."
const UNKNOWN = "The portal does not know how many members the store has that the Kubernetes clusters of this location share (etcd)."

test("a cluster with one control plane replica gets three, after its price was shown", async ({ page }) => {
  await page.clock.install()
  const [service, row] = cluster({ available: true })
  const { sent, priced } = await serve(page, service, row, () => { row.data.cluster.cp_replicas = 3; return {} })
  await page.goto("/p/p1/kubernetes/x1")
  await expect(page.getByText("1 replica", { exact: true })).toBeVisible()
  await expect(page.getByTestId("k8s-single-replica")).toContainText("For a cluster you depend on we recommend high availability.")
  await expect(page.getByTestId("k8s-single-replica").getByRole("link")).toHaveAttribute("href", /\/docs\/guides\/high-availability$/)
  await turnOn(page).click()
  const dialog = page.getByRole("dialog", { name: "Turn on high availability for prod" })
  await expect(dialog).toContainText("This cannot be turned off again")
  await expect(dialog).toContainText("API requests can fail for some seconds")
  await expect(dialog.getByTestId("k8s-ha-price")).toContainText(/\$30(\.00)? a month instead of \$10(\.00)?/)
  expect(priced).toContainEqual(expect.objectContaining({ resourceType: "kubernetes_cluster", values: expect.objectContaining({ cp_replicas: 3, endpoint: "10.0.0.5:6443" }) }))
  await expect(dialog.getByRole("note")).toHaveCount(0)
  expect(sent).toEqual([])
  await dialog.getByRole("button", { name: "Turn on", exact: true }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "SET_HA", data: { ha: true } }])
  // Asked for is not there yet: the page says so, also when ArgoCD calls the cluster healthy, and reads it again.
  await expect(page.getByText("1 of 3 replicas", { exact: true })).toBeVisible()
  await expect(turnOn(page)).toHaveCount(0)
  await page.clock.runFor(61_000)
  await expect(page.getByText("1 of 3 replicas", { exact: true })).toBeVisible()
  row.data.cluster.cp_replicas_live = 3
  await page.clock.runFor(61_000)
  await expect(page.getByText("3 replicas", { exact: true })).toBeVisible()
})

test("a location that does not offer it says why, on the cluster and in the create form", async ({ page }) => {
  await serve(page, ...cluster({ available: false, message: NOT_HERE }))
  await page.goto("/p/p1/kubernetes/x1")
  await expect(page.getByTestId("k8s-ha-message")).toHaveText(NOT_HERE)
  await expect(page.getByTestId("k8s-single-replica")).not.toContainText("recommend") // nothing to press here
  await expect(turnOn(page)).toHaveCount(0)
  await page.getByRole("button", { name: "All clusters" }).click()
  await page.getByRole("button", { name: "Create cluster" }).first().click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("switch", { name: "High availability" })).toBeDisabled()
  await expect(dialog.getByTestId("k8s-ha-message")).toHaveText(NOT_HERE)
})

test("what the portal cannot tell is said before the click, and a refusal stays in the dialog", async ({ page }) => {
  const why = "Another change of this cluster is running. Try again in a moment."
  await serve(page, ...cluster({ available: true, message: UNKNOWN }), () => ({ status: 409, message: why }))
  await page.goto("/p/p1/kubernetes/x1")
  await expect(page.getByTestId("k8s-ha-message")).toHaveText(UNKNOWN)
  await expect(page.getByTestId("k8s-single-replica")).not.toContainText("recommend")
  await turnOn(page).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("note")).toHaveText(UNKNOWN)
  await dialog.getByRole("button", { name: "Turn on", exact: true }).click()
  await expect(dialog.getByRole("alert")).toHaveText(why)
  await dialog.getByRole("button", { name: "Cancel" }).click()

  await page.getByRole("button", { name: "All clusters" }).click()
  await page.getByRole("button", { name: "Create cluster" }).first().click()
  await expect(dialog.getByTestId("k8s-ha-message")).toHaveCount(0)
  // What the choice means is beside it, without a request, and the guide opens next to the filled form.
  const one = dialog.getByTestId("k8s-one-replica")
  await expect(one).toContainText("With 1 replica the cluster's API is away when its platform machine stops, and when a platform upgrade replaces that machine")
  await expect(one.getByRole("link", { name: "What stops when" })).toHaveAttribute("target", "_blank")
  await dialog.getByRole("switch", { name: "High availability" }).click()
  await expect(one).toHaveCount(0)
  await expect(dialog.getByTestId("k8s-ha-message")).toHaveText(UNKNOWN)
})

test("nothing can be sent before the price was read, and a failed read is not called free", async ({ page }) => {
  const { sent, pricing } = await serve(page, ...cluster({ available: true }))
  let rate = () => {}
  pricing.answer = new Promise<void>((resolve) => { rate = resolve })
  await page.goto("/p/p1/kubernetes/x1")
  await turnOn(page).click()
  const dialog = page.getByRole("dialog"), send = dialog.getByRole("button", { name: "Turn on", exact: true })
  await expect(dialog.getByTestId("k8s-ha-price")).toHaveText("Reading the price…")
  await expect(send).toBeDisabled()
  rate()
  await expect(dialog.getByTestId("k8s-ha-price")).toContainText("a month instead of")
  await expect(send).toBeEnabled()

  pricing.answer = "failed"
  await page.reload()
  await turnOn(page).click()
  await expect(dialog.getByRole("alert")).toContainText("The price could not be read")
  await expect(dialog).not.toContainText("No price is published")
  await expect(send).toBeDisabled()
  // An answer with no body and no status text (a proxy's 502 over HTTP/2) is a failed read too.
  await page.evaluate(() => {
    const real = window.fetch
    window.fetch = (...a) => {
      if (!String(a[0]).endsWith("/types")) return real(...a)
      window.fetch = real
      return Promise.resolve(new Response(null, { status: 502 }))
    }
  })
  await dialog.getByRole("button", { name: "Try again" }).click()
  await expect(dialog.getByRole("alert")).toContainText("The price could not be read: HTTP 502")
  await expect(send).toBeDisabled()
  pricing.answer = "unratable"
  await dialog.getByRole("button", { name: "Try again" }).click()
  await expect(dialog.getByRole("alert")).toContainText("The price plan cannot rate this resource")
  await expect(send).toBeDisabled()
  pricing.answer = "no price"
  await dialog.getByRole("button", { name: "Try again" }).click()
  await expect(dialog.getByTestId("k8s-ha-price")).toContainText("No price is published")
  await expect(send).toBeEnabled()
  expect(sent).toEqual([])
})

test("a warning the dialog did not have is shown after the click", async ({ page }) => {
  await serve(page, ...cluster({ available: true }), () => ({ warning: UNKNOWN }))
  await page.goto("/p/p1/kubernetes/x1")
  await turnOn(page).click()
  await page.getByRole("dialog").getByRole("button", { name: "Turn on", exact: true }).click()
  await expect(page.getByText(UNKNOWN)).toBeVisible()
})

test("no offer for a cluster that has three replicas, or from an API that does not know the action", async ({ page }) => {
  for (const [ha, replicas] of [[{ available: true }, 3], [undefined, 1]] as const) {
    await page.unrouteAll()
    await serve(page, ...cluster(ha, replicas))
    await page.goto("/p/p1/kubernetes/x1")
    await expect(page.getByRole("button", { name: "Configure OIDC" })).toBeVisible()
    await expect(turnOn(page)).toHaveCount(0)
    await expect(page.getByTestId("k8s-single-replica")).toHaveCount(0)
  }
})

test("a database that grows to three instances: the dialog says what they do not survive", async ({ page }) => {
  const NOTE = "This location has fewer than three physical nodes. Several instances of a database can run on the same node, and they stop together when that node does."
  const { sent } = await serve(page,
    { provider: "dbaas", databasePlatformVersion: "0.6.2", databasePlacementNote: NOTE, databaseEngines: { postgresql: { versions: ["17"], replicas: [1, 3] } } },
    { type: "DATABASE_CLUSTER", data: { database: { id: "pc-x-1", name: "orders", engine: "postgresql", version: "17", chart_version: "0.6.2", replicas: 1, status: "READY", sync_status: "Synced", shutdown_wait_seconds: 5 } } })
  await page.goto("/p/p1/databases/x1")
  await expect(page.getByTestId("db-single-instance")).toContainText("we recommend several instances (Scale replicas)")
  await page.getByRole("button", { name: "Scale replicas" }).click()
  const dialog = page.getByRole("dialog", { name: "Scale replicas" })
  await expect(dialog).toContainText("Open connections are closed after 5 seconds, and no new ones are accepted in the meantime.")
  await expect(dialog.getByRole("note")).toHaveCount(0) // one instance: nothing to say
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "3 — high availability" }).click()
  await expect(dialog.getByRole("note")).toHaveText(NOTE)
  expect(sent).toEqual([])
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "SCALE_REPLICAS", data: { replicas: 3 } }])
  await expect(page.getByTestId("db-single-instance")).toHaveCount(0)

  await page.goto("/p/p1/databases")
  await page.getByRole("button", { name: "Create database" }).first().click()
  const one = page.getByRole("dialog").getByTestId("db-one-replica")
  await expect(one).toContainText("With 1 replica the database is away while it restarts, when its platform machine stops, and when a platform upgrade replaces that machine")
  await expect(one.getByRole("link", { name: "What stops when" })).toHaveAttribute("href", /\/docs\/guides\/high-availability$/)
  await page.getByRole("dialog").getByRole("combobox").filter({ hasText: "single node" }).click()
  await page.getByRole("option", { name: "3 — high availability" }).click()
  await expect(one).toHaveCount(0)
  await expect(page.getByRole("dialog").getByRole("note")).toHaveText(NOTE)
})

const grown = (extra: object = {}) => [
  { provider: "dbaas", databasePlatformVersion: "0.6.2", databaseEngines: { postgresql: { versions: ["17"], replicas: [1, 3, 5] } } },
  { type: "DATABASE_CLUSTER", data: { database: { id: "pc-x-1", name: "orders", engine: "postgresql", version: "17", chart_version: "0.6.2", replicas: 1, status: "READY", sync_status: "Synced", ...extra } as Record<string, unknown> } },
] as const

test("autoscale of a database: not offered where it cannot work, and one that has it on can only turn it off", async ({ page }) => {
  const WHY = "Autoscale is not offered at this location."
  const message = page.getByTestId("db-autoscale-message"), button = page.getByRole("button", { name: /autoscale/i })
  const [service, row] = grown({ cpu: 2, memory_gib: 4, storage_gib: 20 })
  const { sent } = await serve(page, { ...service, databaseAutoscaleRefusal: WHY }, row, () => { row.data.database.autoscale_enabled = 0; return {} })
  await page.goto("/p/p1/databases/x1")
  await expect(message).toHaveText(WHY)
  await expect(button).toHaveCount(0)

  Object.assign(row.data.database, { autoscale_enabled: 1, autoscale_max_cpu: 4, autoscale_max_memory_gib: 8 })
  await page.reload()
  await expect(message).toContainText("It is still on for this database")
  await expect(page.getByRole("button", { name: "Resize", exact: true })).toBeEnabled()
  await button.click()
  const dialog = page.getByRole("dialog", { name: "Turn off autoscale" })
  await expect(dialog.getByRole("switch")).toHaveCount(0)
  await expect(dialog).toContainText("Changes that waited, such as a new size, take effect now and can restart the database.")
  expect(sent).toEqual([])
  await dialog.getByRole("button", { name: "Turn off", exact: true }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "SET_AUTOSCALE", data: expect.objectContaining({ enabled: false }) }])
  await expect(message).toHaveText(WHY)
  await expect(button).toHaveCount(0)

  // Everywhere else the button and its switch are as before.
  await page.unrouteAll()
  await serve(page, service, row)
  await page.reload()
  await expect(message).toHaveCount(0)
  await button.click()
  await expect(page.getByRole("dialog", { name: "Autoscale" }).getByRole("switch", { name: "Enable autoscale" })).toBeEnabled()
})

test("autoscale of a database: a refusal that arrives while the dialog is open leaves only turning it off", async ({ page }) => {
  const [service, row] = grown({ cpu: 2, memory_gib: 4, storage_gib: 20, autoscale_enabled: 1, autoscale_max_cpu: 4, autoscale_max_memory_gib: 8 })
  const { sent } = await serve(page, { ...service, databaseAutoscaleRefusal: "Autoscale is not offered at this location." }, row)
  let arrive = () => {}
  const late = new Promise<void>((resolve) => { arrive = resolve })
  await page.route(`${API}/project/p1/service`, async (route) => { await late; await route.fallback() })
  await page.goto("/p/p1/databases/x1")
  await page.getByRole("button", { name: "Autoscale", exact: true }).click()
  await expect(page.getByRole("dialog", { name: "Autoscale", exact: true }).getByRole("switch")).toBeChecked()

  arrive()
  const dialog = page.getByRole("dialog", { name: "Turn off autoscale" })
  await expect(dialog.getByRole("switch")).toHaveCount(0)
  await expect(dialog.getByRole("spinbutton")).toHaveCount(0)
  await dialog.getByRole("button", { name: "Turn off", exact: true }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "SET_AUTOSCALE", data: expect.objectContaining({ enabled: false }) }])
})

const instances = (page: Page) => page.locator("dt", { hasText: /^Instances$/ }).locator("xpath=following-sibling::dd[1]")

test("a database that grows says how many instances are ready, also while its status reads READY", async ({ page }) => {
  await page.clock.install()
  const [service, row] = grown({ replicas_ready: 1 })
  await serve(page, service, row, () => { row.data.database.replicas = 3; return {} })
  await page.goto("/p/p1/databases/x1")
  await expect(instances(page)).toHaveText("1")
  await page.getByRole("button", { name: "Scale replicas" }).click()
  const dialog = page.getByRole("dialog", { name: "Scale replicas" })
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "3 — high availability" }).click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  await page.clock.runFor(16_000) // the row is read again: READY, with one of three
  await expect(page.getByText("Working on it")).toHaveCount(0)
  await expect(instances(page)).toHaveText("1 of 3 ready")
  const note = page.getByTestId("db-single-instance")
  await expect(note).toContainText("one instance that is ready: it is away while it restarts")
  await expect(note).not.toContainText("recommend")
  await page.getByRole("button", { name: "Scale replicas" }).click()
  await dialog.getByRole("combobox").click()
  await expect(page.getByRole("option")).toHaveText(["1 — single node", "3 — high availability"]) // back, not further up
  await page.keyboard.press("Escape")
  await dialog.getByRole("button", { name: "Cancel" }).click()

  row.data.database.replicas_ready = 3
  await page.clock.runFor(16_000)
  await expect(instances(page)).toHaveText("3")
  await expect(note).toHaveCount(0)
})

test("an instance that does not follow is named with the reason, and rebuilt only after a confirmation", async ({ page }) => {
  const since = "2026-12-23T10:00:00Z"
  const [service, row] = grown({ replicas: 3, replicas_ready: 1, status: "PROGRESSING", stuck_instances: [
    { name: "pc-x-1-1", since, reason: "Its data went another way than the primary's.", rebuild: true },
    { name: "pc-x-1-3", since, reason: "It is not ready, and its log does not say why.", rebuild: false },
  ] })
  const { sent } = await serve(page, service, row, ({ data }) => {
    row.data.database.stuck_instances = (row.data.database.stuck_instances as { name: string }[]).filter((i) => i.name !== (data as { instance: string }).instance)
    return {}
  })
  await page.goto("/p/p1/databases/x1")
  const one = page.getByRole("status").filter({ hasText: "pc-x-1-1" })
  await expect(one).toContainText("has not followed the primary since")
  await expect(one).toContainText("Its data went another way than the primary's.")
  await expect(page.getByRole("status").filter({ hasText: "pc-x-1-3" })).toContainText("its log does not say why")
  await expect(page.getByRole("button", { name: /^Rebuild/ })).toHaveCount(1)
  const dialog = page.getByRole("dialog", { name: "Rebuild instance" })
  await page.getByRole("button", { name: "Rebuild pc-x-1-1" }).click()
  await expect(dialog).toContainText("The primary and the other instances keep serving.")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  expect(sent).toEqual([])
  await page.getByRole("button", { name: "Rebuild pc-x-1-1" }).click()
  await dialog.getByRole("button", { name: "Rebuild" }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "REBUILD_INSTANCE", data: { instance: "pc-x-1-1" } }])
  await expect(one).toHaveCount(0)
})

test("a full disk is said on the page with the growth beside it, and the size it has can be sent again", async ({ page }) => {
  const [service, row] = grown({ storage_gib: 20, status: "PROGRESSING", disk_full: true, status_message: "The disk is full. Grow the storage, and the database goes on by itself, usually within a few minutes." })
  const message = "The smallest volume is 10 GiB. Billing uses 20 GiB per instance."
  row.data.database.storage_shortfall = { actual_gib: 10, message }
  const why = "Choose a larger size. The volumes of this database have 20 GiB already, or are being enlarged to it"
  const { sent } = await serve(page, service, row, ({ data }) => (data as { storageGiB: number }).storageGiB === 20 ? { status: 409, message: why } : {})
  await page.goto("/p/p1/databases/x1")
  const full = page.getByRole("status").filter({ hasText: "The disk is full. Grow the storage" })
  await expect(page.getByText("Working on it")).toHaveCount(0) // nothing works on it until somebody grows the storage
  await expect(page.getByRole("status").filter({ hasText: message })).toBeVisible()
  await full.getByRole("button", { name: "Grow storage" }).click()
  const dialog = page.getByRole("dialog", { name: "Resize storage" }), send = dialog.getByRole("button", { name: "Resize storage" })
  await expect(dialog).toContainText("The disk is full: enter a larger size. If you grew it to 20 GiB just now, wait a few minutes first.")
  await expect(dialog.getByRole("spinbutton")).toHaveValue("")
  await expect(send).toBeDisabled()
  await dialog.getByRole("spinbutton").fill("19")
  await expect(send).toBeDisabled()
  await dialog.getByRole("spinbutton").fill("20")
  await send.click()
  await expect(page.getByText(why)).toBeVisible()
  await dialog.getByRole("spinbutton").fill("40")
  await send.click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByText(message)).toHaveCount(0)
  expect(sent).toEqual([20, 40].map((storageGiB) => ({ action: "RESIZE_STORAGE", data: { storageGiB } })))
})

test("a database whose disk is not full has no such button, and takes only more storage", async ({ page }) => {
  await serve(page, ...grown({ storage_gib: 20 }))
  await page.goto("/p/p1/databases/x1")
  await page.getByRole("button", { name: "Resize storage" }).click()
  const dialog = page.getByRole("dialog", { name: "Resize storage" }), send = dialog.getByRole("button", { name: "Resize storage" })
  await expect(page.getByText("Grow storage")).toHaveCount(0)
  await dialog.getByRole("spinbutton").fill("20")
  await expect(send).toBeDisabled()
  await dialog.getByRole("spinbutton").fill("21")
  await expect(send).toBeEnabled()
})

test("a disk that is almost full is said before writes fail, with the growth beside it, and a use that is not known is said as that", async ({ page }) => {
  const warning = "The disk of instance pc-x-1-2 is 91 % full. Grow the storage before writes fail."
  const [service, row] = grown({ storage_gib: 20, replicas: 3, disk: { state: "almost_full", used_percent: 91, message: warning,
    instances: [{ name: "pc-x-1-1", used_percent: 60 }, { name: "pc-x-1-2", used_percent: 91 }] } })
  const { sent } = await serve(page, service, row, () => { row.data.database.disk = { state: "unknown" }; return {} })
  await page.goto("/p/p1/databases/x1")
  await expect(page.locator("dd", { hasText: "pc-x-1-1 60 %, pc-x-1-2 91 %, the others are not known" })).toHaveCount(1)
  await page.getByRole("status").filter({ hasText: warning }).getByRole("button", { name: "Grow storage" }).click()
  const dialog = page.getByRole("dialog", { name: "Resize storage" })
  await expect(dialog.getByRole("spinbutton")).toHaveValue("20") // the database runs: only more storage is taken
  await expect(dialog.getByRole("button", { name: "Resize storage" })).toBeDisabled()
  await dialog.getByRole("spinbutton").fill("40")
  await dialog.getByRole("button", { name: "Resize storage" }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "RESIZE_STORAGE", data: { storageGiB: 40 } }])
  await expect(page.getByText(warning)).toHaveCount(0)
  await expect(page.locator("dd", { hasText: "Not known" })).toHaveCount(1)
})

test("a page that stays open shows a disk that fills, while the database stays READY", async ({ page }) => {
  await page.clock.install()
  const [service, row] = grown({ storage_gib: 20, disk: { state: "ok", used_percent: 40, instances: [{ name: "pc-x-1-1", used_percent: 40 }] } })
  await serve(page, service, row)
  await page.goto("/p/p1/databases/x1")
  await expect(page.locator("dd", { hasText: "40 %" })).toHaveCount(1)
  const said = "The disk is full: writes that need more room fail, reads still work. Grow the storage."
  row.data.database.disk = { state: "full", used_percent: 100, message: said, instances: [{ name: "pc-x-1-1", used_percent: 100 }] }
  await page.clock.runFor(61_000)
  await expect(page.getByText(said)).toHaveCount(0) // not faster than the disk is read
  await page.clock.runFor(250_000)
  await expect(page.getByRole("status").filter({ hasText: said }).getByRole("button", { name: "Grow storage" })).toBeVisible()
})

test("a page that is open before the first reading of a new database's disk shows it", async ({ page }) => {
  await page.clock.install()
  const [service, row] = grown({ storage_gib: 20, status: "PROGRESSING" })
  await serve(page, service, row)
  await page.goto("/p/p1/databases/x1")
  await expect(page.getByText("Working on it")).toBeVisible()
  row.data.database.status = "READY"
  await page.clock.runFor(16_000)
  await expect(page.getByText("Working on it")).toHaveCount(0)
  const said = "The disk is full: writes that need more room fail, reads still work. Grow the storage."
  row.data.database.disk = { state: "full", used_percent: 100, message: said, instances: [{ name: "pc-x-1-1", used_percent: 100 }] }
  await page.clock.runFor(301_000)
  await expect(page.getByRole("status").filter({ hasText: said })).toBeVisible()
})

test("a storage shortfall appears and clears on an open page even without disk use readings", async ({ page }) => {
  await page.clock.install()
  const [service, row] = grown({ engine: "mysql", storage_gib: 40 })
  await serve(page, service, row)
  await page.goto("/p/p1/databases/x1")
  await expect(instances(page)).toHaveText("1")
  const message = "The smallest volume is 20 GiB. Billing uses 40 GiB per instance."
  row.data.database.storage_shortfall = { actual_gib: 20, message }
  await page.clock.runFor(301_000)
  await expect(page.getByRole("status").filter({ hasText: message })).toBeVisible()
  await expect(page.getByText("Disk in use")).toHaveCount(0)
  await page.goto("/p/p1/databases")
  await expect(page.getByText("Storage shortfall")).toBeVisible()
  delete row.data.database.storage_shortfall
  await page.clock.runFor(301_000)
  await expect(page.getByText("Storage shortfall")).toHaveCount(0)
})

test("a database that has stopped with a full disk shows one message, and one whose row says nothing of the disk shows no use", async ({ page }) => {
  const said = "The disk is full: writes that need more room fail, reads still work. Grow the storage."
  const [service, row] = grown({ storage_gib: 20, status: "PROGRESSING", disk_full: true, status_message: "The disk is full. Grow the storage.", disk: { state: "full", message: said } })
  await serve(page, service, row)
  await page.goto("/p/p1/databases/x1")
  await expect(page.getByRole("button", { name: "Grow storage" })).toHaveCount(1)
  await expect(page.getByText(said)).toHaveCount(0)
  Object.assign(row.data.database, { status: "READY", disk_full: undefined, status_message: undefined })
  await page.reload()
  await expect(page.getByRole("status").filter({ hasText: said }).getByRole("button", { name: "Grow storage" })).toBeVisible()
  delete row.data.database.disk
  await page.reload()
  await expect(instances(page)).toHaveText("1")
  await expect(page.getByText("Disk in use")).toHaveCount(0)
})

test("a choice that the scale dialog stops offering while it is open is not sent", async ({ page }) => {
  await page.clock.install()
  const [service, row] = grown({ replicas: 3, status: "PROGRESSING" }) // no ready count yet
  await serve(page, service, row)
  await page.goto("/p/p1/databases/x1")
  await page.getByRole("button", { name: "Scale replicas" }).click()
  const dialog = page.getByRole("dialog", { name: "Scale replicas" })
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "5 — high availability" }).click()
  await expect(dialog.getByRole("button", { name: "Apply" })).toBeEnabled()
  row.data.database.replicas_ready = 1
  await page.clock.runFor(16_000)
  await expect(page.locator("dd", { hasText: "1 of 3 ready" })).toHaveCount(1)
  await expect(dialog.getByRole("combobox")).toHaveText("3 — high availability")
  await expect(dialog.getByRole("button", { name: "Apply" })).toBeDisabled()
})

test("a database row without the ready count shows the instances asked for, and is not read again", async ({ page }) => {
  await page.clock.install()
  const [service, row] = grown({ replicas: 3 })
  await serve(page, service, row)
  await page.goto("/p/p1/databases/x1")
  await expect(instances(page)).toHaveText("3")
  await expect(page.getByTestId("db-single-instance")).toHaveCount(0)
  row.data.database.replicas = 5
  await page.clock.runFor(61_000)
  await expect(instances(page)).toHaveText("3")
})

test("a database of an older release: the scale dialog names its long shutdown, and a new database gets no more instances than fit", async ({ page }) => {
  const { sent } = await serve(page,
    { provider: "dbaas", databasePlatformVersion: "0.5.3", databaseMaxNewReplicas: 1, databaseEngines: { postgresql: { versions: ["17"], replicas: [1, 3] } } },
    { type: "DATABASE_CLUSTER", data: { database: { id: "pc-x-1", name: "orders", engine: "postgresql", version: "17", chart_version: "0.6.2", replicas: 1, status: "READY", sync_status: "Synced", shutdown_wait_seconds: 180 } } })
  await page.goto("/p/p1/databases/x1")
  await page.getByRole("button", { name: "Scale replicas" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Open connections are closed after 180 seconds")
  await expect(dialog).not.toContainText("some seconds")
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "3 — high availability" }).click() // offered: the database's own chart decides
  await dialog.getByRole("button", { name: "Cancel" }).click()

  await page.goto("/p/p1/databases")
  await page.getByRole("button", { name: "Create database" }).first().click()
  await dialog.getByRole("combobox").filter({ hasText: "single node" }).click()
  await expect(page.getByRole("option")).toHaveText(["1 — single node"])
  expect(sent).toEqual([])
})

test("an old system image: the dialog says what stops, a refusal stays in it, and the page follows the update", async ({ page }) => {
  await page.clock.install()
  const OLD = "This database runs an older system image that gets no more fixes. Use Update system image on the database's page to get them; the major version of PostgreSQL stays the same."
  const UPDATING = "The system image is being updated. Do not create tables or indexes until this message is gone."
  const why = "Nothing was changed. The new image sorts text by other rules, has other time zone data and rounds some mathematical functions differently. These depend on that, or ProxCloud cannot judge them: index public.i (collation en-x-icu) in app."
  const [service, row] = grown({ notice: OLD, system_image_update: true })
  let refuse = true
  const { sent } = await serve(page, service, row, () => {
    if (refuse) return { status: 409, message: why }
    Object.assign(row.data.database, { notice: UPDATING, system_image_update: undefined, system_image_updating: true })
    return {}
  })
  await page.goto("/p/p1/databases/x1")
  const note = page.getByRole("note"), open = page.getByRole("button", { name: "Update system image" })
  await expect(note).toHaveText(OLD)
  await open.click()
  const dialog = page.getByRole("dialog", { name: "Update system image" })
  await expect(dialog).toContainText("The database is away while it restarts, and until the new image is downloaded.")
  await expect(dialog).toContainText("This database has no backups.")
  await expect(dialog).toContainText("old names of time zones, such as Asia/Saigon")
  await expect(dialog).toContainText("cannot read values encrypted with bf, des or cast5")
  await expect(dialog).not.toContainText(/\d seconds/) // nothing measured for one instance
  expect(sent).toEqual([])
  await dialog.getByRole("button", { name: "Check and update" }).click()
  await expect(dialog.getByRole("alert")).toHaveText(why)
  refuse = false
  await dialog.getByRole("button", { name: "Check and update" }).click()
  await expect(dialog).toHaveCount(0)
  expect(sent).toEqual([{ action: "UPDATE_SYSTEM_IMAGE", data: {} }, { action: "UPDATE_SYSTEM_IMAGE", data: {} }])
  await expect(note).toHaveText(UPDATING)
  await expect(open).toHaveCount(0)
  Object.assign(row.data.database, { notice: undefined, system_image_updating: undefined })
  await page.clock.runFor(16_000) // READY all the while: the page reads the row again because the update runs
  await expect(note).toHaveCount(0)

  row.data.database = { ...row.data.database, replicas: 3, notice: OLD, system_image_update: true, backup: { enabled: true } }
  await page.reload()
  await open.click()
  await expect(dialog).toContainText("Where the database then hands over to one of them, nobody could write for 10 and 18 seconds on two test sites")
  await expect(dialog).toContainText("Where it does not hand over yet, nobody can write until the primary is back")
  await expect(dialog).toContainText("A restore to a time before the update opens on the old image")
})

test("system image rebuild requires the exact latest index list, then offers recovery", async ({ page }) => {
  const [service, row] = grown({ notice: "Older image", system_image_update: true })
  const first = { database: "app", name: "public.search", table: "public.posts", size: 8192 }
  const second = { ...first, database: "other", noRows: true }
  let checks = 0
  const { sent } = await serve(page, service, row, ({ action }) => {
    if (action === "GET_INDEX_DEFINITIONS") return { result: [{ ...first, definition: "CREATE INDEX search ON public.posts (word)" }] }
    if (action === "RETRY_INDEX_REBUILD") return {}
    if (action === "LEAVE_INDEX_OUT") {
      Object.assign(row.data.database, { missing_indexes: (row.data.database as { missing_indexes: object[] }).missing_indexes.slice(1) })
      return {}
    }
    if (++checks === 1) return { status: 409, message: "Unique index blocks the change", details: { reason: "system_image_blocked", indexes: [first] } }
    if (checks <= 3) return { status: 409, message: "Confirm rebuild", details: { reason: "indexes_need_rebuild", indexes: checks === 2 ? [first] : [first, second] } }
    Object.assign(row.data.database, { system_image_update: false, system_image_updating: true, missing_indexes: [{ ...first, reason: "the disk is full", ended: false }, { ...second, reason: "a column it uses is gone", ended: true }] })
    return {}
  })
  await page.goto("/p/p1/databases/x1")
  await page.getByRole("button", { name: "Update system image" }).click()
  const dialog = page.getByRole("dialog", { name: "Update system image" })
  const check = dialog.getByRole("button", { name: "Check and update" })
  const tick = dialog.getByRole("checkbox", { name: /Rebuild these indexes/ })
  const submit = dialog.getByRole("button", { name: "Update and rebuild" })
  await check.click()
  await expect(dialog).toContainText("Unique index blocks")
  await expect(dialog).toContainText("app.public.search on public.posts")
  await expect(tick).toHaveCount(0)
  await check.click()
  await expect(submit).toBeDisabled()
  await tick.check()
  await submit.click()
  await expect(dialog).toContainText("other.public.search")
  await expect(dialog).toContainText("No matching rows were available")
  await expect(tick).not.toBeChecked()
  await expect(submit).toBeDisabled()
  await tick.check()
  await submit.click()
  await expect(dialog).toHaveCount(0)
  expect(sent[3]).toEqual({ action: "UPDATE_SYSTEM_IMAGE", data: { rebuildIndexes: [{ database: "app", name: first.name }, { database: "other", name: second.name }] } })
  await page.reload()
  await expect(page.getByText("Index app.public.search is missing: the disk is full")).toBeVisible()
  await expect(page.getByRole("button", { name: /Leave out/ })).toHaveCount(0)
  Object.assign(row.data.database, { system_image_updating: false, can_leave_index_out: true })
  await page.reload()
  await page.getByRole("button", { name: "Show definitions" }).click()
  await expect(page.getByText("CREATE INDEX search ON public.posts (word)")).toBeVisible()
  await page.getByRole("button", { name: "Create again" }).click()
  await expect.poll(() => sent.at(-1)?.action).toBe("RETRY_INDEX_REBUILD")
  // One that cannot come back is not tried again, only put away.
  await expect(page.getByText("Index other.public.search was not rebuilt: a column it uses is gone")).toBeVisible()
  await page.getByRole("button", { name: "Leave out app.public.search" }).click()
  await expect(page.getByText("Index app.public.search is missing")).toHaveCount(0)
  expect(sent.at(-1)).toEqual({ action: "LEAVE_INDEX_OUT", data: { database: "app", name: first.name } })
  await expect(page.getByRole("button", { name: "Create again" })).toHaveCount(0)
})

// What the drills of the engines showed (docs/managed-dbaas.md, "What was tried of the other engines"): the page, the
// dialogs and the create form say it, and call only that "high availability" where another instance took over.
const HA = "3 — high availability", COUNT = "3 instances"
for (const { engine, says, create, scale } of [
  { engine: "valkey", says: "Keep one instance: with several, nothing takes over when a machine fails", create: "3 — nothing takes over", scale: "3 — nothing takes over" },
  { engine: "kafka", says: "Topics made with one broker keep one copy when you add brokers. Brokers cannot be removed again", create: HA, scale: COUNT },
  { engine: "opensearch", says: "With one instance a new size, setting or version never takes effect, and after an upgrade the database takes no new index. With three instances all of this works, and you cannot go back to one.", create: HA, scale: HA },
  { engine: "ferretdb", says: "nobody could write until it was back. Going back to one keeps the data.", create: COUNT, scale: COUNT },
  { engine: "mysql", says: "After a restart, such as for a new size or after a crash, a database with one instance does not come back until your operator repairs it.", create: COUNT, scale: COUNT },
]) {
  test(`${engine}: the page, the dialog and the create form do not promise more of its instances than they do`, async ({ page }) => {
    const [service, row] = grown({ engine })
    await serve(page, { ...service, databaseEngines: { [engine]: { versions: ["17"], replicas: [1, 2, 3] } } }, row)
    const two = engine === "valkey" ? "2 — nothing takes over" : "2 instances" // two of kafka or opensearch are no majority either
    await page.goto("/p/p1/databases/x1")
    await expect(page.getByTestId("db-single-instance")).toContainText(says)
    await expect(page.getByTestId("db-single-instance")).not.toContainText("we recommend several instances")
    await page.getByRole("button", { name: "Scale replicas" }).click()
    const dialog = page.getByRole("dialog")
    await expect(dialog).toContainText(says)
    await expect(dialog).not.toContainText("the data itself is kept")
    await dialog.getByRole("combobox").click()
    await expect(page.getByRole("option")).toHaveText(["1 — single node", two, scale])
    await page.keyboard.press("Escape")
    await dialog.getByRole("button", { name: "Cancel" }).click()

    await page.getByRole("button", { name: "All databases" }).click()
    await page.getByRole("button", { name: "Create database" }).first().click()
    await expect(dialog.getByTestId("db-instances-note")).toContainText(says)
    await dialog.getByRole("combobox").filter({ hasText: "single node" }).click()
    await expect(page.getByRole("option")).toHaveText(["1 — single node", two, create])
    await page.getByRole("option").nth(2).click()
    await expect(dialog.getByTestId("db-instances-note")).toContainText(says) // beside the choice of several too
    await dialog.getByRole("button", { name: "Cancel" }).click()

    await page.goto("/p/p1/databases/x1")
    await page.getByTestId("db-single-instance").getByRole("link", { name: "What stops when" }).click()
    await page.getByRole("link", { name: "Other engines" }).first().click()
    await expect(page.getByRole("heading", { name: "Other engines" })).toBeInViewport()
  })
}

test("opensearch with one instance, where the location offers no more: no dialog says that a change takes effect", async ({ page }) => {
  const NEVER = "With one instance a new size, setting or version never takes effect, and after an upgrade the database takes no new index."
  const [service, row] = grown({ engine: "opensearch", version: "3.3.0", cpu: 1, memory_gib: 2 })
  await serve(page, { ...service, databaseEngines: { opensearch: { versions: ["3.3.0", "3.10.1"], replicas: [1] } },
    databaseParameters: { opensearch: [{ name: "search.max_buckets", kind: "int", min: "1000", max: "1000000", restart: true }] } }, row)
  await page.goto("/p/p1/databases/x1")
  await expect(page.getByTestId("db-single-instance")).toContainText(`${NEVER} Ask your operator for three.`)
  const dialog = page.getByRole("dialog")
  for (const [button, promise] of [["Resize", "briefly unavailable"], ["Upgrade version", "brief failover"], ["Autoscale", ""]]) {
    await page.getByRole("button", { name: button, exact: true }).click()
    await expect(dialog).toContainText(NEVER)
    if (promise) await expect(dialog).not.toContainText(promise)
    await dialog.getByRole("button", { name: "Cancel" }).click()
  }
  await page.getByRole("tab", { name: "Configuration" }).click()
  await page.getByRole("button", { name: "Edit configuration" }).click()
  await dialog.getByRole("textbox").fill("2000")
  await expect(dialog).toContainText(NEVER)
  await expect(dialog).not.toContainText(/apply in place|These changes restart/)
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(page.getByText("Configuration saved")).toBeVisible()
  await expect(page.getByText("Configuration applied")).toHaveCount(0)

  // Three instances take each of them: the general texts are right again.
  row.data.database.replicas = 3
  await page.reload()
  await expect(page.getByTestId("db-single-instance")).toHaveCount(0)
  await page.getByRole("button", { name: "Resize", exact: true }).click()
  await expect(dialog).toContainText("Instances restart with a rolling update")
})

test("mysql with one instance: a setting that restarts it says so, and that it then stays down", async ({ page }) => {
  const [service, row] = grown({ engine: "mysql", version: "8.4" })
  await serve(page, { ...service, databaseEngines: { mysql: { versions: ["8.4"], replicas: [1] } },
    databaseParameters: { mysql: [{ name: "innodb_buffer_pool_size", kind: "bytes", min: "128MB", max: "128GB", restart: true }] } }, row)
  await page.route(`${API}/project/p1/cloud/x1/action`, (route) => route.request().method() === "POST"
    ? route.fulfill({ headers: CORS, json: { data: { result: "UPDATING", restarts: true } } }) : route.fallback())
  await page.goto("/p/p1/databases/x1")
  await page.getByRole("tab", { name: "Configuration" }).click()
  await page.getByRole("button", { name: "Edit configuration" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("a database with one instance does not come back until your operator repairs it.")
  await expect(dialog).not.toContainText("These changes restart the database.")
  await dialog.getByRole("textbox").fill("1GB")
  await expect(dialog).toContainText("These changes restart the database.")
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(page.getByText("Configuration applied — the database will restart")).toBeVisible()
})

for (const engine of ["opensearch", "mysql"]) {
  test(`${engine}: a delete does not promise that the disks go with it`, async ({ page }) => {
    const KEPT = "Its disks are kept until the last database of this project at this location is deleted."
    const [service, row] = grown({ engine })
    await serve(page, service, row)
    await page.goto("/p/p1/databases/x1")
    await expect(page.getByText(`You lose the database and its data for good. ${KEPT}`)).toBeVisible()
    await expect(page.getByText("Deletes the instance and its storage")).toHaveCount(0)
    await page.getByRole("button", { name: "Delete database" }).click()
    const dialog = page.getByRole("dialog", { name: "Delete database" })
    await expect(dialog).toContainText(`You lose “orders” and all data in it. This cannot be undone. ${KEPT}`)
    await dialog.getByRole("button", { name: "Cancel" }).click()
    await page.getByRole("button", { name: "All databases" }).click()
    await page.getByRole("button", { name: "Database actions" }).click()
    await page.getByRole("menuitem", { name: "Delete" }).click()
    await expect(dialog).toContainText(`All data in the database is lost. This cannot be undone. ${KEPT}`)
    await page.goto("/p/p1/databases/x1")
    row.data.database.engine = "postgresql"
    await page.reload()
    await expect(page.getByText("Deletes the instance and its storage. Backups already taken are kept")).toBeVisible()
  })
}

test("mysql: not to be used, said on its page and where a completed backup is restored, and nothing is switched off", async ({ page }) => {
  const WARNING = "Do not use MySQL for now: its backups fail, and a restored database can say READY and be empty."
  const [service, row] = grown({ engine: "mysql", version: "8.4", replicas: 3, backup: { enabled: true, schedule: "0 2 * * *", retention_days: 7 } })
  await serve(page, { ...service, databaseBackupConfigured: true, databaseEngines: { mysql: { versions: ["8.4"], replicas: [1, 3] } } }, row)
  await page.route(`${API}/project/p1/cloud/x1/action`, async (route) => {
    if (route.request().method() !== "POST" || route.request().postDataJSON().action !== "LIST_BACKUPS") return route.fallback()
    await route.fulfill({ headers: CORS, json: { data: { result: [{ name: "pc-x-1-b-1", phase: "Succeeded", finishedAt: "2026-12-24T02:00:00Z" }] } } })
  })
  await page.goto("/p/p1/databases/x1")
  await expect(page.getByRole("note")).toHaveText(WARNING)
  await page.getByRole("tab", { name: "Backups" }).click()
  await expect(page.getByRole("note")).toHaveText(WARNING)
  await expect(page.getByText("READY does not prove that your data is in it: look before you rely on it.")).toBeVisible()
  await page.getByRole("button", { name: "Restore", exact: true }).click()
  const dialog = page.getByRole("dialog", { name: "Create database" })
  await expect(dialog.getByRole("note")).toHaveText(WARNING)
  await dialog.getByLabel("Name").fill("copy")
  await expect(dialog.getByRole("button", { name: "Create database" })).toBeEnabled()
})

test("the guide both pages link to opens", async ({ page }) => {
  await page.goto("/docs/guides/high-availability")
  await expect(page.getByRole("heading", { level: 1, name: "What stops when" })).toBeVisible()
})
