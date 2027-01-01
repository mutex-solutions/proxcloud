import { expect, test, type Page } from "@playwright/test"

// Organization > Members > Groups, on the mock (src/mocks/handlers/people.ts).
const groups = "/p/prj-aurora/org/members?tab=groups"
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const row = (page: Page, text: string) => page.getByRole("row").filter({ hasText: text })
const menu = async (page: Page, group: string, item: string) => {
  await button(page, `Actions for the group ${group}`).click()
  await page.getByRole("menuitem", { name: item }).click()
  await expect(page.getByRole("menu")).toHaveCount(0)
}

test("make a group, put people in, rename and delete it", async ({ page }) => {
  await page.goto(groups)
  await button(page, "New group").click()
  const dialog = page.getByRole("dialog")
  await page.getByLabel("Name", { exact: true }).fill("operations")
  await button(page, "Create group").click()
  await expect(dialog.getByRole("alert")).toContainText("A group with this name exists already.")
  // Without a configured provider there is nothing to fill a group from.
  await expect(page.getByLabel("Filled by the provider group")).toHaveCount(0)
  await page.getByLabel("Name", { exact: true }).fill("Support")
  await button(page, "Create group").click()
  await expect(dialog).toHaveCount(0)

  await button(page, "People in Support").click()
  await expect(page.getByText("Nobody in this group")).toBeVisible()
  await page.getByLabel("Add a person").click()
  await expect(page.getByRole("option", { name: "dev@example.com" })).toHaveCount(0) // nobody adds themselves
  await page.getByRole("option", { name: "bob@example.com" }).click()
  await button(page, "Add to group").click()
  await expect(row(page, "Bob Example")).toBeVisible()
  await button(page, "All groups").click()
  await expect(row(page, "Support").getByRole("cell").nth(1)).toHaveText("1")

  await menu(page, "Support", "Change")
  await page.getByLabel("Name", { exact: true }).fill("Helpdesk")
  await button(page, "Save").click()
  await expect(row(page, "Helpdesk")).toBeVisible()
  await button(page, "People in Helpdesk").click()
  await button(page, "Remove bob@example.com from the group").click()
  await button(page, "Remove").click()
  await expect(page.getByText("Nobody in this group")).toBeVisible()
  await button(page, "All groups").click()

  // For somebody who gives access at a project and does not see the groups.
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"])
  await menu(page, "Operations", "Copy group ID")
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe("grp_ops")

  await menu(page, "Operations", "Delete")
  await expect(dialog).toContainText("goes with 1 access grant")
  await button(page, "Delete group").click()
  await expect(row(page, "Operations")).toHaveCount(0)
  // Its access went with it.
  await page.getByRole("tab", { name: "Access", exact: true }).click()
  await expect(row(page, "Bob Example")).toBeVisible()
  await expect(row(page, "Operations")).toHaveCount(0)
})

test("a group that the provider fills shows sign-ins and takes nobody by hand", async ({ page }) => {
  await page.goto(groups)
  await expect(row(page, "Field technicians")).toContainText("Filled by the provider group field-tech")
  await button(page, "People in Field technicians").click()
  await expect(row(page, "Bob Example")).toContainText("Lapsed")
  await expect(row(page, "Alice Example")).not.toContainText("Lapsed")
  await expect(page.getByText(/“Lapsed” is normal/)).toBeVisible()
  await expect(page.getByLabel("Add a person")).toHaveCount(0)
  await expect(page.getByRole("button", { name: /^Remove/ })).toHaveCount(0)
  await button(page, "All groups").click()

  // A new name alone leaves the mapping, and with it the people, alone.
  await menu(page, "Field technicians", "Change")
  await page.getByLabel("Name", { exact: true }).fill("Technicians")
  await button(page, "Save").click()
  await expect(row(page, "Technicians").getByRole("cell").nth(1)).toHaveText("2")
  await menu(page, "Technicians", "Change")
  await page.getByLabel("Filled by the provider group").fill("")
  await expect(page.getByText("Saving this takes everybody out of the group first.")).toBeVisible()
  await button(page, "Save").click()
  await expect(row(page, "Technicians").getByRole("cell").nth(1)).toHaveText("0")
  await button(page, "People in Technicians").click()
  await expect(page.getByLabel("Add a person")).toBeVisible()
})

const configureProvider = async (page: Page) => {
  await page.goto("/p/prj-aurora/org/sso")
  await page.getByLabel("Discovery URL").fill("https://idp.example.com/.well-known/openid-configuration")
  await button(page, "Save").click()
  await expect(page.getByLabel("Discovery URL")).toBeDisabled()
}

test("with a configured provider a new group can be filled by it", async ({ page }) => {
  await configureProvider(page)
  await page.getByRole("link", { name: "Members" }).click()
  await page.getByRole("tab", { name: "Groups" }).click()
  await button(page, "New group").click()
  await page.getByLabel("Name", { exact: true }).fill("Developers")
  await page.getByLabel("Filled by the provider group").fill("dev-team")
  // The provider is removed while the form is open: the API refuses, and the form says why.
  await page.evaluate(() => Object.assign(globalThis, {
    __mockFail: (call: string) => call === "POST /organizations/org-acme/groups" ? 409 : undefined, __mockFailMessage: "The organization has no single sign-on provider.",
  }))
  await button(page, "Create group").click()
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("no single sign-on provider")
  await page.evaluate(() => Object.assign(globalThis, { __mockFail: undefined }))
  await button(page, "Create group").click()
  await expect(row(page, "Developers")).toContainText("Filled by the provider group dev-team")
})

for (const configured of [true, false]) {
  test(`a member manager sees the provider field ${configured ? "with" : "without"} a provider, and its settings are not read`, async ({ page }) => {
    if (configured) await configureProvider(page)
    else await page.goto("/docs")
    await page.evaluate(async () => {
      const path = "/src/mocks/fixtures/platform.ts"
      const { organizations } = await import(/* @vite-ignore */ path)
      Object.assign(organizations[0], { currentUserRole: "PEOPLE", currentUserPermissions: ["organization:read", "organization:manage_members"] })
      ;(globalThis as { __mockCalls?: string[] }).__mockCalls = []
      history.pushState({}, "", "/p/prj-aurora/org/members?tab=groups")
      dispatchEvent(new PopStateEvent("popstate"))
    })
    await button(page, "New group").click()
    await expect(page.getByLabel("Name", { exact: true })).toBeVisible()
    await expect(page.getByLabel("Filled by the provider group")).toHaveCount(configured ? 1 : 0)
    await page.waitForTimeout(500)
    const calls = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls!)
    expect(calls.filter((c) => c.endsWith("/sso"))).toEqual([])
  })
}
