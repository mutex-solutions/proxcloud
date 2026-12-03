// Axe accessibility matrix: every route × {light, dark}.
// No exceptions: primary buttons are near-black on Blaze Orange (5.9:1), so
// the old white-on-orange brand exception is gone.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test } from "@playwright/test"
import { routes, themes } from "./routes.ts"

for (const theme of themes) {
  for (const route of routes.filter((r) => !r.redirectsTo)) {
    test(`axe ${route.name} [${theme}]`, async ({ page }) => {
      await page.emulateMedia({ reducedMotion: "reduce" })
      await page.addInitScript((t) => localStorage.setItem("proxcloud.theme", t), theme)
      await page.goto(route.path)
      await page.waitForLoadState("networkidle")
      await page.waitForTimeout(500)

      const results = await new AxeBuilder({ page })
        .withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
        .analyze()

      const violations = results.violations.map((v) => ({
        id: v.id,
        impact: v.impact,
        nodes: v.nodes.slice(0, 5).map((n) => n.target.join(" ")),
      }))
      expect(violations).toEqual([])
    })
  }
}
