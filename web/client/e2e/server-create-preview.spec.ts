import { expect, test } from "@playwright/test"

// What Create server shows before anything is sent: the request body with the password masked, and a monthly price
// on each flavor the price preview rates.

test("the request preview and its Copy button mask the password", async ({ page }) => {
  // The page's own clipboard, so the copied text can be read back on any worker.
  await page.addInitScript(() => {
    const copied: string[] = []
    Object.assign(globalThis, { __copied: copied })
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText: async (text: string) => void copied.push(text) },
    })
  })
  const secret = "Hunter2-only-in-the-create"
  await page.goto("/p/prj-aurora/servers/new")
  await page.getByRole("button", { name: /Ubuntu 24\.04/ }).click()
  await page.getByRole("button", { name: /m1\.small/ }).click()
  await page.getByRole("button", { name: "Password", exact: true }).click()
  await page.getByLabel("Password", { exact: true }).fill(secret)

  const preview = page.locator("pre", { hasText: '"type": "SERVER"' })
  await expect(preview).toContainText('"adminPass": "••••••••"')
  await expect(preview).not.toContainText(secret)

  await page.getByRole("button", { name: "Copy request body" }).click()
  await expect.poll(() => page.evaluate(() => (globalThis as { __copied?: string[] }).__copied?.length)).toBe(1)
  const copied = await page.evaluate(() => (globalThis as { __copied?: string[] }).__copied?.[0] ?? "")
  expect(copied).toContain('"adminPass": "••••••••"')
  expect(copied).not.toContain(secret)
})

test("a flavor the plans rate at zero shows no price, not $0.00", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockPrices: { "flavor:flv-medium": 0 } }))
  await page.goto("/p/prj-aurora/servers/new")
  await page.getByRole("button", { name: /Ubuntu 24\.04/ }).click()

  // One preview rates every flavor: once m1.small shows its price, m1.medium's answer is in too.
  await expect(page.getByRole("button", { name: /m1\.small/ })).toContainText("$11.00 /mo")
  const medium = page.getByRole("button", { name: /m1\.medium/ })
  await expect(medium).toContainText("2 vCPU")
  await expect(medium).not.toContainText("$")
  await expect(medium).not.toContainText("/mo")
})
