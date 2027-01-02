import { expect, test, type Page } from "@playwright/test"

const members = "/p/prj-aurora/org/members"
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const accounts = (page: Page) => page.getByRole("tab", { name: "Service accounts" })

for (const width of [1280, 360]) {
  test(`manage service accounts and their tokens at ${width}px`, async ({ page, context }) => {
    await page.setViewportSize({ width, height: 700 })
    await context.grantPermissions(["clipboard-read", "clipboard-write"])
    await page.goto(members)
    await accounts(page).click()
    await expect(page.getByText(/keeps working when its creator leaves/)).toBeVisible()
    await expect(page.getByText(/project moved to another organization/i)).toBeVisible()
    await button(page, "New service account").click()
    const dialog = page.getByRole("dialog")
    await page.getByLabel("Name", { exact: true }).fill("  deployer  ")
    await dialog.getByRole("radio", { name: /^Manage/ }).check()
    await button(page, "Create account").click()
    await expect(page.getByText("deployer", { exact: true })).toBeVisible()
    await expect(page.getByText("manage", { exact: true })).toBeVisible()
    await expect(page.getByRole("tabpanel").getByText("dev@example.com", { exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    const tokens = page.getByRole("link", { name: "Tokens for deployer" })
    await tokens.click()
    await button(page, "New access token").click()
    await expect(dialog).toContainText("deployer")
    await page.getByLabel("Name", { exact: true }).fill("nightly")
    await expect(dialog.getByRole("radio", { name: /^Full/ })).toHaveCount(0)
    await dialog.getByRole("radio", { name: /^Manage/ }).check()
    await page.getByLabel("Expires after").click()
    await page.getByRole("option", { name: "Choose a date" }).click()
    await page.getByLabel("Expiry date", { exact: false }).fill(new Date(Date.now() + 86400_000).toISOString().slice(0, 10))
    await button(page, "Create token").click()
    const secret = await page.getByLabel("Access token", { exact: true }).inputValue()
    expect(secret).toMatch(/^pct_[0-9a-f]{40}$/)
    await button(page, "Copy access token").click()
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(secret)
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    await button(page, "Done").click()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByText("Expires soon")).toBeVisible()
    await expect(page.getByText(`${secret.slice(0, 8)}…${secret.slice(-4)}`)).toBeVisible()
    expect(await page.content()).not.toContain(secret)
    expect(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))).not.toContain(secret)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.getByRole("tab", { name: "Access tokens" }).click()
    await expect(page.getByText("No access tokens")).toBeVisible()
    await expect(page).not.toHaveURL(/serviceAccount=/)
    await accounts(page).click()
    await tokens.click()
    await page.getByRole("button", { name: /Revoke nightly/ }).click()
    await button(page, "Revoke").click()
    await expect(page.getByText("No access tokens")).toBeVisible()

    await button(page, "New access token").click()
    await page.getByLabel("Name", { exact: true }).fill("replacement")
    await button(page, "Create token").click()
    await button(page, "Done").click()
    await expect(page.getByText("replacement", { exact: true })).toBeVisible()
    await button(page, "All service accounts").click()
    const change = async (action: string) => {
      await button(page, "Actions for deployer").click()
      await page.getByRole("menuitem", { name: action }).click()
    }
    await change("Switch off")
    await expect(dialog).toContainText(/revokes all.*tokens immediately/)
    await button(page, "Cancel").click()
    await change("Switch off")
    await button(page, "Switch off").click()
    await expect(page.getByText("Off", { exact: true })).toBeVisible()
    await tokens.click()
    await expect(button(page, "New access token")).toBeDisabled()
    await button(page, "All service accounts").click()
    await change("Switch on")
    await button(page, "Switch on").click()
    await expect(page.locator('tr, [data-slot="data-table-card"]').filter({ has: tokens }).getByText("On", { exact: true })).toBeVisible()
    await tokens.click()
    await expect(button(page, "New access token")).toBeEnabled()
    await expect(page.getByText("No access tokens")).toBeVisible()
    await button(page, "All service accounts").click()
    await change("Delete")
    await button(page, "Delete").click()
    await expect(tokens).toHaveCount(0)
  })
}

type Mock = { __mockFail?: (call: string) => number | undefined; __mockFailMessage?: string }

test("a failed check does not block removal or leave a previous member’s links", async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 640 })
  await page.goto(members)
  await accounts(page).click()
  await button(page, "New service account").click()
  await page.getByLabel("Name", { exact: true }).fill("inventory")
  await button(page, "Create account").click()
  await page.getByRole("link", { name: "Tokens for inventory" }).click()
  await button(page, "New access token").click()
  await page.getByLabel("Name", { exact: true }).fill("nightly")
  // A failed list refresh must not discard the one-time response to a successful create.
  await page.evaluate(() => {
    (globalThis as Mock).__mockFail = (call) => call.startsWith("GET ") && call.endsWith("/access-tokens") ? 503 : undefined
  })
  await button(page, "Create token").click()
  await expect(page.getByText(/Could not load access tokens/)).toBeVisible()
  await expect(page.getByLabel("Access token", { exact: true })).toHaveValue(/^pct_/)
  await button(page, "Done").click()
  await page.getByRole("tab", { name: "Members" }).click()
  const remove = async (email: string) => {
    const actions = button(page, `Actions for ${email}`)
    await expect(actions).toHaveCount(2)
    // A role that is still being saved closes the menu once.
    await expect(async () => {
      await actions.last().click({ timeout: 2_000 })
      await page.getByRole("menuitem", { name: "Remove" }).click({ timeout: 2_000 })
    }).toPass()
  }
  // An owner of the project is made a member before they can be removed.
  await page.getByLabel("Project role for dev@example.com").click()
  await page.getByRole("option", { name: "Member" }).click()
  await expect(page.getByLabel("Project role for dev@example.com")).toHaveText("Member")
  await remove("dev@example.com")
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("link", { name: /inventory/ })).toBeVisible()
  expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
  await button(page, "Cancel").click()
  await page.evaluate(() => {
    const mock = globalThis as Mock
    mock.__mockFail = (call) => call.endsWith("?tokenMadeBy=user-alice") ? 503 : undefined
    mock.__mockFailMessage = "Try again later."
  })
  await remove("alice@example.com")
  await expect(dialog.getByRole("alert")).toContainText("Try again later.")
  await expect(dialog.getByRole("link")).toHaveCount(0)
  await button(page, "Remove from project").click()
  await expect(dialog).toHaveCount(0)
  await expect(button(page, "Actions for alice@example.com")).toHaveCount(1)
})

test("retry a 503, show a refused write and hide cached accounts after a refused list", async ({ page }) => {
  await page.addInitScript(() => {
    const mock = globalThis as Mock
    mock.__mockFail = (call) => call.endsWith("/service-accounts") ? 503 : undefined
    mock.__mockFailMessage = "Try again later."
  })
  await page.goto(members)
  await expect(page.getByRole("alert")).toContainText("Could not load service accounts: Try again later.")
  await page.evaluate(() => {
    const mock = globalThis as Mock
    mock.__mockFail = (call) => call.startsWith("POST ") && call.endsWith("/service-accounts") ? 403 : undefined
    mock.__mockFailMessage = "The operator has disabled new service accounts."
  })
  await button(page, "Retry").click()
  await accounts(page).click()
  await expect(page.getByText("Old inventory")).toBeVisible()
  await button(page, "New service account").click()
  await page.getByLabel("Name", { exact: true }).fill("nightly")
  await button(page, "Create account").click()
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("The operator has disabled new service accounts.")
  await page.evaluate(() => {
    (globalThis as Mock).__mockFail = (call) => call.startsWith("GET ") && call.endsWith("/service-accounts") ? 403 : undefined
  })
  await button(page, "Create account").click()
  await expect(page.getByRole("heading", { name: "Members", exact: true })).toBeVisible()
  await expect(accounts(page)).toHaveCount(0)
  await expect(page.getByText("Old inventory")).toHaveCount(0)
})

test("the project token guide explains independent accounts and revocation", async ({ page }) => {
  await page.goto("/docs/guides/project-access-tokens#run-a-job-as-a-service-account")
  await expect(page.getByRole("heading", { name: "Run a job as a service account" })).toBeVisible()
  await expect(page.getByText(/It keeps working when its creator/)).toBeVisible()
  await expect(page.getByText(/This revokes the account’s credentials/)).toBeVisible()
  await expect(page.getByRole("heading", { name: "Without a stored key" })).toBeVisible()
})
