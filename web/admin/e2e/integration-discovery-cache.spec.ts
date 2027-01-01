// Keep the SPA cache fresh throughout: a passing test must not depend on the 15 s timer elapsing.
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

const GH_ID = "int-gh-e2e"
const UBUNTU_PKG = "proxcloud-vm-ubuntu-2404"
const STATUS = "/admin/template-updates/status"
const DISCOVERY = "/admin/template-updates"

function vmTemplatesPanel(page: Page) {
  return page.getByRole("tabpanel", { name: "VM templates", exact: true })
}

function discoveredUbuntu(page: Page) {
  return vmTemplatesPanel(page).getByText(UBUNTU_PKG, { exact: true })
}

async function start(page: Page) {
  await page.clock.setFixedTime(new Date("2026-12-14T12:00:00Z"))
  await page.goto("/dashboard")
  await expect(page.getByRole("heading", { name: "Dashboard", exact: true })).toBeVisible()
  await recordCalls(page)
}

// The mock status handler derives "configured" from db.integrations alone — a token-less row is enough.
async function warm(page: Page) {
  await start(page)
  await page.evaluate(async (id) => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    db.integrations.push({ id, name: "GitHub", thirdParty: "GitHub", config: {}, createdAt: "2026-12-01T00:00:00Z" })
  }, GH_ID)
  await navigate(page, "/system/template-updates")
  await expect(page.getByText("Connected as proxcloud-ops")).toBeVisible()
  await expect(discoveredUbuntu(page)).toBeVisible()
  expect(await calls(page, "GET", STATUS)).toHaveLength(1)
  expect(await calls(page, "GET", DISCOVERY)).toHaveLength(1)
}

async function remove(page: Page, name: string, id: string) {
  await navigate(page, "/system/integrations")
  await page.getByRole("button", { name: `Actions for ${name}` }).click()
  await page.getByRole("menuitem", { name: "Delete" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Remove integration")
  await dialog.getByRole("button", { name: "Remove" }).click()
  await expect(dialog).toBeHidden()
  await expect.poll(() => calls(page, "DELETE", `/admin/integrations/${id}`)).toHaveLength(1)
  await expect(page.getByRole("row").filter({ hasText: name })).toHaveCount(0)
}

test("removing the GitHub integration clears the stale Connected banner inside staleTime", async ({ page }) => {
  await warm(page)
  await remove(page, "GitHub", GH_ID)
  await navigate(page, "/system/template-updates")
  await expect(page.getByText("Public VM images need no GitHub token")).toBeVisible()
  await expect(page.getByText(/Connected as/)).toHaveCount(0)
  await expect(discoveredUbuntu(page)).toBeVisible()
  await expect(page.getByRole("tab", { name: "Sandbox templates" })).toBeDisabled()
  // The signed catalog can still list the package without the GitHub integration.
  const catalog = page.locator("[data-slot=card]").filter({ hasText: "VM catalog (" })
  await expect(catalog.getByText(`(${UBUNTU_PKG})`, { exact: true })).toBeVisible()
  expect(await calls(page, "GET", STATUS)).toHaveLength(2)
  expect(await calls(page, "GET", DISCOVERY)).toHaveLength(2)
})

test("Template updates explains an upstream withdrawal", async ({ page }) => {
  await start(page)
  await recordCalls(page, {
    [`GET ${DISCOVERY}`]: {
      providers: [], checkedAt: new Date().toISOString(),
      vm: [{ line: "os", package: UBUNTU_PKG, variant: "os", installed: [], skipped: [{ tag: "old", reason: "digest_withdrawn_upstream" }] }],
    },
  })
  await navigate(page, "/system/template-updates")
  await expect(vmTemplatesPanel(page).getByText("The publisher withdrew this image.")).toBeVisible()
})

test("removing another vendor does not spend a GitHub lookup", async ({ page }) => {
  await warm(page)
  await remove(page, "Platform mail", "int-smtp-01")
  await navigate(page, "/system/template-updates")
  await expect(discoveredUbuntu(page)).toBeVisible()
  expect(await calls(page, "GET", STATUS)).toHaveLength(1)
  expect(await calls(page, "GET", DISCOVERY)).toHaveLength(1)
})

test("Save changes omits a blank secret and refreshes both normal and Check now lists", async ({ page }) => {
  await warm(page)
  const check = page.getByRole("button", { name: "Check now" })
  const refreshPath = /\/admin\/template-updates\?refresh=1$/
  await check.click()
  await expect.poll(() => calls(page, "GET", refreshPath)).toHaveLength(1)
  await expect(check).toBeEnabled()
  await navigate(page, "/system/integrations")
  await page.getByRole("button", { name: "Actions for GitHub" }).click()
  await page.getByRole("menuitem", { name: "Edit" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Configure GitHub")
  await expect(dialog.getByLabel("Personal access token (classic)")).toHaveValue("") // left blank, never filled
  await dialog.getByRole("button", { name: "Save changes" }).click()
  await expect(dialog).toBeHidden()
  await expect.poll(() => calls(page, "PUT", `/admin/integrations/${GH_ID}`)).toHaveLength(1)
  const [put] = await calls(page, "PUT", `/admin/integrations/${GH_ID}`)
  expect(put.body).not.toHaveProperty("secret") // a blank secret is not sent, so the stored token stays

  await navigate(page, "/system/template-updates")
  await expect(page.getByText("Connected as proxcloud-ops")).toBeVisible()
  await expect.poll(() => calls(page, "GET", DISCOVERY)).toHaveLength(3)
  await expect(discoveredUbuntu(page)).toBeVisible()
  expect(await calls(page, "GET", STATUS)).toHaveLength(2)
  // The counter restarts at zero after navigation. A stale [tu-discovery, 1] would skip this GET.
  expect(await calls(page, "GET", refreshPath)).toHaveLength(1)
  await check.click()
  await expect.poll(() => calls(page, "GET", refreshPath)).toHaveLength(2)
  expect(await calls(page, "GET", DISCOVERY)).toHaveLength(4)
})

test("saving GitHub in Platform setup also refreshes the installed integrations list", async ({ page }) => {
  await start(page)
  await navigate(page, "/system/integrations")
  await expect(page.getByRole("button", { name: "Actions for Stripe" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Actions for GitHub" })).toHaveCount(0)
  await page.evaluate(async () => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    db.osImages = [] // show the templates step for an empty mock provider
  })
  await navigate(page, "/setup?tab=templates")
  await page.getByLabel("Personal access token (classic)").fill("mock-only")
  await page.getByRole("button", { name: "Save token" }).click()
  await expect(page.getByText("Connected as proxcloud-ops.", { exact: true })).toBeVisible()
  await expect(page.getByRole("checkbox", { name: /Ubuntu 24\.04/ })).toBeVisible()
  expect(await calls(page, "POST", "/admin/integrations")).toHaveLength(1)
  expect(await calls(page, "GET", STATUS)).toHaveLength(2)
  await navigate(page, "/system/integrations")
  await expect(page.getByRole("button", { name: "Actions for GitHub" })).toBeVisible()
  expect(await calls(page, "GET", "/admin/integrations")).toHaveLength(2)
})

// What was imported and the jobs are this site's own: an outage of GitHub takes neither, nor the way to withdraw an image.
test("an outage of GitHub leaves imported templates, Withdraw and the jobs", async ({ page }) => {
  await start(page)
  const error = "GitHub could not be reached"
  await recordCalls(page, {
    [`GET ${STATUS}`]: { configured: true, integrationId: GH_ID, error, vmUpdatesEnabled: true, sandboxMirrorEnabled: false },
    "GET /admin/template-updates/templates": { smokes: [], vmUpdatesEnabled: true, items: [{
      id: "t1", package: UBUNTU_PKG, tag: "ubuntu-2404-os-20261110", digest: `sha256:${"c".repeat(64)}`, os: "ubuntu-2404", variant: "os", buildVersion: "1",
      slug: "ubuntu-2404", serviceId: "svc-proxmox-01", node: "pve1", vmid: 9201, state: "published", importedAt: "2026-11-14T10:00:00Z",
      requestedBy: "admin@example.com", publishedOnLine: 1, actions: { smoke: false, publish: false, withdraw: true, lastPublished: false },
    }] },
  })
  await navigate(page, "/system/template-updates")
  await expect(page.getByText("GitHub could not be checked")).toBeVisible()
  await expect(page.getByText(error)).toBeVisible()
  const withdraw = page.getByRole("tabpanel", { name: "Imported templates" }).getByRole("button", { name: "Withdraw…" })
  await expect(withdraw).toBeEnabled()
  await withdraw.click()
  await expect(page.getByRole("dialog")).toBeVisible()
  await page.keyboard.press("Escape")
  for (const name of ["VM templates", "Sandbox templates"]) await expect(page.getByRole("tab", { name })).toBeDisabled()
  await page.getByRole("tab", { name: "Jobs" }).click()
  await expect(page.getByRole("tabpanel", { name: "Jobs" })).toBeVisible()
  await page.getByRole("button", { name: "Check now" }).click()
  await expect.poll(() => calls(page, "GET", STATUS)).toHaveLength(2)
  expect(await calls(page, "GET", DISCOVERY)).toHaveLength(0)
})
