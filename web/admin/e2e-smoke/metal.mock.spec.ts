// Physical servers: an operator enrols one, gives the engine its login, prepares it, and releases another from quarantine.
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const base = "/admin/metal"
const open = (page: Page, tab = "") => expect(async () => { // a cold dev server can lose a module of the first load
  await page.goto(`/system/physical-servers${tab}`)
  await page.getByRole("heading", { name: "Physical servers", level: 1 }).waitFor({ timeout: 10_000 })
}).toPass({ timeout: 25_000 })
const sent = async (page: Page, method: string) => (await calls(page, method, /^\/admin\/metal/)).map(({ path, body }) => ({ path, body }))

test("enrol a server, prepare it, release one from quarantine", async ({ page }) => {
  await open(page)
  await recordCalls(page)
  const dialog = page.getByRole("dialog")
  await page.getByRole("button", { name: "Enrol a server" }).click()
  await expect(dialog.getByLabel("Site")).toHaveValue("default")
  const identity = { proxmox_node: "pve2", serial: "SN-NEW", system_id: "System.1", data_mac: "02:00:00:00:00:aa", switch: "leaf-2", switch_port: "Ethernet9" }
  for (const [name, value] of Object.entries(identity)) await dialog.locator(`[name=${name}]`).fill(value)
  await dialog.getByLabel("Wire VLAN").fill("3100")
  await dialog.getByLabel("Serials of all disks").fill("DISK-X\nDISK-Y\n")
  await dialog.getByLabel("Reference of your evidence").fill("OPS-77")
  await dialog.getByRole("button", { name: "Enrol" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "POST")).toEqual([{
    path: `${base}/machines`,
    body: { qualification_ref: "OPS-77", identity: { ...identity, site: "default", wire_vlan: 3100, disk_serials: ["DISK-X", "DISK-Y"] } },
  }])

  const row = page.getByRole("row").filter({ hasText: "SN-NEW" })
  await expect(row).toContainText("enrolled")
  await expect(row.getByRole("button", { name: "Prepare" })).toHaveCount(0) // the engine has no login yet
  await row.getByRole("button", { name: "Engine login" }).click()
  const password = dialog.getByLabel("Password")
  await expect(password).toHaveAttribute("type", "password")
  await dialog.getByLabel("Class").selectOption("m1")
  await dialog.getByLabel("Disk for the system").selectOption("DISK-Y")
  await dialog.getByLabel("BMC address").fill("https://192.0.2.7")
  await dialog.getByLabel("User name").fill("engine")
  await password.fill("write-only")
  await dialog.getByRole("button", { name: "Save login" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "PUT")).toEqual([{
    path: `${base}/machines/metal-4/engine`,
    body: { class: "m1", root_disk: "DISK-Y", bmc_address: "https://192.0.2.7", bmc_username: "engine", bmc_password: "write-only" },
  }])
  await row.getByRole("button", { name: "Engine login" }).click()
  await expect(password).toHaveValue("")
  await dialog.getByRole("button", { name: "Cancel" }).click()

  await row.getByRole("button", { name: "Prepare" }).click()
  await expect(dialog).toContainText("erases every disk")
  await dialog.getByRole("button", { name: "Erase and prepare" }).click()
  await expect(row).toContainText("preparing")
  await expect(row).toContainText("waiting for the server to be off")
  await expect(row.getByRole("button")).toHaveCount(0)

  const held = page.getByRole("row").filter({ hasText: "SN-0003" })
  await expect(held).toContainText("disk DISK-3B was not found by the inspection")
  await held.getByRole("button", { name: "Release" }).click()
  await dialog.getByLabel("Reference of your finding").fill("OPS-78")
  await dialog.getByRole("button", { name: "Erase and prepare again" }).click()
  await expect(held).toContainText("preparing")
  expect((await sent(page, "POST")).slice(1)).toEqual([
    { path: `${base}/machines/metal-4/prepare`, body: undefined },
    { path: `${base}/machines/metal-3/release-quarantine`, body: { evidence_ref: "OPS-78" } },
  ])
})

test("correct the record of a repaired server, then retire it", async ({ page }) => {
  await open(page)
  await recordCalls(page)
  const dialog = page.getByRole("dialog")
  const row = page.getByRole("row").filter({ hasText: "SN-0003" })
  await row.getByRole("button", { name: "Correct" }).click()
  await expect(dialog.getByLabel("Chassis serial")).toHaveValue("SN-0003")
  await dialog.getByLabel("Serials of all disks").fill("DISK-3B\nDISK-NEW")
  await dialog.getByLabel("Serial of the disk for the system").fill("DISK-NEW")
  await dialog.getByLabel("Reference of your evidence").fill("OPS-81")
  await dialog.getByRole("button", { name: "Save correction" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "PUT")).toEqual([{
    path: `${base}/machines/metal-3/identity`,
    body: {
      qualification_ref: "OPS-81", root_disk: "DISK-NEW",
      identity: {
        site: "default", serial: "SN-0003", system_id: "System.Embedded.1", data_mac: "02:00:00:00:00:03", disk_serials: ["DISK-3B", "DISK-NEW"],
        switch: "leaf-1", switch_port: "Ethernet3", wire_vlan: 3003, proxmox_node: "pve1",
      },
    },
  }])

  await row.getByRole("button", { name: "Retire" }).click()
  await expect(dialog).toContainText("without a proof that its disks were erased")
  await dialog.getByLabel("Reference of what you did with the disks").fill("OPS-82")
  await dialog.getByRole("button", { name: "Retire for good" }).click()
  await expect(row).toContainText("retired")
  await expect(row.getByRole("button")).toHaveCount(0)
  expect(await sent(page, "POST")).toEqual([{ path: `${base}/machines/metal-3/retire`, body: { evidence_ref: "OPS-82" } }])
})

for (const status of [404, 503]) {
  test(`enrolment waits for the site read but allows manual entry after ${status}`, async ({ page }) => {
    await page.goto("/dashboard")
    await page.getByRole("link", { name: "Physical servers" }).waitFor()
    await page.evaluate(async (status) => {
      const { ApiError, setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
      const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
      const read = new Promise<void>((answer) => Object.assign(window, { answer }))
      setMockHandler(async (path: string, opts: object) => {
        if (path !== "/admin/metal/site") return dispatch(path, opts)
        await read
        throw new ApiError(status, status, "Site unavailable")
      })
    }, status)
    await navigate(page, "/system/physical-servers")
    const enrol = page.getByRole("button", { name: "Enrol a server" })
    await expect(enrol).toBeDisabled()
    await page.evaluate(() => (window as unknown as { answer: () => void }).answer())
    await enrol.click()
    await expect(page.getByRole("dialog").getByLabel("Site")).toHaveValue("")
  })
}

test("a lease is detached and returned from the revision that the page shows", async ({ page }) => {
  await open(page, "?tab=leases")
  const dialog = page.getByRole("dialog")
  const fence = { project_id: "prj-0001", generation: 4, revision: 3 }
  const give = async (action: string, submit: string, label: string) => {
    await page.getByRole("row").filter({ hasText: "SN-0002" }).getByRole("cell").nth(1).click()
    await expect(dialog).toContainText("Last check")
    await expect(dialog.getByRole("table", { name: "Receipts" })).toContainText("OPS-11")
    await dialog.getByRole("button", { name: action, exact: true }).click()
    await dialog.getByLabel(label).fill("OPS-80")
    await dialog.getByRole("button", { name: submit }).click()
    await expect(dialog).toHaveCount(0)
  }
  await recordCalls(page)
  await give("Detach", "Detach", "Reference of your evidence")
  expect(await sent(page, "POST")).toEqual([{ path: `${base}/leases/lease-1/port`, body: { ...fence, action: "detach", evidence_ref: "OPS-80" } }])

  // A managed delivery owns the return; without one it is a plain transition.
  const delivery = { revision: 3, state: "offline_handover_verified", action: "delivery_step", evidence_ref: "OPS-11", recorded_at: "2026-05-01T12:00:00Z", recorded_by: "operator", delivery: { step: "confirm_delivery", phase: "delivered", outcome: "verified", node_uuid: "uuid-2" } }
  await open(page, "?tab=leases")
  await recordCalls(page, { [`GET ${base}/leases/lease-1/receipts`]: [delivery], [`POST ${base}/leases/lease-1/delivery`]: {} })
  await give("Return", "Record the return", "Reference of the authorized return")
  expect(await sent(page, "POST")).toEqual([{ path: `${base}/leases/lease-1/delivery`, body: { ...fence, machine_id: "metal-2", node_uuid: "uuid-2", step: "request_return", evidence_ref: "OPS-80" } }])
  await open(page, "?tab=leases")
  await recordCalls(page)
  await give("Return", "Record the return", "Reference of the authorized return")
  expect(await sent(page, "POST")).toEqual([{ path: `${base}/leases/lease-1/transitions`, body: { ...fence, action: "begin_return", evidence_ref: "OPS-80" } }])
  await expect(page.getByRole("row").filter({ hasText: "SN-0002" })).toContainText("returning")
})

test("a rental is restored after a port fault, and shows when its network is down", async ({ page }) => {
  const dialog = page.getByRole("dialog")
  const rental = { id: "lease-1", project_id: "prj-0001", machine_id: "metal-2", generation: 4, revision: 5, assignment_mode: "rental", created_at: "2026-05-01T12:00:00Z" }
  const receipt = { revision: 5, action: "port_fault", evidence_ref: "port_fault/lease-1/5", recorded_at: "2026-05-01T12:00:00Z", recorded_by: "system:metal" }
  const show = async (state: string, phase: string, port: object) => {
    await open(page)
    await recordCalls(page, {
      [`GET ${base}/leases`]: [{ ...rental, state }], [`GET ${base}/leases/lease-1/port`]: port, [`POST ${base}/leases/lease-1/restore`]: {},
      [`GET ${base}/leases/lease-1/receipts`]: [{ ...receipt, state, delivery: { step: "report_drift", phase, outcome: "port_fault", node_uuid: "uuid-2" } }],
    })
    await page.getByRole("tab", { name: "Leases" }).click()
    const row = page.getByRole("row").filter({ hasText: "SN-0002" })
    await expect(row).toContainText("acme-production") // the last read of the table
    await row.getByRole("button", { name: "Open lease of SN-0002" }).click()
  }
  await show("offline_handover_verified", "delivered", { stage_wanted: "customer", stage_seen: "customer", verified: false, network_down: true })
  await expect(dialog).toContainText("Down. The portal connects the server again by itself")
  await expect(dialog.getByRole("button", { name: "Restore" })).toHaveCount(0)

  await show("quarantined", "quarantined", { stage_wanted: "closed", stage_seen: "closed", verified: true, fault: "the NICs differ" })
  await dialog.getByRole("button", { name: "Restore" }).click()
  await dialog.getByLabel("Reference of your finding").fill("OPS-90")
  await dialog.getByRole("button", { name: "Restore" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "POST")).toEqual([{ path: `${base}/leases/lease-1/restore`, body: { project_id: "prj-0001", evidence_ref: "OPS-90" } }])
})

test("a rented server shows the work of the portal, and takes a new login", async ({ page }) => {
  await open(page, "?tab=settings") // which reads no server yet
  const machine = (n: number, stock_state: string) => ({
    id: `m-${n}`, class: "m1", root_disk: "DISK-A", node_uuid: `uuid-${n}`, stock_state, qualification_ref: "OPS-1", enrolled_at: "2026-05-01T12:00:00Z",
    identity: { site: "default", serial: `RENTED-${n}`, system_id: "1", data_mac: "02:00:00:00:00:09", disk_serials: ["DISK-A"], switch: "leaf-1", switch_port: "Ethernet9", wire_vlan: 3009, proxmox_node: "pve1" },
  })
  const since = "2026-05-01T12:00:00Z"
  await recordCalls(page, {
    [`GET ${base}/machines`]: [machine(1, "cleaning"), machine(2, "leased"), machine(3, "leased")],
    [`GET ${base}/machines/m-1/maintenance`]: { step: "return_power_off", since, waiting_for: "the machine to switch off" },
    [`GET ${base}/machines/m-2/maintenance`]: { step: "install_gpu_check", since, waiting_for: "a comparison of card 1" },
    [`GET ${base}/machines/m-3/maintenance`]: { step: "delivered", since, ended_at: since },
    [`PUT ${base}/machines/m-3/engine`]: {},
  })
  await page.getByRole("tab", { name: "Servers" }).click()
  const row = (n: number) => page.getByRole("row").filter({ hasText: `RENTED-${n}` })
  await expect(row(1)).toContainText("Step return power off")
  await expect(row(1)).toContainText("waiting for the machine to switch off")
  await expect(row(2)).toContainText("waiting for a comparison of card 1")
  await expect(row(3)).toContainText("leased")
  await expect(row(3)).not.toContainText("Step")

  await row(3).getByRole("button", { name: "Engine login" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("only the address and the login can change")
  await dialog.getByLabel("BMC address").fill("https://192.0.2.8")
  await dialog.getByLabel("User name").fill("engine")
  await dialog.getByLabel("Password").fill("rotated")
  await dialog.getByRole("button", { name: "Save login" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "PUT")).toEqual([{
    path: `${base}/machines/m-3/engine`,
    body: { class: "m1", root_disk: "DISK-A", bmc_address: "https://192.0.2.8", bmc_username: "engine", bmc_password: "rotated" },
  }])
})

test("settings show the site file, the wire script, and the reason of a refusal", async ({ page }) => {
  await open(page, "?tab=settings")
  await expect(page.getByText("vmbr9, MTU 1450")).toBeVisible()
  await page.getByRole("textbox", { name: "Node" }).fill("pve1")
  await page.getByLabel("Port to the switch").fill("eno2")
  await page.getByRole("button", { name: "Show script" }).click()
  await expect(page.getByLabel("wire script of pve1", { exact: true })).toContainText("# wire of pve1 on eno2")
  await expect(page.getByRole("button", { name: "Copy wire script of pve1" })).toBeVisible()
  await expect(page.getByRole("table", { name: "Project limits" }).getByRole("row").filter({ hasText: "acme-production" })).toContainText("Allowed")

  // The Metal routes answer errors in the shape of the Admin API. Here through the real client, not the mock.
  await page.route("**/admin/metal/probe", (route) => route.fulfill({ status: 409, json: { error: { code: "CONFLICT", message: "node pve1 is not qualified for Metal" } } }))
  const message = await page.evaluate(async () => {
    const path = "/src/lib/api.ts"
    const { apiFetch, setMockHandler } = await import(/* @vite-ignore */ path)
    setMockHandler(null)
    return apiFetch("/admin/metal/probe").catch((e: Error) => e.message)
  })
  expect(message).toBe("node pve1 is not qualified for Metal")
})

test("the menu has the page only where the routes are", async ({ page }) => {
  await open(page)
  const entry = page.getByRole("link", { name: "Physical servers" })
  await expect(entry).toBeVisible()
  await recordCalls(page, { [`GET ${base}/machines`]: { apiError: { status: 404, message: "Not Found" } } })
  // Any change on the page reads every Metal route again.
  await page.getByRole("button", { name: "Enrol a server" }).waitFor()
  await page.getByRole("row").filter({ hasText: "SN-0003" }).getByRole("button", { name: "Release" }).click()
  await page.getByRole("dialog").getByLabel("Reference of your finding").fill("OPS-1")
  await page.getByRole("dialog").getByRole("button", { name: "Erase and prepare again" }).click()
  await expect(entry).toHaveCount(0)
})
