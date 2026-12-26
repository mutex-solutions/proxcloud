// The tick "Sell MariaDB" between the console and the API. platform-sell-mariadb.json holds what the settings page reads and
// sends. Here the console's own functions make it, and TestSellMariaDBFromTheConsoleToTheCustomer (test/integration) sends it
// to the API, up to a customer's create of a database: neither side can change the form of it alone.
import { readFileSync } from "node:fs"
import { expect, test } from "@playwright/test"
import { navigate } from "../e2e/mock-calls.ts"

const api = JSON.parse(readFileSync(new URL("./platform-sell-mariadb.json", import.meta.url), "utf8"))

test.beforeEach(async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/platform")
    await expect(page.getByRole("heading", { name: "Managed services", exact: true })).toBeVisible({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
})

test("the settings page sends what the API's test sends, and reads the provider as the API answers it", async ({ page }) => {
  const got = await page.evaluate(async ([path, api]) => {
    const m = await import(/* @vite-ignore */ path)
    // As InstallSteps.tsx does it: the form from what is stored, the tick, and the settings from the form.
    const send = (stored: unknown, on: boolean) => {
      const form = m.sellMariaDB(m.specToForm("lab", stored), on, "custom")
      return JSON.parse(JSON.stringify(m.formToSpec({ ...form, attach: "none" }, stored, "example.org", true, true)))
    }
    const installed = { components: [{ name: "mariadb-operator" }], databaseEngines: ["mariadb"] }
    const says = (mariadb: unknown, ticked: boolean) => m.mariadbNow(installed, { config: { database: { engines: { mariadb } } } }, ticked)
    return { tick: send(api.stored, true), untick: send(api.tick, false), again: send(api.untick, true), onSale: says(api.onSale, true), offSale: says(api.offSale, false) }
  }, ["/src/pages/platform/model.ts", api] as const)
  expect(got).toEqual({
    tick: api.tick, untick: api.untick, again: api.tick,
    onSale: "On sale now: customers can create MariaDB databases.", offSale: "Installed, not on sale: customers cannot create an empty MariaDB database.",
  })
})

test("the form of a databases provider does not send whether an engine is on sale", async ({ page }) => {
  const sent = await page.evaluate(async ([path, mariadb]) => {
    const m = await import(/* @vite-ignore */ path)
    return m.dbaasConfigBlocks(m.dbaasFormFromService({ name: "lab Databases", config: { database: { engines: { mariadb } } } })).database.engines
  }, ["/src/pages/system/dbaasForm.ts", api.offSale] as const)
  expect(sent).toEqual({ mariadb: { versions: ["11.8"], default: "11.8", replicas: [1, 3] } })
})

test("a new installation that sells MariaDB: step 4 says it before the install, with the price that is missing", async ({ page }) => {
  await page.goto("/system/price-plans?mock-platform=engines")
  await expect(page.getByRole("heading", { name: "Price plans", exact: true })).toBeVisible()
  await page.evaluate(async ([api, mock, store]) => {
    const { apiFetch } = await import(/* @vite-ignore */ api), { mockSpec } = await import(/* @vite-ignore */ mock), { db } = await import(/* @vite-ignore */ store)
    const serviceId = db.services.find((s: { config?: { provider?: string } }) => s.config?.provider === "proxmox").id
    await apiFetch("/admin/platform/installations", { method: "POST", body: { name: "lab", serviceId, layout: "shared", spec: { ...mockSpec, databases: { engines: ["mariadb"], offer: ["mariadb"] } } } })
  }, ["/src/lib/api.ts", "/src/mocks/handlers/platform.ts", "/src/mocks/db.ts"])
  await navigate(page, "/platform")
  await expect(page.getByRole("heading", { name: "Database engines on sale" })).toBeVisible()
  await expect(page.getByRole("listitem").filter({ hasText: "databases.mariadb" })).toContainText("so they would be billed as zero")
})
