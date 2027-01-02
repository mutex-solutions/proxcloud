import { expect, test } from "@playwright/test"

test("switching projects drops the open secret and keeps each project's token list separate", async ({ page }) => {
  // Stay in the same app: a reload would clear the dialog and the mock store by itself.
  const switchTo = (pid: string) => page.evaluate((next) => {
    history.pushState({}, "", `/p/${next}/org/members`)
    window.dispatchEvent(new PopStateEvent("popstate"))
  }, pid)
  await page.goto("/p/prj-aurora/org/members")
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await page.getByRole("button", { name: "New access token" }).click()
  await page.getByLabel("Name", { exact: true }).fill("inventory")
  await page.getByRole("button", { name: "Create token" }).click()
  const secret = await page.getByLabel("Access token", { exact: true }).inputValue()
  expect(secret).toMatch(/^pct_[0-9a-f]{40}$/)

  // Wait for the first list refresh: the empty state from before creation is not the other project's answer.
  const hint = page.getByText(`${secret.slice(0, 8)}…${secret.slice(-4)}`)
  await expect(hint).toBeVisible()
  await switchTo("prj-staging")
  await expect(page.getByRole("button", { name: "aurora-staging" })).toBeVisible()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByText("No access tokens", { exact: true })).toBeVisible()
  expect(await page.content()).not.toContain(secret)
  await switchTo("prj-aurora")
  await expect(page.getByRole("button", { name: "aurora-production" })).toBeVisible()
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(hint).toBeVisible()
  expect(await page.content()).not.toContain(secret)
  await page.getByRole("button", { name: /Revoke inventory/ }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Revoke", exact: true }).click()
  await expect(page.getByText("No access tokens", { exact: true })).toBeVisible()
})
