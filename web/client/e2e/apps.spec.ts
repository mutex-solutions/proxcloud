import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

// One-click apps on the mock app (src/mocks/handlers/apps.ts): prj-aurora is offered apps and has the wiki, prj-staging has neither.
const SITE = "/p/prj-aurora"
const WIKI = `${SITE}/apps/res-app-001`
const SECRET = "mock-wiki-password-1"
type Body = { call: string; body: Record<string, any> }
type Hooks = {
  __mockCloudEnding?: string; __mockAppVersion?: string; __mockApps?: string; __mockRecordsRight?: boolean; __mockAppBodies?: Body[]
  __mockCalls?: string[]; __mockFail?: (call: string) => number | undefined; __mockLatency?: (call: string) => number | undefined
}
const hook = (page: Page, h: Partial<Hooks>) => page.addInitScript((x) => void Object.assign(globalThis, x), h)
const bodies = (page: Page, call: string) => page.evaluate((c) => ((globalThis as Hooks).__mockAppBodies ?? []).filter((b) => b.call === c).map((b) => b.body), call)
const entry = (page: Page) => page.locator('[data-sidebar="menu-button"]').filter({ hasText: /^Apps$/ })
const axe = async (page: Page) => expect((await new AxeBuilder({ page }).exclude("[data-sonner-toaster]").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()).violations.map((v) => [v.id, v.nodes.map((n) => n.target.join(" "))])).toEqual([])

// The page reads the app every five seconds while a run is at work.
async function until(page: Page, text: string | RegExp) {
  const status = page.getByRole("region", { name: "Status" })
  await expect(async () => {
    await page.clock.fastForward(5_000)
    await expect(status).toContainText(text, { timeout: 400 })
  }).toPass({ timeout: 20_000 })
}
async function install(page: Page, app: string, host: string, name?: string) {
  await page.goto(`${SITE}/apps/new/${app}`)
  if (name) await page.getByLabel("Name", { exact: true }).fill(name)
  await page.getByLabel("Site address").fill(host)
  await page.getByLabel("Site address").blur()
}
const press = (page: Page) => page.getByRole("button", { name: "Install", exact: true }).click()
// Once the form was checked as it is now.
async function send(page: Page) {
  await expect(page.getByRole("region", { name: "DNS records and certificate" })).toHaveAttribute("aria-busy", "false")
  await press(page)
}
const reader = async (page: Page, rights = ["project:cloud_resource:read"]) => page.evaluate(async (held) => {
  const path = "/src/mocks/fixtures/platform.ts", dbPath = "/src/mocks/db.ts"
  const [{ organizations }, { db }] = await Promise.all([import(/* @vite-ignore */ path), import(/* @vite-ignore */ dbPath)])
  organizations[0].currentUserPermissions = held
  for (const p of db.projects) p.memberships = []
}, rights)
// Inside the app: a page load would read the fixtures again.
const open = (page: Page, route: string) => page.evaluate((next) => { history.pushState({}, "", next); dispatchEvent(new PopStateEvent("popstate")) }, route)

let unanswered: string[]
test.beforeEach(({ page }) => {
  unanswered = []
  page.on("console", (m) => { if (m.text().includes("[mock] no handler")) unanswered.push(m.text()) })
})
test.afterEach(() => expect(unanswered).toEqual([]))

test("without an offer and without an app there is no entry and no page", async ({ page }) => {
  await page.goto("/p/prj-staging/servers")
  await expect(page.getByRole("link", { name: "Servers", exact: true })).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect(entry(page)).toHaveCount(0)

  await hook(page, { __mockApps: "gone" })
  await page.goto(`${SITE}/apps`)
  await expect(page.getByRole("link", { name: "Servers", exact: true })).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect(entry(page)).toHaveCount(0)
  await expect(page.getByRole("heading", { name: "Installed" })).toHaveCount(0)
})

test("an API from before apps shows nothing of them", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockFail = (call) => (/^GET .*\/apps/.test(call) ? 404 : undefined) })
  await page.goto(`${SITE}/servers`)
  await expect(page.getByRole("link", { name: "team-wiki-server" })).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect(entry(page)).toHaveCount(0)
  await expect(page.getByText("Mock failure")).toHaveCount(0)
})

test("an installed app keeps the entry when nothing is offered any more", async ({ page }) => {
  await hook(page, { __mockApps: "none" })
  await page.goto(`${SITE}/servers`)
  await entry(page).click()
  await expect(page.getByRole("link", { name: "team-wiki", exact: true })).toBeVisible()
  await expect(page.getByRole("heading", { name: "Install an app" })).toHaveCount(0)
})

test("the page lists the installed apps and the offers, with the reason where one cannot be installed", async ({ page }) => {
  await page.goto(`${SITE}/apps`)
  await expect(page.getByRole("row", { name: /team-wiki/ })).toContainText("RUNNING", { ignoreCase: true })
  const store = page.getByRole("listitem").filter({ has: page.getByRole("heading", { name: "File store" }) })
  await expect(store).toContainText("Missing image: debian-13")
  await expect(page.getByRole("link", { name: "Install File store" })).toHaveCount(0)
  // An icon is an image and never part of the page.
  await expect(page.locator('img[src^="data:image/svg+xml;base64,"]')).toHaveCount(1)
  await page.getByRole("link", { name: "Install Web server with HTTPS" }).click()
  await expect(page).toHaveURL(/\/apps\/new\/web-server$/)
  await expect(page.getByRole("heading", { name: "What will be made" })).toBeVisible()
  await expect(page.getByRole("region", { name: "What will be made" })).toContainText(/Total.*\/mo/)
})

test("a problem is at its field after it was left, and in a summary after Install", async ({ page }) => {
  await install(page, "web-server", "example")
  const field = page.getByLabel("Site address")
  await expect(field).toHaveAttribute("aria-invalid", "true")
  await expect(field).toHaveAccessibleDescription(/below a public suffix/)
  await expect(page.getByRole("alert")).toHaveCount(0)
  await send(page)
  const summary = page.getByRole("alert")
  await expect(summary).toContainText("This app cannot be installed yet")
  await summary.getByRole("button", { name: /Site address/ }).click()
  await expect(field).toBeFocused()
  await axe(page)
  await expect(page).toHaveURL(/\/apps\/new\/web-server$/)
  await field.fill("www.example.org")
  await field.blur()
  await expect(field).not.toHaveAttribute("aria-invalid", "true")
  await expect(page.getByRole("alert")).toHaveCount(0)
})

test("the answer to the last check wins", async ({ page }) => {
  await install(page, "web-server", "one.example.org")
  const dns = page.getByRole("region", { name: "DNS records and certificate" })
  await expect(dns).toContainText("A record one.example.org")
  // The next check is slow, the one after it is not.
  await page.evaluate(() => {
    let n = 0
    ;(globalThis as Hooks).__mockLatency = (call) => (call.includes("/apps/check") ? (n++ ? 50 : 1_500) : undefined)
  })
  for (const host of ["slow-answer.example.org", "last.example.org"]) {
    await page.getByLabel("Site address").fill(host)
    await page.getByLabel("Site address").blur()
  }
  await expect(dns).toContainText("A record last.example.org")
  await page.waitForTimeout(1_800)
  await expect(dns).toContainText("A record last.example.org")
  await expect(dns).not.toContainText("slow-answer")
})

test("fields follow other fields, and no secret leaves the form", async ({ page }) => {
  await install(page, "wiki", "team.example.org", "second-wiki")
  await expect(page.getByLabel("Contact address")).toHaveValue("admin@team.example.org")
  await expect(page.getByText("The first start takes a few minutes.")).toBeVisible()
  await expect(page.getByLabel("Code to join")).toHaveCount(0)
  await page.getByLabel("Who can join").click()
  await page.getByRole("option", { name: "with a code" }).click()
  const code = page.getByLabel("Code to join")
  await expect(code).toHaveAttribute("type", "password")
  await expect(code).toHaveAttribute("autocomplete", "new-password")
  await code.fill("open-sesame-9")
  await code.blur()
  await send(page)
  await expect(page).toHaveURL(/\/apps\/res-new/)
  const [body] = await bodies(page, "create")
  expect(body).toMatchObject({ app: "wiki", version: "1.0.0", name: "second-wiki", networkId: "net-priv-1", publicNetworkId: "net-public-ext", values: { hostname: "team.example.org", signup: "with a code", code: "open-sesame-9" } })
  // Untouched fields are left to the API's own defaults.
  expect(body.values).not.toHaveProperty("contact")
  const left = await page.evaluate(() => [location.href, JSON.stringify(localStorage), JSON.stringify(sessionStorage), document.body.innerText, ...((globalThis as Hooks).__mockCalls ?? [])].join(" "))
  expect(left).not.toContain("open-sesame-9")
})

test("sizes, disk and SSH key are under Advanced, and a wrong one opens it", async ({ page }) => {
  await install(page, "web-server", "www.example.org")
  const disk = page.getByLabel("Disk of server (GiB)")
  await expect(disk).toBeHidden()
  await page.getByText("Advanced", { exact: true }).click()
  await expect(page.getByLabel("Size of server")).toContainText("m1.small")
  await disk.fill("5")
  await disk.blur()
  await expect(disk).toHaveAccessibleDescription(/at least 12 GiB/)
  await disk.fill("25")
  await page.getByLabel("SSH key").click()
  await page.getByRole("option", { name: "ops-key" }).click()
  await expect(page.getByRole("region", { name: "What will be made" })).toContainText("Disk, 25 GiB")
  await send(page)
  await expect(page).toHaveURL(/\/apps\/res-new/)
  expect((await bodies(page, "create"))[0]).toMatchObject({ keyName: "ops-key", roles: { server: { diskGiB: 25 } } })
})

test("the price is that of the disk and the storage that the API would order", async ({ page }) => {
  await page.goto(`${SITE}/apps/new/web-server`)
  const made = page.getByRole("region", { name: "What will be made" })
  const disk = made.getByRole("listitem").filter({ hasText: "Disk" })
  // The app asks for 10 GiB, its image needs 12: 12 x 0.08, and 11.00 for the server.
  await expect(disk).toContainText("Disk, 12 GiB")
  await expect(disk).toContainText("0.96")
  await expect(made).toContainText(/Total.*11\.96/)
  await page.getByText("Advanced", { exact: true }).click()
  await expect(page.getByLabel("Disk of server (GiB)")).toHaveValue("12")
  // This flavor is on other storage than the default of the site: 12 x 0.16.
  await page.getByLabel("Size of server").click()
  await page.getByRole("option", { name: /m1\.medium/ }).click()
  await expect(disk).toContainText("1.92")
  // No sum for a size that the API has not answered for, also when it does not answer at all.
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = (call) => (call.includes("/apps/check") ? 503 : undefined) })
  await page.getByLabel("Disk of server (GiB)").fill("40")
  await expect(made).not.toContainText("Total")
  await page.getByLabel("Disk of server (GiB)").blur()
  await expect(page.getByRole("region", { name: "DNS records and certificate" }).getByRole("alert")).toContainText("Mock failure")
  await expect(made).toContainText("The sum shows when the sizes are known.")
  await expect(made).not.toContainText("Total")
})

test("the price has the surcharges of the flavor and the storage, as on the bill", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, {
    __mockAppStorage: { profile: "standard", class: "performance" },
    __mockRates: [
      { type: "instance", attribute: "instance_type", equals: "flv-small", month: 100 }, // the slug of m1.small
      { type: "volume", attribute: "storage_class", equals: "performance", month: 50 }, { type: "volume", attribute: "type", equals: "standard", month: 7 },
    ],
  }))
  await page.goto(`${SITE}/apps/new/web-server`)
  const made = page.getByRole("region", { name: "What will be made" })
  await expect(made.getByRole("listitem").filter({ hasText: "Server, m1.small" })).toContainText("111.00")
  await expect(made.getByRole("listitem").filter({ hasText: "Disk" })).toContainText("57.96")
  await expect(made).toContainText(/Total.*168\.96/)
})

test("storage that only the placement decides has no price, and the app can be installed", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockAppStorage: null }))
  await install(page, "web-server", "www.example.org")
  const made = page.getByRole("region", { name: "What will be made" })
  await expect(made.getByRole("listitem").filter({ hasText: "Server" })).toContainText("11.00")
  await expect(made.getByRole("listitem").filter({ hasText: "Disk" })).toHaveText("Disk, 12 GiB")
  await expect(made).toContainText("The price of the disk depends on where the server is placed")
  await expect(made).not.toContainText("Total")
  await send(page)
  await expect(page).toHaveURL(/\/apps\/res-new/)
})

test("nothing is made before the records of the form as it is were shown", async ({ page }) => {
  await install(page, "web-server", "www.example.org")
  const dns = page.getByRole("region", { name: "DNS records and certificate" })
  await expect(dns).toContainText("A record www.example.org")
  await page.evaluate(() => { (globalThis as Hooks).__mockLatency = (call) => (call.includes("/apps/check") ? 800 : undefined) })
  // Enter does not leave the field first, and the records on the page are those of the name before.
  await page.getByLabel("Site address").fill("taken.example.org")
  await page.getByLabel("Site address").press("Enter")
  await expect(page.getByText("Checking the form…")).toBeVisible()
  await press(page) // while the check is under way
  const note = page.getByText(/^Nothing is made yet\..*choose whether to replace what stands there, then press Install\.$/)
  await expect(note).toBeVisible()
  await expect(dns).toContainText("198.51.100.7")
  expect(await bodies(page, "create")).toEqual([])
  expect((await bodies(page, "check")).filter((b) => b.values.hostname === "taken.example.org")).toHaveLength(1)
  // A wrong value is shown at the field, and not sent either.
  await page.getByLabel("Site address").fill("taken")
  await press(page)
  await expect(page.getByRole("alert")).toContainText("This app cannot be installed yet")
  expect(await bodies(page, "create")).toEqual([])
  // What stands there was seen: Install goes on without Replace.
  await page.getByLabel("Site address").fill("taken.example.org")
  await press(page)
  await expect(note).toBeVisible()
  await press(page)
  await expect(page).toHaveURL(/\/apps\/res-new/)
  expect(await bodies(page, "create")).toHaveLength(1)
})

for (const agree of [true, false]) {
  test(`a record that stands already: install ${agree ? "with" : "without"} Replace`, async ({ page }) => {
    await page.clock.install()
    await install(page, "web-server", "taken.example.org")
    const dns = page.getByRole("region", { name: "DNS records and certificate" })
    await expect(dns).toContainText("198.51.100.7")
    await expect(dns).toContainText("the public address of server")
    await expect(dns).toContainText("becomes a to-do item")
    await axe(page)
    if (agree) await dns.getByRole("checkbox", { name: /Replace/ }).click()
    await send(page)
    await expect(page).toHaveURL(/\/apps\/res-new/)
    const [body] = await bodies(page, "create")
    if (agree) expect(body.replace).toEqual({ "dns-a": ["198.51.100.7"] })
    else expect(body).not.toHaveProperty("replace")
    await until(page, "The app is running")
    const todo = page.getByRole("region", { name: "Left for you to do" })
    if (agree) return expect(todo).toHaveCount(0)
    // It can still be agreed to on the page of the app.
    await todo.getByRole("button", { name: /Replace/ }).click()
    await expect(page.getByRole("region", { name: "Status" })).toContainText("The app is being changed")
    await until(page, "The app is running")
    await expect(todo).toHaveCount(0)
    expect((await bodies(page, "SET_VALUES"))[0]).toMatchObject({ values: { hostname: "taken.example.org" }, replace: { "dns-a": ["198.51.100.7"] } })
  })
}

test("a name of this cloud takes the place of the host name, where the site gives names", async ({ page }) => {
  await page.goto(`${SITE}/apps/new/web-server`)
  await expect(page.getByLabel("Site address")).toBeVisible()
  await expect(page.getByLabel("Use a name of this cloud")).toHaveCount(0)

  await hook(page, { __mockCloudEnding: "apps.example.com" })
  await page.clock.install()
  await page.goto(`${SITE}/apps/new/web-server`)
  await page.getByLabel("Use a name of this cloud").click()
  await expect(page.getByLabel("Site address")).toHaveCount(0)
  await expect(page.getByText("There is nothing for you to add.")).toBeVisible()
  await send(page)
  await expect(page).toHaveURL(/\/apps\/res-new/)
  const [body] = await bodies(page, "create")
  expect(body.cloudName).toBe(true)
  expect(body.values).not.toHaveProperty("hostname")
  await until(page, "The app is running")
  await expect(page.getByRole("link", { name: /Your site/ })).toHaveAttribute("href", "https://web-server-3f9a1c.apps.example.com/")

  // Back to a name of their own: the cloud's one is not offered as if it were theirs.
  await page.getByRole("button", { name: "Settings" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel(/Use a name of this cloud/).click()
  await expect(dialog.getByLabel("Site address")).toHaveValue("")
  await dialog.getByLabel("Site address").fill("www.example.org")
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await bodies(page, "SET_VALUES")).toEqual([{ values: { hostname: "www.example.org" }, cloudName: false }])
})

test("the steps of a run show until the links do", async ({ page }) => {
  await page.clock.install()
  await install(page, "web-server", "www.example.org")
  await send(page)
  const steps = page.getByRole("list", { name: "Steps" })
  await expect(steps.locator('[aria-current="step"]')).toHaveCount(1)
  await expect(page.getByRole("region", { name: "Links" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Settings" })).toBeDisabled()
  await until(page, "setting up the app")
  await expect(steps.locator('[aria-current="step"]')).toHaveText("Setting up the app")
  await expect(steps).toContainText("Creating the servers, done")
  await until(page, "The app is running")
  await expect(steps).toHaveCount(0)
  const link = page.getByRole("link", { name: /Your site/ })
  await expect(link).toHaveAttribute("href", "https://www.example.org/")
  await expect(link).toHaveAttribute("rel", "noreferrer noopener")
  await expect(page.getByText("Put your pages in /var/www/site on the server.")).toBeVisible()
  // At rest it is not read again.
  const reads = () => page.evaluate(() => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => /^GET .*\/apps\/res-new/.test(c)).length)
  const before = await reads()
  await page.clock.fastForward(30_000)
  await page.waitForTimeout(300)
  expect(await reads()).toBe(before)
})

test("an app that waits for a CNAME shows it, and goes on when it is there", async ({ page }) => {
  await page.clock.install()
  await install(page, "web-server", "www.example.net")
  await send(page)
  await until(page, "The app waits for you")
  const todo = page.getByRole("region", { name: "Left for you to do" })
  await expect(todo).toContainText("_acme-challenge.www.example.net")
  await expect(todo).toContainText("a1b2c3.acme.example.com")
  await axe(page)
  // A wrong name can be corrected while it waits.
  await expect(page.getByRole("button", { name: "Settings" })).toBeEnabled()
  await page.evaluate(() => { (globalThis as Hooks).__mockRecordsRight = true })
  await until(page, "The app is running")
  await expect(todo).toHaveCount(0)
})

test("the logins show on demand, and hide after a minute and when the page is left", async ({ page }) => {
  await page.clock.install()
  await page.goto(WIKI)
  const logins = page.getByRole("region", { name: "Logins" })
  await expect(logins).toContainText("admin")
  await expect(logins).not.toContainText(SECRET)
  await logins.getByRole("button", { name: "Show" }).click()
  await expect(logins).toContainText(SECRET)
  await axe(page)
  await logins.getByRole("button", { name: "Hide" }).click()
  await expect(logins).not.toContainText(SECRET)

  await logins.getByRole("button", { name: "Show" }).click()
  await expect(logins).toContainText(SECRET)
  await page.clock.fastForward(61_000)
  await expect(logins).not.toContainText(SECRET)

  await logins.getByRole("button", { name: "Show" }).click()
  await expect(logins).toContainText(SECRET)
  await entry(page).click()
  await page.getByRole("link", { name: "team-wiki", exact: true }).click()
  await expect(logins).toContainText("admin")
  await expect(logins).not.toContainText(SECRET)
  expect(await bodies(page, "reveal")).toHaveLength(3)
})

test("a copy that the browser refuses does not put the password into the message", async ({ page }) => {
  await page.addInitScript(() => Object.defineProperty(navigator, "clipboard", { value: { writeText: () => Promise.reject(new Error("no")) } }))
  await page.goto(WIKI)
  await page.getByRole("button", { name: "Show", exact: true }).click()
  await page.getByRole("button", { name: /password of Administrator/ }).click()
  const toast = page.locator("[data-sonner-toast]")
  await expect(toast).toContainText("Couldn't copy")
  await expect(toast).not.toContainText(SECRET)
})

test("without the rights there is no form, and the logins say which one is missing", async ({ page }) => {
  await page.goto("/docs/guides/apps") // it asks for no project yet
  await expect(page.getByRole("heading", { name: "Apps", exact: true, level: 1 })).toBeVisible()
  await reader(page)
  await open(page, `${SITE}/apps`)
  await expect(page.getByText("To install an app you need the permission project:cloud_resource:manage in this project.")).toBeVisible()
  await expect(page.getByRole("link", { name: /^Install / })).toHaveCount(0)
  await open(page, `${SITE}/apps/new/web-server`)
  await expect(page.getByText("You cannot install this app in this project")).toBeVisible()
  await expect(page.getByLabel("Site address")).toHaveCount(0)
  await open(page, WIKI)
  const show = page.getByRole("button", { name: "Show", exact: true })
  await expect(show).toBeDisabled()
  await expect(show).toHaveAccessibleDescription("To see the passwords you need the permission project:cloud_resource:api_access in this project.")
  for (const name of ["Settings", "Repair", "Delete"]) await expect(page.getByRole("button", { name, exact: true })).toHaveCount(0)
})

test("an app with a certificate also needs the right to API access", async ({ page }) => {
  await page.goto("/docs/guides/apps")
  await expect(page.getByRole("heading", { name: "Apps", exact: true, level: 1 })).toBeVisible()
  await reader(page, ["project:cloud_resource:read", "project:cloud_resource:manage"])
  await open(page, `${SITE}/apps/new/web-server`)
  await expect(page.getByText("It needs the permission project:cloud_resource:api_access.")).toBeVisible()
  await expect(page.getByLabel("Site address")).toHaveCount(0)
})

test("after a failure: the log, and a retry that asks for the one-time secret again", async ({ page }) => {
  await page.clock.install()
  await install(page, "wiki", "fails.example.org")
  await page.getByLabel("Import token").fill("one-time-5")
  await page.getByLabel("Import token").blur()
  await send(page)
  await until(page, "The app could not be set up")
  await expect(page.getByRole("region", { name: "Status" }).getByRole("alert")).toBeVisible()
  await page.getByRole("button", { name: "Show log" }).click()
  await expect(page.getByRole("region", { name: "Log", exact: true })).toContainText("The package list could not be read")
  await axe(page)

  await page.getByRole("button", { name: "Try again" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByLabel("Import token")).toHaveValue("")
  await dialog.getByRole("button", { name: "Try again" }).click()
  await expect(dialog.getByRole("alert")).toContainText("Import token: This field is required")
  await dialog.getByLabel("Import token").fill("one-time-6")
  await dialog.getByRole("button", { name: "Try again" }).click()
  await expect(dialog).toHaveCount(0)
  expect((await bodies(page, "RETRY")).at(-1)).toEqual({ values: { importToken: "one-time-6" } })
  await until(page, "The app is running")
  await expect(page.getByRole("button", { name: "Repair" })).toBeEnabled()
})

test("a retry without a one-time secret starts at once", async ({ page }) => {
  await page.goto(WIKI)
  await page.getByRole("button", { name: "Repair" }).click()
  await expect(page.getByRole("region", { name: "Status" })).toContainText("The app is being changed")
  await expect(page.getByRole("dialog")).toHaveCount(0)
  expect(await bodies(page, "RETRY")).toEqual([{}])
  // It was installed before, so its link stays.
  await expect(page.getByRole("link", { name: /Your site/ })).toBeVisible()
})

test("the settings keep what is fixed and the secrets that are stored", async ({ page }) => {
  await page.goto(WIKI)
  await page.getByRole("button", { name: "Settings" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByLabel("Language")).toBeDisabled()
  await expect(dialog.getByLabel("Import token")).toHaveCount(0)
  await axe(page)
  await dialog.getByLabel("Site address").fill("wiki")
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog.getByRole("alert")).toContainText("This cannot be changed yet")
  await dialog.getByLabel("Site address").fill("pages.example.org")
  await dialog.getByLabel("Compact pages").click()
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog).toHaveCount(0)
  expect((await bodies(page, "SET_VALUES")).at(-1)).toEqual({ values: { hostname: "pages.example.org", contact: "admin@wiki.example.org", signup: "nobody", language: "en", compact: true } })
})

test("an app that is not offered any more keeps its settings and its updates", async ({ page }) => {
  await hook(page, { __mockApps: "none", __mockAppVersion: "2.0.0" })
  await page.goto(WIKI)
  const dialog = page.getByRole("dialog")
  await page.getByRole("button", { name: "Update to 2.0.0" }).click()
  const go = dialog.getByRole("button", { name: "Update to 2.0.0" })
  await go.click()
  await dialog.getByLabel("Owner").fill("Ops")
  await go.click()
  await expect(dialog).toHaveCount(0)
  expect((await bodies(page, "UPDATE")).at(-1)).toMatchObject({ version: "2.0.0", values: { owner: "Ops" } })

  await page.reload()
  await page.getByRole("button", { name: "Settings" }).click()
  await expect(dialog.getByLabel("Owner")).toHaveCount(0)
  await dialog.getByLabel("Site address").fill("pages.example.org")
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog).toHaveCount(0)
  expect((await bodies(page, "SET_VALUES")).at(-1)).toMatchObject({ values: { hostname: "pages.example.org" } })
})

test("settings follow the installed version, and an update the new one", async ({ page }) => {
  await hook(page, { __mockAppVersion: "2.0.0" })
  await page.goto(WIKI)
  const dialog = page.getByRole("dialog")
  await page.getByRole("button", { name: "Settings" }).click()
  await expect(dialog.getByLabel("Site address")).toHaveValue("wiki.example.org")
  await expect(dialog.getByLabel("Owner")).toHaveCount(0)
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "Update to 2.0.0" }).click()
  const go = dialog.getByRole("button", { name: "Update to 2.0.0" })
  await go.click()
  await expect(dialog.getByRole("alert")).toContainText("Owner: This field is required")
  await dialog.getByLabel("Owner").fill("Ops")
  await go.click()
  await expect(dialog).toHaveCount(0)
  expect((await bodies(page, "UPDATE")).at(-1)).toMatchObject({ version: "2.0.0", values: { owner: "Ops", hostname: "wiki.example.org" } })
})

test("an update asks for a backup first", async ({ page }) => {
  await hook(page, { __mockAppVersion: "1.1.0" })
  await page.clock.install()
  await page.goto(WIKI)
  await expect(page.getByText("Make a backup of the server first")).toBeVisible()
  await page.getByRole("button", { name: "Update to 1.1.0" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Update to 1.1.0" }).click()
  await expect(page.getByRole("region", { name: "Status" })).toContainText("The app is being changed")
  await until(page, "The app is running")
  expect(await bodies(page, "UPDATE")).toEqual([{ version: "1.1.0" }])
  await expect(page.getByRole("button", { name: /Update to/ })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Settings" })).toBeEnabled()
})

test("deleting an app names what goes, and takes its server with it", async ({ page }) => {
  await page.goto(WIKI)
  await page.getByRole("button", { name: "Delete" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("the server with its disk, its data and its backups, and its public address 203.0.113.51")
  await expect(dialog).not.toContainText("Remove these records yourself")
  const go = dialog.getByRole("button", { name: "Delete" })
  await expect(go).toBeDisabled()
  await dialog.getByLabel("Type team-wiki to confirm").fill("team-wiki")
  await axe(page)
  await go.click()
  await expect(page).toHaveURL(/\/apps$/)
  await expect(page.getByText("No app is installed in this project.")).toBeVisible()
  await open(page, `${SITE}/servers`)
  await expect(page.getByRole("link", { name: "web-01" })).toBeVisible()
  await expect(page.getByText("team-wiki-server")).toHaveCount(0)
})

test("a delete that waits for DNS says so, and can be sent again", async ({ page }) => {
  await page.clock.install()
  await install(page, "web-server", "slow.example.org", "slow")
  await send(page)
  await until(page, "The app is running")
  const remove = async () => {
    await page.getByRole("button", { name: "Delete" }).click()
    await page.getByRole("dialog").getByLabel("Type slow to confirm").fill("slow")
    await page.getByRole("dialog").getByRole("button", { name: "Delete" }).click()
  }
  await remove()
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("The DNS record could not be removed yet")
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await expect(page.getByRole("region", { name: "Status" })).toContainText("The app is being deleted")
  await expect(page.getByRole("region", { name: "Status" })).toContainText("The DNS record could not be removed yet")
  await expect(page.getByRole("button", { name: "Repair" })).toHaveCount(0)
  await remove()
  await expect(page).toHaveURL(/\/apps$/)
  await expect(page.getByRole("link", { name: "slow", exact: true })).toHaveCount(0)
})

test("a delete lists the records that the customer has to remove", async ({ page }) => {
  await hook(page, { __mockRecordsRight: true })
  await page.clock.install()
  await install(page, "web-server", "www.example.net")
  await send(page)
  await until(page, "The app is running")
  await page.getByRole("button", { name: "Delete" }).click()
  await expect(page.getByRole("dialog")).toContainText("Remove these records yourself, where your domain is:")
  await expect(page.getByRole("dialog")).toContainText("A www.example.net 203.0.113.52")
})

test("the server of an app links to it and offers only what the app allows", async ({ page }) => {
  await page.goto(`${SITE}/servers`)
  const row = page.getByRole("row", { name: /team-wiki-server/ })
  await expect(row).toContainText("App: team-wiki")
  await row.getByRole("button", { name: /Actions/ }).click()
  await expect(page.getByRole("menuitem", { name: "Reboot" })).toBeVisible()
  await expect(page.getByRole("menuitem", { name: /Delete/ })).toHaveCount(0)
  await page.keyboard.press("Escape")
  await row.getByRole("link", { name: "team-wiki-server" }).click()

  await expect(page.getByText("Change or delete the app on its page.")).toBeVisible()
  await expect(page.getByRole("tab", { name: "Backups" })).toBeVisible()
  for (const name of ["Protection", "Snapshots", "Images"]) await expect(page.getByRole("tab", { name, exact: true })).toHaveCount(0)
  await page.getByRole("button", { name: /More|Actions/ }).first().click()
  await expect(page.getByRole("menuitem", { name: "Hard reboot" })).toBeVisible()
  for (const name of [/Rename/, /Resize/, /Rebuild/, /Rescue/, /password/i, /Delete/]) await expect(page.getByRole("menuitem", { name })).toHaveCount(0)
  await page.keyboard.press("Escape")
  await page.getByRole("link", { name: "team-wiki", exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`${WIKI}$`))

  // Another server keeps everything.
  await open(page, `${SITE}/servers/res-server-001`)
  await expect(page.getByRole("tab", { name: "Protection" })).toBeVisible()
  await expect(page.getByText("Change or delete the app on its page.")).toHaveCount(0)
})

// Calls that start with one of the keys fail with 503 or wait that long.
const failing = (page: Page, ...calls: string[]) => page.addInitScript((list) => { (globalThis as Hooks).__mockFail = (call) => (list.some((c) => call === c || (c.endsWith("*") && call.startsWith(c.slice(0, -1)))) ? 503 : undefined) }, calls)
const slowly = (page: Page, call: string, ms: number) => page.addInitScript(([start, wait]) => { (globalThis as Hooks).__mockLatency = (c) => (c.startsWith(start as string) ? wait as number : undefined) }, [call, ms])
const count = (page: Page, call: string) => page.evaluate((c) => (globalThis as Hooks).__mockCalls!.filter((x) => x === c).length, call)
const OFFERS = "GET /project/prj-aurora/apps", ROWS = "POST /project/prj-aurora/resource?type=APP"
const CREATE = "POST /project/prj-aurora/cloud", DELETE = "DELETE /project/prj-aurora/cloud/res-app-001"

for (const [what, path, name] of [["list", `${SITE}/apps`, "link"], ["page", WIKI, "heading"]] as const) {
  test(`while the offers cannot be read, the ${what} of an installed app stays and does not ask without end`, async ({ page }) => {
    await failing(page, OFFERS)
    await page.goto(path)
    const app = page.getByRole(name, { name: "team-wiki", exact: true })
    await expect(app).toBeVisible()
    await page.waitForTimeout(3_000) // the page's own read, with its one retry, is over
    const before = await count(page, OFFERS)
    await app.evaluate((el) => Object.assign(el, { kept: true }))
    await page.waitForTimeout(3_000)
    expect(await count(page, OFFERS)).toBe(before)
    expect(await app.evaluate((el) => (el as unknown as { kept?: boolean }).kept)).toBe(true)
  })
}

test("a page stays while the locations of the project cannot be read", async ({ page }) => {
  await failing(page, "GET /project/prj-aurora/resource-types")
  await page.goto(`${SITE}/networks`)
  const title = page.getByRole("heading", { name: "Networks", exact: true })
  await expect(title).toBeVisible()
  await title.evaluate((el) => Object.assign(el, { kept: true }))
  await page.waitForTimeout(4_000)
  expect(await title.evaluate((el) => (el as unknown as { kept?: boolean }).kept)).toBe(true)
})

for (const [what, project, calls] of [
  ["neither read succeeds", "prj-aurora", [OFFERS, ROWS]], ["the offers fail in a project without an app", "prj-staging", ["GET /project/prj-staging/apps"]],
] as const) {
  test(`when ${what}, the page says that Apps could not be loaded, and Retry loads it`, async ({ page }) => {
    await failing(page, ...calls)
    await page.goto(`/p/${project}/apps`)
    await expect(page.getByText("Apps could not be loaded")).toBeVisible()
    await expect(page.getByText(/Your operator has not enabled it/)).toHaveCount(0)
    await page.evaluate(() => { (globalThis as Hooks).__mockFail = undefined })
    await page.getByRole("button", { name: "Retry" }).click()
    await expect(project === "prj-aurora" ? page.getByRole("heading", { name: "Installed" }) : page.getByText(/Your operator has not enabled it/)).toBeVisible()
  })
}

test("a page that waits for its reads shows a skeleton", async ({ page }) => {
  await slowly(page, OFFERS, 3_000)
  await page.goto(`${SITE}/apps`)
  await expect(page.getByRole("main").last().locator('[data-slot="skeleton"]').first()).toBeVisible()
  await expect(page.getByRole("heading", { name: "Installed" })).toBeVisible()
})

test("the first click after typing in the last field counts", async ({ page }) => {
  await page.goto(`${SITE}/apps/new/web-server`)
  await expect(page.getByRole("region", { name: "What will be made" })).toContainText(/Total/)
  await page.evaluate(() => { (globalThis as Hooks).__mockLatency = (call) => (call.includes("/apps/check") ? 500 : undefined) })
  const field = page.getByLabel("Site address"), button = page.getByRole("button", { name: "Install", exact: true })
  await field.click()
  await page.keyboard.type("www.example.org")
  const at = (await button.boundingBox())!
  await page.mouse.move(at.x + at.width / 2, at.y + at.height / 2)
  await page.mouse.down()
  await page.waitForTimeout(150)
  expect(await field.getAttribute("aria-invalid")).not.toBe("true") // now, and not once the new answer is there
  expect(Math.abs((await button.boundingBox())!.y - at.y)).toBeLessThan(4) // a pressed button goes down by one
  await page.mouse.up()
  await expect(page.getByText(/Nothing is made yet/)).toBeVisible()
})

test("size and disk stand beside each other or below, never over each other", async ({ page }) => {
  await page.goto(`${SITE}/apps/new/web-server`)
  await page.getByText("Advanced").click()
  for (const width of [390, 1024, 1100, 1280]) {
    await page.setViewportSize({ width, height: 900 })
    await expect(async () => {
      const [size, disk] = [(await page.getByLabel(/^Size of/).boundingBox())!, (await page.getByLabel(/^Disk of/).boundingBox())!]
      expect(size.x + size.width <= disk.x || size.y + size.height <= disk.y, `${width} px`).toBe(true)
    }).toPass({ timeout: 3_000 })
  }
})

test("a problem in the summary is high enough for a finger, and its bullet is at the first line", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 900 })
  await install(page, "web-server", "example")
  await send(page)
  const link = page.getByRole("alert").getByRole("button", { name: /Site address/ })
  expect((await link.boundingBox())!.height).toBeGreaterThanOrEqual(24)
  await expect(link).toHaveCSS("vertical-align", "top")
})

test("the copy button does not cover a long DNS value", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 900 })
  await install(page, "web-server", "www.a-long-customer-domain-name.example.net")
  const box = page.getByRole("region", { name: "DNS records and certificate" }).getByRole("region", { name: "Name", exact: true }).first()
  const copy = page.getByRole("button", { name: "Copy Name", exact: true }).first()
  const [text, button] = [(await box.boundingBox())!, (await copy.boundingBox())!]
  expect(text.x + text.width).toBeLessThanOrEqual(button.x)
})

test("an app without a public address and a certificate has no card for DNS records", async ({ page }) => {
  await page.goto("/p/prj-staging/databases")
  await expect(page.getByRole("heading", { name: "Databases", exact: true })).toBeVisible()
  await page.evaluate(async () => {
    const apiPath = "/src/lib/api.ts", routerPath = "/src/mocks/router.ts"
    const [{ setMockHandler }, { dispatch }] = await Promise.all([import(/* @vite-ignore */ apiPath), import(/* @vite-ignore */ routerPath)])
    const cache = {
      name: "cache", version: "1.0.0", title: "Cache", summary: "", stability: "stable", form: [], cloudNameField: "", locations: [{ serviceId: "svc-proxmox-1", ready: true, why: "" }],
      roles: [{ name: "server", public: false, certificate: false, size: { vcpu: 1, memoryMiB: 1024, diskGiB: 10 } }],
    }
    const answers: Record<string, unknown> = {
      "GET /project/prj-aurora/apps": { apps: [cache], cloudEnding: "" },
      "POST /project/prj-aurora/apps/check": { problems: [], items: [], roles: [{ name: "server", flavorId: "flv-small", diskGiB: 12, minDiskGiB: 12, storage: null }] },
    }
    setMockHandler(async (call: string, options: { method?: string }) => {
      const own = answers[`${options.method ?? "GET"} ${call}`]
      return own ? { data: structuredClone(own) } : dispatch(call, options)
    })
  })
  await open(page, `${SITE}/apps/new/cache`)
  await expect(page.getByRole("region", { name: "What will be made" })).toContainText("12 GiB")
  await expect(page.getByText("DNS records and certificate")).toHaveCount(0)
})

test("a dialog stays open while its request runs, and shows the failure", async ({ page }) => {
  await page.addInitScript(() => {
    const change = (call: string) => call.startsWith("DELETE ") || call.endsWith("/action")
    Object.assign(globalThis, { __mockFail: (call: string) => (change(call) ? 503 : undefined), __mockLatency: (call: string) => (change(call) ? 800 : undefined) })
  })
  await page.goto(WIKI)
  const dialog = page.getByRole("dialog")
  await page.getByRole("button", { name: "Delete", exact: true }).click()
  await dialog.getByLabel("Type team-wiki to confirm").fill("team-wiki")
  await dialog.getByRole("button", { name: "Delete", exact: true }).click()
  await expect(dialog.getByRole("button", { name: "Cancel" })).toBeDisabled()
  await page.keyboard.press("Escape")
  await expect(dialog.getByRole("alert")).toHaveText("Mock failure")
  await page.keyboard.press("Escape")
  await expect(dialog).toHaveCount(0)

  await page.getByRole("button", { name: "Settings" }).click()
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog.getByRole("button", { name: "Cancel" })).toBeDisabled()
  await page.keyboard.press("Escape")
  await expect(dialog.getByRole("alert")).toHaveText("Mock failure")
})

test("a finished install or delete does not pull the customer back from another page", async ({ page }) => {
  await install(page, "web-server", "www.example.org")
  await page.evaluate(([create, remove]) => { (globalThis as Hooks).__mockLatency = (call) => (call === create || call === remove ? 1_000 : undefined) }, [CREATE, DELETE])
  await send(page)
  await expect(page.getByRole("button", { name: "Installing…" })).toBeVisible()
  await open(page, `${SITE}/networks`)
  await expect(page.getByText("Web server with HTTPS is being installed")).toBeVisible()
  await page.waitForTimeout(300)
  await expect(page).toHaveURL(/\/networks/)

  await open(page, WIKI)
  await page.getByRole("button", { name: "Delete", exact: true }).click()
  await page.getByLabel("Type team-wiki to confirm").fill("team-wiki")
  await page.getByRole("dialog").getByRole("button", { name: "Delete", exact: true }).click()
  await expect(page.getByRole("button", { name: "Deleting…" })).toBeVisible()
  await open(page, `${SITE}/networks`)
  await expect(page.getByText("team-wiki is deleted")).toBeVisible()
  await page.waitForTimeout(300)
  await expect(page).toHaveURL(/\/networks/)
})

test("Escape gives the focus back to what opened the dialog", async ({ page }) => {
  await hook(page, { __mockAppVersion: "2.0.0" })
  for (const [path, name] of [[WIKI, "Settings"], [WIKI, "Delete"], [WIKI, "Update to 2.0.0"], [`${SITE}/coding/ct-1`, "Delete task"], [`${SITE}/coding`, "New coding task"], [`${SITE}/networks`, "Create network"]]) {
    await page.goto(path)
    const opener = page.getByRole("button", { name, exact: true }).first()
    await expect(opener).toBeEnabled()
    await opener.focus()
    await page.keyboard.press("Enter")
    await expect(page.getByRole("dialog")).toBeVisible()
    await page.keyboard.press("Escape")
    await expect(page.getByRole("dialog")).toHaveCount(0)
    await expect(opener, name).toBeFocused()
  }
  // The entry of a menu is gone with its menu: the focus goes to the button of the menu.
  const menu = page.getByRole("button", { name: "Actions for net-private" })
  await menu.click()
  await page.getByRole("menuitem", { name: "Delete" }).click()
  await expect(page.getByRole("dialog")).toBeVisible()
  await page.keyboard.press("Escape")
  await expect(menu).toBeFocused()
})

test("an update does not offer to keep a secret that is used once", async ({ page }) => {
  await hook(page, { __mockAppVersion: "2.0.0" })
  await page.goto(WIKI)
  const update = { name: "Update to 2.0.0" }, dialog = page.getByRole("dialog")
  await page.getByRole("button", update).click()
  await dialog.getByRole("button", update).click()
  await expect(dialog.getByLabel("Import token")).toHaveAccessibleDescription("Reads the pages of your old wiki once.")
})
