import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const cors = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const kube = "KUBERNETES_CLUSTER", db = "DATABASE_CLUSTER"
const scope = (serviceId: string) => ({ serviceId, region: `region-${serviceId}` })
const row = (service: string, type: string, data: object) => ({
  id: `row-${service}`, externalId: `id-${service}`, type, projectId: "p1", ...scope(service), data,
})
const providers = (location: string, suffix = location) => [
  { location, ...scope(`k-${suffix}`), provider: "kamaji", resourceTypes: [kube], computeServiceId: location },
  { location, ...scope(`d-${suffix}`), provider: "dbaas", resourceTypes: [db] },
]
const place = (location: string) => [
  { location, ...scope(location), provider: "proxmox", resourceTypes: ["NETWORK", "SERVER"] },
  ...providers(location),
]
const cluster = (id: string) => row(`k-${id}`, kube, { cluster: {
  name: `cluster-${id}`, version: "1.35.10", status: "READY", sync_status: "Synced", cp_replicas: 1, node_groups: [],
} })
const database = (id: string) => row(`d-${id}`, db, { database: {
  id: `id-d-${id}`, name: `orders-${id}`, engine: "mariadb", version: "11.8", status: "READY", replicas: 1,
  databases: [{ name: "orders" }], users: [{ name: "reader" }], backup: { enabled: true, retentionDays: 7 },
  parameters: { max_connections: "120" },
} })
const network = (id: string) => row(id, "NETWORK", { network: { id: `net-${id}`, name: `network-${id}` } })
const choose = async (page: Page, at: string) => {
  await page.getByRole("button", { name: /^Location:/ }).click()
  await page.getByRole("menuitem", { name: `City ${at}` }).click()
}

type Call = { method: string; path: string; service?: string; region?: string; body?: { type?: string; action?: string; data?: unknown } }
async function serve(page: Page, sites = ["west", "east"], extra = false) {
  const calls: Call[] = []
  const locations = [...sites.flatMap((s) => place(s)), ...(extra ? providers("east", "second") : [])]
  const omitted = new Set<string>() // Older catalogs omit closed providers even when they still hold rows.
  const rows = [...sites, ...(extra ? ["second"] : [])].flatMap((s) => [cluster(s), database(s), network(s)])
  const project = { id: "p1", name: "Project", status: "ENABLED", services: locations }
  await page.addInitScript(([key, user]) => sessionStorage.setItem(key, user), [
    `oidc.user:${issuer}:proxcloud-ui`, JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid",
      expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u1", email: "pat@example.com" } }),
  ])
  await page.route(`${issuer}/**`, (route) => route.fulfill({ status: 404, headers: cors }))
  await page.route(`${api}/**`, async (route) => {
    const req = route.request(), path = req.url().slice(api.length)
    const ok = (data: unknown) => route.fulfill({ headers: cors, json: { data } })
    if (req.method() === "OPTIONS") return route.fulfill({ status: 204, headers: cors })
    const service = req.headers()["x-service-id"], region = req.headers()["x-region-id"]
    const body = req.postDataJSON()
    calls.push({ method: req.method(), path, service, region, body })
    if (path === "/user") return ok({ id: "u1", sub: "u1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/init/p1") return ok({ ...MAY_ALL, menu: { items: { kubernetes: { enabled: true }, database: { enabled: true } } } })
    if (path === "/project/p1/resource-types") return ok(locations.filter((l) => !omitted.has(l.serviceId)).map((entry) => ({
      ...entry, displayName: `City ${entry.location}`, serviceName: entry.serviceId,
      counts: Object.fromEntries([kube, db].map((type) => [type, rows.filter((r) => r.type === type &&
        !locations.some((l) => l.serviceId === r.serviceId && l.location && l.location !== entry.location)).length])),
    })))
    if (path === "/project/p1/service") return ok(locations.map(({ serviceId: id, provider }) => ({
      id, provider, type: "CLOUD", status: "PUBLIC", kubernetesVersions: [id === "k-west" ? "1.34.2" : id === "k-second" ? "1.36.1" : "1.35.10"],
      databaseParameters: { mariadb: [{ name: "max_connections", kind: "int" }] },
      databaseBackupConfigured: true, databaseEngines: id === "d-west" ? { postgresql: { versions: ["17"] } } : { mariadb: { versions: ["11.8"] }, valkey: { versions: ["8"] } },
    })))
    if (path.startsWith("/project/p1/resource?")) {
      const params = new URL(req.url()).searchParams
      const at = params.get("location")
      return ok(rows.filter((r) => r.type === params.get("type") && (!at || !locations.some((l) => l.serviceId === r.serviceId && l.location && l.location !== at))))
    }
    if (path === "/project/p1/quota-usage") return ok({ storage: {}, gpu: { limits: {}, usage: {} } })
    if (path === "/project/p1/cloud/action") return ok({ result: [{ externalId: `size-${service}`, data: { name: `size-${service}`, vcpus: 1, ram: 1024 } }] })
    if (path === "/project/p1/cloud") {
      if (body.type === "NETWORK") rows.push(network(service))
      return ok({ id: "new" })
    }
    if (path.endsWith("/action")) return ok({ result: body.action === "LIST_BACKUPS" ? [{ name: "copy", phase: "completed" }] : "UPDATING" })
    const detail = rows.find((r) => path === `/project/p1/cloud/${r.id}`)
    if (detail) return ok(detail)
    return route.fulfill({ status: 404, headers: cors, json: { errors: { code: 404, message: "not found" } } })
  })
  return { calls, locations, rows, omitted }
}

const openCreate = async (page: Page, kind: string) => {
  await page.getByRole("button", { name: `Create ${kind}` }).first().click()
  return page.getByRole("dialog")
}

test("one location keeps the original requests and has no switch or extra detail lookup", async ({ page }) => {
  const { calls } = await serve(page, ["east"])
  await page.goto("/p/p1/kubernetes")
  await expect(page.getByRole("button", { name: "cluster-east", exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: /^Location:/ })).toHaveCount(0)
  const form = await openCreate(page, "cluster")
  await expect(form.getByLabel("Network", { exact: true })).toContainText("network-east")
  await expect(form).toContainText("never spans")
  await form.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "cluster-east", exact: true }).click()
  await expect(page.getByRole("button", { name: "All clusters" })).toBeVisible()
  await expect(page.getByText(/the whole cluster lives here/)).toBeVisible()
  await page.goto("/p/p1/databases/row-d-east")
  await page.getByRole("tab", { name: "Backups" }).click()
  await expect(page.getByText("copy", { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: /^Location:/ })).toHaveCount(0)
  const sent = calls.filter((c) => /\/resource\?|\/cloud\/[^/]+$|\/quota-usage/.test(c.path) || c.body?.action === "LIST_BACKUPS")
  expect(sent.map((c) => [c.method, c.path, c.service, c.region, c.body?.action].join(" ")).sort()).toEqual([
    ["resource?type=KUBERNETES_CLUSTER", "k-east"], ["cloud/action", "east", "LIST_FLAVORS"], ["quota-usage", "east"],
    ["resource?type=NETWORK", "east"], ["resource?type=SERVER", "east"], ["resource?type=SECURITY_GROUP", "east"],
    ["resource?type=DATABASE_CLUSTER", "d-east"], ["cloud/row-d-east/action", "d-east", "LIST_BACKUPS"],
  ].map(([path, id, action]) => [path === "quota-usage" ? "GET" : "POST", `/project/p1/${path}`, id, `region-${id}`, action].join(" ")).sort())
})

test("one location can still create its first network without a NETWORK offer", async ({ page }) => {
  const { calls, locations, rows } = await serve(page, ["east"])
  locations[0].resourceTypes = ["SERVER"]
  rows.splice(rows.findIndex((r) => r.type === "NETWORK"), 1)
  await page.goto("/p/p1/kubernetes")
  const form = await openCreate(page, "cluster")
  await form.getByRole("button", { name: "Create a network for this cluster" }).click()
  await expect(form.getByLabel("Network", { exact: true })).toContainText("network-east")
  expect(calls.filter((c) => c.body?.type === "NETWORK")).toEqual([{
    method: "POST", path: "/project/p1/cloud", service: "east", region: "region-east", body: { type: "NETWORK", data: { name: "kubernetes-net" } },
  }])
})

for (const [path, kind, type, provider] of [["kubernetes", "cluster", kube, "kamaji"], ["databases", "database", db, "dbaas"]]) {
  test(`${path}: a single site keeps its unassigned provider before the first create`, async ({ page }) => {
    const { locations, rows } = await serve(page, ["east"])
    rows.splice(rows.findIndex((r) => r.type === type), 1)
    Object.assign(locations.find((l) => l.provider === provider)!, { location: undefined })
    await page.goto(`/p/p1/${path}`)
    await expect(page.getByRole("button", { name: `Create ${kind}` }).first()).toBeEnabled()
    await expect(page.getByRole("button", { name: /^Location:/ })).toHaveCount(0)
  })

  test(`${path}: switch, count elsewhere and list retained rows without allowing create`, async ({ page }) => {
    const { rows, locations, calls } = await serve(page)
    rows.splice(rows.findIndex((r) => r.type === type && r.serviceId.endsWith("west")), 1)
    locations.find((l) => l.location === "east" && l.provider === provider)!.resourceTypes = []
    await page.goto(`/p/p1/${path}`)
    await page.getByRole("button", { name: "1 in City east" }).click()
    await expect(page.getByRole("button", { name: kind === "cluster" ? "cluster-east" : "orders-east", exact: true })).toBeVisible()
    await expect(page.getByRole("button", { name: `Create ${kind}` })).toBeDisabled()
    expect(calls.filter((c) => c.path.includes(`type=${type}`)).map((c) => c.path)).toEqual(
      ["west", "east"].map((id) => `/project/p1/resource?type=${type}&location=${id}`))
  })

  test(`${path}: a detail link finds a closed provider missing from the catalog`, async ({ page }) => {
    const { rows, omitted } = await serve(page)
    const target = rows.find((r) => r.type === type && r.serviceId.endsWith("east"))!
    omitted.add(target.serviceId)
    await page.goto(`/p/p1/${path}/${target.id}?location=west`)
    await expect(page).toHaveURL(/location=east$/)
    await expect(page.getByRole("heading", { name: kind === "cluster" ? "cluster-east" : "orders-east" })).toBeVisible()
    await expect(page.getByRole("button", { name: "Location: City east" })).toBeVisible()
  })

  test(`${path}: refreshing the provider list cannot retarget an open form`, async ({ page }) => {
    const { locations } = await serve(page, ["west", "east"], true)
    const now = Date.now()
    await page.clock.setFixedTime(now)
    await page.goto(`/p/p1/${path}?location=east`)
    const form = await openCreate(page, kind)
    const picker = form.getByRole("combobox", { name: "Provider" })
    await expect(picker).toContainText("-east")
    const refresh = async (after: number) => {
      const fetched = page.waitForResponse((r) => r.url().endsWith("/resource-types") && r.request().method() === "GET")
      await page.clock.setFixedTime(now + after)
      await page.evaluate(() => {
        window.dispatchEvent(new Event("offline"))
        window.dispatchEvent(new Event("online"))
      })
      await fetched
    }
    locations.reverse()
    await refresh(30_000)
    await expect(picker).toContainText("-east")
    locations.splice(locations.findIndex((l) => l.location === "east" && l.provider === provider && l.serviceId.endsWith("east")), 1)
    await refresh(60_000)
    await expect(form.getByRole("alert")).toContainText("no longer available")
    await expect(form.getByRole("button", { name: `Create ${kind}` })).toBeDisabled()
  })

  test(`${path}: Back asks before discarding a draft made with a button`, async ({ page }) => {
    await serve(page)
    await page.goto(`/p/p1/${path}`)
    await choose(page, "east")
    await expect(page).toHaveURL(/location=east$/)
    const form = await openCreate(page, kind)
    await expect(form.getByRole("combobox", { name: /Location|Provider/ })).toHaveCount(0)
    await form.getByRole("button", { name: kind === "cluster" ? "Add group" : "Valkey" }).click()
    if (kind === "cluster") await form.getByRole("button", { name: "Remove group" }).first().click()
    const ask = page.waitForEvent("dialog").then((d) => d.dismiss())
    await page.goBack()
    await ask
    await expect(form).toBeVisible()
    await expect(page).toHaveURL(/location=east$/)
  })
}

test("Kubernetes uses the worker location for sizes, quota and the first network, and Kamaji for create", async ({ page }) => {
  const { rows, calls } = await serve(page)
  rows.splice(rows.findIndex((r) => r.id === "row-east"), 1)
  rows.push(network("retired")) // a detached provider's rows are returned at both locations
  await page.goto("/p/p1/kubernetes?location=east")
  const form = await openCreate(page, "cluster")
  await expect(form).toContainText("Location: City east")
  await expect(form).toContainText("never spans")
  await form.locator("#k8s-name").fill("new")
  await form.getByRole("button", { name: "Create a network for this cluster" }).click()
  await expect(form.getByLabel("Network", { exact: true })).toContainText("network-east")
  await form.getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
  await page.getByRole("option", { name: /size-east/ }).click()
  await page.evaluate(() => localStorage.setItem("project-location:p1", "west"))
  await form.getByRole("button", { name: "Create cluster" }).click()
  await expect(form).toHaveCount(0)
  expect(calls.filter((c) => c.path.includes("quota-usage") || c.body?.action === "LIST_FLAVORS" || c.path.includes("type=NETWORK"))
    .map((c) => c.service)).toEqual(["east", "east", "east", "east"])
  expect(calls.filter((c) => c.body?.type)).toMatchObject([
    { service: "east", region: "region-east", body: { type: "NETWORK" } },
    { service: "k-east", region: "region-k-east", body: { type: kube, data: { networkId: "net-east", version: "1.35.10" } } },
  ])
})

test("database and cluster forms offer just the two providers here, and submit to the one picked", async ({ page }) => {
  const { calls, locations } = await serve(page, ["west", "east"], true)
  Object.assign(locations.find((l) => l.serviceId === "k-east")!, { computeServiceId: "west" })
  for (const [path, kind, prefix] of [["databases", "database", "d"], ["kubernetes", "cluster", "k"]]) {
    await page.goto(`/p/p1/${path}?location=east`)
    const form = await openCreate(page, kind)
    if (kind === "cluster") await expect(form).not.toContainText("never spans")
    await form.getByRole("combobox", { name: "Provider" }).click()
    await expect(page.getByRole("option")).toHaveText([new RegExp(`${prefix}-east`), new RegExp(`${prefix}-second`)])
    await page.getByRole("option").last().click()
    await form.getByLabel("Name", { exact: true }).first().fill("new")
    if (kind === "cluster") {
      await form.getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
      await page.getByRole("option", { name: /size-east/ }).click()
    } else {
      await form.getByRole("button", { name: "Valkey" }).click()
    }
    await form.getByRole("button", { name: `Create ${kind}` }).click()
    await expect(form).toHaveCount(0)
  }
  expect(calls.filter((c) => c.body?.type)).toMatchObject([
    { service: "d-second", body: { type: db, data: { engine: "valkey" } } },
    { service: "k-second", body: { type: kube } },
  ])
})

test("a database link follows the row; its backup copy restores on the same provider", async ({ page }) => {
  const { calls } = await serve(page, ["west", "east"], true)
  await page.goto("/p/p1/databases/row-d-second?location=west")
  await expect(page).toHaveURL(/location=east$/)
  await page.getByRole("tab", { name: "Backups" }).click()
  await page.getByRole("button", { name: "Restore" }).click()
  const form = page.getByRole("dialog")
  await expect(page).toHaveURL(/databases\?location=east$/)
  await expect(form.getByRole("combobox", { name: "Provider" })).toBeDisabled()
  await expect(form).toContainText("Backup to restore: copy")
  // A click on the new link needs no project-wide lookup. Only the final duplicate-ID check does.
  expect(calls.filter((c) => c.path.includes(`type=${db}`)).map((c) => c.path)).toEqual([`/project/p1/resource?type=${db}&location=east`])
  await form.locator("#db-name").fill("copy")
  await form.getByRole("button", { name: "Create database" }).click()
  await expect(form).toHaveCount(0)
  expect(calls.filter((c) => c.body?.action === "LIST_BACKUPS").map((c) => c.service)).toEqual(["d-second", "d-second", "d-second"])
  expect(calls.find((c) => c.body?.type === db)).toMatchObject({ service: "d-second", region: "region-d-second",
    body: { data: { restoreFrom: { sourceDatabaseId: "id-d-second", backupName: "copy" } } } })
})

test("Kubernetes follows a detail link and edits the correct provider and cached list", async ({ page }) => {
  const { calls } = await serve(page, ["west", "east"], true)
  await page.goto("/p/p1/kubernetes/row-k-second?location=west")
  await expect(page).toHaveURL(/location=east$/)
  await expect(page.getByText(/Location: City east/)).toContainText("Location: City east")
  await page.getByRole("button", { name: "Upgrade", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "1.36.1" }).click()
  await dialog.getByRole("button", { name: "Upgrade" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByText("1.36.1", { exact: true })).toBeVisible()
  expect(calls.find((c) => c.body?.action === "UPGRADE")).toMatchObject({ service: "k-second", region: "region-k-second" })
  expect(calls.filter((c) => c.path.includes("resource?type=")).map((c) => c.path).sort()).toEqual(
    [`/project/p1/resource?type=${kube}&location=east`, "/project/p1/resource?type=SECURITY_GROUP&location=east", "/project/p1/resource?type=SERVER"])
  await choose(page, "west")
  await expect(page.getByRole("button", { name: "cluster-west", exact: true })).toBeVisible()
  await expect(page.getByText("cluster-second")).toHaveCount(0)
})

test("database detail edits and list deletes use the row provider, not its neighbour", async ({ page }) => {
  const { calls } = await serve(page, ["west", "east"], true)
  await page.goto("/p/p1/databases/row-d-second?location=east")
  await expect(page.getByRole("definition").filter({ hasText: "City east" })).toBeVisible()
  await page.getByRole("button", { name: "Restart", exact: true }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Restart" }).click()
  await expect(page.getByText("progressing", { exact: true })).toBeVisible()
  await page.getByRole("button", { name: "All databases" }).click()
  await page.getByRole("row", { name: /orders-second/ }).getByRole("button", { name: "Database actions" }).click()
  await page.getByRole("menuitem", { name: "Delete" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Delete" }).click()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  expect(calls.filter((c) => c.body?.action === "RESTART" || c.method === "DELETE")).toMatchObject([
    { path: "/project/p1/cloud/row-d-second/action", service: "d-second", region: "region-d-second" },
    { path: "/project/p1/cloud/row-d-second", service: "d-second", region: "region-d-second" },
  ])
})

test("a closed database provider still serves backup history but not restores", async ({ page }) => {
  const { locations, calls, rows } = await serve(page)
  // A third location with just one attached provider and no active offer.
  Object.assign(locations.find((l) => l.serviceId === "d-east")!, { location: "central", resourceTypes: [] })
  rows.find((r) => r.serviceId === "d-east")!.region = "original"
  await page.goto("/p/p1/databases/row-d-east?location=west")
  await expect(page).toHaveURL(/location=central$/)
  await expect(page.getByRole("button", { name: "Location: City central" })).toBeVisible()
  await page.getByRole("tab", { name: "Backups" }).click()
  await expect(page.getByText("copy", { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "Restore" })).toBeDisabled()
  expect(calls.filter((c) => c.body?.action === "LIST_BACKUPS")).toMatchObject([
    { path: "/project/p1/cloud/row-d-east/action", service: "d-east", region: "original" },
  ])
})

test("a legacy database without a provider cannot borrow the switch's backup provider", async ({ page }) => {
  const { rows, locations, calls } = await serve(page)
  const source = rows.find((r) => r.id === "row-d-east")!
  source.serviceId = ""
  for (const l of locations) if (l.provider === "dbaas") l.region = source.region
  await page.goto("/p/p1/databases/row-d-east?location=east")
  await page.getByRole("tab", { name: "Backups" }).click()
  await expect(page.getByRole("button", { name: "Back up now" })).toBeDisabled()
  await expect(page.getByText(/Could not load backup history/)).toBeVisible()
  expect(calls.some((c) => c.body?.action === "LIST_BACKUPS")).toBe(false)
})

test("the worker compute binding, not a provider's display location, owns the network and size", async ({ page }) => {
  const { locations, calls } = await serve(page)
  Object.assign(locations.find((l) => l.serviceId === "k-east")!, { computeServiceId: "west" })
  await page.goto("/p/p1/kubernetes?location=east")
  const form = await openCreate(page, "cluster")
  await expect(form.getByLabel("Network", { exact: true })).toContainText("network-west")
  await expect(form).not.toContainText(/all worker nodes run here|never spans/)
  await form.getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
  await expect(page.getByRole("option", { name: /size-west/ })).toBeVisible()
  expect(calls.find((c) => c.path.includes("type=NETWORK"))).toMatchObject({ service: "west", path: "/project/p1/resource?type=NETWORK&location=west" })
  expect(calls.find((c) => c.path.endsWith("quota-usage"))).toMatchObject({ service: "west" })
  await page.goto("/p/p1/kubernetes/row-k-east?location=east")
  await expect(page.getByRole("button", { name: "Edit node groups" })).toBeVisible()
  await expect.poll(() => calls.filter((c) => /type=(SERVER|SECURITY_GROUP)/.test(c.path)).map((c) => c.path).sort()).toEqual([
    "/project/p1/resource?type=SECURITY_GROUP&location=west", "/project/p1/resource?type=SERVER",
  ])
})

test("one location does not imply local workers on the create form", async ({ page }) => {
  const { locations } = await serve(page, ["east"])
  Object.assign(locations.find((l) => l.serviceId === "k-east")!, { computeServiceId: "west" })
  await page.goto("/p/p1/kubernetes")
  const form = await openCreate(page, "cluster")
  await expect(form).toContainText("Location: City east")
  await expect(form).not.toContainText(/all worker nodes run here|never spans/)
})

test("one location does not imply local workers on a retained cluster", async ({ page }) => {
  const { rows } = await serve(page, ["east"])
  rows.push(row("west", "SERVER", { server: { name: "retained-worker", k8sCluster: "id-k-east", status: "ACTIVE" } }))
  await page.goto("/p/p1/kubernetes/row-k-east")
  await expect(page.getByRole("row", { name: /retained-worker/ })).toBeVisible()
  await expect(page.getByText(/the whole cluster lives here/)).toHaveCount(0)
})

test("a cluster without a provider stamp cannot claim the first provider's location", async ({ page }) => {
  const { rows } = await serve(page, ["east"])
  rows.find((r) => r.type === kube)!.serviceId = ""
  await page.goto("/p/p1/kubernetes/row-k-east")
  await expect(page.getByText("No worker instances yet.")).toBeVisible()
  await expect(page.getByText(/the whole cluster lives here/)).toHaveCount(0)
})

test("a running cluster keeps its original worker compute after the provider changes", async ({ page }) => {
  const { rows, calls } = await serve(page)
  const name = "id-k-east-workers-hash-first"
  rows.push(
    { ...row("east", "SERVER", { server: { name: "id-k-east-lookalike" } }), id: "other" },
    { ...row("west", "SERVER", { server: { name, k8sCluster: "id-k-east", status: "ACTIVE" } }), id: "worker" },
  )
  await page.goto("/p/p1/kubernetes/row-k-east?location=east")
  await expect(page.getByRole("row", { name: new RegExp(name) })).toBeVisible()
  await expect(page.getByText("id-k-east-lookalike")).toHaveCount(0)
  await expect(page.getByText(/the whole cluster lives here/)).toHaveCount(0)
  await page.getByRole("button", { name: "Edit node groups" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
  await expect(page.getByRole("option", { name: /size-west/ })).toBeVisible()
  expect(calls.filter((c) => c.path.includes("quota-usage") || c.body?.action === "LIST_FLAVORS" || c.path.includes("type=SECURITY_GROUP"))
    .map((c) => c.service)).toEqual(["west", "west", "west"])
})

test("a provider without a worker binding cannot borrow the active location's compute", async ({ page }) => {
  const { locations, calls } = await serve(page)
  Object.assign(locations.find((l) => l.serviceId === "k-east")!, { computeServiceId: undefined })
  await page.goto("/p/p1/kubernetes?location=east")
  const form = await openCreate(page, "cluster")
  await expect(form.getByRole("alert")).toContainText("no longer available")
  await expect(form.getByRole("button", { name: "Create cluster" })).toBeDisabled()
  expect(calls.filter((c) => c.path.includes("quota-usage") || c.body?.action === "LIST_FLAVORS" || c.path.includes("type=NETWORK"))).toEqual([])
})

test("a restore checks for duplicate source IDs even outside the selected list", async ({ page }) => {
  const { rows, calls } = await serve(page)
  await page.goto("/p/p1/databases/row-d-east?location=east")
  await page.getByRole("tab", { name: "Backups" }).click()
  await page.getByRole("button", { name: "Restore" }).click()
  const form = page.getByRole("dialog")
  await expect(form).toContainText("Backup to restore: copy")
  await form.locator("#db-name").fill("restored")
  rows.find((r) => r.serviceId === "d-west")!.externalId = "id-d-east"
  await form.getByRole("button", { name: "Create database" }).click()
  await expect(form.getByRole("alert")).toContainText("Restore unavailable")
  expect(calls.filter((c) => c.body?.type === db)).toHaveLength(0)
})

test("a link from a load balancer can name a cluster by its external ID", async ({ page }) => {
  await serve(page)
  await page.goto("/p/p1/kubernetes/id-k-east?location=west")
  await expect(page).toHaveURL(/location=east$/)
  await expect(page.getByText(/Location: City east/)).toContainText("Location: City east")
})

test("a backup link saved before the switch finds its source before opening the form", async ({ page }) => {
  await serve(page)
  await page.goto("/p/p1/databases?restore=id-d-east&backup=copy")
  await expect(page).toHaveURL(/databases\?location=east$/)
  await expect(page.getByRole("dialog")).toContainText("Backup to restore: copy")
})

for (const [draft, tab, edit, change] of [
  ["changed database grant", "Databases & users", "Manage", "orders"],
  ["staged parameter reset", "Configuration", "Edit configuration", "Reset"],
]) {
  test(`Forward protects a ${draft}`, async ({ page }) => {
    await serve(page)
    await page.goto("/p/p1/databases/row-d-east?location=east")
    await expect(page.getByRole("button", { name: "All databases" })).toBeVisible()
    await choose(page, "west")
    await expect(page).toHaveURL(/databases\?location=west$/)
    await page.goBack()
    await page.getByRole("tab", { name: tab }).click()
    await page.getByRole("button", { name: edit, exact: true }).click()
    const dialog = page.getByRole("dialog")
    await dialog.getByRole("button", { name: change, exact: true }).click()
    const ask = page.waitForEvent("dialog", { timeout: 5000 }).then((d) => d.dismiss())
    await page.goForward()
    await ask
    await expect(dialog).toBeVisible()
    await expect(page).toHaveURL(/location=east$/)
    if (change === "Reset") await expect(dialog.getByLabel("max_connections")).toHaveValue("")
  })
}
