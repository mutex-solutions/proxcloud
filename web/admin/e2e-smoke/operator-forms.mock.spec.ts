// What the forms of the operator console do when something is not as planned: an answer that is late or never comes, an entry
// that cannot be right, a list that cannot be read, a small screen. And where the keyboard goes after a dialog.
import { expect, test, type Locator, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const fixture = async (page: Page, change: string) =>
  page.route("**/src/mocks/fixtures/dashboard.ts*", async (route) => {
    const res = await route.fetch()
    await route.fulfill({ response: res, body: `${await res.text()}\n${change}\n` })
  })

// Every change waits for `ms`, or is made and then loses its answer.
async function changes(page: Page, how: { ms?: number; lost?: boolean }) {
  await page.evaluate(async ({ ms, lost }) => {
    const { setMockHandler } = await import("/src/lib/api.ts" as string)
    const { dispatch } = await import("/src/mocks/router.ts" as string)
    setMockHandler(async (path: string, opts: { method?: string; body?: unknown }) => {
      const read = (opts.method ?? (opts.body === undefined ? "GET" : "POST")) === "GET"
      if (!read && ms) await new Promise((ok) => setTimeout(ok, ms))
      const answer = await dispatch(path, opts)
      if (!read && lost) throw new TypeError("Failed to fetch")
      return answer
    })
  }, how)
}
const button = (page: Page, name: string | RegExp) => page.getByRole("button", { name, exact: true })
const dialog = (page: Page) => page.getByRole("dialog")
const fits = async (page: Page) =>
  expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
// The whole control is inside the window, and not under the edge of a table that scrolls.
const inView = async (page: Page, el: Locator) => {
  const box = (await el.boundingBox())!
  expect(box.x).toBeGreaterThanOrEqual(0)
  expect(box.x + box.width).toBeLessThanOrEqual(page.viewportSize()!.width)
}

// ── dialogs ─────────────────────────────────────────────────────────────────

const openers: [what: string, url: string, opener: (p: Page) => Locator, key?: string, item?: string][] = [
  ["a button", "/system/pve-flavors", (p) => button(p, "Add flavor")],
  ["a row", "/system/pve-flavors", (p) => button(p, "Edit medium")],
  ["a switch", "/system/reverse-dns", (p) => p.getByRole("switch", { name: /Second uplink/ }), "Space"],
  ["a dialog of its own component", "/system/reverse-dns", (p) => button(p, "Delete zone").first()],
  ["a tab", "/system/roles", (p) => button(p, "Give a role")],
  ["a menu", "/system/taxes", (p) => p.getByRole("row").nth(1).getByRole("button"), "Enter", "Edit"],
]
for (const [what, url, opener, key = "Enter", item] of openers) {
  test(`the focus goes back to what opened the dialog: ${what}`, async ({ page }) => {
    await page.goto(url)
    await opener(page).focus()
    await page.keyboard.press(key)
    if (item) {
      await expect(page.getByRole("menuitem", { name: item })).toBeFocused()
      await page.keyboard.press("Enter")
    }
    await expect(dialog(page)).toBeVisible()
    await expect.poll(() => dialog(page).evaluate((d) => d.contains(document.activeElement))).toBe(true)
    await page.keyboard.press("Escape")
    await expect(dialog(page)).toHaveCount(0)
    await expect(opener(page)).toBeFocused()
  })
}

const slow: [what: string, url: string, open: (p: Page) => Promise<void>, save: string][] = [
  ["a flavor", "/system/pve-flavors", (p) => button(p, "Edit medium").click(), "Save"],
  ["the delete of a flavor", "/system/pve-flavors", (p) => button(p, "Delete medium").click(), "Delete"],
  ["a reverse DNS switch", "/system/reverse-dns", (p) => p.getByRole("switch", { name: /Second uplink/ }).click(), "Switch on"],
  ["the delete of a zone", "/system/reverse-dns", (p) => button(p, "Delete zone").last().click(), "Delete zone"],
  ["an operator", "/system/roles", (p) => button(p, "Change the role of new.colleague@example.com").click(), "Save role"],
  ["a tax", "/system/taxes", async (p) => { await p.getByRole("row").nth(1).getByRole("button").click(); await p.getByRole("menuitem", { name: "Edit" }).click() }, "Save changes"],
]
for (const [what, url, open, save] of slow) {
  test(`a dialog stays until its answer is there, so that the answer cannot close another one: ${what}`, async ({ page }) => {
    await page.goto(url)
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    await changes(page, { ms: 1500 })
    await open(page)
    await dialog(page).getByRole("button", { name: save, exact: true }).click()
    await expect(dialog(page).getByRole("button", { name: "Cancel" })).toBeDisabled()
    await page.keyboard.press("Escape")
    await page.waitForTimeout(300)
    await expect(dialog(page)).toBeVisible()
    await expect(page.locator("[data-sonner-toast], [role=dialog] [role=alert]").first()).toBeVisible() // done, or refused
  })
}

// ── lost answers ────────────────────────────────────────────────────────────

test("a change whose answer is lost is not called undone", async ({ page }) => {
  const unknown = "The server did not answer, so this may have been done. Look at what is there now before you try again."
  await page.goto("/system/reverse-dns")
  const uplink = page.getByRole("switch", { name: /Second uplink/ })
  await expect(uplink).not.toBeChecked()
  await changes(page, { lost: true })
  await uplink.click()
  await dialog(page).getByRole("button", { name: "Switch on" }).click()
  await expect(dialog(page).getByRole("alert")).toHaveText(`No answer${unknown}`)

  await navigate(page, "/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("switch", { name: "Enable network peering at this location" }).click()
  await expect(page.getByRole("alert").filter({ hasText: unknown })).toHaveText(`No answer${unknown}`)

  // A form that shows only the message.
  await navigate(page, "/system/pve-flavors")
  await button(page, "Edit small").click()
  await dialog(page).getByRole("button", { name: "Save" }).click()
  await expect(page.getByText(unknown)).toBeVisible()
})

test("a refusal keeps its own title, and a failed read says what failed", async ({ page }) => {
  await page.goto("/system/taxes")
  await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
  const refused = { apiError: { status: 503, message: "The database is busy." } }
  await recordCalls(page, { "GET /admin/flavors": refused, "GET /admin/apps": refused, "PUT /admin/reverse-dns/networks/svc-proxmox-01/net-ext-02": refused })
  await navigate(page, "/system/pve-flavors")
  await expect(page.getByRole("alert")).toHaveText("Could not read the flavorsThe database is busy.", { timeout: 20_000 })
  await expect(page.getByText(/No flavors yet/)).toHaveCount(0)
  await recordCalls(page, { "GET /admin/apps": refused, "PUT /admin/reverse-dns/networks/svc-proxmox-01/net-ext-02": refused })
  await button(page, "Try again").click()
  await expect(button(page, "Edit small")).toBeVisible()
  await expect(page.getByRole("alert")).toHaveCount(0)
  await navigate(page, "/system/apps")
  await expect(page.getByRole("alert")).toHaveText("Could not read the appsThe database is busy.", { timeout: 20_000 })
  await navigate(page, "/system/reverse-dns")
  await page.getByRole("switch", { name: /Second uplink/ }).click()
  await dialog(page).getByRole("button", { name: "Switch on" }).click()
  await expect(dialog(page).getByRole("alert")).toHaveText("Nothing was changedThe database is busy.")
})

// ── entries that cannot be right ────────────────────────────────────────────

test("a new flavor with the slug of another one is refused and stays in the form", async ({ page }) => {
  await page.goto("/system/pve-flavors")
  await button(page, "Add flavor").click()
  await page.getByLabel("Slug").fill("small")
  await dialog(page).getByRole("button", { name: "Save" }).click()
  await expect(page.getByText(/a flavor with this slug exists already/)).toBeVisible()
  await expect(page.getByLabel("Slug")).toHaveValue("small")
})

test("an operator who may only read gets no buttons for flavors", async ({ page }) => {
  await fixture(page, `Object.assign(adminMe, { role: "SUPPORT", permissions: ["admin:service:read"] })`)
  await page.goto("/system/pve-flavors")
  await expect(page.getByRole("cell", { name: "medium", exact: true }).first()).toBeVisible()
  for (const name of ["Add flavor", "Edit medium", "Delete medium"]) await expect(button(page, name)).toHaveCount(0)
})

test("a role is given to one person at a time", async ({ page }) => {
  await page.goto("/system/roles")
  await button(page, "Give a role").click()
  await page.getByLabel("Role", { exact: true }).click()
  await page.getByRole("option", { name: "Support" }).click()
  const person = page.getByLabel("E-mail address or account ID"), save = dialog(page).getByRole("button", { name: "Save role" })
  for (const two of ["a@b.example, d@e.example", "a@b.example,d@e.example", "a@b.example d@e.example", "a@b.example;d@e.example"]) {
    await person.fill(two)
    await expect(person).toHaveAttribute("aria-invalid", "true")
    await expect(page.getByText("Name one person: an address or ID has no spaces, commas or semicolons.")).toBeVisible()
    await expect(save).toBeDisabled()
  }
  await person.fill(" a@b.example ")
  await expect(person).toHaveAttribute("aria-invalid", "false")
  await expect(save).toBeEnabled()
})

test("a wrong address block is reported at the address block", async ({ page }) => {
  await page.goto("/system/reverse-dns")
  await button(page, "Set up a reverse zone").click()
  const block = page.getByLabel("Address block")
  const said = () => block.evaluate((el: HTMLInputElement) => el.validationMessage)
  await recordCalls(page)
  for (const wrong of ["203.0.113.0/33", "203.0.113.0", "2001:db8::/64", "203.0.0.0/16", "203.0.113.5/27"]) {
    await block.fill(wrong)
    await button(page, "Look").click()
    await expect(block).toBeFocused()
    expect(await said(), wrong).toBe("Enter an IPv4 block from /24 to /31, starting at its first address.")
  }
  expect(await calls(page, "POST", /zones/)).toHaveLength(0)
  await block.fill("203.0.113.32/27")
  expect(await said()).toBe("")
  await button(page, "Look").click()
  await expect(page.getByRole("heading", { name: "2. Names that exist" })).toBeVisible()
})

test("a sandbox provider that cannot be saved says which field is the reason", async ({ page }) => {
  await page.goto("/system/cloud-providers")
  await button(page, "Add provider").click()
  await dialog(page).getByRole("button", { name: "Sandboxes" }).click()
  const create = dialog(page).getByRole("button", { name: "Create provider" }), why = dialog(page).locator("#sandbox-problem")
  const field = (id: string) => dialog(page).locator(`#${id}`)
  const expectProblem = async (id: string, text: string) => {
    await expect(why).toContainText(text)
    await expect(field(id)).toHaveAttribute("aria-invalid", "true")
    await expect(dialog(page).locator("[aria-invalid=true]")).toHaveCount(1)
    await expect(create).toBeDisabled()
  }
  await expectProblem("sb-name", "Name: enter a name.")
  await field("sb-name").fill("sbx")
  await expectProblem("sb-region", "Region: enter a region.")
  await field("sb-region").fill("az1")
  await expectProblem("sb-pve", "Proxmox provider of the workers: choose one.")
  await field("sb-pve").click()
  await page.getByRole("option").first().click()
  await expectProblem("sb-kubeconfig", "Kubeconfig: paste")
  await field("sb-kubeconfig").fill("apiVersion: v1")
  await expectProblem("sb-templates", "Templates: enter at least one")
  await field("sb-templates").fill("python= 1 2")
  await expectProblem("sb-templates", "Templates: enter at least one")
  await field("sb-templates").fill("python=python:3.12-slim 1 2")
  await expect(why).toHaveText("")
  await expect(create).toBeEnabled()
  for (const [id, wrong, right, text] of [
    ["sb-abuse", "{", "{}", "Sustained CPU policy"], ["sb-rotation", "[]", "{}", "Worker rotation"], ["sb-egress", "-1", "100", "Default egress cap"],
    ["sb-maxcpu", "many", "", "Max vCPU per sandbox"], ["sb-qg", "1.5", "0", "Default project quota, GPUs"],
  ]) {
    await field(id).fill(wrong)
    await expectProblem(id, text)
    await field(id).fill(right)
    await expect(create).toBeEnabled()
  }
})

// ── small screens ───────────────────────────────────────────────────────────

test.describe("on a phone", () => {
  test.use({ viewport: { width: 390, height: 844 } })
  const long = `Task UPID:pve1:${"0123456789ABCDEF".repeat(6)}:root@pam: failed`

  test("a long word in an error stays inside its card and dialog", async ({ page }) => {
    await page.goto("/system/taxes")
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    const fail = { apiError: { status: 400, message: long } }, server = "/admin/cloud-resource/cr-0001"
    await recordCalls(page, {
      "GET /admin/apps": fail, "PUT /admin/reverse-dns/networks/svc-proxmox-01/net-ext-02": fail,
      [`GET ${server}/network-speed`]: { mode: "flavor", mbps: 100, flavorMbps: 100, appliedMbps: 100, applied: true }, [`PUT ${server}/network-speed`]: fail,
    })
    await navigate(page, "/system/apps")
    await expect(page.getByRole("alert")).toContainText(long, { timeout: 20_000 })
    await fits(page)
    const inDialog = async () => {
      await expect(dialog(page).getByRole("alert")).toContainText(long)
      expect(await dialog(page).evaluate((d) => d.scrollWidth - d.clientWidth)).toBeLessThanOrEqual(1)
      for (const b of await dialog(page).getByRole("button").all()) await inView(page, b)
    }
    await navigate(page, "/system/reverse-dns")
    await page.getByRole("switch", { name: /Second uplink/ }).click()
    await dialog(page).getByRole("button", { name: "Switch on" }).click()
    await inDialog()
    await navigate(page, "/clients/cloud-resources/cr-0001")
    await button(page, "Change the network speed").click()
    await dialog(page).getByRole("radio", { name: "No limit" }).check()
    await dialog(page).getByRole("button", { name: "Save" }).click()
    await inDialog()
  })

  test("the metrics form and the release gates are as wide as the page", async ({ page }) => {
    await page.goto("/system/cloud-providers/svc-proxmox-01?tab=metrics")
    await page.getByRole("combobox", { name: "Source" }).click()
    await page.getByRole("option", { name: "Prometheus-compatible" }).click()
    await expect(page.getByRole("combobox", { name: "Metric schema" })).toBeVisible()
    await fits(page)
    await inView(page, page.getByRole("combobox", { name: "Metric schema" }))

    const sandbox = { id: "svc-sbx", name: "Sandboxes", type: "CLOUD", status: "DISABLED", config: { provider: "sandbox", region: "az1", sandbox: {} } }
    await recordCalls(page, { "GET /admin/service/svc-sbx": sandbox })
    await navigate(page, "/system/cloud-providers/svc-sbx")
    await expect(button(page, "Check release gates")).toBeVisible()
    await fits(page)
    await inView(page, button(page, "Check release gates"))
  })

  test("an app is a card that can be read and switched", async ({ page }) => {
    await page.goto("/system/apps")
    const card = page.getByRole("list", { name: "Apps in this release" }).getByRole("listitem").first()
    await card.getByRole("button", { name: "Show details" }).click()
    await expect(card).toContainText("Secondary Proxmox: Missing images: debian-13")
    await fits(page)
    for (const el of [card.getByRole("heading"), card.getByRole("switch"), card.getByRole("button"), card.getByText("Licences:")]) await inView(page, el)
    expect((await card.getByText(/^Serve a static site/).boundingBox())!.width).toBeGreaterThan(250)
  })

  test("the switch of a network is in view", async ({ page }) => {
    await page.goto("/system/reverse-dns")
    await expect(page.getByRole("switch")).toHaveCount(3)
    for (const s of await page.getByRole("switch").all()) await inView(page, s)
    await fits(page)
  })
})

test("on a tablet, Edit and Delete of a flavor are in view", async ({ page }) => {
  await page.setViewportSize({ width: 1024, height: 768 })
  await page.goto("/system/pve-flavors")
  await expect(button(page, "Delete medium")).toBeVisible()
  await inView(page, button(page, "Edit medium"))
  await inView(page, button(page, "Delete medium"))
})
