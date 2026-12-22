import { expect, test, type Page } from "@playwright/test"

const hint = "PostgreSQL supports TLS, and clients that negotiate TLS by default (such as psql and common Go and Python drivers) use it with this URI. With Node.js pg, set the client's ssl option to enable TLS."

async function showConnection(page: Page) {
  await page.getByRole("row", { name: /orders-db/ }).click()
  await page.getByRole("tab", { name: "Connection" }).click()
  await page.getByRole("button", { name: "Show connection info" }).click()
  const copy = page.getByRole("button", { name: "Copy connection URI" })
  await expect(copy).toBeVisible()
  return copy
}

test("the PostgreSQL connection card explains TLS beside Copy connection URI", async ({ page }) => {
  await page.goto("/p/prj-aurora/databases")
  const copy = await showConnection(page)
  await expect(copy.locator("..").getByText(hint, { exact: true })).toBeVisible()
})

test("FerretDB offers Copy connection URI without PostgreSQL guidance", async ({ page }) => {
  await page.goto("/p/prj-aurora/databases")
  await page.evaluate(async () => {
    const path = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ path)
    const orders = db.cloud.find((r: { name: string }) => r.name === "orders-db")
    Object.assign(orders.data.database, { engine: "ferretdb", version: "2.5", port: 27017 })
  })
  await showConnection(page)
  await expect(page.getByText(/PostgreSQL supports TLS/)).toHaveCount(0)
})
