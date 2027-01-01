// The card "Network connections between projects and locations" of a Proxmox provider: the switch and drain of a location,
// and the tunnel to other locations. recordCalls replaces the whole API state, so each step of a walk installs the next one.
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const west = "svc-proxmox-01", east = "svc-proxmox-02"
const path = `/admin/service/${west}/peering`
const key = "q2V5LW9mLXRoZS13ZXN0LWdhdGV3YXktbm9kZS0wMDA="
const ok = { ok: true, reason: "" }
const view = { enabled: false, gateway: null, sameLocation: ok, enforced: ok, livePeerings: 0, drained: true }
const on = { ...view, enabled: true, drained: false }
const gateway = { node: "pve1", address: "203.0.113.10", port: 51820 }
const peer = { serviceId: east, name: "East", state: "not_set_up", where: [] as string[] }
const site = { ...on, gateways: { node: "pve1" }, publicKey: "", tunnelConnections: 0, peers: [peer] }
const refuse = (message: string, status = 409) => ({ apiError: { status, message } })

const card = (page: Page) => page.getByRole("region", { name: "Network connections", exact: true })
const others = (page: Page) => card(page).getByRole("region", { name: "Other locations" })
const button = (page: Page, name: string) => card(page).getByRole("button", { name, exact: true })
const toggle = (page: Page) => card(page).getByRole("switch", { name: "Enable network peering at this location" })
const bodies = async (page: Page, method: string, url = path) => (await calls(page, method, url)).map((c) => c.body)

async function open(page: Page, answer: unknown, more: Record<string, unknown> = {}) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { [`GET ${path}`]: answer, ...more })
  await navigate(page, `/system/cloud-providers/${west}`)
  await expect(toggle(page)).toBeVisible()
}

test("the switch goes on and off, and one location has no part for others", async ({ page }) => {
  await page.goto(`/system/cloud-providers/${west}`)
  await expect(toggle(page)).not.toBeChecked()
  await recordCalls(page)
  await toggle(page).click()
  await expect(toggle(page)).toBeChecked()
  await expect(card(page)).toContainText("Live: 0 connections.")
  await toggle(page).click()
  await expect(toggle(page)).not.toBeChecked()
  await expect(card(page)).toContainText("Drained: no connection is left.")
  expect(await bodies(page, "PUT")).toEqual([{ enabled: true }, { enabled: false }])
  await expect(others(page)).toHaveCount(0)
})

test("only one provider: an API that knows tunnels shows no part for others", async ({ page }) => {
  await open(page, { ...site, peers: [] })
  await expect(others(page)).toHaveCount(0)
  // The other provider is gone and the gateway is not: it holds this provider's settings, so it can still be taken away.
  await open(page, { ...site, gateway, peers: [] })
  await expect(button(page, "Take the gateway away")).toBeVisible()
})

test("a location that cannot do it says why and cannot be switched on", async ({ page }) => {
  await open(page, { ...view, sameLocation: { ok: false, reason: "A VLAN zone cannot connect networks." }, enforced: { ok: false, reason: "The datacenter firewall is off." } })
  await expect(card(page)).toContainText("A VLAN zone cannot connect networks.")
  await expect(card(page)).toContainText("The datacenter firewall is off.")
  await expect(toggle(page)).toBeDisabled()
  await expect(card(page).getByRole("alert")).toHaveCount(0)
})

test("a disabled provider shows its saved switch and still allows drain", async ({ page }) => {
  const disabled = { ...view, providerDisabled: true }
  await open(page, disabled)
  await expect(toggle(page)).not.toBeChecked()
  await expect(toggle(page)).toBeDisabled()
  await expect(card(page)).toContainText("This provider is disabled. Customers cannot start new peerings here.")

  await open(page, { ...on, providerDisabled: true, livePeerings: 2 })
  await expect(toggle(page)).toBeChecked()
  await expect(toggle(page)).toBeEnabled()
  const saved = { ...disabled, livePeerings: 2, drained: false, tunnelRefreshFailed: true }
  await recordCalls(page, { [`GET ${path}`]: refuse("The database is busy.", 503), [`POST ${path}/drain`]: saved })
  page.once("dialog", (d) => d.accept())
  await button(page, "End all and switch off").click()
  await expect(card(page)).toContainText("Change saved. Live tunnel status could not be refreshed.")
  await expect(card(page)).not.toContainText("The connections were not ended")
  await expect(card(page)).not.toContainText("Drained: no connection is left.")

  // The card keeps polling until a read confirms the drain.
  await recordCalls(page, { [`GET ${path}`]: disabled })
  await expect(toggle(page)).not.toBeChecked()
  await expect(card(page)).toContainText("Drained: no connection is left.")
  await expect(card(page)).not.toContainText("Live tunnel status could not be refreshed.")
})

test("switching off with live connections is refused, then ends all until drained", async ({ page }) => {
  const live = { ...on, livePeerings: 2 }
  await open(page, live, { [`PUT ${path}`]: refuse("Live peerings: 2. Use drain to end them."), [`POST ${path}/drain`]: refuse("The database is busy.", 503) })
  await expect(button(page, "End all and switch off")).toHaveCount(0)
  await toggle(page).click()
  await expect(card(page)).toContainText("Live peerings: 2. Use drain to end them.")
  await expect(toggle(page)).toBeChecked()

  let question = ""
  page.once("dialog", (d) => { question = d.message(); return d.dismiss() })
  await button(page, "End all and switch off").click()
  expect(question).toContain("End 2 connections")
  expect(await bodies(page, "POST", `${path}/drain`)).toEqual([])
  page.on("dialog", (d) => d.accept())
  await button(page, "End all and switch off").click()
  await expect(card(page)).toContainText("The database is busy.")

  const reason = "location west: datacenter firewall rule at position 7 still connects the networks"
  const closing = { ...live, enabled: false, removalErrors: [reason] }
  await recordCalls(page, { [`GET ${path}`]: closing, [`POST ${path}/drain`]: closing })
  await button(page, "End all and switch off").click()
  await expect(card(page)).toContainText("Closing: 2 connections left.")
  await expect(card(page).getByRole("alert")).toContainText(reason)
  await expect(toggle(page)).not.toBeChecked()
  await expect(card(page)).not.toContainText("Drained: no connection is left.")
  expect(await bodies(page, "POST", `${path}/drain`)).toEqual([{ scope: "all" }])
  // The page reads again by itself.
  await recordCalls(page, { [`GET ${path}`]: view })
  await expect(card(page)).toContainText("Drained: no connection is left.")
  await expect(card(page)).not.toContainText(reason)
  await expect(card(page)).toContainText("Before you go back to an older version")
})

test("a drained location seen before is not verified until it was read again", async ({ page }) => {
  const draining = { ...site, enabled: false, drained: true, gateway: { ...gateway, draining: true } }
  const clear = ["Drained: no connection is left.", "No connection between locations is left"]
  await open(page, draining)
  for (const text of clear) await expect(card(page)).toContainText(text)
  await navigate(page, "/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  // The next read hangs until the test lets it fail.
  await page.evaluate(async (path) => {
    const api = "/src/lib/api.ts", router = "/src/mocks/router.ts"
    const { setMockHandler } = await import(/* @vite-ignore */ api)
    const { dispatch } = await import(/* @vite-ignore */ router)
    setMockHandler((p: string, opts: object) => p !== path ? dispatch(p, opts) : new Promise((_, reject) => {
      (window as unknown as { __fail: () => void }).__fail = () => reject(new Error("no answer"))
    }))
  }, path)
  await navigate(page, `/system/cloud-providers/${west}`)
  const unverified = card(page).getByText("Drain status not verified.")
  await expect(unverified).toHaveCount(2)
  for (const text of clear) await expect(card(page)).not.toContainText(text)

  await recordCalls(page, { [`GET ${path}`]: refuse("The database is busy.", 503) })
  await page.evaluate(() => (window as unknown as { __fail: () => void }).__fail())
  await expect(card(page)).toContainText("What is shown may be old")
  await expect(unverified).toHaveCount(2)
  for (const text of clear) await expect(card(page)).not.toContainText(text)

  await recordCalls(page, { [`GET ${path}`]: draining })
  await button(page, "Try again").click()
  for (const text of clear) await expect(card(page)).toContainText(text)
  await expect(unverified).toHaveCount(0)
})

test("a read that the page was left before never says drained on the next visit", async ({ page }) => {
  await open(page, view)
  await navigate(page, "/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  // Each read takes its answer at once and hands it out when the test says so.
  await page.evaluate(async ({ path, view }) => {
    const api = "/src/lib/api.ts", router = "/src/mocks/router.ts"
    const { setMockHandler } = await import(/* @vite-ignore */ api)
    const { dispatch } = await import(/* @vite-ignore */ router)
    const w = Object.assign(window, { now: view as object, reads: [] as (() => void)[] })
    setMockHandler((p: string, opts: object) => p !== path ? dispatch(p, opts) : new Promise((resolve) => {
      const data = w.now
      w.reads.push(() => resolve({ data }))
    }))
  }, { path, view })
  type Held = { now: object; reads: (() => void)[] }
  const reads = () => page.evaluate(() => (window as unknown as Held).reads.length)
  const answer = (from: number, to?: number) => page.evaluate(([a, b]) => (window as unknown as Held).reads.slice(a, b).forEach((r) => r()), [from, to] as const)
  const unverified = card(page).getByText("Drain status not verified.")
  await navigate(page, `/system/cloud-providers/${west}`)
  await expect(unverified).toBeVisible()
  await navigate(page, "/system/cloud-providers")
  await expect(card(page)).toHaveCount(0)
  const before = await reads()
  expect(before).toBeGreaterThan(0)
  // Another operator switches it on.
  await page.evaluate((on) => { (window as unknown as Held).now = on }, on)
  await navigate(page, `/system/cloud-providers/${west}`)
  await expect(unverified).toBeVisible()
  await expect.poll(reads).toBeGreaterThan(before)
  await answer(0, before)
  await page.waitForTimeout(500) // the old answer has had its time to show
  await expect(unverified).toBeVisible()
  await expect(card(page)).not.toContainText("Drained: no connection is left.")
  await answer(before)
  await expect(card(page)).toContainText("Live: 0 connections.")
  await expect(toggle(page)).toBeChecked()
})

test("rules that are not in force are a warning while connections exist", async ({ page }) => {
  await open(page, { ...on, livePeerings: 1, enforced: { ok: false, reason: "Node pve2 runs the legacy firewall." } })
  const alert = card(page).getByRole("alert")
  await expect(alert).toContainText("The rules of this location are not in force. Connections cannot be confirmed or ended until this is repaired.")
  await expect(alert).toContainText("Node pve2 runs the legacy firewall.")
})

test("a gateway is saved once, then read only until it is taken away", async ({ page }) => {
  await open(page, site)
  await button(page, "Save gateway").click() // the browser refuses an empty address
  expect(await bodies(page, "PUT")).toEqual([])
  await expect(card(page).getByLabel("UDP port")).toHaveValue("51820")
  await recordCalls(page, { [`GET ${path}`]: { ...site, gateway }, [`PUT ${path}`]: {} })
  await card(page).getByLabel("IPv4 address").fill(" 203.0.113.10 ")
  await button(page, "Save gateway").click()
  await expect(others(page)).toContainText("To change it: end the connections between locations, remove the tunnel from the node, press Apply, then take the gateway away here.")
  expect(await bodies(page, "PUT")).toEqual([{ gateway }])
  await expect(others(page).getByRole("textbox")).toHaveCount(0)
  await expect(others(page)).toContainText("203.0.113.10")

  await recordCalls(page, { [`GET ${path}`]: { ...site, gateway }, [`PUT ${path}`]: refuse("Remove the tunnel from the node first.") })
  await button(page, "Take the gateway away").click()
  await expect(others(page)).toContainText("Remove the tunnel from the node first.")
  await recordCalls(page, { [`GET ${path}`]: site, [`PUT ${path}`]: {} })
  await button(page, "Take the gateway away").click()
  await expect(button(page, "Save gateway")).toBeVisible()
  expect(await bodies(page, "PUT")).toEqual([{ gateway: null }])
})

test("a gateway change from an old page leaves the switch as another operator set it", async ({ page }) => {
  await open(page, { ...site, gateway: { ...gateway, draining: true } })
  // Meanwhile another operator ended everything and switched it off. This page still shows it on.
  const off = { ...site, enabled: false, drained: true, gateway }
  await recordCalls(page, { [`GET ${path}`]: off, [`PUT ${path}`]: {} })
  await expect(toggle(page)).toBeChecked()
  await button(page, "Accept connections again").click()
  await expect(toggle(page)).not.toBeChecked()
  expect(await bodies(page, "PUT")).toEqual([{ gateway }])
})

test("without a possible gateway node the reason shows, and no form", async ({ page }) => {
  await open(page, { ...site, gateways: { reason: "A tunnel needs exactly one EVPN exit node." } })
  await expect(others(page)).toContainText("No node here can be the gateway: A tunnel needs exactly one EVPN exit node.")
  await expect(button(page, "Save gateway")).toHaveCount(0)
})

test("connections between locations end alone, and can be accepted again", async ({ page }) => {
  await open(page, { ...site, gateway, tunnelConnections: 3 })
  let question = ""
  page.once("dialog", (d) => { question = d.message(); return d.accept() })
  const draining = { ...site, gateway: { ...gateway, draining: true }, tunnelConnections: 3 }
  await recordCalls(page, { [`GET ${path}`]: draining, [`POST ${path}/drain`]: {}, [`PUT ${path}`]: {} })
  await button(page, "End connections between locations").click()
  await expect(others(page)).toContainText("Closing: 3 connections between locations left.")
  expect(question).toContain("End 3 connections between this location and others")
  expect(await bodies(page, "POST", `${path}/drain`)).toEqual([{ scope: "locations" }])
  await button(page, "Accept connections again").click()
  await expect.poll(() => bodies(page, "PUT")).toEqual([{ gateway }])
})

test("each state of another location comes with its next step", async ({ page }) => {
  const at = (n: number, state: string, more = {}) => ({ serviceId: `svc-${n}`, name: `Site ${n}`, state, where: [], ...more })
  const peers = [
    at(1, "not_set_up"),
    at(2, "overlap", { reason: "The pool 10.64.0.0/12 is part of Site 2." }),
    at(3, "command_needed", { where: [west, "svc-3"] }),
    at(4, "apply_needed", { where: ["svc-4"] }),
    at(5, "connected", { handshakeAt: new Date(Date.now() - 125_000).toISOString() }),
    at(6, "no_answer"),
    at(7, "apply_needed", { where: [west] }),
  ]
  await open(page, { ...site, gateway, publicKey: key, peers })
  await expect(others(page)).toContainText(key)
  await expect(others(page)).toContainText("A single node carries this traffic")
  const rows = others(page).getByRole("list", { name: "State of the other locations" }).getByRole("listitem")
  const texts = [
    ["Not set up there", "Save a gateway at Site 1."],
    ["The address ranges overlap", "The pool 10.64.0.0/12 is part of Site 2."],
    ["Run the command", "Run it here and at Site 3."],
    ["Press Apply", "Press it at Site 4."],
    ["Connected, last seen 2m ago"],
    ["No answer", "Check the public address, the UDP port in the firewalls in front of both nodes, and port forwarding.", "There is no relay."],
    ["Press Apply", "Press it here."],
  ]
  await expect(rows).toHaveCount(texts.length)
  for (const [i, row] of texts.entries()) for (const text of row) await expect(rows.nth(i)).toContainText(text)
})

test("the command is asked for at each click, and never kept for another location", async ({ page }) => {
  const script = `bash -c 'echo gateway of ${west}'`
  const command = `${path}/command`
  const state = { ...site, gateway, peers: [{ ...peer, state: "command_needed", where: [west, east] }] }
  await open(page, state, { [`POST ${command}`]: { script, complete: false } })
  await button(page, "Show command").click()
  const shown = others(page).getByRole("group", { name: "Gateway command" })
  await expect(shown).toContainText(script)
  await expect(shown).toContainText("Run this as root on the node pve1.")
  await expect(shown).toContainText("Run it here and at the other location, then come back and run it once more.")
  await expect(button(page, "Copy gateway command")).toBeVisible()
  await expect(others(page)).toContainText("to check it, press Show command and run the new command")
  expect(await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }, location.href]))).not.toContain("gateway of")

  await recordCalls(page, {
    [`GET ${path}`]: state, [`POST ${command}`]: { script, complete: true },
    [`GET /admin/service/${east}`]: { id: east, name: "East", type: "CLOUD", status: "PUBLIC", config: { provider: "proxmox" } },
    [`GET /admin/service/${east}/peering`]: { ...state, peers: [{ ...peer, serviceId: west, name: "West" }] },
  })
  await button(page, "Show command").click()
  await expect(shown).toContainText("Then press Apply.")
  await expect(shown).not.toContainText("run it once more")
  expect(await calls(page, "POST", command)).toHaveLength(1)
  await others(page).getByRole("link", { name: "East" }).first().click()
  await expect(others(page).getByRole("link", { name: "West" }).first()).toBeVisible()
  await expect(shown).toHaveCount(0)

  await open(page, state, { [`POST ${command}`]: refuse("The firewall rules could not be written.") })
  await button(page, "Show command").click()
  await expect(others(page)).toContainText("The firewall rules could not be written.")
  await expect(shown).toHaveCount(0)
})

test("a command goes when a fresh read shows another gateway or other peers", async ({ page }) => {
  const command = `POST ${path}/command`
  const two = { ...site, gateway, peers: [{ ...peer, state: "connected", handshakeAt: new Date(Date.now() - 125_000).toISOString() }] }
  const south = { serviceId: "svc-proxmox-03", name: "South", state: "command_needed", where: [west] }
  const three = { ...two, peers: [...two.peers, south] }
  const refocus = () => page.evaluate(() => { window.dispatchEvent(new Event("visibilitychange")) })
  await open(page, two, { [command]: { script: "echo two", complete: true } })
  await button(page, "Show command").click()
  const shown = others(page).getByRole("group", { name: "Gateway command" })
  await expect(shown).toContainText("echo two")
  // A newer handshake alone changes nothing in it.
  await recordCalls(page, { [`GET ${path}`]: { ...two, peers: [{ ...two.peers[0], handshakeAt: new Date().toISOString() }] } })
  await refocus()
  await expect(others(page)).toContainText("Connected, last seen just now")
  await expect(shown).toContainText("echo two")

  // Another operator adds a third location.
  await recordCalls(page, { [`GET ${path}`]: three, [command]: { script: "echo three", complete: true } })
  await refocus()
  await expect(others(page).getByRole("link", { name: "South" })).toBeVisible()
  await expect(shown).toHaveCount(0)
  expect(await calls(page, "POST", `${path}/command`)).toHaveLength(0)
  await button(page, "Show command").click()
  await expect(shown).toContainText("echo three")

  // Another operator moves the gateway to another port.
  await recordCalls(page, { [`GET ${path}`]: { ...three, gateway: { ...gateway, port: 51821 } } })
  await refocus()
  await expect(others(page)).toContainText("51821")
  await expect(shown).toHaveCount(0)
})

test("Apply names what it does, shows a busy refusal, and then follows the state", async ({ page }) => {
  const state = { ...site, gateway, publicKey: key, peers: [{ ...peer, state: "apply_needed", where: [west] }] }
  await open(page, state, { [`POST ${path}/apply`]: refuse("Another network change is running. Try again in a minute.") })
  await expect(others(page)).toContainText("Apply reloads the network configuration of this location, as each network change does.")
  await button(page, "Apply").click()
  await expect(others(page)).toContainText("Another network change is running. Try again in a minute.")
  await recordCalls(page, { [`GET ${path}`]: { ...state, peers: [{ ...peer, state: "no_answer" }] }, [`POST ${path}/apply`]: {} })
  await button(page, "Apply").click()
  await expect(others(page)).toContainText("No answer")
  await expect(others(page)).not.toContainText("Another network change is running.")
  await recordCalls(page, { [`GET ${path}`]: { ...state, peers: [{ ...peer, state: "connected", handshakeAt: new Date().toISOString() }] } })
  await expect(others(page)).toContainText("Connected, last seen just now")
})

test("without an action the page does not read again", async ({ page }) => {
  await open(page, { ...site, gateway })
  const before = (await calls(page, "GET", path)).length
  await page.waitForTimeout(6000)
  expect(await calls(page, "GET", path)).toHaveLength(before)
})

test("a reader sees everything and no button", async ({ page }) => {
  await page.route(/\/src\/mocks\/fixtures\/dashboard\.ts/, async (route) => {
    const resp = await route.fetch()
    await route.fulfill({ response: resp, body: (await resp.text()).replace('permissions: ["admin:*"]', 'permissions: ["admin:service:read"]') })
  })
  await open(page, { ...site, livePeerings: 2, gateway, publicKey: key })
  await expect(toggle(page)).toBeChecked()
  await expect(toggle(page)).toBeDisabled()
  for (const text of ["Live: 2 connections.", "203.0.113.10", key, "Not set up there"]) await expect(card(page)).toContainText(text)
  await expect(card(page).getByRole("button")).toHaveCount(0)
})
