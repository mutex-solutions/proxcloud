import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// Only the local preview may receive traffic. The session and API are synthetic Playwright responses;
// DELETE only records the intended request and answers from this test's in-memory fixture.
test.use({ serviceWorkers: "block" })

const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const REFUSAL = "Fixture refused server deletion"
const PROJECT = "p1"
const OTHER_PROJECT = "p2"
const LOCATION = { serviceId: "svc", region: "r1" }
// The two ordinary servers from src/mocks/fixtures/cloud.ts, using the smoke fixture's API envelope.
const server = (id: string, name: string) => ({ id, name, ...LOCATION, projectId: PROJECT, externalId: `ext-${id}`,
  type: "SERVER", data: { server: { name, status: "ACTIVE" } } })
const [first, second] = [server("res-server-001", "web-01"), server("res-server-002", "web-02")]
// A different project, deliberately reusing the same location and resource ID.
const twin = { ...server(first.id, "web-01-other-project"), projectId: OTHER_PROJECT }
const rows = [first, second, twin]
type Row = typeof first
type Surface = "list" | "detail"
const serversPath = (pid: string) => `/p/${pid}/servers`
const listPath = serversPath(PROJECT)
const detailPath = (row: Row) => `${serversPath(row.projectId)}/${row.id}`
const target = (row: Row) => `/project/${row.projectId}/cloud/${row.id}`
const optIn = (row: Row) => `${target(row)}?deleteVolumes=true`
const ledgers = new WeakMap<Page, { all: string[]; expected: string[]; unexpected: string[] }>()

test.afterEach(({ page }) => {
  const ledger = ledgers.get(page)
  if (!ledger) return
  expect(ledger.unexpected, "DELETEs rejected outside this test's allowed sequence").toEqual([])
  expect(ledger.all, "every attempted DELETE, including extra or wrong-scope targets").toEqual(ledger.expected)
})

async function serve(page: Page, baseURL: string, expected: string[], reply = async (_path: string) => 409) {
  const origin = new URL(baseURL).origin
  const projects = [PROJECT, OTHER_PROJECT].map((id) => ({ id, name: id, status: "ENABLED", services: [LOCATION] }))
  const calls: string[] = []
  const unexpected: string[] = []
  ledgers.set(page, { all: calls, expected, unexpected })
  const deleted = new Set<string>()
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "fixture", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route("**/*", async (route) => {
    const request = route.request(), url = new URL(request.url())
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const refuse = (status: number, message: string) => route.fulfill({ status, headers: CORS, json: { errors: { code: status, message } } })
    if (request.method() === "DELETE") {
      const api = url.href.startsWith(`${API}/`)
      const path = api ? url.pathname.slice("/api/v1".length) : url.pathname
      const call = api ? `${path}${url.search}` : url.href
      const index = calls.push(call) - 1 // Record every DELETE before matching its destination or scope.
      const row = rows.find((r) => path === target(r))
      const headers = request.headers()
      if (!api || !row || call !== expected[index] || headers["x-service-id"] !== row.serviceId || headers["x-region-id"] !== row.region) {
        unexpected.push(`${call} [service=${headers["x-service-id"] ?? "missing"}, region=${headers["x-region-id"] ?? "missing"}]`)
        return refuse(404, "DELETE outside the fixture's expected sequence or scope")
      }
      if (await reply(call) !== 202) return refuse(409, REFUSAL)
      deleted.add(path)
      return route.fulfill({ status: 202, headers: CORS })
    }
    if (url.origin === origin && request.method() === "GET") return route.continue()
    if (url.href.startsWith(`${ISSUER}/`)) return refuse(404, "No issuer in this fixture")
    if (!url.href.startsWith(`${API}/`)) return route.abort()
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const path = url.pathname.slice("/api/v1".length)
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok(projects)
    for (const project of projects) {
      const pid = project.id, projectPath = `/project/${pid}`
      if (path === projectPath) return ok(project)
      if (path === `/init/${pid}`) return ok({ ...MAY_ALL, id: pid, menu: { items: { compute: { enabled: true } } }, features: { svc: ["serverRebuild"] } })
      if (path === `/search/${pid}`) return ok(rows.filter((r) => r.projectId === pid).map((data) => ({ type: "SERVER", data })))
      if (path === `${projectPath}/cloud/action` && request.postDataJSON().action === "PUBLIC_IMAGES") return ok({ result: [{ id: "os", name: "Linux" }] })
      if (path === `${projectPath}/resource-types`) return ok([{ ...LOCATION, provider: "proxmox", resourceTypes: ["SERVER"] }])
      if (path === `${projectPath}/resource`) {
        return ok(url.searchParams.get("type") === "SERVER" ? rows.filter((r) => r.projectId === pid && !deleted.has(target(r))) : [])
      }
    }
    const row = rows.find((r) => path === target(r))
    if (row && request.method() === "GET" && !deleted.has(path)) return ok(row)
    return refuse(404, "Fixture path not found")
  })
  return calls
}

async function openDelete(page: Page, surface: Surface, row = first, keyboard = false) {
  const actions = page.getByRole("button", { name: surface === "list" ? `Actions for ${row.name}` : "More actions", exact: true })
  const option = page.getByRole("menuitem", { name: "Delete", exact: true })
  if (keyboard) {
    await actions.press("Enter")
    await option.press("Enter")
  } else {
    await actions.click()
    await option.click()
  }
  const dialog = page.getByRole("dialog", { name: "Delete server" })
  await expect(dialog).toContainText(`"${row.name}"`)
  return { dialog, checkbox: dialog.getByRole("checkbox", { name: "Also delete this server's volumes" }) }
}

const confirmDelete = (dialog: Awaited<ReturnType<typeof openDelete>>["dialog"]) =>
  dialog.getByRole("button", { name: /^Delete( server)?$/ }).click()

async function moveWithinSPA(page: Page, path: string) {
  await page.evaluate((path) => {
    history.pushState({}, "", path)
    dispatchEvent(new PopStateEvent("popstate"))
  }, path)
}

async function expectCalls(calls: string[], expected: string[]) {
  await expect.poll(() => calls.length, { timeout: 3000 }).toBe(expected.length)
  expect(calls).toEqual(expected)
}

for (const surface of ["list", "detail"] as const) {
  for (const close of ["Cancel", "Escape", "backdrop"] as const) {
    test(`${surface}: ${close} discards the opt-in for the same server`, async ({ page, baseURL }) => {
      const calls = await serve(page, baseURL!, [target(first)])
      await page.goto(surface === "list" ? listPath : detailPath(first))
      const { dialog, checkbox } = await openDelete(page, surface)
      await expect(checkbox).not.toBeChecked()
      await checkbox.check()
      if (close === "Cancel") await dialog.getByRole("button", { name: "Cancel" }).click()
      else if (close === "Escape") await page.keyboard.press("Escape")
      else await page.locator('[data-slot="dialog-overlay"]').click({ position: { x: 4, y: 4 } })
      await expect(dialog).toBeHidden()
      expect(calls).toEqual([])
      const reopened = await openDelete(page, surface, first, close === "Escape")
      await expect.soft(reopened.checkbox).not.toBeChecked({ timeout: 1500 })
      await confirmDelete(reopened.dialog)
      await expectCalls(calls, [target(first)])
    })
  }

  test(`${surface}: a refused opt-in does not carry over to a new request`, async ({ page, baseURL }) => {
    const calls = await serve(page, baseURL!, [optIn(first), target(first)])
    await page.goto(surface === "list" ? listPath : detailPath(first))
    const { dialog, checkbox } = await openDelete(page, surface)
    await checkbox.check()
    await confirmDelete(dialog)
    await expect(page.getByText(REFUSAL, { exact: true })).toBeVisible()
    expect(calls).toEqual([optIn(first)])
    await expect(page.getByText("Server deletion requested", { exact: true })).toHaveCount(0)
    const retry = await openDelete(page, surface)
    await expect.soft(retry.checkbox).not.toBeChecked({ timeout: 1500 })
    await confirmDelete(retry.dialog)
    await expectCalls(calls, [optIn(first), target(first)])
  })

  for (const removeVolumes of [false, true]) {
    test(`${surface}: a mock success keeps volumes unless explicitly selected in that dialog (${removeVolumes ? "opt-in" : "default"})`, async ({ page, baseURL }) => {
      const calls = await serve(page, baseURL!, [removeVolumes ? optIn(first) : target(first)], async () => 202)
      await page.goto(surface === "list" ? listPath : detailPath(first))
      const { dialog, checkbox } = await openDelete(page, surface)
      await expect(checkbox).not.toBeChecked()
      if (removeVolumes) await checkbox.check()
      await confirmDelete(dialog)
      await expect(page.getByText("Server deletion requested", { exact: true })).toBeVisible()
      await expect(page).toHaveURL(new URL(listPath, baseURL!).href)
      await expectCalls(calls, [removeVolumes ? optIn(first) : target(first)])
    })
  }
}

test("list: an opt-in on server A does not affect the request for server B", async ({ page, baseURL }) => {
  const calls = await serve(page, baseURL!, [target(second)])
  await page.goto(listPath)
  const a = await openDelete(page, "list", first)
  await a.checkbox.check()
  await a.dialog.getByRole("button", { name: "Cancel" }).click()
  const b = await openDelete(page, "list", second)
  await expect.soft(b.checkbox).not.toBeChecked({ timeout: 1500 })
  await confirmDelete(b.dialog)
  await expectCalls(calls, [target(second)])
})

test("list: a second confirmation keeps its own choice while the first request is pending", async ({ page, baseURL }) => {
  let answer!: (status: number) => void
  const held = new Promise<number>((resolve) => { answer = resolve })
  const calls = await serve(page, baseURL!, [optIn(first), target(second)], async (path) => path === optIn(first) ? held : 409)
  try {
    await page.goto(listPath)
    const a = await openDelete(page, "list", first)
    await a.checkbox.check()
    await confirmDelete(a.dialog)
    await expectCalls(calls, [optIn(first)])
    const b = await openDelete(page, "list", second)
    await expect.soft(b.checkbox).not.toBeChecked({ timeout: 1500 })
    await confirmDelete(b.dialog)
    await expectCalls(calls, [optIn(first), target(second)])
  } finally {
    answer(409)
  }
})

test("detail: server actions wrap before they squeeze the name next to the sidebar", async ({ page, baseURL }) => {
  await serve(page, baseURL!, [])
  await page.setViewportSize({ width: 820, height: 900 })
  await page.goto(detailPath(first))
  const title = page.getByRole("heading", { name: first.name, level: 1 })
  const actions = page.getByRole("button", { name: "More actions" })
  await expect(title).toBeVisible()
  await page.evaluate(() => document.fonts.ready)
  expect(await title.evaluate((el) => el.clientHeight / parseFloat(getComputedStyle(el).lineHeight))).toBe(1)
  await expect(actions).toBeInViewport({ ratio: 1 })
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(820)
})

test("detail: changing the route while a confirmation is open drops its target and opt-in", async ({ page, baseURL }) => {
  const calls = await serve(page, baseURL!, [target(second)])
  await page.goto(detailPath(first))
  const a = await openDelete(page, "detail", first)
  await a.checkbox.check()
  // This is client-side navigation to the same route definition, not page.goto (a full reload).
  await moveWithinSPA(page, detailPath(second))
  // The confirmation can briefly unmount while the new resource loads; test after B is ready.
  await expect(page.locator("h1").filter({ hasText: second.name })).toBeVisible()
  await expect(a.dialog).toBeHidden({ timeout: 1500 })
  const b = await openDelete(page, "detail", second)
  await expect(b.checkbox).not.toBeChecked()
  await confirmDelete(b.dialog)
  await expectCalls(calls, [target(second)])
})

test("list: browser history to another project drops the old confirmation even at the same location", async ({ page, baseURL }) => {
  const calls = await serve(page, baseURL!, [target(first)])
  await page.goto(listPath)
  await expect(page.getByRole("button", { name: `Actions for ${first.name}` })).toBeVisible()
  await page.getByRole("button", { name: PROJECT, exact: true }).click()
  await page.getByRole("menuitem", { name: OTHER_PROJECT, exact: true }).click()
  await page.getByRole("link", { name: "Servers", exact: true }).click()
  await expect(page).toHaveURL(new URL(serversPath(OTHER_PROJECT), baseURL!).href)
  const draft = await openDelete(page, "list", twin)
  await draft.checkbox.check()
  // Entries were created by the real switcher and sidebar; skip the intervening dashboard.
  await page.evaluate(() => history.go(-2))
  await expect(page).toHaveURL(new URL(listPath, baseURL!).href)
  await expect(draft.dialog).toBeHidden({ timeout: 3000 })
  expect(calls).toEqual([])
  const current = await openDelete(page, "list", first)
  await expect(current.checkbox).not.toBeChecked()
  await confirmDelete(current.dialog)
  await expectCalls(calls, [target(first)])
})

for (const destination of [second, twin]) {
  test(`detail: A's late success leaves B open (${destination === twin ? "same ID in another project" : "same project"})`, async ({ page, baseURL }) => {
    let answer!: (status: number) => void
    const held = new Promise<number>((resolve) => { answer = resolve })
    const calls = await serve(page, baseURL!, [optIn(first), target(destination)], async (path) => path === optIn(first) ? held : 409)
    try {
      await page.goto(detailPath(first))
      const a = await openDelete(page, "detail", first)
      await a.checkbox.check()
      await confirmDelete(a.dialog)
      await expectCalls(calls, [optIn(first)])
      await moveWithinSPA(page, detailPath(destination))
      const b = await openDelete(page, "detail", destination)
      await expect(b.checkbox).not.toBeChecked()
      answer(202)
      await expect(page.getByText("Server deletion requested", { exact: true })).toBeVisible()
      await expect(page).toHaveURL(new URL(detailPath(destination), baseURL!).href, { timeout: 3000 })
      await expect(b.dialog).toBeVisible()
      await expect(b.checkbox).not.toBeChecked()
      await confirmDelete(b.dialog)
      await expectCalls(calls, [optIn(first), target(destination)])
    } finally {
      answer(202)
    }
  })
}

test("Back to a cached server closes another server's rebuild draft", async ({ page, baseURL }) => {
  await serve(page, baseURL!, [])
  const actions: string[] = []
  page.on("request", (r) => {
    if (r.method() === "POST" && /\/cloud\/[^/]+\/action$/.test(r.url())) actions.push(r.postDataJSON().action)
  })
  await page.goto(detailPath(second))
  await expect(page.getByRole("heading", { name: second.name })).toBeVisible()
  await page.keyboard.press("Control+k")
  await page.getByRole("option", { name: /web-01/ }).click()
  await expect(page.getByRole("heading", { name: first.name })).toBeVisible()
  await page.getByRole("button", { name: "More actions" }).click()
  await page.getByRole("menuitem", { name: "Rebuild" }).click()
  const dialog = page.getByRole("dialog", { name: "Rebuild server" })
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "Linux" }).click()
  await expect(dialog.getByRole("button", { name: "Rebuild" })).toBeEnabled()
  await expect.soft(dialog).toContainText(first.name)
  await page.goBack()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByRole("heading", { name: second.name })).toBeVisible()
  expect(actions).toEqual([])
})
