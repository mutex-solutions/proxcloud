import { expect, test } from "@playwright/test"
import { calls, recordCalls } from "../e2e/mock-calls.ts"

const plan = "/admin/price-plan/pp-0002"

test("disable and delete an assigned plan only after seeing the profile count and confirming", async ({ page }) => {
  await page.goto("/system/price-plans")
  const toggle = page.getByRole("switch", { name: "Enable Enterprise reserved" })
  await expect(toggle).toBeChecked()
  await recordCalls(page)
  const prompts: string[] = []
  page.on("dialog", async (d) => {
    prompts.push(d.message())
    if (prompts.length === 1) await d.dismiss()
    else await d.accept()
  })

  await toggle.click()
  await expect.poll(() => prompts).toHaveLength(1)
  expect(prompts[0]).toContain("1 billing profile")
  await expect(toggle).toBeChecked()
  expect(await calls(page, "PUT", plan)).toHaveLength(1)

  await toggle.click()
  await expect(toggle).not.toBeChecked()
  const change = { name: "Enterprise reserved", enabled: false, accessMode: "SCOPED", serviceProviders: [{ serviceId: "svc-proxmox-01" }] }
  expect((await calls(page, "PUT", plan)).map(c => c.body)).toEqual([change, change, { ...change, confirm: true }])

  await page.getByRole("row").filter({ hasText: "Enterprise reserved" }).getByRole("button", { name: "Price plan actions" }).click()
  await page.getByRole("menuitem", { name: "Delete" }).click()
  await page.getByRole("button", { name: "Delete price plan" }).click()
  await expect(page.getByText("Price plan deleted", { exact: true })).toBeVisible()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await expect(toggle).toHaveCount(0)
  expect(prompts).toHaveLength(3)
  expect(prompts[2]).toContain("1 billing profile")
  expect((await calls(page, "DELETE", plan)).map(c => c.body)).toEqual([undefined, { confirm: true }])
})

test("other price plan conflicts do not offer confirmation", async ({ page }) => {
  await page.goto("/system/price-plans")
  const toggle = page.getByRole("switch", { name: "Enable Enterprise reserved" })
  await expect(toggle).toBeChecked()
  const message = "The registry already has a price."
  await recordCalls(page, { [`PUT ${plan}`]: { apiError: { status: 409, message } } })
  page.once("dialog", (d) => d.accept())
  await toggle.click()
  await expect(page.getByText(message)).toBeVisible()
  expect(await calls(page, "PUT", plan)).toHaveLength(1)
})
