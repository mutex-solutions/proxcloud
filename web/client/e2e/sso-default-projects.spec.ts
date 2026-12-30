import { expect, test } from "@playwright/test"

// Organization > Single sign-on: the projects people added on first sign-in also join. The save
// sends defaultProjectIds, and the page shows the stored list when opened again.
type Hooks = { __mockSsoPuts?: { defaultProjectIds?: string[] }[] }

test("default projects are sent with the save and shown again", async ({ page }) => {
  await page.goto("/p/prj-aurora/org/sso")
  const projects = page.getByRole("group", { name: "Default projects" })
  await expect(projects.getByText("People added on first sign-in also join these projects as Member")).toBeVisible()
  await projects.getByRole("checkbox", { name: "aurora-staging" }).click()

  await page.getByLabel("Discovery URL").fill("https://idp.example.com/.well-known/openid-configuration")
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => page.evaluate(() => (globalThis as Hooks).__mockSsoPuts?.length ?? 0)).toBe(1)
  const [body] = await page.evaluate(() => (globalThis as Hooks).__mockSsoPuts ?? [])
  expect(body.defaultProjectIds).toEqual(["prj-staging"])

  // Away and back inside the app (a reload would reset the mock): the form starts from what was stored.
  await page.getByRole("link", { name: "Members" }).click()
  await expect(page).toHaveURL(/\/org\/members$/)
  await page.getByRole("link", { name: "Single sign-on" }).click()
  // Saved, the provider's source is fixed: another one needs a new provider.
  for (const field of ["Protocol", "Discovery URL", "Client ID"]) await expect(page.getByLabel(field)).toBeDisabled()
  await expect(page.getByLabel("Client secret")).toBeEnabled()
  const again = page.getByRole("group", { name: "Default projects" })
  await expect(again.getByRole("checkbox", { name: "aurora-staging" })).toBeChecked()
  await expect(again.getByRole("checkbox", { name: "aurora-production" })).not.toBeChecked()
})
