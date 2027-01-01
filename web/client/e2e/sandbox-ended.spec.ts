import { expect, test } from "@playwright/test"

// A sandbox that ended before its time stays in the list for a few minutes with the reason; only a delete is left.
for (const width of [1280, 390]) {
  test(`a sandbox over its disk limit shows its end and the reason [${width}px]`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 })
    await page.addInitScript(() => Object.assign(globalThis, { __mockEndedSandbox: true }))
    await page.goto("/p/prj-aurora/sandboxes")
    const list = page.getByRole("tabpanel", { name: "Sandboxes" })
    await expect(list).toContainText("filled-up")
    await expect(list).toContainText("ended")
    await expect(list).toContainText("it wrote more than the 10 GiB of disk a sandbox may use")
    await list.getByRole("button", { name: "Actions for filled-up", exact: true }).click()
    for (const name of ["Run command", "Logs", "Outbound rules", "Extend by 1 hour"]) {
      await expect(page.getByRole("menuitem", { name, exact: true })).toBeDisabled()
    }
    await page.getByRole("menuitem", { name: "Delete", exact: true }).click()
    await page.getByRole("dialog").getByRole("button", { name: "Delete", exact: true }).click()
    await expect(page.getByText("filled-up")).toHaveCount(0)
  })
}
