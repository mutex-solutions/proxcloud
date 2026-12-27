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

test("the form of a platform's own provider says what an apply writes over and where MariaDB is sold", async ({ page }) => {
  await expect(async () => {
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  const provider = (id: string, by: object) => ({ [`GET /admin/service/${id}`]: { id, name: id, type: "CLOUD", status: "PUBLIC", config: {
    ...by, provider: "dbaas", region: "az1", regions: { az1: {} }, services: { database: { az1: true } }, argocd: { chartVersion: "0.6.4" },
    database: { egressFence: true, engines: { postgresql: { versions: ["18"], default: "18", replicas: [1, 3] } } } } } })
  await recordCalls(page, {
    ...provider("svc-platform", { platformInstallationId: "pi-1" }),
    ...provider("svc-kept", { platformInstallationId: "pi-1", platformReplaced: true }),
    ...provider("svc-own", {}),
  })
  const warning = page.getByRole("note").filter({ hasText: "A managed-services platform wrote this provider." })
  await navigate(page, "/system/cloud-providers/svc-platform")
  await page.getByRole("tab", { name: "Connection" }).click()
  await expect(page.getByLabel(/^Engines/)).toHaveValue("postgresql=18@1,3")
  // TestSellMariaDBFromTheConsoleToTheCustomer (test/integration) holds the server to both halves.
  await expect(warning).toContainText("Where an apply has installed MariaDB's operator and written its entry here, the tick Sell MariaDB on the page Managed services decides")
  await expect(warning).toContainText("Where none has, a new MariaDB line here puts it on sale with this save, and taking the line out ends the sale.")
  const removing = page.getByText("Removing an engine or version stops it being offered")
  await expect(removing).toContainText("(for MariaDB read the box above)") // its entry stays when an apply wrote it
  for (const id of ["svc-own", "svc-kept"]) {
    await navigate(page, `/system/cloud-providers/${id}`)
    await expect(page.getByRole("heading", { name: id, exact: true })).toBeVisible()
    await page.getByRole("tab", { name: "Connection" }).click()
    await expect(page.getByLabel("Display name")).toHaveValue(id)
    await expect(page.getByLabel(/^Engines/)).toHaveValue("postgresql=18@1,3")
    await expect(warning).toHaveCount(0)
    await expect(removing).not.toContainText("MariaDB")
  }
})
