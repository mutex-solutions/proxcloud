import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

const orgSso = "/p/prj-aurora/org/sso"
const guestPath = "/sso/org-3f9a1c2b7d4e"
const saveBodies = (page: Page) => page.evaluate(() => (globalThis as { __mockSsoPuts?: unknown[] }).__mockSsoPuts ?? [])
const deletes = (page: Page) => page.evaluate(() =>
  ((globalThis as { __mockCalls?: string[] }).__mockCalls ?? []).filter((c) => /^DELETE \/organizations\/[^/]+\/sso$/.test(c)),
)

test("guest settings are absent without provider support", async ({ page }) => {
  await page.goto(orgSso)
  await expect(page.getByRole("heading", { name: "Provisioning" })).toBeVisible()
  await expect(page.getByLabel("Guests from other Microsoft tenants")).toHaveCount(0)
  await page.getByLabel("Discovery URL").fill("https://idp.example.com/.well-known/openid-configuration")
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => saveBodies(page)).toHaveLength(1)
  expect((await saveBodies(page))[0]).not.toHaveProperty("guestAccess")
})

test("each guest setting saves without dropping the other settings", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 800 })
  await page.goto(`${orgSso}?guest-sso`)
  const selector = page.getByRole("combobox", { name: "Guests from other Microsoft tenants" })
  const address = page.getByRole("button", { name: "Copy Guest sign-in address" })
  const warning = page.getByText("They get an account, but see nothing until you add them.")
  const save = page.getByRole("button", { name: "Save", exact: true })
  await expect(selector).toHaveText("Not allowed")
  await page.getByRole("checkbox", { name: "aurora-staging" }).click()

  const choices = [["Only people you invite", "invited"], ["Every guest of your tenant", "all"], ["Not allowed", ""]]
  for (const [i, [option, guestAccess]] of choices.entries()) {
    await selector.click()
    await page.getByRole("option", { name: option }).click()
    if (i === 0) {
      await expect(address).toHaveCount(0)
      await expect(page.getByText(/Without .* no guest can sign in/)).toBeVisible()
    }
    await expect(warning).toHaveCount(guestAccess === "all" ? 1 : 0)
    await save.click()
    await expect.poll(() => saveBodies(page)).toHaveLength(i + 1)
    expect((await saveBodies(page))[i]).toEqual({
      protocol: "oidc", discoveryUrl: "https://login.microsoftonline.com/22222222-2222-4222-8222-222222222222/v2.0/.well-known/openid-configuration",
      clientId: "example-client", clientSecret: "", scopes: "", providerName: "Partner sign-in", defaultRole: "MEMBER",
      groupsClaim: "groups", groupRoleMap: {}, defaultProjectIds: ["prj-staging"], autoProvision: false,
      trustEmail: false, enabled: true, enforceSso: false, breakGlassSubs: [], guestAccess,
    })
    await expect(save).toBeEnabled()
    if (guestAccess) {
      await expect(address).toBeVisible()
      await expect(page.getByText(new URL(page.url()).origin + guestPath, { exact: true })).toBeVisible()
    } else {
      await expect(address).toHaveCount(0)
    }
    if (guestAccess === "all") {
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(375)
      expect((await new AxeBuilder({ page }).include('[data-slot="card"]:has(#sso-guests)').withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()).violations).toEqual([])
    }
  }
})

test("removing SSO with guests warns first and only non-guest owners can keep password access", async ({ page }) => {
  await page.goto(`${orgSso}?guest-sso&guest-member`)
  await expect(page.getByRole("checkbox", { name: "dev@example.com" })).toBeVisible()
  await expect(page.getByRole("checkbox", { name: "pat@example.net" })).toHaveCount(0)
  const remove = page.getByRole("button", { name: "Remove single sign-on", exact: true })
  await remove.click()
  const dialog = page.getByRole("dialog", { name: "Remove single sign-on?" })
  await expect(dialog).toContainText("1 guest loses access to this organization and their API tokens.")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(dialog).toBeHidden()
  expect(await deletes(page)).toEqual([])
  await remove.click()
  await dialog.getByRole("button", { name: "Remove", exact: true }).click()
  await expect.poll(() => deletes(page)).toHaveLength(1)
  await expect(remove).toBeHidden()
})

test("removing SSO without guests needs no confirmation", async ({ page }) => {
  await page.goto(`${orgSso}?guest-sso`)
  await page.getByRole("button", { name: "Remove single sign-on" }).click()
  await expect.poll(() => deletes(page)).toHaveLength(1)
  await expect(page.getByRole("dialog")).toHaveCount(0)
})

test("guests are marked and can find their next sign-in address", async ({ page }) => {
  await page.goto("/p/prj-aurora/org/members?guest-member")
  await expect(page.getByTitle("Account of another Microsoft tenant")).toHaveText("Guest")
  await page.goto("/p/prj-aurora/account?guest-member")
  const address = new URL(page.url()).origin + guestPath
  await expect(page.getByText("Sign in as a guest", { exact: true })).toBeVisible()
  await expect(page.getByText(address, { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "Copy guest sign-in address" })).toBeVisible()
  await page.goto("/join-organization?invite-token=tok-guest&guest-member")
  await expect(page.getByText("Keep this address for your next visit.")).toHaveCount(0)
  await page.getByRole("button", { name: "Accept invite" }).click()
  await expect(page.getByText("Keep this address for your next visit.")).toBeVisible()
  await expect(page.getByText(address, { exact: true })).toBeVisible()
})
