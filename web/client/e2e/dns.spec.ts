import { expect, test } from "@playwright/test"

// The records of a zone are read with GET .../records, which a member who may only read the project can do. The actions
// need the manage permission.
test("the records of a zone show without an action call", async ({ page }) => {
  await page.goto("/p/prj-aurora/dns")
  await page.getByRole("row", { name: /shop\.example\.org/ }).getByRole("button", { name: "Records" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("row", { name: /www\.shop\.example\.org/ })).toContainText("203.0.113.10")
  // The zone's own NS records have no delete button: the operator sets them.
  await expect(dialog.getByRole("button", { name: /^Delete / })).toHaveCount(1)
  const sent = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
  expect(sent.filter((c) => /^GET .*\/records$/.test(c))).toHaveLength(1)
  expect(sent.filter((c) => c.endsWith("/action"))).toHaveLength(0)
})
