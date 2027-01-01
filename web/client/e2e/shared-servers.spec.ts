import { expect, test, type Page } from "@playwright/test"

// Somebody was given access to one server: they find it after signing in, see it and restart it, in a project or in none.
type Hooks = { __mockAccess?: null; __mockCalls?: string[]; __mockFail?: (call: string) => number | undefined }
const calls = (page: Page, of: string) =>
  page.evaluate((of) => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => c.startsWith(of)).length, of)
const takeAway = (page: Page) => page.evaluate(async () => {
  const { sharedServers } = await import(/* @vite-ignore */ "/src/mocks/handlers/access.ts" as string)
  sharedServers.length = 0
})
const WEB = "/shared-servers/shared-server-1?as=shared"
const restart = (page: Page) => page.getByRole("button", { name: "Restart", exact: true })
const gone = (page: Page) => page.getByText("You no longer have access to this server.")
const switcher = (page: Page) => page.getByRole("button", { name: "aurora-production" })

test("only shared servers: the start page lists them and does not ask for a project", async ({ page }) => {
  await page.goto("/?as=shared")
  await expect(page.getByText("Servers shared with you")).toBeVisible()
  await expect(page.getByRole("link", { name: /shop-db-01/ })).toBeVisible()
  await expect(page.getByText(/Create your organization|Create your first project|Waiting for a project/)).toHaveCount(0)
  await page.getByRole("link", { name: /shop-web-01/ }).click()
  await expect(page).toHaveURL(/\/shared-servers\/shared-server-1$/)
  const main = page.getByRole("main")
  for (const text of ["shop-web-01", "192.0.2.11", "2 vCPU · 4 GiB · 40 GiB", "Example Partner"]) await expect(main).toContainText(text)
  await expect(main).toContainText(/Access until\s*.*2030/)
})

test("an ordinary project and a shared server: sign-in leads to the project, the switcher to the server", async ({ page }) => {
  await page.goto("/?as=shared-project")
  await expect(page).toHaveURL(/\/p\/prj-aurora\/dashboard/)
  await switcher(page).click()
  await expect(page.getByText("Servers shared with you")).toBeVisible()
  await page.getByRole("menuitem", { name: "shop-web-01" }).click()
  await expect(page.getByRole("main")).toContainText("Example Partner")
  await expect(restart(page)).toBeEnabled()
})

test("a project and no shared server: the switcher is as before", async ({ page }) => {
  await page.goto("/p/prj-aurora/dashboard?as=viewer")
  await switcher(page).click()
  await expect(page.getByRole("menuitem", { name: "All projects" })).toBeVisible()
  await expect.poll(() => calls(page, "GET /shared-servers")).toBe(1)
  await expect(page.getByText("Servers shared with you")).toHaveCount(0)
})

test("an older API is not asked for shared servers from a project", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockAccess = null })
  await page.goto("/p/prj-aurora/dashboard")
  await switcher(page).click()
  await expect(page.getByRole("menuitem", { name: "All projects" })).toBeVisible()
  expect(await calls(page, "GET /shared-servers")).toBe(0)
})

test("a project that the person may no longer read: the switcher still leads to the shared server", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as Hooks).__mockFail = (call) => (/ \/(init\/prj-aurora|project\/prj-aurora\/init)$/.test(call) ? 403 : undefined)
  })
  await page.goto("/?as=shared-project")
  await expect(page).toHaveURL(/\/p\/prj-aurora\/dashboard/)
  await switcher(page).click()
  await page.getByRole("menuitem", { name: "shop-web-01" }).click()
  await expect(page.getByRole("main")).toContainText("Example Partner")
})

test("restart asks first, then the page looks every five seconds", async ({ page }) => {
  await page.clock.install()
  await page.goto(WEB)
  await restart(page).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Are you sure you want to restart this server?")
  expect(await calls(page, "POST /shared-servers/")).toBe(0)
  await dialog.getByRole("button", { name: "Restart server" }).click()
  await expect(page.getByText("Restart requested")).toBeVisible()
  expect(await calls(page, "POST /shared-servers/shared-server-1/action")).toBe(1)
  await expect(restart(page)).toBeEnabled()
  const before = await calls(page, "GET /shared-servers/shared-server-1")
  await page.clock.fastForward(5_500)
  await expect.poll(() => calls(page, "GET /shared-servers/shared-server-1")).toBeGreaterThan(before)
})

test("a stopped server can be started, not restarted", async ({ page }) => {
  await page.goto(WEB)
  await page.getByRole("button", { name: "Stop", exact: true }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Stop server" }).click()
  await expect(restart(page)).toBeDisabled()
  await expect(page.getByRole("button", { name: "Start", exact: true })).toBeEnabled()
})

test("the level Viewer has no buttons", async ({ page }) => {
  await page.goto("/shared-servers/shared-server-2?as=shared")
  await expect(page.getByRole("main")).toContainText("192.0.2.12")
  await expect(page.getByRole("main")).toContainText("No end date")
  await expect(page.getByRole("button", { name: /^(Start|Stop|Restart)$/ })).toHaveCount(0)
})

test("the level goes down to Viewer while the confirmation is open", async ({ page }) => {
  await page.clock.install()
  await page.goto(WEB)
  await restart(page).click()
  await expect(page.getByRole("dialog")).toBeVisible()
  const level = (to: string) => page.evaluate(async (to) => {
    const { sharedServers } = await import(/* @vite-ignore */ "/src/mocks/handlers/access.ts" as string)
    sharedServers[0].level = to
  }, to)
  await level("read")
  await page.clock.fastForward(31_000)
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await expect(restart(page)).toHaveCount(0)
  // Nor is it there again when the level comes back.
  await level("operate")
  await page.clock.fastForward(31_000)
  await expect(restart(page)).toBeVisible()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  expect(await calls(page, "POST /shared-servers/")).toBe(0)
})

test("access taken away while the page is open", async ({ page }) => {
  await page.clock.install()
  await page.goto(WEB)
  await expect(restart(page)).toBeVisible()
  await takeAway(page)
  await page.clock.fastForward(31_000)
  await expect(gone(page)).toBeVisible()
  await expect(restart(page)).toHaveCount(0)
  // It is over: nothing is asked again.
  const asked = await calls(page, "GET /shared-servers/shared-server-1")
  await page.clock.fastForward(61_000)
  expect(await calls(page, "GET /shared-servers/shared-server-1")).toBe(asked)
})

test("a server that is not shared, or not any more", async ({ page }) => {
  await page.goto("/shared-servers/nothing-here?as=shared")
  await expect(gone(page)).toBeVisible()
  await page.getByRole("link", { name: "Back to the start page" }).click()
  await expect(page.getByRole("link", { name: /shop-web-01/ })).toBeVisible()
})

test("an API without shared servers: the start page asks once and shows what it showed", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as Hooks).__mockFail = (call) => (call === "GET /shared-servers" ? 404 : undefined)
  })
  await page.goto("/?no-projects")
  await expect(page.getByText("Create your first project")).toBeVisible()
  await expect(page.getByText("Servers shared with you")).toHaveCount(0)
  expect(await calls(page, "GET /shared-servers")).toBe(1)
})

test("the list fails: invitations and the first project stay in reach", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as Hooks).__mockFail = (call) => (call === "GET /shared-servers" ? 503 : undefined)
  })
  const failed = page.getByText(/Servers shared with you could not be loaded/)
  await page.goto("/?no-projects&invited")
  await expect(failed).toBeVisible()
  await expect(page.getByRole("button", { name: "Accept" }).first()).toBeEnabled()
  await page.goto("/?no-projects&no-org")
  await expect(failed).toBeVisible()
  await expect(page.getByRole("button", { name: "Create organization" })).toBeVisible()
  await page.goto("/?as=shared-project&no-projects")
  await expect(failed).toBeVisible()
  await expect(page.getByLabel("Project name")).toBeVisible()
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = undefined })
  await page.getByRole("button", { name: "Try again" }).click()
  await expect(page.getByRole("link", { name: /shop-web-01/ })).toBeVisible()
  await expect(failed).toHaveCount(0)
})

test("a shared server and an organization that lets them make a project: both", async ({ page }) => {
  await page.goto("/?as=shared-project&no-projects")
  await expect(page.getByRole("link", { name: /shop-web-01/ })).toBeVisible()
  await page.getByLabel("Project name").fill("mine")
  await page.getByRole("button", { name: "Create project" }).click()
  await expect.poll(() => calls(page, "POST /project")).toBe(1)
})
