import { AxeBuilder } from "@axe-core/playwright"
import { expect, type Page, test } from "@playwright/test"

// The reverse name of a public address, on the page of the server or load balancer that has it. web-02 has 203.0.113.21.
type Reverse = Record<string, unknown>
type Hooks = {
  __mockPublicAddresses?: { ip: string; reverse: Reverse }[]
  __mockReverseNames?: unknown[]
  __mockCalls?: string[]
  __mockFail?: (call: string) => number | undefined
  __mockFailMessage?: string
  __mockLatency?: (call: string) => number | undefined
}
const SERVER = "res-server-002", IP = "203.0.113.21"
const LB = "res-load-balancer-002" // of a cluster: an address for each Service, and two that it keeps
const LB_IPS = [21, 22, 23, 24, 25, 30, 31].map((n) => `203.0.113.${n}`)
// The API names the server or load balancer by the provider's id.
const row = (reverse: Reverse, ip = IP, resource = SERVER) =>
  ({ serviceId: "svc-proxmox-1", networkId: "vmbr1", ip, resource: { id: `ext-${resource}` }, reverse: { offered: true, name: "", state: "", ...reverse } })
const todo = [{
  id: "forward", kind: "dns", required: true, state: "WAITING", title: `Point mail.example.org at ${IP}`, checkedAt: null,
  values: [{ label: "Name", value: "mail.example.org" }, { label: "Type", value: "A" }, { label: "Value", value: IP }],
}]
const WARNING = "This address still answers with old.example.net from before. It ends when your operator's provider removes it."

async function open(page: Page, rows: unknown[], path = `servers/${SERVER}`, query = "") {
  await page.addInitScript((rows) => { (globalThis as Hooks).__mockPublicAddresses = rows as Hooks["__mockPublicAddresses"] }, rows)
  await page.goto(`/p/prj-aurora/${path}${query}`)
  if (path.startsWith("servers/")) await page.getByRole("tab", { name: "Network" }).click()
}
const block = (page: Page, ip = IP) => page.getByTestId(`reverse-name-${ip}`)
const button = (page: Page, what: string, ip = IP) => page.getByRole("button", { name: `${what} the reverse name of ${ip}` })
// What the API says from now on.
const becomes = (page: Page, reverse: Reverse) => page.evaluate((reverse) => {
  Object.assign((globalThis as Hooks).__mockPublicAddresses![0].reverse, reverse)
}, reverse)
const calls = (page: Page) => page.evaluate(() => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => c.includes("/public-addresses")))
const asked = async (page: Page) => (await calls(page)).filter((c) => c.startsWith("GET")).length
// Every poll is due after 15 s, and the mock API takes its time to answer.
const poll = (page: Page) => page.clock.runFor(16_000)
const networkTabIsThere = (page: Page) => expect(page.getByRole("button", { name: "Detach" })).toBeVisible()

test("an app server allows a reverse name but not a change of public network", async ({ page }) => {
  const wiki = "res-server-005", ip = "203.0.113.51"
  await open(page, [row({}, ip, wiki)], `servers/${wiki}`)
  await expect(page.getByText("Change or delete the app on its page.")).toBeVisible()
  await expect(button(page, "Set", ip)).toBeVisible()
  await expect(page.getByRole("button", { name: /Detach|Attach public IP/ })).toHaveCount(0)
  await expect(page.getByRole("combobox", { name: "Public network" })).toHaveCount(0)
})

test("a name goes from a missing record to active without a reload, and the page stops asking then", async ({ page }) => {
  await page.clock.install()
  await open(page, [row({})])
  await expect(block(page)).toContainText("No reverse name")
  const before = await asked(page)
  await poll(page)
  expect(await asked(page)).toBe(before) // nothing to wait for

  await button(page, "Set").click()
  const dialog = page.getByRole("dialog", { name: "Reverse name" })
  await expect(dialog).toContainText("The name your mail server greets with, such as mail.example.org. It needs an A record with this address.")
  await expect(dialog.getByRole("link", { name: "Learn more" })).toHaveAttribute("href", "/docs/guides/servers#reverse-name")
  await dialog.getByLabel("Name").fill(" mail.example.org ")
  await dialog.getByRole("button", { name: "Save" }).click()
  await page.clock.runFor(1000)
  await expect(dialog).toHaveCount(0)
  await expect(block(page)).toContainText("mail.example.org")
  await expect(block(page)).toContainText("Add this record first. The portal goes on by itself when it is there.")
  await expect(block(page).getByRole("region", { name: "Value" })).toHaveText(IP)
  await expect(block(page)).not.toContainText("Active")
  expect(await page.evaluate(() => (globalThis as Hooks).__mockReverseNames)).toEqual([{ name: "mail.example.org" }])
  expect((await calls(page)).filter((c) => !c.startsWith("GET"))).toEqual([`PUT /project/prj-aurora/public-addresses/svc-proxmox-1/${IP}/reverse`])

  await becomes(page, { state: "WRITTEN", todo: null })
  await poll(page)
  await expect(block(page)).toContainText("Set. DNS servers may take a few minutes to show it.")
  await expect(block(page).getByRole("region", { name: "Value" })).toHaveCount(0)
  await becomes(page, { state: "ACTIVE" })
  await poll(page)
  await expect(block(page).getByText("Active", { exact: true })).toBeVisible()
  const final = await asked(page)
  await page.clock.runFor(60_000)
  expect(await asked(page)).toBe(final)
})

for (const [state, text] of [
  ["CHECKING", "Checking the DNS."],
  ["ASKED", "Asked your operator, who asks the provider of this address. This can take days."],
  ["FAILED", "The change failed. The portal retries every minute."],
  ["REMOVING", "Being removed."],
]) {
  test(`${state} is said in words and is asked again`, async ({ page }) => {
    await page.clock.install()
    await open(page, [row({ name: state === "REMOVING" ? "" : "mail.example.org", state, message: "No clear answer from the DNS" })])
    await expect(block(page)).toContainText(text)
    await expect(block(page)).toContainText("No clear answer from the DNS")
    const before = await asked(page)
    await poll(page)
    await expect.poll(() => asked(page)).toBe(before + 1)
  })
}

test("a name is changed, and removed after a question", async ({ page }) => {
  await open(page, [row({ name: "mail.example.org", state: "ACTIVE", kept: true })])
  await expect(block(page)).toContainText("Set by your operator's provider before.")
  await button(page, "Change").click()
  const field = page.getByRole("dialog").getByLabel("Name")
  await expect(field).toHaveValue("mail.example.org")
  await field.fill("smtp.example.org")
  await page.keyboard.press("Enter")
  await expect(block(page)).toContainText("smtp.example.org")
  await expect(block(page)).not.toContainText("Set by your operator's provider before.")

  await button(page, "Remove").click()
  const dialog = page.getByRole("dialog", { name: "Remove reverse name" })
  await expect(dialog).toContainText(`${IP} no longer answers with smtp.example.org`)
  expect(await page.evaluate(() => (globalThis as Hooks).__mockReverseNames?.length)).toBe(1)
  await dialog.getByRole("button", { name: "Remove" }).click()
  await expect(block(page)).toContainText("Being removed.")
  await expect(block(page)).toContainText("No reverse name")
  await expect(button(page, "Remove")).toHaveCount(0)
  await expect(button(page, "Set")).toBeFocused()
  expect((await calls(page)).at(-1)).toBe(`DELETE /project/prj-aurora/public-addresses/svc-proxmox-1/${IP}/reverse`)
})

test("a refused name stays in the field, with the reason", async ({ page }) => {
  await open(page, [row({})])
  await button(page, "Set").click()
  const dialog = page.getByRole("dialog"), field = dialog.getByLabel("Name")
  await expect(dialog.getByRole("button", { name: "Save" })).toBeDisabled()
  await field.fill("mail")
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog.getByRole("alert")).toHaveText("Enter a full host name, such as mail.example.org")
  await expect(field).toHaveValue("mail")
  await expect(field).toHaveAccessibleDescription(/Enter a full host name/)
  await field.fill("mail.example.org")
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(block(page)).toContainText("Add this record first.")
})

test("without an offer and without a name the page is as before, with one request", async ({ page }) => {
  await open(page, [row({ offered: false })])
  await networkTabIsThere(page)
  await page.waitForLoadState("networkidle")
  await expect.poll(() => calls(page)).toEqual(["GET /project/prj-aurora/public-addresses"])
  await expect(page.getByText(/reverse name/i)).toHaveCount(0)
  // Detach does not ask either.
  await page.getByRole("button", { name: "Detach" }).click()
  await expect(page.getByText("Public IP detached")).toBeVisible()
})

test("an API without the route shows nothing and is asked once", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockFail = (call) => (call.includes("/public-addresses") ? 404 : undefined) })
  await page.clock.install()
  await open(page, [row({ name: "mail.example.org", state: "ASKED" })])
  await networkTabIsThere(page)
  await page.clock.runFor(60_000)
  expect(await asked(page)).toBe(1)
  await expect(page.getByText(/reverse name/i)).toHaveCount(0)
})

test("a server without a public address asks nothing", async ({ page }) => {
  await open(page, [row({}, IP, "res-server-001")], "servers/res-server-001")
  await expect(page.getByRole("button", { name: "Attach public IP" })).toBeVisible()
  expect(await calls(page)).toEqual([])
  await expect(page.getByText(/reverse name/i)).toHaveCount(0)
})

for (const [what, reverse, query] of [
  ["on a network that takes no new name", { offered: false }, ""],
  ["in a suspended project", {}, "?project-inactive"],
] as const) {
  test(`a name ${what} can only be removed`, async ({ page }) => {
    await open(page, [row({ name: "mail.example.org", state: "ACTIVE", ...reverse })], undefined, query)
    await expect(button(page, "Remove")).toBeVisible()
    await expect(button(page, "Change")).toHaveCount(0)
  })
}

test("a member who may only read sees the name and its state, and no button", async ({ page }) => {
  await page.goto("/p/prj-aurora/servers")
  await page.evaluate(async (rows) => {
    ;(globalThis as Hooks).__mockPublicAddresses = rows as Hooks["__mockPublicAddresses"]
    const { mockProfile } = await import(/* @vite-ignore */ "/src/mocks/enabled.ts" as string)
    mockProfile.sub = "reader-user-0002"
    const { organizations } = await import(/* @vite-ignore */ "/src/mocks/fixtures/platform.ts" as string)
    organizations[0].currentUserPermissions = ["project:cloud_resource:read"]
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    db.projects.find((x: { id: string }) => x.id === "prj-aurora").memberships = [{ sub: "reader-user-0002", role: "MEMBER" }]
  }, [row({ name: "mail.example.org", state: "ACTIVE" })])
  // Without a reload, which would bring the rights back. The lists of projects and organizations are read again.
  await page.clock.install()
  await page.clock.runFor(16_000)
  await page.getByRole("link", { name: "web-02", exact: true }).click()
  await page.clock.resume()
  await page.getByRole("tab", { name: "Network" }).click()
  await expect(block(page)).toContainText("mail.example.org")
  await expect(block(page).getByText("Active", { exact: true })).toBeVisible()
  await expect(block(page).getByRole("button")).toHaveCount(0)
})

test("a load balancer shows each of its addresses, and not another resource's", async ({ page }) => {
  await open(page, [
    row({ name: "web.example.org", state: "ACTIVE" }, "203.0.113.21", LB), row({}, "203.0.113.22", LB),
    row({ name: "other.example.org" }, "203.0.113.99", SERVER),
  ], `load-balancers/${LB}`)
  const card = page.getByTestId("lb-reverse-names")
  await expect(card.getByRole("listitem")).toHaveCount(2)
  await expect(block(page, "203.0.113.21")).toContainText("web.example.org")
  await button(page, "Set", "203.0.113.22").click()
  await page.getByRole("dialog").getByLabel("Name").fill("gw.example.org")
  await page.keyboard.press("Enter")
  await expect(block(page, "203.0.113.22")).toContainText("gw.example.org")
  await expect(block(page, "203.0.113.21")).toContainText("web.example.org")
})

test("a load balancer that gains or loses an address shows that without a reload", async ({ page }) => {
  const NEW = "203.0.113.40", GONE = "203.0.113.22"
  await page.clock.install()
  await open(page, [row({ name: "web.example.org", state: "ACTIVE" }, IP, LB), row({ name: "gw.example.org", state: "ACTIVE" }, GONE, LB)], `load-balancers/${LB}`)
  await expect(block(page, GONE)).toContainText("gw.example.org")
  const before = await asked(page)
  await poll(page)
  expect(await asked(page)).toBe(before) // the same addresses: nothing to ask

  // The dialog of an address that goes meanwhile goes with it. The list still has the old row, as while it is read again.
  await button(page, "Change", GONE).click()
  await page.evaluate(async ({ id, gone, next, added }) => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    const i = db.cloud.findIndex((x: { id: string }) => x.id === id), lb = structuredClone(db.cloud[i])
    lb.data.loadbalancer.cluster.services.find((s: { vip?: string }) => s.vip === gone).vip = next
    db.cloud[i] = lb
    ;(globalThis as Hooks).__mockPublicAddresses!.push(added as never)
  }, { id: LB, gone: GONE, next: NEW, added: row({}, NEW, LB) })
  await poll(page)
  await expect(button(page, "Set", NEW)).toBeVisible()
  await expect(block(page, GONE)).toHaveCount(0)
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await expect(block(page)).toContainText("web.example.org")
  expect(await asked(page)).toBe(before + 1)
})

test("a server of another provider with the same number is another one", async ({ page }) => {
  await open(page, [row({ name: "mail.example.org", state: "ACTIVE" })], "servers")
  await page.evaluate(async (id) => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    db.cloud.find((x: { id: string }) => x.id === id).serviceId = "svc-proxmox-2"
  }, SERVER)
  await page.getByRole("link", { name: "web-02", exact: true }).click()
  await page.getByRole("tab", { name: "Network" }).click()
  await networkTabIsThere(page)
  await expect.poll(() => calls(page)).toHaveLength(1)
  await page.waitForTimeout(500)
  await expect(page.getByText(/reverse name/i)).toHaveCount(0)
})

test("the warning about a previous holder's name comes from the API's warning alone", async ({ page }) => {
  await open(page, [row({ warning: WARNING, current: "old.example.net" })])
  await expect(block(page).getByRole("alert")).toHaveText(WARNING)
  await expect(block(page).getByText(/old\.example\.net/)).toHaveCount(1)
  await expect(button(page, "Set")).toBeVisible()
})

test("a previous holder's warning clears without a reload even with new names switched off", async ({ page }) => {
  await page.clock.install()
  await open(page, [row({ offered: false, warning: WARNING, current: "old.example.net" })])
  await expect(block(page).getByRole("alert")).toHaveText(WARNING)
  await expect(button(page, "Set")).toHaveCount(0)
  await becomes(page, { warning: "", current: "" })
  await poll(page)
  await expect(block(page)).toHaveCount(0)
})

test("an older answer of the DNS is no warning, and the name itself is not an older one", async ({ page }) => {
  await open(page, [row({ name: "mail.example.org", state: "ASKED", current: "old.example.net" })])
  await expect(block(page)).toContainText("DNS still answers with old.example.net from before. It ends when your operator's provider removes it.")
  await expect(block(page).getByRole("alert")).toHaveCount(0)
  await becomes(page, { state: "ACTIVE", current: "mail.example.org", forwardOk: false })
  await page.getByRole("tab", { name: "Overview" }).click()
  await page.getByRole("tab", { name: "Network" }).click()
  await expect(block(page)).toContainText("mail.example.org does not point at this address any more. Mail servers may refuse your mail.")
  await expect(block(page)).not.toContainText("from before")
})

test("detaching an address says that its name goes too", async ({ page }) => {
  await open(page, [row({ name: "mail.example.org", state: "ACTIVE" })])
  await expect(block(page)).toBeVisible()
  await page.getByRole("button", { name: "Detach" }).click()
  const dialog = page.getByRole("dialog", { name: "Detach public IP" })
  await expect(dialog).toContainText("Its reverse name mail.example.org goes with it.")
  await dialog.getByRole("button", { name: "Detach" }).click()
  await expect(page.getByText("Public IP detached")).toBeVisible()
})

// The address went to another resource of the project, or this server got another one, and the page does not know it yet.
const moves = (page: Page, rows: unknown[], ip?: string) => page.evaluate(async ({ id, rows, ip }) => {
  ;(globalThis as Hooks).__mockPublicAddresses = rows as Hooks["__mockPublicAddresses"]
  const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
  const i = db.cloud.findIndex((x: { id: string }) => x.id === id), server = structuredClone(db.cloud[i])
  server.data.server.addresses.public = ip ? [{ addr: ip, version: 4 }] : []
  db.cloud[i] = server
}, { id: SERVER, rows, ip })

for (const what of ["Change", "Remove"]) {
  test(`${what} in a dialog of an address that is another server's by now sends nothing, and the page shows that`, async ({ page }) => {
    await open(page, [row({ name: "mail.example.org", state: "ACTIVE" })])
    await button(page, what).click()
    const dialog = page.getByRole("dialog")
    if (what === "Change") await dialog.getByLabel("Name").fill("smtp.example.org")
    await moves(page, [row({ name: "other.example.org", state: "ACTIVE" }, IP, "res-server-001")])
    await dialog.getByRole("button", { name: what === "Change" ? "Save" : "Remove" }).click()
    await expect(page.getByText(`${IP} is no longer on this server or load balancer. Nothing was changed.`)).toBeVisible()
    await expect(dialog).toHaveCount(0)
    await expect(block(page)).toHaveCount(0)
    await expect(page.getByRole("button", { name: "Attach public IP" })).toBeVisible()
    expect((await calls(page)).filter((c) => !c.startsWith("GET"))).toEqual([])
  })
}

const NEXT = "203.0.113.50"
for (const name of ["new.example.org", ""]) {
  test(`detaching an address that replaced the one on the page asks with the new one ${name ? "and its name" : "without a name"}`, async ({ page }) => {
    await open(page, [row({})])
    await expect(block(page)).toBeVisible()
    await moves(page, [row({ name, state: name && "ACTIVE" }, NEXT)], NEXT)
    const before = await detached(page)
    await page.getByRole("button", { name: "Detach" }).click()
    const dialog = page.getByRole("dialog", { name: "Detach public IP" })
    await expect(dialog).toContainText("The public address of this server has changed since the page showed it.")
    await expect(dialog).toContainText(`${NEXT} goes back to the pool.${name && ` Its reverse name ${name} goes with it.`}`)
    await expect(block(page, NEXT)).toHaveCount(1) // the page behind it shows it too
    await expect(block(page)).toHaveCount(0)
    expect(await detached(page)).toBe(before)
    await dialog.getByRole("button", { name: "Detach" }).click()
    await expect(page.getByText("Public IP detached")).toBeVisible()
    expect(await detached(page)).toBe(before + 1)
  })
}

test("an address that changes while the question is open is asked about again", async ({ page }) => {
  await open(page, [row({ name: "mail.example.org", state: "ACTIVE" })])
  await page.getByRole("button", { name: "Detach" }).click()
  const dialog = page.getByRole("dialog", { name: "Detach public IP" })
  await expect(dialog).toContainText(`${IP} goes back to the pool. Its reverse name mail.example.org goes with it.`)
  await moves(page, [row({ name: "new.example.org", state: "ACTIVE" }, NEXT)], NEXT)
  const before = await detached(page)
  await dialog.getByRole("button", { name: "Detach" }).click()
  await expect(dialog).toContainText(`${NEXT} goes back to the pool. Its reverse name new.example.org goes with it.`)
  expect(await detached(page)).toBe(before)
  await dialog.getByRole("button", { name: "Detach" }).click()
  await expect(page.getByText("Public IP detached")).toBeVisible()
})

const detached = async (page: Page) => (await page.evaluate(() => (globalThis as Hooks).__mockCalls ?? [])).filter((c) => c.startsWith("POST") && c.includes(`${SERVER}/action`)).length
for (const [what, reverse, asks] of [["with a name asks first", { name: "mail.example.org", state: "ACTIVE" }, true], ["without a name does not ask", {}, false]] as const) {
  test(`detaching before the names are read waits for them: an address ${what}`, async ({ page }) => {
    await page.addInitScript(() => { (globalThis as Hooks).__mockLatency = (call) => (call.includes("/public-addresses") ? 3000 : undefined) })
    await open(page, [row(reverse)])
    const detach = page.getByRole("button", { name: "Detach" })
    await detach.click()
    await expect(detach).toBeDisabled()
    await expect(block(page)).toHaveCount(0) // not read yet
    const before = await detached(page)
    if (!asks) return void (await expect(page.getByText("Public IP detached")).toBeVisible())
    await expect(page.getByRole("dialog", { name: "Detach public IP" })).toContainText("Its reverse name mail.example.org goes with it.")
    expect(await detached(page)).toBe(before)
  })
}

for (const [status, asks] of [[500, true], [404, false]] as const) {
  test(`detaching ${asks ? "asks when the names cannot be read" : "does not ask when the API has no names"} [${status}]`, async ({ page }) => {
    await page.addInitScript((status) => { (globalThis as Hooks).__mockFail = (call) => (call.includes("/public-addresses") ? status : undefined) }, status)
    await open(page, [row({ name: "mail.example.org", state: "ACTIVE" })])
    await page.getByRole("button", { name: "Detach" }).click()
    const dialog = page.getByRole("dialog", { name: "Detach public IP" })
    if (asks) {
      await expect(dialog).toContainText("Its reverse name could not be checked. If it has one, the name goes with it.")
      await dialog.getByRole("button", { name: "Detach" }).click()
    }
    await expect(page.getByText("Public IP detached")).toBeVisible()
    await expect(dialog).toHaveCount(0)
  })
}

for (const [what, name, suspend] of [
  ["the offer ends", "mail.example.org", false], ["the offer ends for an address without a name", "", false], ["the project is suspended", "mail.example.org", true],
] as const) {
  test(`${what} while the dialog is open: the refused name stays, and is not sent again`, async ({ page }) => {
    await open(page, [row({ name, state: name && "ACTIVE" })])
    await button(page, name ? "Change" : "Set").click()
    if (suspend) {
      await page.evaluate(() => {
        history.replaceState(history.state, "", "?project-inactive")
        const hooks = globalThis as Hooks
        hooks.__mockFail = (call) => (call.startsWith("PUT") ? 409 : undefined)
        hooks.__mockFailMessage = "The project is suspended"
      })
    } else await becomes(page, { offered: false })
    const dialog = page.getByRole("dialog"), field = dialog.getByLabel("Name"), save = dialog.getByRole("button", { name: "Save" })
    await field.fill("smtp.example.org")
    await save.click()
    await expect(dialog.getByRole("alert")).toHaveText(suspend ? "The project is suspended" : "Reverse names are not offered on this network")
    await expect(save).toBeDisabled()
    await expect(field).toHaveValue("smtp.example.org")
    await field.press("Enter")
    await page.waitForTimeout(300)
    expect((await calls(page)).filter((c) => c.startsWith("PUT"))).toHaveLength(1)
    await dialog.getByRole("button", { name: "Cancel" }).click()
    await expect(page.getByRole("dialog")).toHaveCount(0)
    await expect(button(page, name ? "Change" : "Set")).toHaveCount(0)
    await expect(button(page, "Remove")).toHaveCount(name ? 1 : 0)
  })
}

test("the keyboard alone sets a name, and comes back to its button", async ({ page }) => {
  await open(page, [row({})])
  await button(page, "Set").focus()
  await page.keyboard.press("Enter")
  const field = page.getByRole("dialog").getByLabel("Name")
  await field.focus()
  await page.keyboard.press("Escape")
  await expect(button(page, "Set")).toBeFocused()
  await page.keyboard.press("Enter")
  await field.focus()
  await page.keyboard.type("mail.example.org")
  await page.keyboard.press("Enter")
  await expect(button(page, "Change")).toBeFocused()
})

const long = `${"a".repeat(48)}.example.org` // 60 characters
const states: [string, Reverse][] = [
  ["no name, previous holder", { warning: WARNING }], ["waiting", { name: long, state: "WAITING_FORWARD", todo }],
  ["asked", { name: long, state: "ASKED", current: `old-${long}` }], ["written", { name: long, state: "WRITTEN" }],
  ["active, forward gone", { name: long, state: "ACTIVE", kept: true, forwardOk: false }], ["removing", { state: "REMOVING" }],
  ["failed", { name: long, state: "FAILED", message: "The DNS server is unavailable" }],
]
for (const theme of ["light", "dark"]) {
  test(`every state passes axe and fits 375 px [${theme}]`, async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 800 })
    await page.emulateMedia({ reducedMotion: "reduce" })
    await page.addInitScript((t) => localStorage.setItem("proxcloud.theme", t), theme)
    // All of them on one page: a cluster's load balancer has many addresses.
    await open(page, states.map(([, reverse], i) => row(reverse, LB_IPS[i], LB)), `load-balancers/${LB}`)
    const card = page.getByTestId("lb-reverse-names")
    await expect(card.locator("[data-testid^=reverse-name-]")).toHaveCount(states.length)
    const check = async (at: string) => expect((await new AxeBuilder({ page }).include(at).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze())
      .violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target).join(" ")}`)).toEqual([])
    await check("[data-testid=lb-reverse-names]")
    expect(await card.evaluate((el) => [el, ...el.querySelectorAll("*:not(pre)")].filter((x) => x.getBoundingClientRect().right > window.innerWidth).length)).toBe(0)
    for (const [what, i] of [["Change", 3], ["Remove", 3]] as const) {
      await button(page, what, LB_IPS[i]).click()
      await check("[role=dialog]")
      expect(await page.getByRole("dialog").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      await page.keyboard.press("Escape")
      await expect(page.getByRole("dialog")).toHaveCount(0)
    }
  })
}
