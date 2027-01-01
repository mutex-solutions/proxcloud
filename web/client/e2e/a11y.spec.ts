// Axe accessibility matrix: every route × {light, dark}.
// No exceptions: primary buttons are near-black on Blaze Orange (5.9:1), so
// the old white-on-orange brand exception is gone.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test } from "@playwright/test"
import { routes, themes } from "./routes.ts"

for (const theme of themes) {
  test(`axe network connections and consent at 360 px [${theme}]`, async ({ page }) => {
    await page.setViewportSize({ width: 360, height: 800 })
    await page.emulateMedia({ reducedMotion: "reduce" })
    await page.addInitScript((t) => {
      localStorage.setItem("proxcloud.theme", t)
      Object.assign(globalThis, { __mockNetworkPeering: { items: [] } })
    }, theme)
    await page.goto("/p/prj-aurora/networks/res-network-001?tab=connections")
    const connect = page.getByRole("button", { name: "Connect a network" })
    await expect(connect).toBeVisible()
    const analyze = () => new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
    expect((await analyze()).violations).toEqual([])
    await connect.click()
    const dialog = page.getByRole("dialog")
    await dialog.getByRole("radio", { name: "A network in another project" }).check()
    await expect(dialog.getByText("What is open at once")).toBeVisible()
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    expect((await analyze()).violations).toEqual([])
    await page.keyboard.press("Escape")
    await expect(connect).toBeFocused()
  })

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
