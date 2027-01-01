// New nodes: an operator adds a server, approves the disk that is erased, and goes on after a stop.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const base = "/admin/metal"
const open = (page: Page, tab = "?tab=nodes") => expect(async () => { // a cold dev server can lose a module of the first load
  await page.goto(`/system/physical-servers${tab}`)
  await page.getByRole("heading", { name: "Physical servers", level: 1 }).waitFor({ timeout: 10_000 })
}).toPass({ timeout: 25_000 })
const posts = async (page: Page) => (await calls(page, "POST", /^\/admin\/metal/)).map(({ path, body }) => ({ path, body }))
const reads = async (page: Page) => (await calls(page, "GET", /^\/admin\/metal\/hosts/)).length
const show = (page: Page, node: string) => page.getByRole("button", { name: `Open ${node}`, exact: true }).click()
const erase = (page: Page) => page.getByRole("button", { name: "Erase the disk and install" })
const host = (more: object) => ({
  id: "h-1", service_id: "svc", node: "pve7", address: "198.51.100.17", serial: "AbC-7", data_mac: "02:00:00:00:01:07", system_id: "1", bmc_address: "",
  closed: false, created_at: "2026-05-01T12:00:00Z", created_by: "operator", ...more,
})
const found = (check: number) => ({
  check, at: "2026-05-01T12:00:00Z", hardware: { Manufacturer: "Example", Model: "2U", BIOSVersion: "1", CPU: "CPU", Sockets: 1, PCI: null }, macs: ["02:00:00:00:01:07"],
  disks: [{ name: "/dev/sda", serial: "D1", size_bytes: 480103981056 }, { name: "/dev/sdb", serial: "D2", size_bytes: 480103981056 }],
})

// The page, its inputs, its storage, and every query and mutation that the app still holds.
const held = (page: Page) => page.evaluate(() => {
  const root = document.getElementById("root") as unknown as Record<string, any>
  const todo = [root[Object.keys(root).find((k) => k.startsWith("__reactContainer$"))!]]
  let client: any
  for (let f; !client && (f = todo.pop());) {
    client = f.memoizedProps?.client?.getMutationCache ? f.memoizedProps.client : undefined
    todo.push(...[f.sibling, f.child].filter(Boolean))
  }
  const mutations = client.getMutationCache().getAll(), queries = client.getQueryCache().getAll()
  return {
    queries: queries.length, refused: mutations.filter((m: any) => m.state.status === "error").length,
    text: JSON.stringify([mutations.map((m: any) => m.state), queries.map((q: any) => [q.queryKey, q.state.data]), { ...localStorage }, { ...sessionStorage }])
      + document.documentElement.outerHTML + [...document.querySelectorAll("input")].map((i) => i.value).join(),
  }
})
const enrolment = {
  node: "pve7", serial: "AbC-7", address: "198.51.100.17", data_mac: "02:00:00:00:01:07", bmc_address: "https://192.0.2.77", system_id: "System.Embedded.1",
  bmc_username: "admin", bmc_password: " write-only-secret ",
}

test("a second server waits, a new one is sent with eight fields and its password stays nowhere", async ({ page }) => {
  await open(page)
  await recordCalls(page)
  const dialog = page.getByRole("dialog"), addButton = page.getByRole("button", { name: "Add a server" })
  await expect(page.getByText("One server at a time: pve6 must be open or cancelled first.")).toBeVisible()
  await expect(addButton).toBeDisabled()
  for (const node of ["pve6", "pve5"]) {
    await show(page, node)
    await expect(dialog).toContainText("refused while the node is in the cluster")
    await expect(dialog).toContainText("The power of the server is not touched")
    await dialog.getByRole("button", { name: "Cancel this server" }).click()
    await expect(dialog.getByRole("status")).toContainText("Cancelled")
    await page.keyboard.press("Escape")
    await expect(page.getByRole("row").filter({ hasText: node })).toHaveCount(0)
  }
  await page.getByLabel("Show cancelled").click()
  await expect(page.getByRole("row").filter({ hasText: "pve5" })).toContainText("Cancelled")

  await addButton.click()
  await expect(dialog).toContainText("must be switched off")
  await expect(dialog).toContainText("not a member of a cluster and not a rental server")
  await expect(dialog.getByLabel("BMC password")).toHaveAttribute("autocomplete", "new-password")
  await expect(dialog.getByLabel("BMC password")).toHaveAttribute("type", "password")
  const body = enrolment
  for (const [name, value] of Object.entries(body)) await dialog.locator(`[name=${name}]`).fill(value)
  await dialog.locator("[name=node]").fill("123") // the installer takes no name of digits alone
  await dialog.getByRole("button", { name: "Check the server" }).click()
  await expect(dialog).toBeVisible()
  await dialog.locator("[name=node]").fill(body.node)
  await dialog.getByRole("button", { name: "Check the server" }).click()
  await expect(dialog).toHaveCount(0)
  expect((await posts(page)).slice(2)).toEqual([{ path: `${base}/hosts`, body }])
  const row = page.getByRole("row").filter({ hasText: "pve7" })
  await expect(row).toContainText("Checking the hardware")
  await expect(row).toContainText("the engine is logging in to the BMC")
  await expect(addButton).toBeDisabled()

  const kept = await held(page)
  expect(kept.queries).toBeGreaterThan(2)
  expect(kept.text).toContain("AbC-7")
  expect(kept.text).not.toContain("write-only-secret")
})

test("a refused enrolment keeps the form and the reason, but not the password", async ({ page }) => {
  await open(page, "?tab=leases")
  const message = "another new node is still on its way for this provider"
  await recordCalls(page, { [`GET ${base}/hosts`]: [], [`POST ${base}/hosts`]: { apiError: { status: 409, message } } })
  await page.getByRole("tab", { name: "New nodes" }).click()
  await page.getByRole("button", { name: "Add a server" }).click()
  const dialog = page.getByRole("dialog"), password = dialog.getByLabel("BMC password"), send = dialog.getByRole("button", { name: "Check the server" })
  for (const [name, value] of Object.entries(enrolment)) await dialog.locator(`[name=${name}]`).fill(value)
  await send.click()
  await expect(dialog.getByText(message)).toBeVisible()
  await expect(password).toHaveValue("")
  await expect(dialog.getByLabel("Chassis serial")).toHaveValue("AbC-7")
  const kept = await held(page)
  expect(kept.refused).toBe(1)
  expect(kept.text).toContain("AbC-7")
  expect(kept.text).not.toContain("write-only-secret")
  await send.click() // the browser asks for the password again
  expect(await posts(page)).toHaveLength(1)
  await password.fill(enrolment.bmc_password)
  await send.click()
  await expect.poll(() => posts(page)).toEqual([{ path: `${base}/hosts`, body: enrolment }, { path: `${base}/hosts`, body: enrolment }])
  await expect(password).toHaveValue("")
})

test("the approval needs a disk and the exact serial, and sends the check that it shows", async ({ page }) => {
  await open(page)
  await recordCalls(page)
  const dialog = page.getByRole("dialog"), serial = dialog.getByLabel("Type the serial of the server"), disks = dialog.getByRole("radio")
  // By keyboard alone.
  await page.getByRole("button", { name: "Open pve6", exact: true }).focus()
  await page.keyboard.press("Enter")
  await expect(dialog).toContainText("Everything on it is lost.")
  await expect(dialog).toContainText("The portal cannot see what is on the disks")
  await expect(dialog.getByRole("listitem").filter({ hasText: "Your approval" })).toHaveAttribute("aria-current", "step")
  await expect(disks).toHaveCount(2)
  for (const disk of await disks.all()) await expect(disk).not.toBeChecked()
  await expect(erase(page)).toBeDisabled()
  await serial.focus()
  await page.keyboard.type("NEW-0006a")
  await expect(erase(page)).toBeDisabled() // no disk yet
  await page.keyboard.press("Enter")
  await disks.first().focus()
  await page.keyboard.press("Space")
  await expect(disks.first()).toBeChecked()
  await expect(erase(page)).toBeEnabled()
  for (const wrong of ["", "NEW-0006", "new-0006A", "NEW-0005a"]) {
    await serial.fill(wrong)
    await expect(erase(page)).toBeDisabled()
    await serial.press("Enter")
  }
  expect(await posts(page)).toEqual([])
  const axe = await new AxeBuilder({ page }).include("[role=dialog]").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(axe.violations.map((v) => [v.id, v.nodes.map((n) => n.target)])).toEqual([])
  await serial.fill(" NEW-0006a ")
  await serial.press("Enter")
  await expect(dialog.getByRole("status")).toContainText("Installing Proxmox VE")
  await expect(dialog.getByRole("status")).toContainText("the Proxmox installer to switch the server off")
  await expect(erase(page)).toHaveCount(0)
  await expect(dialog.getByRole("button", { name: "Cancel this server" })).toHaveCount(0)
  expect(await posts(page)).toEqual([{ path: `${base}/hosts/host-6/install`, body: { serial: "NEW-0006a", root_disk: "SYS-6A", check: 7 } }])
})

test("a refused approval shows the reason, reads again, and forgets the choice made for the older check", async ({ page }) => {
  await open(page, "?tab=leases")
  // The same object is answered each time, so that the page below can change it.
  await recordCalls(page, {
    [`GET ${base}/hosts`]: [host({ state: "checked", found: found(3) })],
    [`POST ${base}/hosts/h-1/install`]: { apiError: { status: 409, message: "the server needs approval for its latest check" } },
  })
  await page.getByRole("tab", { name: "New nodes" }).click()
  await show(page, "pve7")
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Type the serial of the server").fill("AbC-7")
  await dialog.getByRole("radio").nth(1).check()
  const before = await reads(page)
  await page.evaluate((next) => {
    const answer = (window as any).__calls.find((c: any) => c.path.startsWith("/admin/metal/hosts")).response
    answer.splice(0, 1, next)
  }, host({ state: "checked", found: found(4) }))
  await erase(page).click()
  await expect(dialog.getByText("the server needs approval for its latest check")).toBeVisible()
  await expect.poll(() => reads(page)).toBeGreaterThan(before)
  await expect(dialog.getByLabel("Type the serial of the server")).toHaveValue("")
  await expect(dialog.getByRole("radio").nth(1)).not.toBeChecked()
  await expect(erase(page)).toBeDisabled()
  expect((await posts(page)).map((c) => c.body)).toEqual([{ serial: "AbC-7", root_disk: "D2", check: 3 }])
})

test("a stopped server says why and goes on, before and after the installation", async ({ page }) => {
  await open(page)
  await recordCalls(page)
  const dialog = page.getByRole("dialog")
  await expect(page.getByRole("row").filter({ hasText: "pve5" })).toContainText("198.51.100.15:8006 answered")
  await show(page, "pve5")
  await expect(dialog.getByRole("alert")).toContainText("From a customer network on pve5: 198.51.100.15:8006 answered.")
  await expect(dialog.getByRole("listitem").filter({ hasText: "Stopped here" })).toContainText("Test with one virtual server")
  await expect(dialog).toContainText("network pcprobe")
  await expect(dialog).toContainText("goes on with the join, erases nothing")
  await dialog.getByRole("button", { name: "Try again" }).click()
  await expect(dialog.getByRole("status")).toContainText("Joining the cluster")
  expect(await posts(page)).toEqual([{ path: `${base}/hosts/host-5/retry`, body: undefined }])

  await open(page, "?tab=leases")
  await recordCalls(page, { [`GET ${base}/hosts`]: [host({ state: "stopped", reason: "the chassis serial does not match" })] })
  await page.getByRole("tab", { name: "New nodes" }).click()
  await show(page, "pve7")
  await expect(dialog.getByRole("listitem").filter({ hasText: "Stopped here" })).toContainText("Check the hardware")
  await expect(dialog).toContainText("checks the server again, erases nothing")
})

test("an installed server names the command of the installer host, and only a server on its way is read again", async ({ page }) => {
  await open(page, "?tab=leases")
  await recordCalls(page, { [`GET ${base}/hosts`]: [host({ state: "installed", installed_at: "2026-05-01T12:00:00Z", found: found(3) })] })
  await page.getByRole("tab", { name: "New nodes" }).click()
  await show(page, "pve7")
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Waiting for the installer host. Without the timer run make servers")
  await expect(dialog.getByRole("button", { name: "Copy command for the installer host" })).toBeVisible()
  await expect(dialog.getByRole("table", { name: "Disks" })).toContainText("447.1 GiB")
  for (const name of ["Join", "Test", "Open"]) await expect(dialog.getByRole("button", { name, exact: true })).toHaveCount(0)
  await expect.poll(() => reads(page), { timeout: 12_000 }).toBeGreaterThan(1)

  await open(page, "?tab=leases")
  await recordCalls(page, { [`GET ${base}/hosts`]: [host({ state: "open" })] })
  await page.getByRole("tab", { name: "New nodes" }).click()
  await expect(page.getByRole("row").filter({ hasText: "pve7" })).toContainText("Open")
  await expect(page.getByRole("button", { name: "Add a server" })).toBeEnabled()
  await page.waitForTimeout(6_000)
  expect(await reads(page)).toBe(1)
})

test("the tab is there only with a hosts section, and a site without rental and wire works", async ({ page }) => {
  const site = { site: "default", serviceId: "svc", engine: { url: "https://engine.example" } }
  const at = async (answer: object) => {
    await page.goto("/dashboard")
    await page.getByRole("link", { name: "Physical servers" }).waitFor()
    await recordCalls(page, { [`GET ${base}/site`]: answer })
    await navigate(page, "/system/physical-servers?tab=nodes")
  }
  await at({ ...site, wire: { bridge: "vmbr9", mtu: 1450, portTemplate: "debian-13", portStorage: "local-lvm" } })
  await expect(page.getByRole("button", { name: "Enrol a server" })).toBeVisible()
  await expect(page.getByRole("tab", { name: "New nodes" })).toHaveCount(0)
  expect(await reads(page)).toBe(0)

  const hosts = { iso: "proxmox.iso", cidr: "198.51.100.0/24", domain: "pve.example", testTarget: "192.0.2.80:443" }
  for (const wire of [undefined, { bridge: "", mtu: 0, portTemplate: "", portStorage: "" }]) {
    await at({ ...site, hosts, ...(wire && { wire }) })
    await expect(page.getByRole("row").filter({ hasText: "pve4" })).toBeVisible()
    await page.getByRole("tab", { name: "Settings" }).click()
    await expect(page.getByText("198.51.100.0/24, image proxmox.iso")).toBeVisible()
    await expect(page.getByText("Wire script")).toHaveCount(0) // the API has neither route without a wire
    expect((await calls(page, "GET", /qualifications/)).length).toBe(0)
  }
})

test("without admin:service:manage nothing of it is shown or read", async ({ page }) => {
  await page.route("**/src/mocks/fixtures/dashboard.ts*", async (route) => {
    const res = await route.fetch()
    await route.fulfill({ response: res, body: `${await res.text()}\nObject.assign(adminMe, { role: "SUPPORT", permissions: ["admin:user:read", "admin:service:read"] })\n` })
  })
  await page.goto("/system/physical-servers?tab=nodes")
  await expect(page.getByText("Physical servers need admin:service:manage.")).toBeVisible()
  await expect(page.getByRole("tab")).toHaveCount(0)
})
