// A list the API could not read is an error with a retry on the operator's pages, never an empty list, a zero or a blank
// form: an operator who reads "nothing here" makes it again, deletes what is in use or saves the blank over the values.
import { expect, test, type Page } from "@playwright/test"
import { navigate, recordCalls } from "../e2e/mock-calls.ts"

test.describe.configure({ mode: "parallel" })

const AWAY = { apiError: { status: 503, message: "The database is away." } }
const BP = "/clients/billing-profiles/bp-0001"
const RAW = "GET /admin/billing-profile/search"
const SANDBOXES = { "GET /admin/template-updates/status": { configured: true, integrationId: "i-1", vmUpdatesEnabled: true, sandboxMirrorEnabled: true } }
const SITE = "/system/cloud-providers/svc-proxmox-01?tab=gpu"

async function open(page: Page, url: string, broken: string[]) {
  // A dev server can lose a module on its first load and leave the page blank: load again.
  await expect(async () => {
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  await recordCalls(page, { ...SANDBOXES, ...Object.fromEntries(broken.map((b) => [b, AWAY])) })
  await navigate(page, url)
}

// gone: what the page shows when the list was read and is empty, or the form that must not be offered.
const PAGES: { url: string; broken: string; what: string; gone?: (page: Page) => ReturnType<Page["getByText"]> }[] = [
  { url: SITE, broken: "GET /admin/service/svc-proxmox-01/gpu-info", what: "GPU capacity" },
  { url: SITE, broken: "GET /admin/service/svc-proxmox-01/unpriced-flavors", what: "unpriced flavors" },
  { url: `${BP}?tab=address`, broken: RAW, what: "billing settings", gone: (p) => p.getByRole("main").getByRole("button", { name: /^Save/ }) },
  { url: `${BP}?tab=tax`, broken: RAW, what: "billing settings", gone: (p) => p.getByRole("main").getByRole("button", { name: /^Save/ }) },
  { url: `${BP}?tab=quota`, broken: RAW, what: "billing settings", gone: (p) => p.getByRole("main").getByRole("button", { name: /^Save/ }) },
  { url: `${BP}?tab=suspend`, broken: RAW, what: "billing settings", gone: (p) => p.getByRole("main").getByRole("button", { name: /^Save/ }) },
  { url: `${BP}?tab=validation`, broken: "GET /admin/billing-profile/validations", what: "validation requests" },
  { url: "/clients/transactions?tab=collects", broken: "GET /admin/collect-transactions", what: "collect transactions" },
  { url: "/system/template-updates?tab=imported", broken: "GET /admin/template-updates/templates", what: "imported templates" },
  { url: "/system/template-updates?tab=history", broken: "GET /admin/template-updates/history", what: "jobs" },
  { url: "/system/template-updates?tab=sandbox", broken: "GET /admin/template-updates/sandbox/state", what: "what the sandbox locations run" },
]

for (const c of PAGES) {
  test(`${c.url}: ${c.what} that could not be read are an error with a retry`, async ({ page }) => {
    await open(page, c.url, [c.broken])
    const alert = page.getByRole("alert").filter({ hasText: `Could not load ${c.what}: The database is away.` })
    await expect(alert).toBeVisible()
    if (c.gone) await expect(c.gone(page)).toHaveCount(0)
    await recordCalls(page, { ...SANDBOXES, "GET /admin/template-updates/sandbox/state": { states: [], items: [] } })
    await alert.getByRole("button", { name: `Retry ${c.what}` }).click()
    await expect(alert).toHaveCount(0)
    if (c.gone) await expect(c.gone(page).first()).toBeVisible()
  })
}

test("a balance the API left out reads as unknown, not as zero", async ({ page }) => {
  await open(page, "/system/cloud-providers", [])
  await page.evaluate(async (path) => {
    const { db } = await import(/* @vite-ignore */ path)
    delete db.billingProfiles.find((p: { id: string }) => p.id === "bp-0001").balance
  }, "/src/mocks/db.ts")
  await navigate(page, "/clients/billing-profiles")
  const row = page.getByRole("row").filter({ hasText: "Alice Tran" })
  await expect(row.getByText("Could not be read")).toHaveCount(1)
  await expect(row.getByText("$342.18")).toHaveCount(1)
  await expect(row.getByText("$0.00")).toHaveCount(0)
})

test("the dashboard names the provider whose GPUs could not be read", async ({ page }) => {
  await open(page, "/", ["GET /admin/service/svc-proxmox-01/gpu-info"])
  await expect(page.getByRole("alert").filter({ hasText: /Could not load the GPUs of .+: The database is away\./ })).toBeVisible()
})

test("a new user's project list that could not be read does not say there are no projects", async ({ page }) => {
  await open(page, "/clients/users", ["GET /admin/project"])
  await page.getByRole("button", { name: /^(Add|Create|New) user/ }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("alert")).toContainText("Could not load projects: The database is away.")
  await recordCalls(page)
  await dialog.getByRole("button", { name: "Retry projects" }).click()
  await expect(dialog.getByRole("alert")).toHaveCount(0)
})

test("the catalog's forms do not say that a provider offers no flavors or templates when it could not be asked", async ({ page }) => {
  await open(page, "/system/catalog", ["GET /admin/flavor-categories/flavors", "GET /admin/service/os-images"])
  const dialog = page.getByRole("dialog")
  await page.getByRole("button", { name: /flavor category$/ }).first().click()
  await expect(dialog.getByRole("alert")).toContainText("Could not load flavors: The database is away.")
  await expect(dialog.getByText("No live flavors available from the cloud provider.")).toHaveCount(0)
  await page.keyboard.press("Escape")
  await page.getByRole("tab", { name: "Image groups" }).click()
  await page.getByRole("button", { name: /image group$/ }).first().click()
  await expect(dialog.getByRole("alert")).toContainText("Could not load templates: The database is away.")
})

test("a run whose failed projects could not be read says so", async ({ page }) => {
  await open(page, "/system/cloud-providers", [])
  const run = {
    id: "run-1", serviceId: "svc-proxmox-01", status: "completed_with_failures", scope: { mode: "all" }, concurrency: 2, planned: true, createdAt: "2026-12-22T10:40:00Z",
    counts: { total: 3, attached: 2, skipped: 0, failed: 1, pending: 0, running: 0, cancelled: 0, byCode: {} },
  }
  await recordCalls(page, {
    "GET /admin/service/svc-proxmox-01/bulk-attach": { runs: [run], active: null, attachToNewProjects: true },
    "GET /admin/service/svc-proxmox-01/bulk-attach/run-1/items": AWAY,
  })
  await navigate(page, "/system/cloud-providers/svc-proxmox-01?tab=projects")
  await expect(page.getByRole("alert").filter({ hasText: "Could not load failed projects: The database is away." })).toBeVisible()
})
