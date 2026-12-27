import { expect, test } from "@playwright/test"
import { pricePlans } from "../src/mocks/fixtures/system.ts"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

test.beforeEach(async ({ page }) => {
  await page.goto("/clients/billing-profiles")
  await expect(page.getByRole("heading", { name: "Billing profiles", exact: true })).toBeVisible()
  await recordCalls(page, {
    "GET /admin/price-plan": [
      ...pricePlans,
      { id: "old", name: "Retired", enabled: false, accessMode: "SCOPED" },
    ],
  })
  await navigate(page, "/clients/billing-profiles/bp-0002?tab=priceplans")
})

test("only enabled scoped plans can be assigned, and assignment keeps the public rates setting", async ({ page }) => {
  await page.getByRole("button", { name: "Assign price plan" }).click()
  await page.getByRole("combobox", { name: "Price plan" }).click()
  await expect(page.getByRole("option")).toHaveText(["Enterprise reserved"])
  await page.getByRole("option", { name: "Enterprise reserved" }).click()
  await page.getByRole("button", { name: "Assign", exact: true }).click()
  await expect(page.getByRole("cell", { name: "Enterprise reserved", exact: true })).toBeVisible()
  await expect(page.getByRole("cell", { name: "Public standard" })).toBeVisible()
  expect((await calls(page, "PUT", "/admin/billing-profile/bp-0002")).map(c => c.body)).toEqual([
    { pricePlanConfig: { pricePlanIds: ["pp-0002"], includePublicPricePlans: true } },
  ])
})

test("public rates always apply without assignments and the switch preserves assigned IDs", async ({ page }) => {
  const toggle = page.getByRole("switch", { name: "Include public price plans" })
  const standard = page.getByRole("cell", { name: "Public standard" })
  await expect(toggle).toBeChecked()
  await expect(toggle).toHaveAccessibleDescription(/both public and scoped rates or off to charge only scoped rates/)
  await toggle.click()
  await expect(toggle).not.toBeChecked()
  await expect(page.getByText("Without assigned plans, enabled public plans always apply.")).toBeVisible()
  await expect(standard).toBeVisible()
  await page.getByRole("button", { name: "Assign price plan" }).click()
  await page.getByRole("combobox", { name: "Price plan" }).click()
  await page.getByRole("option", { name: "Enterprise reserved" }).click()
  await page.getByRole("button", { name: "Assign", exact: true }).click()
  await expect(standard).toHaveCount(0)
  await toggle.click()
  await expect(standard).toBeVisible()
  await toggle.click()
  await expect(standard).toHaveCount(0)
  await page.getByRole("button", { name: "Remove", exact: true }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Remove" }).click()
  await expect(standard).toBeVisible()
  await expect(toggle).not.toBeChecked()
  expect((await calls(page, "PUT", "/admin/billing-profile/bp-0002")).map(c => c.body.pricePlanConfig)).toEqual([
    { pricePlanIds: [], includePublicPricePlans: false },
    { pricePlanIds: ["pp-0002"], includePublicPricePlans: false },
    { pricePlanIds: ["pp-0002"], includePublicPricePlans: true },
    { pricePlanIds: ["pp-0002"], includePublicPricePlans: false },
    { pricePlanIds: [], includePublicPricePlans: false },
  ])
})
