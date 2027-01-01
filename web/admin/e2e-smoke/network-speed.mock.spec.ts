// The network speed of a Proxmox flavor and of one server: what the operator enters, what is sent, and what the pages say.
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"
import { fmtMbps } from "../src/lib/format.ts"
import { draftMbps, speedDraft } from "../src/lib/network-speed.ts"

test("a speed is shown and entered without changing its value", () => {
  for (const [mbps, text] of [[1, "1 Mbps"], [100, "100 Mbps"], [999, "999 Mbps"], [1000, "1 Gbps"], [1500, "1.5 Gbps"], [2500, "2.5 Gbps"], [1234, "1.234 Gbps"], [100000, "100 Gbps"]] as const) {
    expect(fmtMbps(mbps)).toBe(text)
  }
  for (const [mbps, amount, unit] of [[undefined, "", "Mbps"], [0, "", "Mbps"], [100, "100", "Mbps"], [1000, "1", "Gbps"], [2300, "2.3", "Gbps"], [1250, "1250", "Mbps"]] as const) {
    expect(speedDraft(mbps)).toEqual({ amount, unit })
  }
  for (let mbps = 1; mbps <= 100_000; mbps++) {
    if (draftMbps(speedDraft(mbps)) !== mbps || draftMbps({ amount: String(mbps / 1000), unit: "Gbps" }) !== mbps) throw new Error(`${mbps} changed`)
  }
  expect(draftMbps({ amount: " ", unit: "Gbps" })).toBeNull()
  expect(draftMbps({ amount: "1.2300", unit: "Gbps" })).toBe(1230)
  for (const [amount, unit] of [["1.5", "Mbps"], ["1.0000001", "Mbps"], ["0.0001", "Gbps"], ["1.0000000001", "Gbps"], ["0", "Mbps"], ["-1", "Mbps"], ["100001", "Mbps"], ["100.1", "Gbps"], ["1,5", "Gbps"], ["1e3", "Mbps"], ["fast", "Mbps"]] as const) {
    expect(draftMbps({ amount, unit }), `${amount} ${unit}`).toBeUndefined()
  }
})

async function openFlavors(page: Page) {
  await page.goto("/system/pve-flavors")
  await expect(page.getByRole("cell", { name: "small" }).first()).toBeVisible()
  await recordCalls(page)
}
const row = (page: Page, slug: string) => page.getByRole("row").filter({ has: page.getByRole("cell", { name: slug, exact: true }) })
const speed = (page: Page) => page.getByRole("dialog").getByLabel("Network speed", { exact: true })
const unit = (page: Page) => page.getByRole("dialog").getByLabel("Unit of the network speed")
async function pickUnit(page: Page, name: string) {
  await unit(page).click()
  await page.getByRole("option", { name }).click()
}
// The body as it goes over the network, where a key without a value is left out.
async function save(page: Page, method: string) {
  await page.getByRole("dialog").getByRole("button", { name: "Save" }).click()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  return JSON.parse(JSON.stringify((await calls(page, method, /^\/admin\/flavors/)).at(-1)!.body))
}

test("a new flavor gets its speed in whole Mbps, and none when the field stays empty", async ({ page }) => {
  await openFlavors(page)
  await page.getByRole("button", { name: "Add flavor" }).click()
  await expect(page.getByText("For each network card, in and out. Empty = no limit.")).toBeVisible()
  await page.getByLabel("Slug").fill("plain")
  expect(await save(page, "POST")).toEqual({ slug: "plain", name: "", vcpus: 1, ramMb: 1024, diskGb: 10, gpuCount: 0, active: true })
  await expect(row(page, "plain")).toContainText("No limit")

  await page.getByRole("button", { name: "Add flavor" }).click()
  await page.getByLabel("Slug").fill("fast")
  const send = page.getByRole("dialog").getByRole("button", { name: "Save" })
  for (const [amount, per] of [["1.5", "Mbps"], ["0.0001", "Gbps"], ["fast", "Gbps"]]) {
    await pickUnit(page, per)
    await speed(page).fill(amount)
    await expect(page.getByRole("alert")).toHaveText("Enter a speed from 1 Mbps to 100 Gbps, in whole Mbps.")
    await expect(speed(page)).toHaveAttribute("aria-invalid", "true")
    await expect(send).toBeDisabled()
  }
  await speed(page).fill("1")
  await expect(page.getByRole("alert")).toHaveCount(0)
  expect((await save(page, "POST")).networkMbps).toBe(1000)
  await expect(row(page, "fast")).toContainText("1 Gbps")
  await row(page, "fast").getByRole("button", { name: "Edit" }).click()
  await expect(speed(page)).toHaveValue("1")
  await expect(unit(page)).toHaveText("Gbps")
})

test("an edit keeps a speed never set out of the request, and sends 0 for one that is cleared", async ({ page }) => {
  await openFlavors(page)
  const follow = page.getByRole("dialog").getByRole("status")
  await row(page, "small").getByRole("button", { name: "Edit" }).click()
  await page.getByLabel("Display name").fill("Small")
  await expect(follow).toHaveCount(0)
  expect(await save(page, "PUT")).toEqual({ slug: "small", name: "Small", vcpus: 2, ramMb: 2048, diskGb: 20, gpuCount: 0, active: true })

  // How many servers a flavor has is known only once it has a speed.
  await row(page, "small").getByRole("button", { name: "Edit" }).click()
  await speed(page).fill("200")
  await expect(follow).toHaveText("Servers of this flavor follow, normally within about 15 minutes and without a restart. Servers with their own speed keep it.")
  expect((await save(page, "PUT")).networkMbps).toBe(200)

  await expect(row(page, "medium")).toContainText("3 of 40 servers still to follow")
  await expect(row(page, "large")).toContainText("No limit")
  await expect(row(page, "large")).not.toContainText("still to follow")
  await row(page, "medium").getByRole("button", { name: "Edit" }).click()
  await expect(speed(page)).toHaveValue("1")
  await expect(follow).toHaveCount(0)
  await speed(page).fill("")
  await expect(follow).toContainText("38 servers follow, normally")
  const body = await save(page, "PUT")
  expect(body.networkMbps).toBe(0)
  expect(body).not.toHaveProperty("networkServers")
  await expect(row(page, "medium")).toContainText("No limit")
})

test("an edit of something else keeps the speed that another operator set meanwhile", async ({ page }) => {
  await openFlavors(page)
  for (const [slug, mbps, text] of [["large", 1000, "1 Gbps"], ["medium", 200, "200 Mbps"]] as const) {
    await row(page, slug).getByRole("button", { name: "Edit" }).click()
    await page.evaluate(async ({ slug, mbps }) => {
      const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
      await dispatch(`/admin/flavors/${slug}`, { method: "PUT", body: { slug, networkMbps: mbps } })
    }, { slug, mbps })
    await page.getByLabel("Display name").fill("Renamed")
    expect(await save(page, "PUT")).not.toHaveProperty("networkMbps")
    await expect(row(page, slug)).toContainText("Renamed")
    await expect(row(page, slug)).toContainText(text)
  }
})

test("the delete of a flavor with a speed says what its servers keep", async ({ page }) => {
  await openFlavors(page)
  const keeps = page.getByText("Its servers keep their network speed.")
  await row(page, "small").getByRole("button", { name: "Delete" }).click()
  await expect(page.getByRole("dialog")).toContainText('Delete flavor "small"?')
  await expect(keeps).toHaveCount(0)
  await page.keyboard.press("Escape")
  await row(page, "medium").getByRole("button", { name: "Delete" }).click()
  await expect(keeps).toBeVisible()
})

const server = (data: object = {}, more: object = {}) => ({
  id: "s1", type: "SERVER", externalId: "101", serviceId: "svc-proxmox-01", projectId: "p-1", data: { server: { name: "web", status: "ACTIVE", ...data } }, ...more,
})
const PATH = "/admin/cloud-resource/s1"
async function openServer(page: Page, speed: unknown, row: object = server(), answers: Record<string, unknown> = {}) {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  await recordCalls(page, { [`GET ${PATH}`]: row, [`GET ${PATH}/network-speed`]: speed, [`PUT ${PATH}/network-speed`]: speed, "GET /admin/cloud-resource": [], ...answers })
  await navigate(page, "/clients/cloud-resources/s1")
  await expect(page.getByRole("heading", { level: 1, name: "web" })).toBeVisible()
}
const card = (page: Page) => page.locator('[data-slot="card"]').filter({ has: page.getByText("Network speed", { exact: true }) })
const change = (page: Page) => page.getByRole("button", { name: "Change the network speed" })

test("the three choices for one server send its speed, no limit, and the flavor's", async ({ page }) => {
  await openServer(page, { mode: "flavor", mbps: 100, flavorMbps: 100, appliedMbps: 100, applied: true })
  await expect(card(page)).toContainText("In force now100 Mbps")
  await expect(card(page)).toContainText("From the flavor (100 Mbps)")
  await expect(card(page)).not.toContainText("Set by")
  const dialog = page.getByRole("dialog"), send = dialog.getByRole("button", { name: "Save" })
  const reads = async () => [(await calls(page, "GET", PATH)).length, (await calls(page, "GET", `${PATH}/network-speed`)).length]
  const before = await reads()

  await change(page).click()
  await expect(dialog.getByRole("radio", { name: "As the flavor (100 Mbps)" })).toBeChecked()
  await dialog.getByRole("radio", { name: "Own speed" }).check()
  await expect(send).toBeDisabled()
  await dialog.getByLabel("Speed", { exact: true }).fill("200.5")
  await expect(dialog.getByRole("alert")).toContainText("in whole Mbps")
  await expect(send).toBeDisabled()
  await dialog.getByLabel("Speed", { exact: true }).fill("200")
  await send.click()
  await expect(dialog).toHaveCount(0)
  await expect.poll(async () => (await reads()).every((n, i) => n > before[i])).toBe(true) // the card and the row again

  for (const name of ["No limit", "As the flavor (100 Mbps)"]) {
    await change(page).click()
    await dialog.getByRole("radio", { name }).check()
    await send.click()
    await expect(dialog).toHaveCount(0)
  }
  expect((await calls(page, "PUT", `${PATH}/network-speed`)).map((c) => c.body)).toEqual([{ mbps: 200 }, { mbps: 0 }, { mbps: null }])
})

test("the card says what is in force, from where, by whom, and what still waits", async ({ page }) => {
  const at = "2027-01-02T10:00:00Z"
  for (const [speed, texts] of [
    [{ mode: "own", mbps: 200, flavorMbps: 100, appliedMbps: 100, applied: false, by: "kc-7", at }, ["In force now100 Mbps", "Set for this server (200 Mbps)", "kc-7, 02 Jan 2027", "Not on the server yet. The next sync sets it."]],
    [{ mode: "unlimited", mbps: 0, applied: false, by: "kc-7", at }, ["In force nowBeing set", "No limit for this server", "Not on the server yet. The next sync sets it."]],
    [{ mode: "flavor", mbps: 0, flavorMbps: 0, appliedMbps: 0, applied: true }, ["In force nowNo limit", "From the flavor (no limit)"]],
    [{ mode: "flavor", applied: true }, ["In force nowNot set in the portal", "From the flavor (no speed set)"]],
    [{ mode: "flavor", mbps: 100, flavorMbps: 100, applied: true }, ["In force nowNo network card"]],
  ] as const) {
    await openServer(page, speed)
    for (const text of texts) await expect(card(page)).toContainText(text)
    await expect(card(page).getByRole("status")).toHaveCount(speed.applied ? 0 : 1)
  }
})

test("a refused return to the flavor stays in the dialog and says that the own speed is still saved", async ({ page }) => {
  const message = "The inherited network speed could not be applied. Try again"
  await openServer(page, { mode: "own", mbps: 2000, flavorMbps: 100, appliedMbps: 2000, applied: true }, server(), { [`PUT ${PATH}/network-speed`]: { apiError: { status: 409, message } } })
  await change(page).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByLabel("Speed", { exact: true })).toHaveValue("2")
  await expect(unit(page)).toHaveText("Gbps")
  await dialog.getByRole("radio", { name: "As the flavor (100 Mbps)" }).check()
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog.getByRole("alert")).toContainText(message)
  await expect(dialog.getByRole("alert")).toContainText("The server's own setting is still saved.")
  await expect(dialog.getByRole("button", { name: "Save" })).toBeEnabled()
  await page.keyboard.press("Escape")
  await expect(change(page)).toBeFocused()
})

test("a refused return to the flavor claims nothing about a setting that waits or is gone", async ({ page }) => {
  const waiting = { mode: "own", mbps: 200, flavorMbps: 100, appliedMbps: 100, applied: false }
  const refused = { [`PUT ${PATH}/network-speed`]: { apiError: { status: 409, message: "Try again" } } }
  await openServer(page, waiting, server(), refused)
  await change(page).click()
  const dialog = page.getByRole("dialog"), alert = dialog.getByRole("alert")
  await dialog.getByRole("radio", { name: "As the flavor (100 Mbps)" }).check()
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(alert).toContainText("The server's own setting is still saved.")
  await expect(dialog).not.toContainText("in force")
  await expect(card(page)).toContainText("Not on the server yet. The next sync sets it.")

  // The read after the refusal fails, or finds that another operator took the setting away.
  for (const now of [{ apiError: { status: 500, message: "internal.error" } }, { mode: "flavor", mbps: 100, flavorMbps: 100, appliedMbps: 100, applied: true }]) {
    await recordCalls(page, { [`GET ${PATH}`]: server(), [`GET ${PATH}/network-speed`]: now, ...refused })
    await dialog.getByRole("button", { name: "Save" }).click()
    await expect(alert).toHaveText("Try again")
    await expect.poll(async () => (await calls(page, "GET", `${PATH}/network-speed`)).length).toBeGreaterThan(0)
    await expect(alert).toHaveText("Try again")
  }
  await expect(card(page)).toContainText("From the flavor (100 Mbps)")
})

test("a worker, a balancer's machine and a reader of the page get no button", async ({ page }) => {
  const speed = { mode: "flavor", mbps: 100, flavorMbps: 100, appliedMbps: 100, applied: true }
  for (const data of [{ k8sCluster: "pc-c-1" }, { loadBalancerId: "lb-1" }]) {
    await openServer(page, speed, server(data))
    await expect(card(page)).toContainText("Set the speed on the flavor.")
    await expect(change(page)).toHaveCount(0)
  }
  await page.route("**/src/mocks/fixtures/dashboard.ts*", async (r) => {
    const response = await r.fetch()
    await r.fulfill({ response, body: `${await response.text()}\nadminMe.permissions = ["admin:cloud_resource:read", "admin:project:read"]\n` })
  })
  await openServer(page, speed)
  await expect(card(page)).toContainText("In force now100 Mbps")
  await expect(change(page)).toHaveCount(0)
})

test("what is no server of a Proxmox provider has no such card, and a failed read says so", async ({ page }) => {
  await openServer(page, {}, server({}, { type: "VOLUME" }))
  await expect(card(page)).toHaveCount(0)
  expect(await calls(page, "GET", `${PATH}/network-speed`)).toEqual([])
  await openServer(page, { apiError: { status: 404, message: "Proxmox server not found" } })
  await expect.poll(async () => (await calls(page, "GET", `${PATH}/network-speed`)).length).toBe(2)
  await expect(card(page)).toHaveCount(0)
  await openServer(page, { apiError: { status: 500, message: "internal.error" } })
  await expect(card(page).getByRole("alert")).toContainText("Could not read the network speed: internal.error")
})
