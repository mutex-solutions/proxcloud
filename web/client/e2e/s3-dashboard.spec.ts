import { expect, test, type Page } from "@playwright/test"

const dashboard = "/p/prj-aurora/dashboard"
const endpoints = (page: Page) => page.getByRole("region", { name: "Object storage connections" })

async function expectNoKeyRequests(page: Page) {
  const calls = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
  expect(calls.some((call) => call.endsWith("/resource-types"))).toBe(true)
  expect(calls.filter((call) => /\/s3-(credentials|keys)/.test(call))).toEqual([])
}

test("dashboard shows the S3 data endpoint and signing region without reading keys", async ({ page }) => {
  await page.goto(dashboard)
  await expect(endpoints(page)).toContainText("https://s3.example.com")
  await expect(endpoints(page)).toContainText("ProxCloud S3 · Region: RegionOne")
  await expect(endpoints(page)).not.toContainText("web.s3.example.com")
  await expectNoKeyRequests(page)
  await page.getByRole("link", { name: "S3 access keys" }).click()
  await expect(page.getByLabel("Endpoint", { exact: true })).toHaveValue("https://s3.example.com")
  await expect(page.getByLabel("Region", { exact: true })).toHaveValue("RegionOne")
})

test("a project with hidden object storage shows no connection details", async ({ page }) => {
  await page.goto("/p/prj-staging/dashboard")
  await expect(page.getByRole("heading", { name: "aurora-staging" })).toBeVisible()
  await expect(page.getByText("Hanoi (RegionOne)").first()).toBeVisible()
  await expect(endpoints(page)).toHaveCount(0)
  await expect(page.getByText("https://s3.example.com")).toHaveCount(0)
  await expectNoKeyRequests(page)
})
