import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const first = {
  id: "existing", name: "Old cluster", config: {
    provider: "proxmox", region: "pve", regions: { pve: { name: "pve", displayName: "Default", country: "US" } },
    network: { cidrPool: "10.100.0.0/15", zones: { overlay: {}, tags: { kind: "vlan", vlanMin: 100, vlanMax: 284 } } },
  },
}
const second = {
  id: "second", name: "New cluster", additionalCluster: true,
  config: { provider: "proxmox", region: "east", attachToNewProjects: false, capabilities: { detectedAt: "2026-01-03T00:00:00Z" } },
}
const status = (serviceId: string) => ({
  serviceId, live: true,
  steps: ["connect", "network", "storage", "templates", "catalog", "golive"].map((id) => ({
    id, state: id === "golive" ? "todo" : "done",
    items: id === "golive" ? [{ id: serviceId === second.id ? "projects" : "attachPolicy", state: "todo", message: "Not attached" }] : [],
  })),
})
const listDown = { apiError: { status: 503, message: "Provider list unavailable" } }
const syncPath = "/admin/job/external-service/sync?serviceId=second"
const syncResult = { serviceId: second.id, ready: true }
const setup = {
  "GET /admin/service": [first, second], "GET /admin/setup/status": status(second.id),
  "GET /admin/service/second": second, [`POST ${syncPath}`]: syncResult,
}

test.beforeEach(async ({ page }) => {
  await page.goto("/system/taxes")
  await expect(page.getByRole("heading", { name: "Taxes", level: 1 })).toBeVisible()
})

test("the first region is pve; adding a cluster starts blank and leaves other steps off the original provider", async ({ page }) => {
  await recordCalls(page, { "GET /admin/setup/status": status(""), "GET /admin/service": [] })
  await navigate(page, "/setup?tab=connect")
  await expect(page.getByLabel("Region", { exact: true })).toHaveValue("pve")
  await recordCalls(page, {
    "GET /admin/setup/status": status(first.id), "GET /admin/service": [first], "POST /admin/service": second,
    "GET /admin/setup/status?live=1&serviceId=second": status(second.id),
    "POST /admin/service/proxmox/auth": { nodes: [{ node: "one", status: "online" }] },
  })
  await page.getByRole("button", { name: "Check again" }).click()
  await page.getByRole("button", { name: "Add another cluster" }).click()
  const region = page.getByLabel("Region", { exact: true })
  await expect(region).toHaveValue("")
  await expect(page.getByRole("tab", { name: /3\. Network/ })).toBeDisabled()
  await expect(page.getByText(/automatic attachment off/)).toBeVisible()
  await expect(page.getByRole("link", { name: /Name the first location/ })).toHaveAttribute("href", "/system/cloud-providers/existing")
  await region.fill("east")
  await page.getByLabel("Provider name").fill(second.name)
  await page.getByLabel("Location display name").fill("East")
  await page.getByLabel("Country").fill("US")
  await page.getByLabel("API URL", { exact: true }).fill("https://example.invalid")
  await page.getByLabel(/^Token secret/).fill("unused")
  await page.getByRole("button", { name: "Run the checks" }).click()
  await expect(page.getByRole("button", { name: "Re-check" })).toBeVisible()
  const save = page.getByRole("button", { name: "Save provider" })
  page.once("dialog", (d) => d.dismiss())
  await save.click()
  expect(await calls(page, "POST", "/admin/service")).toHaveLength(0)
  page.once("dialog", (d) => d.accept())
  await save.click()
  await expect(page).toHaveURL(/serviceId=second/)
  expect((await calls(page, "POST", "/admin/service"))[0].body.config).toMatchObject({
    region: "east", regions: { east: { displayName: "East", country: "US" } }, attachToNewProjects: false,
  })
})

test("Connect works without the provider list and only a current multi-node check skips confirmation", async ({ page }) => {
  await recordCalls(page, {
    "GET /admin/setup/status": status(first.id), "GET /admin/service": listDown, "POST /admin/service": second,
    "GET /admin/setup/status?live=1&serviceId=second": status(second.id),
    "POST /admin/service/proxmox/auth": {
      nodes: [{ node: "one" }, { node: "two" }], checks: [{ id: "nodes", status: "ok", message: "Two nodes found" }],
    },
  })
  await navigate(page, "/setup?tab=connect")
  await expect(page.getByText("The cluster list could not be read")).toBeVisible()
  await page.getByRole("button", { name: "Add another cluster" }).click()
  await expect(page.getByLabel("Region", { exact: true })).toHaveValue("")
  await expect(page.getByLabel("Provider name")).toHaveValue("")
  await expect(page.getByText(/You cannot merge two regions/)).toBeVisible()
  await expect(page.getByRole("link", { name: /Name the first location/ })).toHaveCount(0)
  await page.getByLabel("Region", { exact: true }).fill("east")
  await page.getByLabel("Provider name").fill(second.name)
  const url = page.getByLabel("API URL", { exact: true })
  await url.fill("https://example.invalid")
  await page.getByLabel(/^Token secret/).fill("unused")
  const save = page.getByRole("button", { name: "Save provider" })
  const questions: string[] = []
  page.on("dialog", async (d) => { questions.push(d.message()); await d.dismiss() })
  await save.click()
  expect(questions[0]).toContain("separate region")
  await page.getByRole("button", { name: "Run the checks" }).click()
  const checks = page.getByRole("list", { name: "Connection checks" })
  await expect(checks).toContainText("Two nodes found")
  await url.fill("https://other.invalid")
  await expect(checks).toHaveCount(0)
  await save.click()
  expect(questions[1]).toContain("separate region")
  expect(await calls(page, "POST", "/admin/service")).toHaveLength(0)
  await page.getByRole("button", { name: "Re-check" }).click()
  await page.getByLabel("Location display name").fill("East")
  await save.click()
  await expect(page).toHaveURL(/serviceId=second/)
  expect(questions).toHaveLength(2)
})

test("Add provider starts a further region blank and asks about a possible duplicate separately", async ({ page }) => {
  await recordCalls(page, {
    "GET /admin/service": [first],
    "POST /admin/service": { apiError: { status: 409, message: "Same node", details: { reason: "same_cluster" } } },
  })
  await navigate(page, "/system/cloud-providers?add=truenas")
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("button", { name: "Proxmox VE" }).click()
  const region = dialog.getByLabel("Region", { exact: true })
  await expect(region).toHaveValue("")
  await region.fill("east")
  await dialog.getByLabel("Provider name").fill("East")
  await dialog.getByLabel("API URL", { exact: true }).fill("https://example.invalid")
  await dialog.getByLabel("API token ID").fill("unused")
  await dialog.getByLabel("Token secret").fill("unused")
  page.once("dialog", (d) => d.accept())
  await dialog.getByRole("button", { name: "Create provider" }).click()
  await expect.poll(() => calls(page, "POST", "/admin/service")).toHaveLength(2)
  const [initial, confirmed] = await calls(page, "POST", "/admin/service")
  expect(initial.body.config.attachToNewProjects).toBe(false)
  expect(confirmed.body).toEqual({ ...initial.body, differentCluster: true })
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "Add provider" }).click()
  await expect(region).toHaveValue("")
  await expect(dialog.getByLabel("Token secret")).toHaveValue("")
})

test("a connection save changes only the location label and country within the existing regions", async ({ page }) => {
  const provider = { ...first, config: {
    ...first.config, tokenId: "unused", apiUrl: "https://example.invalid",
    regions: { ...first.config.regions, old: { displayName: "Legacy" } },
  } }
  await recordCalls(page, { "GET /admin/service/existing": provider, "PUT /admin/service/existing": provider })
  await navigate(page, "/system/cloud-providers/existing")
  await expect(page.getByLabel("Region", { exact: true })).toBeDisabled()
  await expect(page.getByText("Customers see this label when choosing a location.")).toBeVisible()
  await expect(page.getByText("Only operators see this name.")).toHaveCount(0)
  await expect(page.getByLabel("Country")).toHaveValue("US")
  await expect(page.getByLabel("Location display name")).toHaveValue("Default")
  await page.getByLabel("Location display name").fill("West")
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => calls(page, "PUT", "/admin/service/existing")).toHaveLength(1)
  const [put] = await calls(page, "PUT", "/admin/service/existing")
  expect(put.body.config.regions).toEqual({ pve: { name: "pve", displayName: "West", country: "US" }, old: { displayName: "Legacy" } })
  expect(put.body.config).not.toHaveProperty("region")
  await page.getByLabel("Location display name").fill("Default")
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => calls(page, "PUT", "/admin/service/existing")).toHaveLength(2)
  const [, revert] = await calls(page, "PUT", "/admin/service/existing")
  expect(revert.body.config.regions.pve.displayName).toBe("Default")
})

test("new networks avoid the entire tenant range, VLAN range and implicit ASN; only acknowledge an overlap on request", async ({ page }) => {
  await recordCalls(page, { ...setup, "PUT /admin/service/second": {
    apiError: { status: 409, message: "Shared ASN", details: { reason: "overlap" } },
  } })
  await navigate(page, "/setup?tab=network&serviceId=second")
  await expect(page.getByLabel("Project range (cidrPool)")).toHaveValue("10.102.0.0/16")
  const asn = page.getByLabel("EVPN ASN")
  await expect(asn).toHaveValue("65001")
  const kind = page.getByRole("combobox", { name: "Zone kind" })
  await kind.click()
  await page.getByRole("option", { name: /VLAN on/ }).click()
  await expect(page.getByLabel("First VLAN tag")).toHaveValue("285")
  await expect(page.getByLabel("Last VLAN tag")).toHaveValue("384")
  await kind.click()
  await page.getByRole("option", { name: /EVPN/ }).click()
  await asn.fill("0")
  const save = page.getByRole("button", { name: "Save network" })
  await expect(save).toBeDisabled()
  await asn.fill("65000")
  page.once("dialog", (d) => d.dismiss())
  await save.click()
  await expect(save).toBeEnabled()
  expect(await calls(page, "PUT", "/admin/service/second")).toHaveLength(1)
  page.once("dialog", (d) => d.accept())
  await save.click()
  await expect.poll(() => calls(page, "PUT", "/admin/service/second")).toHaveLength(3)
  const [initial, retry, confirmed] = await calls(page, "PUT", "/admin/service/second")
  expect(initial.body.config.network.zones.overlay.asn).toBe(65000)
  expect(retry.body).not.toHaveProperty("acknowledgeOverlap")
  expect(confirmed.body).toEqual({ ...retry.body, acknowledgeOverlap: true })
  await recordCalls(page, { ...setup, "PUT /admin/service/second": { apiError: { status: 400, message: "Tenant range overlaps" } } })
  page.once("dialog", (d) => d.accept())
  await save.click()
  await expect(save).toBeEnabled()
  expect(await calls(page, "PUT", "/admin/service/second")).toHaveLength(1)
})

test("finishing Network out of order leaves the first cluster its defaults", async ({ page }) => {
  const original = { ...first, additionalCluster: false, config: { ...first.config, network: { isolation: "shared" } } }
  await recordCalls(page, { ...setup, "GET /admin/service": [second, original] })
  await navigate(page, "/setup?tab=network&serviceId=second")
  const kind = page.getByRole("combobox", { name: "Zone kind" })
  await expect(page.getByLabel("Project range (cidrPool)")).toHaveValue("10.101.0.0/16")
  await expect(page.getByLabel("EVPN ASN")).toHaveValue("65001")
  await kind.click()
  await page.getByRole("option", { name: /VLAN on/ }).click()
  await expect(page.getByLabel("First VLAN tag")).toHaveValue("200")
  await expect(page.getByLabel("Last VLAN tag")).toHaveValue("299")

  // The operator chose different values on the second cluster before returning to the first.
  const configured = { ...second, name: "Configured cluster", config: { ...second.config, network: first.config.network } }
  await recordCalls(page, {
    ...setup, "GET /admin/setup/status?live=1&serviceId=existing": status(first.id),
    "GET /admin/service": [configured, original], "GET /admin/service/existing": original,
  })
  await page.getByRole("button", { name: "Check again" }).click()
  const cluster = page.getByRole("combobox", { name: "Proxmox cluster" })
  await expect(cluster).toContainText("Configured cluster")
  await cluster.click()
  await page.getByRole("option", { name: /Old cluster/ }).click()
  await expect(page.getByLabel("Project range (cidrPool)")).toHaveValue("10.100.0.0/16")
  await expect(page.getByLabel("EVPN ASN")).toHaveValue("65000")
  await kind.click()
  await page.getByRole("option", { name: /VLAN on/ }).click()
  await expect(page.getByLabel("First VLAN tag")).toHaveValue("100")
  await expect(page.getByLabel("Last VLAN tag")).toHaveValue("199")
})

test("switching clusters discards edits and preserves an existing implicit ASN", async ({ page }) => {
  await recordCalls(page, {
    ...setup,
    "GET /admin/service/existing": { ...first, config: { ...first.config, network: { ...first.config.network, defaultZone: "overlay" } } },
    "GET /admin/setup/status?live=1&serviceId=existing": status("existing"),
  })
  await navigate(page, "/setup?tab=network&serviceId=second")
  await page.getByLabel("EVPN ASN").fill("65123")
  await page.getByRole("combobox", { name: "Proxmox cluster" }).click()
  await page.getByRole("option", { name: /Old cluster/ }).click()
  await expect(page.getByLabel("EVPN ASN")).toHaveValue("65000")
  await expect(page.getByLabel("Project range (cidrPool)")).toHaveValue("10.100.0.0/15")
  expect(await calls(page, "PUT", /service/)).toHaveLength(0)
})

test("an additional cluster gets no guessed ranges when the list is unavailable", async ({ page }) => {
  await recordCalls(page, { ...setup, "GET /admin/service": listDown })
  await navigate(page, "/setup?tab=network&serviceId=second")
  await expect(page.getByLabel("Project range (cidrPool)")).toHaveValue("")
  await expect(page.getByLabel("EVPN ASN")).toHaveValue("")
  await expect(page.getByRole("button", { name: "Save network" })).toBeDisabled()
})

for (const [failure, result] of Object.entries({
  rejected: { apiError: { status: 500, message: "Sync failed" } },
  empty: {},
  skipped: { ...syncResult, ready: false },
  mismatched: { ...syncResult, serviceId: first.id },
})) {
  test(`the second cluster stays closed after a sync error: ${failure}`, async ({ page }) => {
    await recordCalls(page, { ...setup, [`POST ${syncPath}`]: result })
    await navigate(page, "/setup?tab=golive&serviceId=second")
    await page.getByRole("button", { name: "Go live", exact: true }).click()
    await expect(page.getByText("Go live stopped")).toBeVisible()
    expect(await calls(page, "POST", /sync\?serviceId=second$/)).toHaveLength(1)
    expect(await calls(page, "PUT", /attach-policy/)).toHaveLength(0)
    expect(await calls(page, "POST", /bulk-attach/)).toHaveLength(0)
    await expect(page.getByRole("dialog")).toHaveCount(0)
  })
}

test("the original cluster keeps first-install setup when another cluster is added", async ({ page }) => {
  const original = { ...first, config: { ...first.config, attachToNewProjects: false } }
  await recordCalls(page, {
    "GET /admin/setup/status": status(first.id), "GET /admin/service": [second, original],
    "PUT /admin/service/existing/attach-policy": {}, "POST /admin/job/external-service/sync": {},
    "POST /admin/service/existing/bulk-attach/preview": { toAttach: 0 },
  })
  await navigate(page, "/setup?tab=golive&serviceId=existing")
  await page.getByRole("button", { name: "Go live", exact: true }).click()
  await expect(page.getByRole("list", { name: "Go live results" })).toContainText("Existing projects")
  expect((await calls(page, "PUT", "/admin/service/existing/attach-policy"))[0].body.attachToNewProjects).toBe(true)
  expect((await calls(page, "POST", /bulk-attach\/preview/))[0].body.scope).toEqual({ mode: "all" })
})

test("one cluster can finish Network and Go live when the provider list returns 503", async ({ page }) => {
  await recordCalls(page, {
    "GET /admin/setup/status": status(first.id), "GET /admin/service": listDown,
    "GET /admin/service/existing": { ...first, config: { provider: "proxmox" } },
    "PUT /admin/service/existing": {}, "PUT /admin/service/existing/attach-policy": {},
    "POST /admin/job/external-service/sync": {}, "POST /admin/service/existing/bulk-attach/preview": { toAttach: 0 },
  })
  await navigate(page, "/setup?tab=network")
  await expect(page.getByText("The cluster list could not be read")).toBeVisible()
  await expect(page.getByLabel("Project range (cidrPool)")).toHaveValue("10.100.0.0/16")
  await page.getByRole("button", { name: "Save network" }).click()
  await expect.poll(() => calls(page, "PUT", "/admin/service/existing")).toHaveLength(1)
  await page.getByRole("tab", { name: /7\. Go live/ }).click()
  await page.getByRole("button", { name: "Go live", exact: true }).click()
  await expect(page.getByRole("list", { name: "Go live results" })).toContainText("Existing projects")
  expect((await calls(page, "PUT", "/admin/service/existing/attach-policy"))[0].body).toEqual({ attachToNewProjects: true })
  expect(await calls(page, "POST", /sync$/)).toHaveLength(1)
})

test("without a provider list, an additional cluster still needs its own sync and a project choice", async ({ page }) => {
  await recordCalls(page, {
    ...setup, "GET /admin/service": listDown, [`POST ${syncPath}`]: { ...syncResult, ready: false },
  })
  await navigate(page, "/setup?tab=golive&serviceId=second")
  await page.getByRole("button", { name: "Go live", exact: true }).click()
  await expect(page.getByText("Go live stopped")).toBeVisible()
  expect(await calls(page, "PUT", /attach-policy/)).toHaveLength(0)
  expect(await calls(page, "POST", /bulk-attach/)).toHaveLength(0)
  await expect(page.getByRole("dialog")).toHaveCount(0)

  const base = "/admin/service/second/bulk-attach"
  await recordCalls(page, {
    ...setup, "GET /admin/service": listDown,
    [`GET ${base}/candidates`]: [{ id: "one", name: "First project" }, { id: "two", name: "Second project" }],
    [`POST ${base}/preview`]: { toAttach: 1, inScope: 1, alreadyAttached: 0, deleting: 0 }, [`POST ${base}`]: { id: "run" },
  })
  await page.getByRole("button", { name: "Go live", exact: true }).click()
  const picker = page.getByRole("dialog")
  await expect(picker.getByRole("checkbox", { name: "First project" })).not.toBeChecked()
  await expect(picker.getByRole("button", { name: "Attach", exact: true })).toBeDisabled()
  expect(await calls(page, "POST", /bulk-attach/)).toHaveLength(0)
  const order = await page.evaluate(() => (window as unknown as { __calls: {path: string}[] }).__calls.map((c) => c.path))
  expect(order.indexOf(syncPath)).toBeGreaterThan(-1)
  expect(order.findIndex((path) => path.startsWith(`${base}/candidates`))).toBeGreaterThan(order.indexOf(syncPath))
  expect(await calls(page, "GET", "/admin/service/second")).toHaveLength(0)
  await picker.getByRole("checkbox", { name: "Second project" }).click()
  const attach = picker.getByRole("button", { name: "Attach", exact: true })
  await attach.click()
  await picker.getByRole("checkbox", { name: "Second project" }).click()
  await expect(attach).toBeDisabled()
  await picker.getByRole("checkbox", { name: "Second project" }).click()
  await attach.click()
  await picker.getByRole("button", { name: /Confirm: attach 1/ }).click()
  await expect.poll(() => calls(page, "POST", base)).toHaveLength(1)
  expect((await calls(page, "POST", base))[0].body.scope).toEqual({ mode: "projects", projectIds: ["two"] })
  expect(await calls(page, "PUT", /attach-policy/)).toHaveLength(0)
})

test("reopening Go live reports the chosen project with automatic attachment off", async ({ page }) => {
  await page.evaluate(async (provider) => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    const original = db.services.find((s: { id: string }) => s.id === "svc-proxmox-01")
    db.services.push({ ...provider, config: { ...original.config, ...provider.config, defaultStorageProfile: "std" } })
    db.osImages.push({ ...db.osImages[0], serviceId: provider.id })
  }, second)
  await recordCalls(page)
  const url = "/setup?tab=golive&serviceId=second"
  await navigate(page, url)
  const checks = page.getByRole("list", { name: "Checks of this step" })
  await expect(checks).toContainText("No project is attached to this cluster yet")
  await page.getByText("Go live without a complete catalog").click()
  await page.getByRole("button", { name: "Go live", exact: true }).click()
  const picker = page.getByRole("dialog")
  await picker.getByRole("checkbox", { name: "acme-staging" }).click()
  await picker.getByRole("button", { name: "Attach", exact: true }).click()
  await picker.getByRole("button", { name: /Confirm: attach 1/ }).click()
  await expect(picker).toHaveCount(0)
  await navigate(page, "/system/taxes")
  await expect(page.getByRole("heading", { name: "Taxes", level: 1 })).toBeVisible()
  const statusReads = () => calls(page, "GET", /setup\/status\?live=1&serviceId=second$/)
  const before = (await statusReads()).length
  await navigate(page, url)
  await expect.poll(async () => (await statusReads()).length).toBeGreaterThan(before)
  await expect(checks).toContainText("Projects are attached to this cluster")
  await expect(checks).not.toContainText("attachPolicy")
  // The mock has no scheduler. It still warns, but Go live is no longer To do.
  await expect(page.getByRole("tab", { name: /Go live \(Needs attention\)/ })).toBeVisible()
  expect(await calls(page, "PUT", /attach-policy/)).toHaveLength(0)
})

const project = "/admin/project/prj-0001"
const networks = "/admin/cloud-resource/public-networks"
const services = [
  { serviceId: "other", provider: "kamaji" }, { serviceId: first.id, provider: "proxmox", region: "pve" },
  { serviceId: second.id, provider: "proxmox", region: "east" },
]
const networkMocks = {
  [`GET ${networks}/existing`]: [{ id: "bridge", name: "Internet west" }, { id: "backup", name: "Backup west" }],
  [`GET ${networks}/second`]: [{ id: "bridge", name: "Internet east" }, { id: "backup", name: "Backup east" }, { id: "extra" }],
  [`PUT ${project}/public-networks`]: {},
}

for (const [scenario, bindings] of Object.entries({
  // A valid service ID can also be a property of Object.prototype.
  "on one compute provider": [services[0], { serviceId: "constructor", provider: "proxmox" }],
  "after the other provider was removed": services,
})) {
  test(`public networks ${scenario} still save bare IDs`, async ({ page }) => {
    await recordCalls(page, {
      ...networkMocks,
      [`GET ${project}`]: { publicNetworkIds: ["old", "bridge"], services: bindings },
      [`GET ${networks}/constructor`]: networkMocks[`GET ${networks}/existing`],
      [`GET ${networks}/second`]: { apiError: { status: 404, message: "Service not found: second" } },
    })
    await navigate(page, "/clients/projects/prj-0001")
    await expect(page.getByRole("checkbox", { name: /Internet west/ })).toBeChecked()
    await page.getByRole("checkbox", { name: /Backup west/ }).click()
    await page.getByRole("button", { name: "Save", exact: true }).click()
    await expect.poll(async () => (await calls(page, "PUT", `${project}/public-networks`))[0]?.body).toEqual({
      publicNetworkIds: ["old", "bridge", "backup"], publicNetworksVisible: false,
    })
  })
}

test("public networks expand bare IDs and save each cluster independently", async ({ page }) => {
  await recordCalls(page, {
    ...networkMocks,
    [`GET ${project}`]: { publicNetworkIds: ["bridge", "second/backup", "extra"], publicNetworksVisible: true, services },
  })
  await navigate(page, "/clients/projects/prj-0001")
  const east = page.getByRole("group", { name: /east/ })
  const bridge = east.getByRole("checkbox", { name: /Internet east/ })
  await expect(bridge).toBeChecked()
  await expect(east.getByRole("checkbox", { name: /Backup east/ })).toBeChecked()
  const backup = page.getByRole("checkbox", { name: /Backup west/ })
  await expect(backup).not.toBeChecked()
  await bridge.click()
  await expect(page.getByRole("checkbox", { name: /Internet west/ })).toBeChecked()
  await backup.click()
  expect(await calls(page, "GET", `${networks}/other`)).toHaveLength(0)
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(async () => (await calls(page, "PUT", `${project}/public-networks`))[0]?.body).toEqual({
    publicNetworkIds: ["existing/bridge", "existing/backup", "second/backup", "second/extra"], publicNetworksVisible: true,
  })
})

test("public networks include providers attached while editing a bare grant", async ({ page }) => {
  const policy = { publicNetworkIds: ["bridge"], services }
  await recordCalls(page, { ...networkMocks, [`GET ${project}`]: policy })
  await navigate(page, "/clients/projects/prj-0001")
  await expect(page.getByRole("checkbox", { name: /Internet east/ })).toBeChecked()
  await recordCalls(page, {
    ...networkMocks,
    [`GET ${project}`]: { ...policy, services: [...services, { serviceId: "third", provider: "proxmox" }] },
    [`GET ${networks}/third`]: [{ id: "bridge", name: "Internet north" }],
  })
  const save = page.getByRole("button", { name: "Save", exact: true })
  await save.click()
  await expect(save).toBeEnabled()
  expect(await calls(page, "PUT", `${project}/public-networks`)).toHaveLength(0)
  await expect(page.getByRole("checkbox", { name: /Internet north/ })).toBeChecked()
})

test("public networks refresh bare grants before replacing them", async ({ page }) => {
  const data = { ...networkMocks, [`GET ${project}`]: { publicNetworkIds: ["backup"], services } }
  await recordCalls(page, { ...data, [`GET ${networks}/second`]: [{ id: "bridge", name: "Internet east" }] })
  await navigate(page, "/clients/projects/prj-0001")
  await expect(page.getByRole("checkbox", { name: /Internet east/ })).not.toBeChecked()
  const restored = page.getByRole("checkbox", { name: /Backup east/ })
  await expect(restored).toHaveCount(0)
  await recordCalls(page, data)
  await page.getByRole("switch", { name: /Let users pick/ }).click()
  const save = page.getByRole("button", { name: "Save", exact: true })
  await save.click()
  await expect(page.getByText(/Public networks changed/)).toBeVisible()
  await expect(restored).toBeChecked()
  expect(await calls(page, "PUT", `${project}/public-networks`)).toHaveLength(0)
  await save.click()
  await expect.poll(async () => (await calls(page, "PUT", `${project}/public-networks`))[0]?.body).toEqual({
    publicNetworkIds: ["existing/backup", "second/backup"], publicNetworksVisible: true,
  })
})

test("public networks distinguish an empty inventory from a failed refresh", async ({ page }) => {
  const data = { ...networkMocks, [`GET ${project}`]: { publicNetworkIds: ["bridge"], services } }
  await recordCalls(page, { ...data, [`GET ${networks}/second`]: [] })
  await navigate(page, "/clients/projects/prj-0001")
  await expect(page.getByText("No public networks available.")).toBeVisible()
  const save = page.getByRole("button", { name: "Save", exact: true })
  await save.click()
  await expect.poll(async () => (await calls(page, "PUT", `${project}/public-networks`))[0]?.body.publicNetworkIds).toEqual(["existing/bridge"])
  await recordCalls(page, { ...data, [`GET ${networks}/second`]: listDown })
  await save.click()
  await expect(page.getByRole("group", { name: /east/ })).toContainText("Provider list unavailable")
  expect(await calls(page, "PUT", `${project}/public-networks`)).toHaveLength(0)
})

test("public networks cannot save a partial list if a cluster failed to load", async ({ page }) => {
  await recordCalls(page, {
    ...networkMocks,
    [`GET ${project}`]: { publicNetworkIds: ["bridge"], services },
    [`GET ${networks}/second`]: listDown,
  })
  await navigate(page, "/clients/projects/prj-0001")
  await expect(page.getByText("Provider list unavailable")).toBeVisible()
  await expect(page.getByRole("button", { name: "Save", exact: true })).toBeDisabled()
})
