import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls, type MockCall } from "../e2e/mock-calls.ts"

const installations = "/admin/platform/installations"
const west = "svc-proxmox-01", east = "svc-proxmox-02"
const first = `${installations}/pi-00000001`
const picker = (page: Page) => page.getByRole("combobox", { name: "Location" })
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })

async function open(page: Page, preset: string, url = "/platform") {
  await page.goto(`/system/roles?mock-platform=${preset}`)
  await page.getByRole("heading", { name: "Admin permissions", exact: true }).waitFor()
  await recordCalls(page)
  await navigate(page, url)
}

test("one provider and one installation keep the same page and requests", async ({ page }) => {
  await open(page, "draft")
  await expect(button(page, "Save settings")).toBeVisible()
  await expect(page.getByLabel("root command", { exact: true })).toBeVisible()
  await expect(picker(page)).toHaveCount(0)
  await expect(page).toHaveURL(/\/platform$/)
  // Strict Mode mounts twice. The installation list aborts the first read; the other queries share theirs.
  const paths = await page.evaluate(() => (window as unknown as { __calls: MockCall[] }).__calls.map((c) => `${c.method} ${c.path}`).sort())
  expect(paths).toEqual([
    "GET /admin/platform/bom", expect.stringMatching(/^GET \/admin\/platform\/bom\?sha256=[a-f0-9]{64}$/),
    `GET ${installations}`, `GET ${installations}`, `GET ${first}/plan`,
    "GET /admin/service", `GET /admin/service/${west}/peer-fence`,
    expect.stringMatching(/^GET \/admin\/setup\/proxmox-script\?installation=pi-00000001&tokenId=[^&]+$/),
    `GET /admin/setup/status?live=1&serviceId=${west}`, `GET /admin/setup/status?serviceId=${west}`,
    "GET /admin/template-updates/status", `POST /admin/service/proxmox/auth?checks=all&externalServiceId=${west}`,
  ])
})

test("choose a location before reading its platform, keep the choice on reload", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 760 })
  await open(page, "locations", "/platform?mock-platform=locations")
  await expect(picker(page)).toHaveValue("")
  await expect(picker(page)).toContainText("West (Helium Proxmox) — Ready")
  await expect(picker(page)).toContainText("East (Neon Proxmox) — Not installed")
  await expect(button(page, "Save settings")).toHaveCount(0)
  expect(await calls(page, "GET", /\/installations\//)).toHaveLength(0)
  await picker(page).selectOption(east)
  await expect(page).toHaveURL(/location=svc-proxmox-02/)
  await expect(page.getByText(/at least 5 machines and 32 GiB of free memory on one node/)).toContainText("Without it this location offers servers, networks, volumes and load balancers.")
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
  await page.reload()
  await expect(picker(page)).toHaveValue(east)
  await recordCalls(page, {
    "GET /admin/setup/status": { steps: [{ id: "connect", state: "fail", summary: "Cannot connect" }] },
  })
  await button(page, "Create installation").click()
  await expect(page.getByRole("link", { name: "Open Platform setup" })).toHaveAttribute("href", `/setup?tab=connect&serviceId=${east}`)
  const name = page.getByLabel("Name", { exact: true })
  await name.fill("east")
  let prompt = ""
  page.once("dialog", (d) => { prompt = d.type(); return d.dismiss() })
  await page.evaluate(() => window.location.reload())
  await expect.poll(() => prompt).toBe("beforeunload")
  page.once("dialog", (d) => { prompt = d.message(); return d.dismiss() })
  await picker(page).selectOption(west)
  await expect.poll(() => prompt).toContain("Discard unsaved changes")
  await expect(picker(page)).toHaveValue(east)
  await expect(name).toHaveValue("east")
  page.once("dialog", (d) => d.accept())
  await picker(page).selectOption(west)
  await expect(picker(page)).toHaveValue(west)
  await expect(name).toHaveValue("west")
  await expect(page.locator("[data-platform-state]")).toHaveText("Ready")
})

test("a split installer owns its location; an ingress alone leaves creation available", async ({ page }) => {
  await page.goto("/system/roles")
  await page.getByRole("heading", { name: "Admin permissions" }).waitFor()
  await recordCalls(page, {
    [`GET ${installations}`]: [],
    "GET /admin/service": [
      { id: west, name: "West", config: { provider: "proxmox", region: "west", installerNetwork: {
        platformPrefix: "192.0.2.0/24", platformCidrs: ["192.0.2.10/32"], loadBalancers: ["192.0.2.20-192.0.2.30"],
      } } },
      { id: "legacy", name: "Legacy", config: { provider: "proxmox", region: "legacy", installerNetwork: { platformCidrs: ["203.0.113.5/32"] } } },
      { id: east, name: "East", config: { provider: "proxmox", region: "east", installerNetwork: {
        platformPrefix: "", platformCidrs: [], loadBalancers: [], ingress: "198.51.100.5",
      } } },
      { id: "k8s", name: "East Kubernetes", config: { provider: "kamaji", cluster: { proxmoxServiceId: east } } },
    ],
  })
  await navigate(page, `/platform?location=${west}`)
  await expect(picker(page)).toHaveValue(west)
  await expect(button(page, "Create installation")).toHaveCount(0)
  await expect(picker(page).locator("option:checked")).toContainText("Managed by the installer")
  await expect(page.getByText("Managed by the installer", { exact: true })).toBeVisible()
  await expect(page.getByText(/Without it this location offers|this page builds on Proxmox/)).toHaveCount(0)
  await picker(page).selectOption("legacy")
  await expect(picker(page)).toHaveValue("legacy")
  await expect(button(page, "Create installation")).toHaveCount(0)
  await picker(page).selectOption(east)
  await expect(button(page, "Create installation")).toBeEnabled()
})

test("an older split installer is identified by its linked provider without network data", async ({ page }) => {
  await page.goto("/system/roles")
  await page.getByRole("heading", { name: "Admin permissions" }).waitFor()
  await recordCalls(page, {
    [`GET ${installations}`]: [],
    "GET /admin/service": [
      { id: west, name: "West", config: { provider: "proxmox" } },
      { id: east, name: "East", config: { provider: "proxmox" } },
      { id: "north", name: "North", config: { provider: "proxmox" } },
      { id: "south", name: "South", config: { provider: "proxmox" } },
      { id: "k8s", name: "West Kubernetes", config: { provider: "kamaji", cluster: { proxmoxServiceId: west } } },
      { id: "db", name: "North Databases", config: { provider: "dbaas", proxmoxServiceId: "north" } },
      { id: "sb", name: "South Sandboxes", config: { provider: "sandbox", sandbox: { proxmoxServiceId: "south" } } },
      { id: "manual", name: "Manual Kubernetes", config: { provider: "kamaji", cluster: { proxmoxServiceId: east } } },
      { id: "portal", name: "East Databases", config: { provider: "dbaas", proxmoxServiceId: east, platformInstallationId: "pi-east" } },
      { id: "elsewhere", name: "East Sandboxes", config: { provider: "sandbox", sandbox: { proxmoxServiceId: west } } },
    ],
  })
  await navigate(page, `/platform?location=${west}`)
  for (const id of [west, "north", "south"]) {
    await picker(page).selectOption(id)
    await expect(picker(page)).toHaveValue(id)
    await expect(button(page, "Create installation")).toHaveCount(0)
    await expect(picker(page).locator("option:checked")).toContainText("Managed by the installer")
  }
  await picker(page).selectOption(east)
  await expect(button(page, "Create installation")).toBeEnabled()
})

async function reconnect(page: Page) {
  await page.clock.setFixedTime(Date.now() + 16_000) // past the query's 15 s stale time
  await page.evaluate(() => {
    window.dispatchEvent(new Event("offline"))
    window.dispatchEvent(new Event("online"))
  })
}

for (const preset of ["draft", ""]) {
  test(`discovering a second provider keeps the open ${preset ? "installation" : "creation form"}`, async ({ page }) => {
    await open(page, preset)
    const name = page.getByLabel("Name", { exact: true })
    await name.fill("draft-west")
    await recordCalls(page, { "GET /admin/service": [
      { id: east, name: "East", config: { provider: "proxmox" } },
      { id: west, name: "West", config: { provider: "proxmox" } },
    ] })
    await reconnect(page)
    await expect(picker(page)).toHaveValue(west)
    await expect(page).toHaveURL(`/platform?location=${west}`)
    await expect(name).toHaveValue("draft-west")
    await expect(button(page, preset ? "Save settings" : "Save draft")).toBeEnabled()
  })
}

for (const [list, path] of [["provider", "/admin/service"], ["installation", installations]]) {
  test(`a failed ${list} refresh on reconnect keeps the location and draft`, async ({ page }) => {
    await page.goto(`/platform?mock-platform=locations&location=${east}`)
    await button(page, "Create installation").click()
    const name = page.getByLabel("Name", { exact: true })
    await name.fill("draft-east")
    await recordCalls(page, { [`GET ${path}`]: { apiError: { status: 503, message: "List unavailable" } } })
    await reconnect(page)
    const error = page.getByRole("alert").filter({ hasText: "List unavailable" })
    await expect(error).toBeVisible()
    await expect(name).toHaveValue("draft-east")
    await expect(picker(page)).toHaveValue(east)
    await expect(button(page, "Save draft")).toBeDisabled()
    await recordCalls(page)
    await reconnect(page)
    await expect(error).toHaveCount(0)
    await expect(name).toHaveValue("draft-east")
    await expect(button(page, "Save draft")).toBeEnabled()
  })
}

test("an unavailable provider list still opens the only saved installation, never a different location", async ({ page }) => {
  await page.goto("/system/roles?mock-platform=draft")
  await page.getByRole("heading", { name: "Admin permissions" }).waitFor()
  await recordCalls(page, { "GET /admin/service": { apiError: { status: 503, message: "Provider list unavailable" } } })
  await navigate(page, "/platform")
  await expect(page.getByRole("alert").filter({ hasText: "Provider list unavailable" })).toBeVisible()
  await expect(button(page, "Save settings")).toBeEnabled()
  await expect(page.getByLabel("root command", { exact: true })).toBeVisible()
  expect(await calls(page, "GET", `${first}/plan`)).toHaveLength(1)
  expect((await calls(page, "GET", "/admin/setup/proxmox-script"))[0].path).toBe("/admin/setup/proxmox-script?installation=pi-00000001")
  await navigate(page, `/platform?location=${east}`)
  await expect(button(page, "Save settings")).toHaveCount(0)
  await expect(button(page, "Create installation")).toHaveCount(0)
  await expect(button(page, "Save draft")).toHaveCount(0)
})

test("the sidebar keeps the location and cancelling navigation keeps the draft", async ({ page }) => {
  await page.goto(`/platform?mock-platform=locations&location=${east}`)
  await button(page, "Create installation").click()
  const name = page.getByLabel("Name", { exact: true })
  await name.fill("draft-east")
  const prompts: string[] = []
  page.on("dialog", (d) => { prompts.push(d.message()); return d.dismiss() })
  await page.getByRole("link", { name: "Managed services", exact: true }).click()
  await expect(page).toHaveURL(/location=svc-proxmox-02/)
  await expect(name).toHaveValue("draft-east")
  expect(prompts).toHaveLength(0)
  await page.getByRole("link", { name: "Platform setup", exact: true }).click()
  await expect.poll(() => prompts[0]).toContain("Discard unsaved changes")
  await expect(page).toHaveURL(/location=svc-proxmox-02/)
  await expect(name).toHaveValue("draft-east")
})

test("Back asks before replacing an edited installation with another location", async ({ page }) => {
  await page.goto(`/platform?mock-platform=locations&location=${west}`)
  await picker(page).selectOption(east)
  await button(page, "Create installation").click()
  const name = page.getByLabel("Name", { exact: true })
  await name.fill("draft-east")
  let prompt = ""
  page.once("dialog", (d) => { prompt = d.message(); return d.dismiss() })
  await page.goBack()
  await expect.poll(() => prompt).toContain("Discard unsaved changes")
  await expect(page).toHaveURL(/location=svc-proxmox-02/)
  await expect(name).toHaveValue("draft-east")
  page.once("dialog", (d) => d.accept())
  await page.goBack()
  await expect(picker(page)).toHaveValue(west)
  await expect(name).toHaveValue("west")
})

test("setup links to the selected location; a stale link never opens another installation", async ({ page }) => {
  await open(page, "locations", `/setup?tab=managed&serviceId=${east}`)
  const link = page.getByRole("link", { name: "Open Managed services" })
  await expect(link).toHaveAttribute("href", `/platform?location=${east}`)
  await link.click()
  await expect(button(page, "Create installation")).toBeVisible()
  await navigate(page, "/platform?location=gone")
  await expect(picker(page)).toHaveValue("")
  await expect(button(page, "Create installation")).toHaveCount(0)
  expect(await calls(page, "GET", /\/installations\//)).toHaveLength(0)
})

test("Standard with separate sandboxes explains how to run functions", async ({ page }) => {
  await open(page, "locations", `/platform?location=${east}`)
  await button(page, "Create installation").click()
  await page.getByRole("radio", { name: /^Shared node group/ }).check()
  await page.getByRole("radio", { name: /^Standard/ }).check()
  await expect(page.getByRole("radio", { name: /^Separate sandbox cluster/ })).toBeChecked()
  const hint = page.getByText(/Functions need the shared placement/)
  await expect(hint).toBeVisible()
  await page.getByRole("radio", { name: /^Shared node group/ }).check()
  await expect(hint).toHaveCount(0)
})

test("correct a location conflict, create a draft and manage only the second installation", async ({ page }) => {
  const second = `${installations}/pi-00000002`
  await open(page, "locations", `/platform?location=${east}`)
  await button(page, "Create installation").click()
  await expect(page.getByText("Use a new name. It prefixes the provider names.")).toBeVisible()
  await page.getByRole("checkbox", { name: "Group system: node pve1" }).waitFor()
  expect((await calls(page, "POST", "/admin/service/proxmox/auth"))[0].path).toContain(`externalServiceId=${east}`)
  expect((await calls(page, "GET", "/admin/setup/status")).map((c) => c.path).sort()).toEqual([
    `/admin/setup/status?live=1&serviceId=${east}`, `/admin/setup/status?serviceId=${east}`,
  ])
  expect(await calls(page, "GET", /\/installations\//)).toHaveLength(0)
  await page.getByRole("radio", { name: /^Homelab/ }).check()
  for (const [label, value] of Object.entries({
    Name: "west", Bridge: "vmbr1", Network: "10.91.0.0/24", Gateway: "10.91.0.1", "DNS servers": "10.91.0.1",
    "API address": "10.91.0.10", "Node range": "10.91.0.20-10.91.0.60", "Load balancer range": "10.91.0.100-10.91.0.150",
    "Proxmox API URL": "https://10.91.0.2:8006", "Seed address": "10.91.0.5", "Seed API sources": "192.0.2.10/32", "Boot store": "local-zfs",
  })) await page.getByLabel(label, { exact: true }).fill(value)

  const problems = ['installation name "west" is already in use at location "West (Helium Proxmox)"', 'provider name "west Kubernetes" is already in use at location "West (Helium Proxmox)"']
  const domain = 'spec.sandbox.domain "sandbox.example.org" is already in use at location "West (Helium Proxmox)"'
  await recordCalls(page, { [`POST ${installations}`]: { apiError: { status: 409, message: problems[0], details: { code: "location_conflict", problems: [...problems, domain] } } } })
  await button(page, "Save draft").click()
  const refusal = page.getByRole("alert").filter({ hasText: "The settings were not saved" })
  await expect(refusal).toContainText("Another location uses these settings")
  for (const problem of problems) await expect(refusal.getByText(problem, { exact: true })).toHaveCount(1)
  await expect(refusal).toContainText('Sandbox domain "sandbox.example.org" is already in use at location "West (Helium Proxmox)"')
  expect(await calls(page, "GET", installations)).toHaveLength(0)
  await page.getByLabel("Name", { exact: true }).fill("east")
  await recordCalls(page)
  await button(page, "Save draft").click()
  await expect(button(page, "Save settings")).toBeVisible()
  const [created] = await calls(page, "POST", installations)
  expect(created.body).toMatchObject({ name: "east", serviceId: east, spec: { clusters: [{ name: "east" }] } })
  await expect(picker(page)).toContainText("East (Neon Proxmox) — Draft")
  await expect(page.getByText("The save also changed the provider")).toBeVisible()
  expect((await calls(page, "GET", "/admin/setup/proxmox-script"))[0].path).toBe("/admin/setup/proxmox-script?installation=pi-00000002")
  expect(await calls(page, "GET", `${second}/plan`)).toHaveLength(1)

  // An unsent enrollment is separate from the saved settings. It cannot follow us to another cluster.
  const enrollment = page.locator("#enroll-line")
  await enrollment.fill("unfinished")
  let prompt = ""
  page.once("dialog", (d) => { prompt = d.message(); return d.dismiss() })
  await picker(page).selectOption(west)
  await expect.poll(() => prompt).toContain("Discard unsaved changes")
  await expect(enrollment).toHaveValue("unfinished")
  page.once("dialog", (d) => d.accept())
  await picker(page).selectOption(west)
  await expect(page.getByLabel("Name", { exact: true })).toHaveValue("west")
  await expect(enrollment).toHaveValue("")
  await expect(page.getByText("The save also changed the provider")).toHaveCount(0)
  await picker(page).selectOption(east)
  await expect(page.getByLabel("Name", { exact: true })).toHaveValue("east")
  await button(page, "Save settings").click()
  await expect(button(page, "Save settings")).toBeEnabled()
  const updates = await calls(page, "PUT", /\/installations\//)
  expect(updates.map((c) => c.path)).toEqual([second])
  expect(updates[0].body.spec.clusters[0].name).toBe("east")
  await recordCalls(page, { [`POST ${second}/preflight`]: { ok: false, checks: [{ id: "isolation", status: "fail", message: "Sync needed" }] } })
  await button(page, "Check").click()
  await page.getByRole("button", { name: /sync.*then check again/i }).click()
  await expect.poll(async () => (await calls(page, "POST", `${second}/preflight`)).length).toBe(2)
  expect((await calls(page, "POST", "/admin/job/external-service/sync"))[0].path).toBe(`/admin/job/external-service/sync?serviceId=${east}`)
  await button(page, "Install").click()
  await button(page, "Cancel the run").click()
  const [apply] = await calls(page, "POST", `${second}/runs`)
  expect(apply.body).toEqual({ kind: "apply", rev: 2 })
  expect(await calls(page, "GET", `${second}/runs/${apply.response.runId}`)).not.toHaveLength(0)
  expect(await calls(page, "POST", `${second}/runs/${apply.response.runId}/cancel`)).toHaveLength(1)
})

for (const action of ["upgrade", "remove"]) {
  test(`${action} targets the chosen installation, not the first row`, async ({ page }) => {
    await page.goto("/system/roles?mock-platform=locations")
    await page.getByRole("heading", { name: "Admin permissions" }).waitFor()
    await page.evaluate(async (id) => {
      const { mockPlatform, mockSpec } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
      mockPlatform.installations.unshift({ id: "pi-00000002", name: "east", serviceId: id, spec: mockSpec, status: { phase: "draft" }, rev: 1 })
    }, east)
    await recordCalls(page)
    await navigate(page, `/platform?location=${west}`)
    await expect(page.getByRole("button", { name: /^Upgrade to release/ })).toBeVisible()
    expect((await calls(page, "GET", first))[0].path).toBe(`${first}?live=1`)
    expect(await calls(page, "GET", /\/installations\/pi-00000002/)).toHaveLength(0)
    if (action === "upgrade") {
      await button(page, "Save settings").click()
      await expect(button(page, "Save settings")).toBeEnabled()
      expect((await calls(page, "PUT", first))[0].body.spec.clusters[0].name).toBe("pc-platform")
    }
    const upgrade = action === "upgrade"
    await button(page, upgrade ? "Upgrade to release 0.7.0" : "Remove managed services").click()
    const dialog = page.getByRole("dialog")
    await dialog.getByLabel(/to confirm/).fill(upgrade ? "upgrade west to 0.7.0" : "remove west")
    await dialog.getByRole("button", { name: upgrade ? "Upgrade" : "Remove", exact: true }).click()
    await expect(dialog).toHaveCount(0)
    const [run] = await calls(page, "POST", /\/runs$/)
    expect(run.path).toBe(`${first}/runs`)
    expect(run.body).toEqual(upgrade ? { kind: "apply", rev: 2, targetBom: expect.any(String), confirm: "upgrade west to 0.7.0" } : { kind: "remove" })
    await picker(page).selectOption(east)
    await expect(page.locator("[data-platform-state]")).toHaveText("Draft")
    await expect(page.getByRole("list", { name: "Stages" })).toHaveCount(0)
  })
}
