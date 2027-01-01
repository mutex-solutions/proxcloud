import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

// open shows the page on a configuration whose seller an older API stored: it took values of any type.
async function open(page: Page, company: unknown, address: unknown) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  const stored = await page.evaluate(async () => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    return db.billingConfiguration as Record<string, unknown>
  })
  const path = `/admin/billing/configuration/${stored.id}`
  const fail = { apiError: { status: 400, message: "company.uen has the wrong type (object)" } }
  const current = { ...stored, company, address }
  // The shell has already read the configuration and keeps that copy: a first save answers with the one above.
  await recordCalls(page, { "GET /admin/billing/configuration/current": current, [`PUT ${path}`]: current })
  await navigate(page, "/system/billing-configuration")
  await page.getByRole("button", { name: "Save configuration" }).click()
  await expect(page.getByLabel("Business name")).toHaveValue("Example")
  await recordCalls(page, { "GET /admin/billing/configuration/current": current, [`PUT ${path}`]: fail })
  const save = async (n: number) => {
    await page.getByRole("button", { name: "Save configuration" }).click()
    await expect.poll(() => calls(page, "PUT", path)).toHaveLength(n)
    return (await calls(page, "PUT", path))[n - 1].body
  }
  return save
}

test("a zip code and a UEN stored as numbers are saved as text", async ({ page }) => {
  const save = await open(page, { businessName: "Example", uen: 202312345 }, { country: "DE", zipCode: 10115 })
  await page.getByLabel("Configuration name").fill("Acme")
  const body = await save(1)
  expect(body.company).toEqual({ businessName: "Example", uen: "202312345" })
  expect(body.address).toEqual({ country: "DE", zipCode: "10115" })
})

// The API refuses such a value and names it. Text made of it would be printed on the invoices.
test("a seller value of another type is sent back as it is until its field is edited", async ({ page }) => {
  const company = { businessName: "Example", uen: { number: "202312345A" }, gstRegistrationNumber: [], gstRegistered: "yes", own: 1 }
  const save = await open(page, company, "10 Anson Road")
  await page.getByLabel("Configuration name").fill("Acme")
  let body = await save(1)
  expect(body.name).toBe("Acme")
  expect(body.company).toEqual(company)
  expect(body.address).toBe("10 Anson Road")
  await expect(page.getByRole("alert").filter({ hasText: "company.uen has the wrong type" })).toBeVisible()

  await expect(page.getByLabel("UEN")).toHaveValue('{"number":"202312345A"}')
  await page.getByLabel("UEN").fill("202312345A")
  await page.getByLabel("GST registration no.").fill("")
  await page.getByLabel("City").fill("Singapore")
  body = await save(2)
  expect(body.company).toEqual({ businessName: "Example", uen: "202312345A", gstRegistered: "yes", own: 1 })
  expect(body.address).toEqual({ city: "Singapore" })

  const gst = page.getByRole("switch", { name: /GST registered/ })
  await gst.click()
  expect((await save(3)).company.gstRegistered).toBe(true)
  await gst.click()
  expect((await save(4)).company).toEqual({ businessName: "Example", uen: "202312345A", own: 1 })
})
