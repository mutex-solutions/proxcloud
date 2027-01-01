import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

const B = "/admin/reverse-dns"
const internet = { serviceId: "svc-proxmox-01", serviceName: "pve-fra1", networkId: "net-ext-01", name: "Internet", cidr: "203.0.113.0/24", on: true, dnsServiceId: "svc-dns-01", names: 1, eligible: true }
const dnsServers = [{ id: "svc-dns-01", name: "Site DNS" }]

test.use({ permissions: ["clipboard-read", "clipboard-write"] })

async function open(page: Page, overrides: Record<string, unknown> = {}) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, overrides)
  await navigate(page, "/system/reverse-dns")
  await expect(page.getByRole("heading", { name: "Reverse DNS", level: 1 })).toBeVisible()
}

async function expectAccessible(page: Page) {
  await expect(page.locator("[data-sonner-toast]")).toHaveCount(0, { timeout: 10_000 }) // a toast is not part of the page
  const results = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(results.violations.map((v) => ({ id: v.id, nodes: v.nodes.slice(0, 5).map((n) => n.target.join(" ")) }))).toEqual([])
}

const netSwitch = (page: Page, name: string) => page.getByRole("switch", { name: `Reverse names of ${name}` })

test("a network is switched on with a DNS provider, and off again", async ({ page }) => {
  await open(page)
  await netSwitch(page, "Second uplink").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Customers can then set a reverse name (PTR)")
  await expectAccessible(page)
  await dialog.getByLabel("DNS provider (optional)").selectOption("Site DNS")
  expect(await calls(page, "PUT", /networks/)).toHaveLength(0)
  await dialog.getByRole("button", { name: "Switch on" }).click()
  await expect(netSwitch(page, "Second uplink")).toBeChecked()

  await netSwitch(page, "Second uplink").click()
  await expect(dialog).toContainText("The names that are set stay")
  await dialog.getByRole("button", { name: "Switch off" }).click()
  await expect(netSwitch(page, "Second uplink")).not.toBeChecked()
  const put = await calls(page, "PUT", `${B}/networks/svc-proxmox-01/net-ext-02`)
  expect(put.map((c) => c.body)).toEqual([{ on: true, dnsServiceId: "svc-dns-01" }, { on: false, dnsServiceId: "svc-dns-01" }])
})

test("a network with private addresses cannot be switched on, one that became unfit can be switched off", async ({ page }) => {
  await open(page)
  await expect(netSwitch(page, "Lab")).toBeDisabled()
  await expect(page.getByRole("row").filter({ hasText: "10.20.0.0/24" })).toContainText("Addresses of this network are private; reverse names cannot be written by public DNS")
  await netSwitch(page, "Lab").click({ force: true })
  await expect(page.getByRole("dialog")).toHaveCount(0)

  await open(page, { [`GET ${B}/networks`]: { networks: [{ ...internet, eligible: false }], dnsServers } })
  await expect(netSwitch(page, "Internet")).toBeEnabled()
  await expect(page.getByText("another network of this location that is on has them too")).toBeVisible()
})

test("a refused switch keeps the dialog with the sentence of the API", async ({ page }) => {
  const message = "Another network of this provider has the same addresses."
  await open(page, { [`PUT ${B}/networks/svc-proxmox-01/net-ext-02`]: { apiError: { status: 400, message } } })
  await netSwitch(page, "Second uplink").click()
  await page.getByRole("dialog").getByRole("button", { name: "Switch on" }).click()
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText(message)
})

test("the text of a request is copied and marked as sent with the revisions on the page", async ({ page }) => {
  await open(page)
  const card = page.getByRole("region", { name: "Requests: 113.0.203.in-addr.arpa" })
  await expect(card).toContainText("Contact: hostmaster@provider.example. Name servers: ns1.provider.example, ns2.provider.example.")
  await expect(card.getByRole("button", { name: "Mark as sent" })).toBeDisabled()
  await card.getByRole("button", { name: "Copy text" }).click()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toContain("203.0.113.7    set to    mail.example.org")
  await card.getByRole("button", { name: "Mark as sent" }).click()
  await expect(card.getByText("Sent just now")).toHaveCount(2)
  await expect(card.getByRole("button", { name: "Mark as sent" })).toHaveCount(0)
  expect((await calls(page, "POST", `${B}/requests/asked`)).map((c) => c.body)).toEqual([
    { ids: [{ id: "svc-proxmox-01/203.0.113.7", revision: 3 }, { id: "svc-proxmox-01/203.0.113.9", revision: 5 }] },
  ])
  const undelegated = page.getByRole("region", { name: "Requests: Blocks without a zone" })
  await expect(undelegated).toContainText("not delegated to anybody yet")
  await expect(undelegated).toContainText("Sent 2d ago")
})

test("an address with two lines is marked once, and a line that changed meanwhile is told", async ({ page }) => {
  const line = { id: "svc-proxmox-01/203.0.113.7", revision: 8, ip: "203.0.113.7", current: ["old.example.net"] }
  await open(page, {
    [`GET ${B}/requests`]: [{ zone: "113.0.203.in-addr.arpa", nameServers: null, text: "text", requests: [
      { ...line, action: "SET", name: "new.example.org" }, { ...line, action: "REMOVE", name: "old.example.net" },
    ] }],
    [`POST ${B}/requests/asked`]: [],
  })
  await page.getByRole("button", { name: "Copy text for 113.0.203.in-addr.arpa" }).click()
  await page.getByRole("button", { name: "Mark as sent" }).click()
  await expect(page.getByText("1 of 1 changed meanwhile and were not marked")).toBeVisible()
  expect((await calls(page, "POST", `${B}/requests/asked`))[0].body).toEqual({ ids: [{ id: line.id, revision: 8 }] })
  await expect(page.getByRole("button", { name: "Mark as sent" })).toBeVisible()
})

test("a line that changes between Copy and Mark is not marked with its new revision", async ({ page }) => {
  // The mock API holds revision 5 of the first address and revision 1 of the second.
  const line = { id: "svc-proxmox-01/203.0.113.9", revision: 4, ip: "203.0.113.9", action: "REMOVE", name: "first.example.net", current: null }
  const other = { id: "svc-proxmox-01/203.0.113.20", revision: 1, ip: "203.0.113.20", action: "SET", name: "www.example.org", current: null }
  const groups = (a: object, b: object) => ({ [`GET ${B}/requests`]: [
    { zone: "a.example", nameServers: null, text: `a.example\n${{ ...line, ...a }.name}\n`, requests: [{ ...line, ...a }] },
    { zone: "b.example", nameServers: null, text: "text b", requests: [{ ...other, ...b }] },
  ] })
  await open(page, groups({}, {}))
  const a = page.getByRole("region", { name: "Requests: a.example" }), b = page.getByRole("region", { name: "Requests: b.example" })
  const text = a.getByLabel("text for a.example", { exact: true })
  const copyZoneName = async () => {
    await page.evaluate(() => navigator.clipboard.writeText(""))
    await text.evaluate((el) => window.getSelection()!.setBaseAndExtent(el.firstChild!, 0, el.firstChild!, "a.example".length))
    await page.keyboard.press("ControlOrMeta+c")
    await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe("a.example")
  }
  // A part of the text, for example for the subject of the mail, is not the request.
  await copyZoneName()
  await expect(a.getByRole("button", { name: "Mark as sent" })).toBeDisabled()
  await a.getByRole("button", { name: "Copy text" }).click()
  await b.getByRole("button", { name: "Copy text" }).click()
  await recordCalls(page, groups({ revision: 5, name: "second.example.net" }, { askedAt: new Date().toISOString() }))
  await b.getByRole("button", { name: "Mark as sent" }).click()
  await expect(text).toContainText("second.example.net")
  await copyZoneName()
  await a.getByRole("button", { name: "Mark as sent" }).click()
  await expect(page.getByText("1 of 1 changed meanwhile and were not marked")).toBeVisible()
  expect((await calls(page, "POST", `${B}/requests/asked`)).map((c) => c.body)).toEqual([{ ids: [{ id: other.id, revision: 1 }] }, { ids: [{ id: line.id, revision: 4 }] }])
  // The new text has to be copied before it can be marked.
  await expect(a.getByRole("button", { name: "Mark as sent" })).toBeDisabled()
  await text.selectText()
  await page.keyboard.press("ControlOrMeta+c")
  await a.getByRole("button", { name: "Mark as sent" }).click()
  await expect.poll(async () => (await calls(page, "POST", `${B}/requests/asked`)).at(-1)?.body).toEqual({ ids: [{ id: line.id, revision: 5 }] })
})

test("more than 500 addresses are marked in parts, all with the copied revisions", async ({ page }) => {
  const requests = Array.from({ length: 501 }, (_, i) => ({ id: `s/${i}`, revision: i + 1, ip: `198.51.${100 + (i >> 8)}.${i & 255}`, action: "SET", name: "a.example.org", current: null }))
  await open(page, { [`GET ${B}/requests`]: [{ zone: "a.example", nameServers: null, text: "text", requests }] })
  await page.getByRole("button", { name: "Copy text for a.example" }).click()
  await page.getByRole("button", { name: "Mark as sent" }).click()
  await expect(page.getByText("501 of 501 changed meanwhile")).toBeVisible()
  const sent = (await calls(page, "POST", `${B}/requests/asked`)).map((c) => c.body.ids)
  expect(sent.map((ids) => ids.length)).toEqual([500, 1])
  expect(sent.flat()).toEqual(requests.map(({ id, revision }) => ({ id, revision })))
})

test("without requests there is nothing to ask for", async ({ page }) => {
  await open(page, { [`GET ${B}/requests`]: null })
  await expect(page.getByText("Nothing to ask for.", { exact: true })).toBeVisible()
})

test("a reverse zone is set up in four steps with the keyboard", async ({ page }) => {
  await open(page)
  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await expect(page.getByLabel("Address block")).toHaveValue("203.0.113.0/24")
  await expect(page.getByLabel("Zone name")).toHaveValue("113.0.203.in-addr.arpa")
  await page.getByLabel("Address block").fill("203.0.113.32/27")
  await expect(page.getByLabel("Zone name")).toHaveValue("32-63.113.0.203.in-addr.arpa")
  await page.getByLabel("Zone name").fill("32/27.113.0.203.in-addr.arpa")
  await page.getByLabel("Zone name").press("Enter")

  await expect(page.getByRole("heading", { name: "2. Names that exist" })).toBeFocused()
  await expect(page.getByText("Your provider answers for this block now")).toBeVisible()
  const names = page.getByRole("table", { name: "Names of the block" })
  await expect(names).toContainText("mail.example.com, smtp.example.com")
  await expectAccessible(page)
  const create = page.getByRole("button", { name: "Create zone" })
  await create.focus()
  await page.keyboard.press("Enter")

  await expect(page.getByRole("heading", { name: "32/27.113.0.203.in-addr.arpa" })).toBeFocused()
  const card = page.getByRole("region", { name: "Reverse zone 32/27.113.0.203.in-addr.arpa" })
  await expect(card).toContainText("3. Ask for the delegation")
  await expect(card).toContainText("0 of 32 addresses delegated here. Not checked yet.")
  await card.getByRole("button", { name: "Check now" }).click()
  await expect(card).toContainText("Checked just now.")
  const body = { block: "203.0.113.32/27", zone: "32/27.113.0.203.in-addr.arpa", dnsServiceId: "svc-dns-01", serviceId: "svc-proxmox-01", networkId: "net-ext-01" }
  expect((await calls(page, "POST", `${B}/zones/check`)).map((c) => c.body)).toEqual([body])
  expect((await calls(page, "POST", `${B}/zones`)).map((c) => c.body)).toEqual([body])
  expect(await calls(page, "POST", `${B}/zones/203.0.113.32-27/check`)).toHaveLength(1)

  await card.getByRole("button", { name: "Delete zone" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Delete zone" }).click()
  await expect(card).toHaveCount(0)
  expect(await calls(page, "DELETE", `${B}/zones/203.0.113.32-27`)).toHaveLength(1)
})

test("a changed block takes the answer back, and a larger network is offered by its /24 parts", async ({ page }) => {
  await open(page, { [`GET ${B}/networks`]: { networks: [{ ...internet, cidr: "198.51.100.0/23" }], dnsServers } })
  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await expect(page.locator("#rdns-blocks option")).toHaveCount(2)
  await expect(page.locator("#rdns-blocks option").last()).toHaveAttribute("value", "198.51.101.0/24")
  await page.getByRole("button", { name: "Look" }).click()
  await expect(page.getByRole("button", { name: "Create zone" })).toBeEnabled()
  await page.getByLabel("Address block").fill("198.51.101.0/24")
  await expect(page.getByRole("button", { name: "Create zone" })).toHaveCount(0)
})

test("switching off the chosen network closes the steps, and the other network is not put in its place", async ({ page }) => {
  const uplink = { ...internet, networkId: "net-ext-02", name: "Second uplink", cidr: "198.51.100.0/24" }
  await open(page, { [`GET ${B}/networks`]: { networks: [internet, uplink], dnsServers } })
  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await page.getByRole("button", { name: "Look" }).click()
  const create = page.getByRole("button", { name: "Create zone" })
  await expect(create).toBeEnabled()

  await recordCalls(page, { [`GET ${B}/networks`]: { networks: [{ ...internet, on: false }, uplink], dnsServers } })
  await netSwitch(page, "Internet").click()
  await page.getByRole("dialog").getByRole("button", { name: "Switch off" }).click()
  await expect(page.getByText("The network that you chose is no longer switched on.")).toBeVisible()
  await expect(create).toHaveCount(0)
  await expectAccessible(page)

  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await expect(page.getByText("The network that you chose is no longer switched on.")).toHaveCount(0)
  await expect(page.getByLabel("Network", { exact: true })).toHaveValue("svc-proxmox-01/net-ext-02")
  await expect(page.getByLabel("Address block")).toHaveValue("198.51.100.0/24")
  await expect(create).toHaveCount(0)
  await page.getByRole("button", { name: "Look" }).click()
  await create.click()
  const body = { block: "198.51.100.0/24", zone: "100.51.198.in-addr.arpa", dnsServiceId: "svc-dns-01", serviceId: "svc-proxmox-01", networkId: "net-ext-02" }
  await expect.poll(async () => (await calls(page, "POST", `${B}/zones`)).map((c) => c.body)).toEqual([body])
  expect((await calls(page, "POST", `${B}/zones/check`)).map((c) => c.body)).toEqual([body])
})

test("an address without a clear answer stops the zone, with no way around", async ({ page }) => {
  await open(page)
  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await page.getByLabel("Address block").fill("203.0.113.64/26")
  await page.getByRole("button", { name: "Look" }).click()
  const stop = page.getByRole("alert").filter({ hasText: "The zone cannot be created yet" })
  await expect(stop).toContainText("203.0.113.70: ns2.provider.example gave no answer")
  await expect(page.getByRole("button", { name: "Create zone" })).toBeDisabled()
  await expect(page.getByRole("checkbox")).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Look again" })).toBeEnabled()
  await expectAccessible(page)
})

test("a 409 of Create lists the addresses and stops too", async ({ page }) => {
  const message = "Not every address gave a clear answer."
  await open(page, { [`POST ${B}/zones`]: { apiError: { status: 409, message, details: { incomplete: [{ ip: "203.0.113.5", message: "two servers disagree" }] } } } })
  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await page.getByRole("button", { name: "Look" }).click()
  await page.getByRole("button", { name: "Create zone" }).click()
  const stop = page.getByRole("alert").filter({ hasText: "The zone cannot be created yet" })
  await expect(stop).toContainText(message)
  await expect(stop).toContainText("203.0.113.5: two servers disagree")
  await expect(page.getByRole("button", { name: "Create zone" })).toBeDisabled()
  await page.getByRole("button", { name: "Look again" }).click()
  await expect(page.getByRole("button", { name: "Create zone" })).toBeEnabled()
})

test("a waiting zone shows what is missing, and a refused delete says why", async ({ page }) => {
  await open(page)
  const card = page.getByRole("region", { name: "Reverse zone 128-159.113.0.203.in-addr.arpa" })
  await expect(card).toContainText("30 of 32 addresses delegated here.")
  await expect(card).toContainText("203.0.113.140 and 203.0.113.141 still lead to ns1.provider.example.")
  await expect(card.getByLabel("lines for 128-159.113.0.203.in-addr.arpa", { exact: true })).toContainText("128 CNAME 128.128-159.113.0.203.in-addr.arpa.")
  await card.getByRole("button", { name: "Delete zone" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("the names of 2 addresses")
  await expect(dialog).toContainText("Copy node and gateway records to the new provider first")
  await expectAccessible(page)
  await dialog.getByRole("button", { name: "Delete zone" }).click()
  await expect(dialog.getByRole("alert")).toContainText("is still delegated to this DNS server")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(card).toBeVisible()
})

test("an API without reverse zones hides that part only", async ({ page }) => {
  await open(page, { [`GET ${B}/zones`]: { apiError: { status: 404, message: "Not found" } } })
  await expect(netSwitch(page, "Internet")).toBeVisible()
  await expect(page.getByRole("region", { name: "Requests: 113.0.203.in-addr.arpa" })).toBeVisible()
  await expect.poll(() => calls(page, "GET", `${B}/zones`)).toHaveLength(1)
  await expect(page.getByText("Reverse zones")).toHaveCount(0)
  await expect(page.getByText("Not found")).toHaveCount(0)
})

test("without a PowerDNS provider the zones part leads to Add provider", async ({ page }) => {
  await open(page, { [`GET ${B}/networks`]: { networks: [{ ...internet, dnsServiceId: "" }], dnsServers: null }, [`GET ${B}/zones`]: null })
  await expect(page.getByText("A reverse zone needs a PowerDNS provider.")).toBeVisible()
  await expect(page.getByRole("button", { name: "Set up a reverse zone" })).toHaveCount(0)
  await expect(netSwitch(page, "Internet")).toBeEnabled()
  await page.getByRole("link", { name: "Add provider" }).click()
  await expect(page.getByRole("dialog")).toContainText("PowerDNS")
})

test("an operator without admin:service:manage reads the page and changes nothing", async ({ page }) => {
  await page.route(/\/src\/mocks\/fixtures\/dashboard\.ts/, async (route) => {
    const resp = await route.fetch()
    await route.fulfill({ response: resp, body: (await resp.text()).replace('permissions: ["admin:*"]', 'permissions: ["admin:service:read"]') })
  })
  await open(page)
  await expect(page.getByText("needs the permission admin:service:manage")).toBeVisible()
  await expect(page.getByRole("row").filter({ hasText: "203.0.113.0/24" })).toContainText("On")
  await expect(page.getByRole("region", { name: /^Reverse zone \d/ })).toHaveCount(2)
  await expect(page.getByRole("switch")).toHaveCount(0)
  for (const name of ["Mark as sent", "Set up a reverse zone", "Check now", "Delete zone"]) await expect(page.getByRole("button", { name })).toHaveCount(0)
})

test("an API that is down says so and can be asked again", async ({ page }) => {
  const down = { apiError: { status: 503, message: "Reverse DNS is not available." } }
  await open(page, { [`GET ${B}/networks`]: down, [`GET ${B}/requests`]: down, [`GET ${B}/zones`]: down })
  await expect(page.getByText("Reverse DNS is not available.")).toHaveCount(3, { timeout: 10_000 })
  await recordCalls(page)
  await page.getByRole("button", { name: "Try again" }).first().click()
  await expect(netSwitch(page, "Internet")).toBeVisible()
  await expect(page.getByText("Reverse DNS is not available.")).toHaveCount(2)
})

test("at 375 px the long lines scroll inside their box", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 })
  await open(page)
  const lines = page.getByLabel("lines for 128-159.113.0.203.in-addr.arpa", { exact: true })
  await expect(lines).toBeVisible()
  expect(await lines.evaluate((el) => el.scrollWidth > el.clientWidth)).toBe(true)
  await page.getByRole("button", { name: "Set up a reverse zone" }).click()
  await page.getByRole("button", { name: "Look" }).click()
  await expect(page.getByRole("heading", { name: "2. Names that exist" })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
})
