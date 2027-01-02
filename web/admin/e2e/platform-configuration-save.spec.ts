import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

async function open(page: Page) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page)
  await navigate(page, "/system/configuration")
  await expect(page.getByLabel("Brand name")).toBeVisible()
}

const save = (page: Page) => page.getByRole("button", { name: "Save platform configuration" })

test("a save of the logo leaves the switches alone that another operator changed meanwhile", async ({ page }) => {
  await open(page)
  // Another operator switches them while this form is open.
  await page.evaluate(async () => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    const c = db.platformConfiguration
    db.platformConfiguration = { ...c, access: { grants: true, workloadIdentity: true }, branding: { ...c.branding, showVersion: false } }
  })
  await page.getByLabel("Logo").fill("/brand/new.svg")
  await save(page).click()
  await expect(page.getByText("Platform configuration saved")).toBeVisible()
  const [put] = await calls(page, "PUT", /^\/admin\/platform-configuration\/[^/]+$/)
  expect(JSON.parse(JSON.stringify(put.body)).access).toEqual({})
  expect(JSON.parse(JSON.stringify(put.body)).branding).not.toHaveProperty("showVersion")
  expect(put.body.branding.logo).toBe("/brand/new.svg")
  // The page shows what the site has now, and a switch that is touched is sent.
  await expect(page.getByRole("switch", { name: "Workload identity" })).toBeChecked()
  await expect(page.getByRole("switch", { name: "Show the version to customers" })).not.toBeChecked()
  await page.getByRole("switch", { name: "Workload identity" }).click()
  await save(page).click()
  await expect.poll(() => calls(page, "PUT", /^\/admin\/platform-configuration\/[^/]+$/)).toHaveLength(2)
  const [, second] = await calls(page, "PUT", /^\/admin\/platform-configuration\/[^/]+$/)
  expect(JSON.parse(JSON.stringify(second.body)).access).toEqual({ workloadIdentity: false })
})

for (const [name, id] of [["Project provisioning quota", "pc-limit"], ["Organization provisioning quota", "pc-org-limit"]]) {
  test(`${name}: a limit that is no whole number is not saved`, async ({ page }) => {
    await open(page)
    const on = page.getByRole("switch", { name })
    if ((await on.getAttribute("aria-checked")) !== "true") await on.click()
    for (const bad of ["2.5", "-1", ""]) {
      await page.locator(`#${id}`).fill(bad)
      await expect(page.getByText("Enter a whole number, 0 or more.")).toBeVisible()
      await expect(save(page)).toBeDisabled()
    }
    await page.locator(`#${id}`).fill("3")
    await expect(save(page)).toBeEnabled()
  })
}

test("a fraction that is stored already is shown and can be corrected", async ({ page }) => {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await page.evaluate(async () => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    const half = { enabled: false, limit: 2.5 }
    db.platformConfiguration = { ...db.platformConfiguration, projectProvisioningQuota: half, organizationProvisioningQuota: half }
  })
  await recordCalls(page)
  await navigate(page, "/system/configuration")
  await expect(page.getByText("Enter a whole number, 0 or more.")).toHaveCount(2)
  await expect(save(page)).toBeDisabled()
  for (const id of ["pc-limit", "pc-org-limit"]) {
    await expect(page.locator(`#${id}`)).toHaveValue("2.5")
    await page.locator(`#${id}`).fill("3")
  }
  await save(page).click()
  await expect(page.getByText("Platform configuration saved")).toBeVisible()
  const [put] = await calls(page, "PUT", /^\/admin\/platform-configuration\/[^/]+$/)
  expect(put.body.projectProvisioningQuota).toEqual({ enabled: false, limit: 3 })
  expect(put.body.organizationProvisioningQuota).toEqual({ enabled: false, limit: 3 })
})
