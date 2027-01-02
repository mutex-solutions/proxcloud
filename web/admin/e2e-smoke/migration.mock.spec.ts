import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const path = "/admin/migrations"
const route = "/system/migration"
const provider = "svc-proxmox-01"
const project = "prj-0001"
const iso = { toolISO: "repair.iso", toolISOSHA256: "a".repeat(64) }

async function open(page: Page, overrides: Record<string, unknown> = {}) {
  await page.goto("/system/taxes")
  await expect(page.getByRole("heading", { name: "Taxes", level: 1 })).toBeVisible()
  await recordCalls(page, overrides)
  await page.getByRole("link", { name: "Migration", exact: true }).click()
  await expect(page.getByRole("heading", { name: "Migration", level: 1 })).toBeVisible()
}

test("an unused site has one menu link and makes no migration or picker requests", async ({ page }) => {
  // Install request capture before the admin shell mounts.
  await page.goto("/docs")
  await expect(page.getByRole("heading", { level: 1, name: "Running the Platform" })).toBeVisible()
  await recordCalls(page)
  await navigate(page, "/system/taxes")
  await expect(page.getByRole("heading", { level: 1, name: "Taxes" })).toBeVisible()
  await expect(page.getByRole("link", { name: "Migration", exact: true })).toHaveCount(1)
  expect(await calls(page, "GET", /^\/admin\/(migrations|service|project|flavors|cloud-resource)\b/)).toEqual([])
})

for (const permission of ["admin:service:manage", "admin:project:update", ""]) {
  test(`migration permissions: ${permission || "no service read"}`, async ({ page }) => {
    const permissions = permission ? ["admin:service:read", permission] : ["admin:project:update", "admin:service:manage"]
    await page.route("**/src/mocks/fixtures/dashboard.ts*", async (r) => {
      const response = await r.fetch()
      await r.fulfill({ response, body: `${await response.text()}\nadminMe.permissions = ${JSON.stringify(permissions)}\n` })
    })
    await page.goto("/system/taxes")
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    await recordCalls(page)
    await navigate(page, route)
    if (!permission) {
      await expect(page.getByText(/requires admin:service:read/)).toBeVisible()
      await expect(page.getByRole("link", { name: "Migration", exact: true })).toHaveCount(0)
      expect(await calls(page, "GET", path)).toHaveLength(0)
      return
    }
    const details = page.getByRole("button", { name: "Details for ready-one" })
    await expect(details).toBeVisible()
    await expect(page.getByRole("button", { name: "New copy" })).toHaveCount(0)
    await expect(page.getByRole("checkbox")).toHaveCount(0)
    await details.click()
    await expect(page.getByRole("button", { name: /Go live|Cancel|Retry/ })).toHaveCount(0)
    await page.getByRole("button", { name: "Close", exact: true }).click()
    await navigate(page, `/system/cloud-providers/${provider}`)
    await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
    await expect(page.getByRole("button", { name: "Save migration repair CD" })).toHaveCount(permission === "admin:service:manage" ? 1 : 0)
  })
}

test("new copy keeps the boot disk first, scopes projects and only sends a network for repair", async ({ page }) => {
  const repair = { id: "repair", name: "Repair", config: { provider: "proxmox", migration: iso } }
  const plain = { id: provider, name: "Plain", config: { provider: "proxmox" } }
  await open(page, {
    "GET /admin/service": [repair, plain, { ...plain, id: "off", status: "DISABLED" }, { id: "other", config: { provider: "kamaji" } }],
    "GET /admin/project": [
      { id: project, name: "Shop", status: "ENABLED", services: [{ serviceId: provider }] },
      { id: "second", name: "News", status: "ENABLED", services: [{ serviceId: repair.id }] },
      { id: "paused", status: "DISABLED", services: [{ serviceId: repair.id }] },
    ],
  })
  const d = page.getByRole("dialog")
  const disks = ["files:import/system.qcow2", "files:import/data.raw"]
  for (const withRepair of [false, true]) {
    await page.getByRole("button", { name: "New copy" }).click()
    await expect(d).toContainText("no public address")
    const service = d.getByRole("combobox", { name: "Provider", exact: true })
    await expect(service.locator("option")).toHaveCount(3)
    await service.selectOption(provider)
    const projects = d.getByRole("combobox", { name: "Project", exact: true })
    await projects.selectOption(project)
    await service.selectOption(repair.id)
    await expect(projects).toHaveValue("")
    await expect(projects.locator("option")).toHaveCount(2)
    await d.getByLabel("IPv4 address").fill("192.0.2.14")
    if (withRepair) {
      await d.getByLabel("Prefix length").fill("24")
      await d.getByLabel("Gateway").fill("192.0.2.1")
      await d.getByLabel(/DNS servers/).fill("192.0.2.2, 192.0.2.3")
    } else {
      await service.selectOption(provider)
      await expect(d.getByLabel("IPv4 address")).toHaveCount(0)
    }
    await projects.selectOption(withRepair ? "second" : project)
    await d.getByLabel("Node", { exact: true }).fill("node1")
    await d.getByLabel("Target store").fill("fast")
    await d.getByLabel("Firmware").selectOption("uefi")
    const files = d.getByLabel(/Disk files/)
    await files.fill(disks.concat(disks).join("\n"))
    await d.getByRole("button", { name: "Start copy" }).click()
    await expect(d).toContainText("distinct")
    await files.fill(disks.join("\n") + "\n")
    if (withRepair) {
      await d.getByLabel("IPv4 address").fill("192.0.2.5")
      await d.getByRole("button", { name: "Start copy" }).click()
      await expect(d.getByRole("alert")).toContainText("static pool")
      expect(await calls(page, "POST", path)).toHaveLength(1) // Only the copy without repair.
      await d.getByLabel("IPv4 address").fill("192.0.2.14")
    }
    await d.getByRole("button", { name: "Start copy" }).click()
    await expect(d).toHaveCount(0)
    expect((await calls(page, "POST", path)).at(-1)?.body).toEqual({
      node: "node1", storage: "fast", disks, firmware: "uefi",
      serviceId: withRepair ? repair.id : provider, projectId: withRepair ? "second" : project,
      ...(withRepair ? { network: { address: "192.0.2.14", gateway: "192.0.2.1", prefix: 24, dns: ["192.0.2.2", "192.0.2.3"] } } : {}),
    })
  }
})

test("only repairs inside the static pool can go live, including on small subnets", async ({ page }) => {
  const copy = (id: string, address: number, prefix: number, gateway: number) => ({
    id, serviceId: provider, projectId: project, state: "ready", revision: 8, wasReady: true, disks: [], vm: { task: {} },
    repair: { status: "repaired", network: { address: `192.0.2.${address}`, prefix, gateway: `192.0.2.${gateway}` } },
  })
  await open(page, { [`GET ${path}`]: [
    copy("reserved", 5, 24, 1), copy("ninth", 25, 28, 17), copy("tenth", 26, 28, 17),
    copy("gateway", 27, 28, 27), copy("broadcast", 31, 28, 17), copy("small", 5, 29, 1),
  ] })
  await expect(page.getByRole("checkbox", { name: "Select tenth" })).toBeVisible()
  await expect(page.getByRole("checkbox", { name: "Select small" })).toBeVisible()
  await expect(page.getByRole("checkbox")).toHaveCount(2)
  await page.getByRole("button", { name: "Details for reserved" }).click()
  const d = page.getByRole("dialog")
  await expect(d).toContainText("outside the static pool")
  await expect(d.getByRole("button", { name: "Go live" })).toHaveCount(0)
  await expect(d.getByRole("button", { name: "Cancel" })).toBeVisible()
})

test("Go live rechecks suspended projects for a batch and keeps Cancel available", async ({ page }) => {
  await open(page)
  const setStatus = (status: string) => page.evaluate(async (path) => {
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    await dispatch(path, { method: "POST" })
  }, `/admin/project/${project}/${status}`)
  const first = page.getByRole("checkbox", { name: "Select ready-one" })
  const second = page.getByRole("checkbox", { name: "Select ready-two" })
  await first.check()
  await second.check()
  await setStatus("DISABLED")
  await page.getByRole("button", { name: "Go live (2)" }).click()
  const d = page.getByRole("dialog")
  await expect(d.getByRole("alert")).toContainText(/prj-0001.*Re-enable/)
  await expect(d.getByRole("button", { name: "Go live" })).toHaveCount(0)
  await d.getByRole("button", { name: "Close" }).click()
  await expect(first).toHaveCount(0)
  await expect(second).toBeChecked()
  await page.getByRole("button", { name: "Details for ready-one" }).click()
  await expect(d.getByRole("alert")).toContainText("Re-enable")
  await expect(d).not.toContainText("outside the static pool")
  await expect(d.getByRole("button", { name: "Go live" })).toHaveCount(0)
  await expect(d.getByRole("button", { name: "Cancel" })).toBeEnabled()
  await d.getByRole("button", { name: "Close" }).click()
  await setStatus("ENABLED")
  await page.getByRole("button", { name: "Refresh", exact: true }).click()
  await expect(first).toBeVisible()
  expect(await calls(page, "POST", `${path}/go-live`)).toHaveLength(0)
})

test("a disabled provider blocks batch and single Go live but not Cancel", async ({ page }) => {
  await open(page)
  for (const id of ["ready-one", "ready-two"]) await page.getByRole("checkbox", { name: `Select ${id}` }).check()
  await page.evaluate(async (id) => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    db.services.find((s: { id: string }) => s.id === id).status = "DISABLED"
  }, provider)
  await page.getByRole("button", { name: "Go live (2)" }).click()
  const d = page.getByRole("dialog")
  await expect(d.getByRole("alert")).toContainText(`Provider ${provider} is disabled. Re-enable`)
  await expect(d.getByRole("button", { name: "Go live" })).toHaveCount(0)
  await d.getByRole("button", { name: "Close" }).click()
  await expect(page.getByRole("checkbox")).toHaveCount(0)
  await page.getByRole("button", { name: "Details for ready-one" }).click()
  await expect(d.getByRole("alert")).toContainText(`Provider ${provider} is disabled. Re-enable`)
  await expect(d.getByRole("button", { name: "Go live" })).toHaveCount(0)
  await expect(d.getByRole("button", { name: "Cancel" })).toBeEnabled()
  expect(await calls(page, "POST", `${path}/go-live`)).toHaveLength(0)
})

test("a suspension conflict hides Go live even when the ready revision did not change", async ({ page }) => {
  const copy = { id: "refused", serviceId: provider, projectId: project, state: "ready", revision: 8, disks: [], vm: { task: {} },
    repair: { status: "skipped" }, target: { name: "shop", flavorId: "small", networkId: "private-1" } }
  await open(page, { [`GET ${path}`]: [copy] })
  const details = page.getByRole("button", { name: "Details for refused" })
  await details.click()
  const d = page.getByRole("dialog")
  const live = d.getByRole("button", { name: "Go live" })
  await live.click()
  await expect(d.getByLabel("Server name")).toHaveValue("shop")
  await expect(live).toBeEnabled()
  await recordCalls(page, {
    [`POST ${path}/go-live`]: { apiError: { status: 409, message: "Project suspended" } },
    [`GET ${path}`]: [{ ...copy, projectInactive: true }],
  })
  await live.click()
  await expect(page.getByRole("alert")).toContainText("Reloaded")
  await details.click()
  await expect(d.getByRole("alert")).toContainText("Re-enable")
  await expect(live).toHaveCount(0)
  await expect(d.getByRole("button", { name: "Cancel" })).toBeEnabled()
  expect(await calls(page, "POST", `${path}/go-live`)).toHaveLength(1)
})

test("Go live checks the matching static pool for repairs and the default pool otherwise", async ({ page }) => {
  const copy = { serviceId: provider, projectId: project, state: "ready", revision: 1, disks: [], vm: { task: {} } }
  const network = { address: "192.0.2.5", prefix: 29, gateway: "192.0.2.1" }
  const row = (id: string, staticPool?: boolean) => ({
    id, type: "NETWORK", serviceId: provider, projectId: project, externalId: id,
    data: { network: { vnet: id, name: id, status: "ACTIVE", dhcp: false, staticPool, cidr: "192.0.2.0/29", gateway: network.gateway } },
  })
  // Proxmox defaults to IPv6 here, but the display order puts IPv4 first.
  const mixed = row("mixed", false)
  const subnetDetails = [
    { cidr: "192.0.2.0/29", gateway: network.gateway, staticPool: true },
    { cidr: "2001:db8::/64", gateway: "2001:db8::1", staticPool: false },
  ]
  await open(page, {
    [`GET ${path}`]: [{ ...copy, id: "fixed", repair: { status: "repaired", network } }, { ...copy, id: "plain", repair: { status: "skipped" } }],
    [`GET /admin/cloud-resource/project/${project}`]: [row("dhcp-zone", false), row("old-row"), row("static-zone", true),
      { ...mixed, data: { network: { ...mixed.data.network, subnetDetails } } }],
  })
  for (const id of ["fixed", "plain"]) await page.getByRole("checkbox", { name: `Select ${id}` }).check()
  await page.getByRole("button", { name: "Go live (2)" }).click()
  const pickers = page.getByRole("dialog").getByLabel("Private network")
  await expect(pickers.first().locator("option")).toHaveCount(3)
  await pickers.first().selectOption("mixed")
  await expect(pickers.last().locator("option")).toHaveCount(2)
  await pickers.last().selectOption("static-zone")
})

test("one ready copy: inspect the guest and hand it over stopped on its own network", async ({ page }) => {
  const net = { id: "row", type: "NETWORK", serviceId: provider, projectId: project, externalId: "private", data: { network: { vnet: "private", name: "Inside", status: "ACTIVE", dhcp: false, staticPool: true, cidr: "192.0.2.0/24", gateway: "192.0.2.1" } } }
  const flavor = { slug: "cpu", id: "not-the-slug", vcpus: 2, ramMb: 2048, active: true }
  await open(page, {
    [`GET /admin/cloud-resource/project/${project}`]: [net, { ...net, id: "foreign", serviceId: "other" }, { ...net, id: "wrong", projectId: "other" },
      { ...net, id: "dynamic", data: { network: { ...net.data.network, dhcp: true, staticPool: false } } }, { ...net, id: "server", type: "SERVER" },
      { ...net, id: "wrong-cidr", data: { network: { ...net.data.network, cidr: "198.51.100.0/24" } } },
      { ...net, id: "other-pool", data: { network: { ...net.data.network, gateway: "192.0.2.2" } } }],
    "GET /admin/flavors": [flavor, { ...flavor, slug: "gpu", gpuCount: 1 }, { ...flavor, slug: "inactive", active: false }],
  })
  await page.getByRole("button", { name: "Details for ready-one" }).click()
  const d = page.getByRole("dialog")
  for (const part of ["linux", "eth0", "repaired", "firstBoot", "192.0.2.14/24"]) await expect(d).toContainText(part)
  await d.getByRole("button", { name: "Go live" }).click()
  await expect(d).toContainText("no public address")
  await expect(d).toContainText(/original.*off/)
  await d.getByLabel("Server name").fill("shop")
  await expect(d.getByLabel("CPU flavor").locator("option")).toHaveCount(2)
  await d.getByLabel("CPU flavor").selectOption("cpu")
  await expect(d.getByLabel("Private network").locator("option")).toHaveCount(2)
  await d.getByLabel("Private network").selectOption("private")
  await d.getByLabel("Start server").uncheck()
  await d.getByRole("button", { name: "Go live" }).click()
  await expect(d).toHaveCount(0)
  expect((await calls(page, "POST", `${path}/go-live`))[0].body).toEqual({ migrations: [
    { id: "ready-one", revision: 8, projectId: project, name: "shop", flavorId: "cpu", networkId: "private", start: false },
  ] })
  await expect(page.getByRole("row").filter({ hasText: "ready-one" })).toContainText("going-live")
})

test("batch keeps each project, network and revision, and reports a partial conflict", async ({ page }) => {
  await open(page, { [`POST ${path}/go-live`]: [{ id: "ready-one", status: 202 }, { id: "ready-two", status: 409, error: "Address taken" }] })
  for (const id of ["ready-one", "ready-two"]) await page.getByRole("checkbox", { name: `Select ${id}` }).check()
  await page.getByRole("button", { name: "Go live (2)" }).click()
  const d = page.getByRole("dialog")
  await expect(d).toContainText("files:import/ready-one.raw")
  await expect(d).toContainText("files:import/ready-two.raw")
  for (const [i, name] of ["shop", "news"].entries()) {
    await d.getByLabel("Server name").nth(i).fill(name)
    await d.getByLabel("CPU flavor").nth(i).selectOption("small")
    await d.getByLabel("Private network").nth(i).selectOption(`private-${i + 1}`)
  }
  await d.getByRole("button", { name: "Go live" }).click()
  await expect(page.getByRole("alert")).toContainText("ready-two: Address taken")
  await expect(page.getByRole("alert")).toContainText("Reloaded")
  expect((await calls(page, "POST", `${path}/go-live`))[0].body.migrations).toEqual([
    { id: "ready-one", revision: 8, projectId: project, name: "shop", flavorId: "small", networkId: "private-1", start: true },
    { id: "ready-two", revision: 12, projectId: "prj-0002", name: "news", flavorId: "small", networkId: "private-2", start: true },
  ])
  expect(await calls(page, "GET", path)).toHaveLength(3) // Initial list, preflight, conflict reload.
})

for (const [action, id] of [["Retry", "attention"], ["Cancel", "copying"]]) {
  test(`${action} confirms removal and submits the displayed revision`, async ({ page }) => {
    await open(page)
    await page.getByRole("button", { name: `Details for ${id}` }).click()
    const d = page.getByRole("dialog")
    if (id === "attention") await expect(d).toContainText(/fresh copy.*file fingerprints.*repair CD digest/)
    page.once("dialog", (prompt) => prompt.dismiss())
    await d.getByRole("button", { name: action, exact: true }).click()
    const endpoint = `${path}/${id}/${action.toLowerCase()}`
    expect(await calls(page, "POST", endpoint)).toHaveLength(0)
    page.once("dialog", (prompt) => prompt.accept())
    await d.getByRole("button", { name: action, exact: true }).click()
    await expect(d).toHaveCount(0)
    expect((await calls(page, "POST", endpoint))[0].body).toEqual({ revision: 5 })
    await expect(page.getByRole("row").filter({ hasText: `files:import/${id}.raw` })).toContainText("cancelling")
  })
}

test("a refused handover retries only the pool move", async ({ page }) => {
  const copy = {
    id: "staged", serviceId: provider, projectId: project, revision: 17, state: "attention", wasReady: true,
    serverId: "server", handoverRefused: true, reason: "Check the project and pool permissions",
    repair: { status: "skipped" }, disks: [], vm: { task: { action: "start", result: "ok" } },
  }
  const endpoint = `${path}/staged/retry`
  await open(page, { [`GET ${path}`]: [copy], [`POST ${endpoint}`]: { state: "going-live" } })
  await page.getByRole("button", { name: "Details for staged" }).click()
  const d = page.getByRole("dialog")
  await expect(d).toContainText(copy.reason)
  await expect(d.getByRole("button", { name: /Go live|Cancel/ })).toHaveCount(0)
  let question = ""
  page.once("dialog", (prompt) => { question = prompt.message(); return prompt.accept() })
  await d.getByRole("button", { name: "Retry", exact: true }).click()
  expect(question).toContain("Retry only the pool move")
  expect(question).not.toContain("Remove")
  await expect(d).toHaveCount(0)
  expect((await calls(page, "POST", endpoint))[0].body).toEqual({ revision: 17 })
})

test("a stale revision reloads before another action and does not replay it", async ({ page }) => {
  await open(page)
  await page.getByRole("button", { name: "Details for ready-two" }).click()
  const before = (await calls(page, "GET", path))[0].response.find((m: { id: string }) => m.id === "ready-two")
  const endpoint = `${path}/ready-two/cancel`
  await recordCalls(page, {
    [`POST ${endpoint}`]: { apiError: { status: 409, message: "Revision changed" } },
    [`GET ${path}`]: [{ ...before, state: "live", revision: 13, serverId: "server" }],
  })
  page.once("dialog", (prompt) => prompt.accept())
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await expect(page.getByRole("alert")).toContainText("Reloaded")
  expect(await calls(page, "GET", path)).toHaveLength(1)
  expect(await calls(page, "POST", endpoint)).toHaveLength(1)
  await page.getByRole("button", { name: "Details for ready-two" }).click()
  await expect(page.getByRole("dialog")).toContainText("server")
  await expect(page.getByRole("dialog").getByRole("button", { name: /Go live|Cancel|Retry/ })).toHaveCount(0)
})

test("state gates include unresolved tasks, prior readiness, handover and a refused start", async ({ page }) => {
  const base = { serviceId: provider, projectId: project, revision: 6, state: "attention", repair: { status: "skipped" }, disks: [], vm: { task: {} } }
  const cases = [
    { id: "lost", vm: { task: { action: "copy" } } }, { id: "lost-tools", vm: { task: { action: "tools" } } }, { id: "uncertain", vm: { task: { action: "start", upid: "task" } } },
    { id: "moving", serverId: "server" }, { id: "was-ready", wasReady: true }, { id: "known", vm: { task: { action: "copy", upid: "task" } } },
    { id: "refused", state: "ready", wasReady: true, vm: { task: { action: "start", result: "refused" } }, target: { name: "shop", flavorId: "small", networkId: "private-1" } },
    ...["checking", "copying", "repairing", "going-live", "cancelling", "cancelled", "live", "unknown"].map((id) => ({ id, state: id })),
  ]
  await open(page, { [`GET ${path}`]: cases.map((c) => ({ ...base, ...c })) })
  const d = page.getByRole("dialog")
  for (const { id } of cases) {
    await page.getByRole("button", { name: `Details for ${id}`, exact: true }).click()
    await expect(d.getByRole("button", { name: "Cancel", exact: true })).toHaveCount(["checking", "copying", "repairing", "lost", "known", "was-ready", "refused"].includes(id) ? 1 : 0)
    await expect(d.getByRole("button", { name: "Retry" })).toHaveCount(["lost", "known"].includes(id) ? 1 : 0)
    await expect(d.getByRole("button", { name: "Go live" })).toHaveCount(id === "refused" ? 1 : 0)
    if (id === "refused") {
      await d.getByRole("button", { name: "Go live" }).click()
      for (const label of ["Server name", "CPU flavor", "Private network"]) await expect(d.getByLabel(label)).not.toBeEditable()
    }
    await d.getByRole("button", { name: "Close", exact: true }).click()
  }
})

test("the provider saves only the repair CD block", async ({ page }) => {
  await page.goto("/system/taxes")
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
  await recordCalls(page)
  await navigate(page, `/system/cloud-providers/${provider}`)
  const cd = page.getByLabel(/Migration repair CD/)
  const save = page.getByRole("button", { name: "Save migration repair CD" })
  await cd.fill(JSON.stringify({ toolISO: iso.toolISO }))
  await save.click()
  await expect(page.getByText(/64-digit SHA-256/)).toBeVisible()
  expect(await calls(page, "PUT", `/admin/service/${provider}`)).toHaveLength(0)
  await cd.fill(JSON.stringify(iso))
  await save.click()
  await expect.poll(async () => (await calls(page, "PUT", `/admin/service/${provider}`))[0]?.body).toEqual({ config: { migration: iso } })
  await cd.fill("{}")
  await save.click()
  await expect.poll(async () => (await calls(page, "PUT", `/admin/service/${provider}`))[1]?.response?.config.migration).toEqual({})
})

test("a refreshed revision needs a new selection, even if still ready", async ({ page }) => {
  const copy = { id: "review", state: "ready", revision: 1, projectId: project, serviceId: provider, disks: [], vm: { task: {} }, repair: { status: "skipped" } }
  await open(page, { [`GET ${path}`]: [copy] })
  const check = page.getByRole("checkbox", { name: "Select review" })
  await check.check()
  await recordCalls(page, { [`GET ${path}`]: [{ ...copy, revision: 2, reason: "Start refused" }] })
  await page.getByRole("button", { name: "Refresh", exact: true }).click()
  await expect(page.getByText("Start refused")).toBeVisible()
  await expect(check).not.toBeChecked()
  await expect(page.getByRole("button", { name: /Go live/ })).toHaveCount(0)
})

test("write grants work without project or cloud resource list access", async ({ page }) => {
  await page.route("**/src/mocks/fixtures/dashboard.ts*", async (r) => {
    const response = await r.fetch()
    await r.fulfill({ response, body: `${await response.text()}\nadminMe.permissions = ["admin:service:*", "admin:project:update"]\n` })
  })
  await open(page)
  const d = page.getByRole("dialog")
  await page.getByRole("button", { name: "New copy" }).click()
  await d.getByLabel("Provider").selectOption(provider)
  await d.getByLabel("Project").fill(project)
  await d.getByRole("button", { name: "Close" }).click()
  await page.getByRole("button", { name: "Details for ready-two" }).click()
  await d.getByRole("button", { name: "Go live" }).click()
  await d.getByLabel("Server name").fill("shop")
  await d.getByLabel("CPU flavor").selectOption("small")
  await d.getByLabel("Private network").fill("private-2")
  await d.getByRole("button", { name: "Go live" }).click()
  await expect(d).toHaveCount(0)
  expect(await calls(page, "GET", /^\/admin\/(project|cloud-resource)\b/)).toEqual([])
  expect((await calls(page, "POST", `${path}/go-live`))[0].body.migrations[0]).toMatchObject({ projectId: "prj-0002", networkId: "private-2" })
})

test("the table and dialog fit a phone and the guide opens", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 720 })
  await page.goto(route)
  await expect(page.getByRole("table")).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(375)
  await page.getByRole("button", { name: "New copy" }).click()
  const d = page.getByRole("dialog")
  await expect(d).toBeVisible()
  expect(await d.evaluate((el) => el.scrollWidth - el.clientWidth)).toBe(0)
  await d.getByRole("button", { name: "Close" }).click()
  await page.getByRole("link", { name: "Guide", exact: true }).click()
  await expect(page.getByRole("heading", { name: "Before copying" })).toBeVisible()
})
