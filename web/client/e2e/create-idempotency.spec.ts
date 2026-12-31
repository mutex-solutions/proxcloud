import { expect, test, type Page } from "@playwright/test"

// Create pressed again after a lost answer must not make, and bill, a second database or cluster. The mock lists what
// each create carried in __mockCreates and answers the next ones with the statuses in __mockCreateAnswers.
type Hooks = { __mockCreates?: { key?: string; name?: string }[]; __mockCreateAnswers?: number[] }

const creates = (page: Page) => page.evaluate(() => (globalThis as Hooks).__mockCreates ?? [])

for (const { kind, path, open } of [
  { kind: "Database", path: "databases", open: "Create database" },
  { kind: "Cluster", path: "kubernetes", open: "Create cluster" },
]) {
  test(`${kind}: a create sent again carries the same Idempotency-Key, a changed form a new one`, async ({ page }) => {
    await page.goto(`/p/prj-aurora/${path}`)
    await page.getByRole("button", { name: open, exact: true }).first().click()
    const dialog = page.getByRole("dialog")
    const name = dialog.getByLabel("Name", { exact: true }).first()
    const submit = dialog.getByRole("button", { name: open, exact: true })
    if (kind === "Cluster") {
      await dialog.getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
      await page.getByRole("option").filter({ hasNot: page.locator("[data-disabled]") }).first().click()
    }
    await page.evaluate(() => { (globalThis as Hooks).__mockCreateAnswers = [504, 504, 504, 409] })
    for (const [i, typed] of ["orders-1", "orders-1", "orders-2"].entries()) {
      await name.fill(typed)
      await submit.click()
      await expect.poll(async () => (await creates(page)).length).toBe(i + 1)
      await expect(submit).toBeEnabled()
    }
    const [first, second, third] = await creates(page)
    expect(first.key).toBeTruthy()
    expect(second.key).toBe(first.key)
    expect(third.key).toBeTruthy()
    expect(third.key).not.toBe(first.key)

    // The first try still runs: the form closes and says so.
    await submit.click()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByText(`${kind} "orders-2" is still being created`)).toBeVisible()
    expect((await creates(page))[3].key).toBe(third.key)
  })
}
