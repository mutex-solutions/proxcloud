import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

// The outbound rules of a sandbox from the console: the form block of the create dialog, the row, and a replace on
// the running sandbox. Against the mock app.

async function axeDialog(page: Page) {
  const dialog = page.getByRole("dialog")
  await expect(dialog).toBeVisible()
  const results = await new AxeBuilder({ page })
    .include('[role="dialog"]')
    // The white-on-brand primary button is the one documented contrast exception (e2e/a11y.spec.ts): excluded by
    // node, never by switching the rule off.
    .exclude('button[class*="bg-primary"]')
    .withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
    .analyze()
  expect(results.violations.map((item) => ({ id: item.id, impact: item.impact, nodes: item.nodes.map((node) => node.target) }))).toEqual([])
  expect(await dialog.evaluate((node) => node.scrollWidth - node.clientWidth)).toBeLessThanOrEqual(1)
}

async function choose(page: Page, box: string, option: string) {
  await page.getByRole("dialog").getByRole("combobox", { name: box }).click()
  await page.getByRole("option", { name: option, exact: true }).click()
}

for (const theme of ["light", "dark"]) {
  for (const width of [1280, 390]) {
    test(`a sandbox's outbound rules are set at create, shown on the row and replaced [${theme}, ${width}px]`, async ({ page }) => {
      await page.setViewportSize({ width, height: width === 390 ? 844 : 900 })
      await page.emulateMedia({ reducedMotion: "reduce" })
      await page.addInitScript((value) => localStorage.setItem("proxcloud.theme", value), theme)
      await page.goto("/p/prj-aurora/sandboxes")

      // Create with an allow list.
      await page.getByRole("button", { name: "New sandbox" }).first().click()
      const dialog = page.getByRole("dialog")
      await choose(page, "Template", "base")
      await dialog.getByLabel("Name (optional)").fill("allow-listed")
      // The default is the open internet, with no warning text and no list to fill.
      await expect(dialog.getByRole("combobox", { name: "Outbound traffic" })).toContainText("Open internet")
      await expect(dialog.getByLabel("Allowed destinations")).toHaveCount(0)
      await choose(page, "Outbound traffic", "Only the destinations I list")
      // An allow list with nothing in it cannot be sent: that is "No internet", which has its own choice.
      await expect(dialog.getByRole("button", { name: "Start sandbox" })).toBeDisabled()
      await dialog.getByLabel("Allowed destinations").fill("203.0.113.10\napi.example.com")
      await expect(dialog).toContainText("does not stop data from leaving through DNS")
      await axeDialog(page)
      await dialog.getByRole("button", { name: "Start sandbox" }).click()
      await expect(dialog).not.toBeVisible()
      // A table row on a wide screen, a card on a phone: the list is read as a whole.
      const list = page.getByRole("tabpanel", { name: "Sandboxes" })
      await expect(list).toContainText("allow-listed")
      await expect(list).toContainText("Allow list (2)")

      // The rules dialog shows what is in force, then replaces it with "No internet".
      await list.getByRole("button", { name: "Actions for allow-listed", exact: true }).click()
      await page.getByRole("menuitem", { name: "Outbound rules", exact: true }).click()
      await expect(dialog).toContainText("203.0.113.10, api.example.com")
      await expect(dialog.getByLabel("Allowed destinations")).toHaveValue("203.0.113.10\napi.example.com")
      await axeDialog(page)
      await choose(page, "Outbound traffic", "No internet")
      await expect(dialog).toContainText("The sandbox reaches nothing outside.")
      await axeDialog(page)
      await dialog.getByRole("button", { name: "Replace rules" }).click()
      await expect(dialog).not.toBeVisible()
      await expect(list).toContainText("No internet")
      await expect(list).not.toContainText("Allow list (2)")

      // A create that touches nothing of the block stays the open internet.
      await page.getByRole("button", { name: "New sandbox" }).first().click()
      await choose(page, "Template", "base")
      await dialog.getByLabel("Name (optional)").fill("plain")
      await dialog.getByRole("button", { name: "Start sandbox" }).click()
      await expect(dialog).not.toBeVisible()
      await expect(list).toContainText("plain")
      await expect(list).toContainText("Open internet")
      await expect(list).toContainText("No internet")
      expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)
    })
  }
}
