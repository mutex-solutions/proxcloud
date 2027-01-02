// Axe accessibility matrix: every route × {light, dark}.
// No exceptions: primary buttons are near-black on Blaze Orange (5.9:1), so
// the old white-on-orange brand exception is gone.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { routes, themes } from "./routes.ts"

async function expectNoViolations(page: Page) {
  const results = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
    .analyze()

  const violations = results.violations.map((v) => ({
    id: v.id,
    impact: v.impact,
    nodes: v.nodes.slice(0, 5).map((n) => n.target.join(" ")),
  }))
  expect(violations).toEqual([])
}

for (const theme of themes) {
  for (const route of routes.filter((r) => !r.redirectsTo)) {
    test(`axe ${route.name} [${theme}]`, async ({ page }) => {
      await page.emulateMedia({ reducedMotion: "reduce" })
      await page.addInitScript((t) => localStorage.setItem("proxcloud.theme", t), theme)
      await page.goto(route.path)
      await page.waitForLoadState("networkidle")
      await page.waitForTimeout(500)

      await expectNoViolations(page)
    })
  }

  test(`axe dialog for outgoing mail [${theme}]`, async ({ page }) => {
    await page.emulateMedia({ reducedMotion: "reduce" })
    await page.addInitScript((t) => localStorage.setItem("proxcloud.theme", t), theme)
    await page.goto("/system/apps")
    await page.getByRole("button", { name: "Allow example.org" }).click()
    await expect(page.getByRole("dialog")).toBeVisible()
    await page.waitForTimeout(500)
    await expectNoViolations(page)
  })
}
