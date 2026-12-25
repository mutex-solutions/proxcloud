// The form of a database provider says which engines not to offer, and its example does not show one of them.
import { expect, test } from "@playwright/test"
import { navigate, recordCalls } from "../e2e/mock-calls.ts"

test("the engines field warns of what does not work, and links to why", async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).click({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("button", { name: "Database (DBaaS)" }).click()
  await expect(dialog.getByRole("note")).toHaveCount(0) // a new provider has nothing to lose
  await expect(dialog).toContainText("Do not offer mysql: nobody can log in to a new database.")
  await expect(dialog).toContainText("kafka and opensearch with @3 only, valkey and ferretdb with @1 only")
  const example = await dialog.getByLabel(/^Engines/).getAttribute("placeholder")
  expect(example).not.toContain("mysql")
  expect(example).toContain("kafka=4.3.0@3")
  const guide = page.waitForEvent("popup")
  await dialog.getByRole("link", { name: "What was tried" }).click()
  await expect((await guide).getByRole("heading", { name: "Engines a platform does not have" })).toBeInViewport()
})

// The form does not send back what a platform run wrote into config.database.backup (dbaasConfigBlocks).
test("the form of a provider with the platform's own backup store says not to save it", async ({ page }) => {
  await expect(async () => {
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  const provider = (id: string, backup: object) => ({ [`GET /admin/service/${id}`]: { id, name: id, type: "CLOUD", status: "PUBLIC", config: {
    provider: "dbaas", region: "az1", regions: { az1: {} }, services: { database: { az1: true } }, argocd: { chartVersion: "0.6.4" },
    database: { egressFence: true, backup, engines: { postgresql: { versions: ["18"], default: "18", replicas: [1, 3] } } } } } })
  const store = { endpoint: "http://store.example.com:9000", bucket: "backups", pathStyle: true }
  await recordCalls(page, { ...provider("svc-platform", { ...store, platformManaged: true, storeNamespace: "store" }), ...provider("svc-own", store) })
  const warning = page.getByRole("note").filter({ hasText: "Do not save this form." })
  await navigate(page, "/system/cloud-providers/svc-platform")
  await page.getByRole("tab", { name: "Connection" }).click()
  await expect(page.getByLabel(/^Engines/)).toHaveValue("postgresql=18@1,3")
  await expect(warning).toContainText("the portal then refuses every action on these databases until the next apply of the platform")
  await navigate(page, "/system/cloud-providers/svc-own")
  await page.getByRole("tab", { name: "Connection" }).click()
  await expect(page.getByLabel(/^Engines/)).toHaveValue("postgresql=18@1,3")
  await expect(warning).toHaveCount(0)
})
