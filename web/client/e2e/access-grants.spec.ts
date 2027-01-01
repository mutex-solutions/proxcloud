import { expect, test, type Page } from "@playwright/test"

// Organization > Members > Access, the role Basic and its place on the sign-in page, on the mock (src/mocks/handlers/people.ts).
type Hooks = {
  __mockCalls?: string[]
  __mockAccess?: { grants: boolean; workloadIdentity: boolean } | null
  __mockAccessEmpty?: boolean
  __mockFail?: (call: string) => number | undefined
  __mockFailMessage?: string
  __mockFailDetails?: unknown
  __mockSsoPuts?: { defaultRole?: string; groupRoleMap?: Record<string, string> }[]
}
const members = "/p/prj-aurora/org/members"
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const tab = (page: Page, name: string) => page.getByRole("tab", { name, exact: true })
const row = (page: Page, text: string) => page.getByRole("row").filter({ hasText: text })
const pick = async (page: Page, label: string, option: string) => {
  await page.getByLabel(label, { exact: true }).click()
  await page.getByRole("option", { name: option, exact: true }).click()
}
// Opens Members as somebody with this role in the organization and in every project. The page is loaded elsewhere first, so
// that the answers about the person can be changed before Members reads them. refuse: the calls that answer 403.
// homeless: they see no project, and start at the start page.
const openAs = async (page: Page, who: { role: string; permissions: string[]; inProjects?: string; refuse?: string[]; homeless?: boolean }) => {
  await page.goto("/docs")
  await page.evaluate(async (who) => {
    const path = "/src/mocks/fixtures/platform.ts", db = "/src/mocks/db.ts"
    const { organizations } = await import(/* @vite-ignore */ path)
    Object.assign(organizations[0], { currentUserRole: who.role, currentUserPermissions: who.permissions })
    const store = await import(/* @vite-ignore */ db)
    for (const p of store.db.projects) p.memberships = [{ sub: "mock-user-0001", role: who.inProjects ?? "MEMBER" }]
    if (who.homeless) store.db.projects = []
    ;(globalThis as Hooks).__mockFail = (call) => who.refuse?.includes(call) ? 403 : undefined
    history.pushState({}, "", who.homeless ? "/" : "/p/prj-aurora/org/members?tab=access")
    dispatchEvent(new PopStateEvent("popstate"))
  }, who)
}
const newCalls = (page: Page) => page.evaluate(() => (globalThis as Hooks).__mockCalls!.filter((c) => /\/(grants|groups)(\/|$)/.test(c)))

test("give a person access with an end, change it and remove it", async ({ page }) => {
  await page.goto(members)
  await tab(page, "Access").click()
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("S3 keys, cluster logins and passwords the person has seen go on working after this date.")
  // Nobody gives access to themselves.
  await page.getByLabel("Person or group").click()
  await expect(page.getByRole("option", { name: "dev@example.com" })).toHaveCount(0)
  await page.getByRole("option", { name: "alice@example.com" }).click()
  await dialog.getByRole("radio", { name: /^Editor/ }).check()
  await pick(page, "Ends", "Choose a date")
  const date = new Date(Date.now() + 3 * 86400_000).toISOString().slice(0, 10)
  await page.getByLabel("End date", { exact: false }).fill(date)
  await dialog.getByRole("button", { name: "Give access" }).click()
  await expect(dialog).toHaveCount(0)
  const alice = row(page, "Alice Example").filter({ hasText: "This project" })
  await expect(alice).toContainText("Editor")
  await expect(alice).toContainText("dev@example.com")

  await alice.getByRole("button", { name: "Change the access of Alice Example" }).click()
  // The end stays unless another one is chosen.
  await expect(page.getByLabel("Ends", { exact: true })).toContainText("As now")
  await dialog.getByRole("radio", { name: /^Viewer/ }).check()
  await pick(page, "Ends", "No end")
  await button(page, "Save").click()
  await expect(alice).toContainText("Viewer")
  await expect(alice).toContainText("No end")

  await alice.getByRole("button", { name: "Remove the access of Alice Example" }).click()
  await button(page, "Remove access").click()
  await expect(alice).toHaveCount(0)
})

test("give a group access to the whole organization, and find it from the project", async ({ page }) => {
  await page.goto(`${members}?tab=access`)
  await button(page, "Give access").click()
  await pick(page, "Person or group", "Field technicians")
  await pick(page, "Where", "Whole organization")
  await expect(page.getByText("This includes projects created later.")).toBeVisible()
  await pick(page, "Ends", "In 7 days")
  await page.getByRole("dialog").getByRole("button", { name: "Give access" }).click()
  await expect(row(page, "Field technicians")).toContainText("Whole organization")
  await expect(row(page, "Bob Example")).toHaveCount(0)

  await pick(page, "Show access to", "This project")
  const inherited = row(page, "Field technicians")
  await expect(inherited).toContainText("Inherited")
  await expect(inherited.getByRole("button", { name: /^(Change|Remove)/ })).toHaveCount(0)
  await inherited.getByRole("button", { name: /^Open organization list/ }).click()
  await expect(page.getByLabel("Show access to")).toContainText("Whole organization")
})

test("one server takes the levels of a server, and an ended row is marked", async ({ page }) => {
  await page.goto(`${members}?tab=access`)
  await expect(row(page, "Alice Example")).toContainText("Ended")
  await expect(row(page, "Alice Example")).toContainText("Operator")
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  await pick(page, "Person or group", "bob@example.com")
  await pick(page, "Where", "One server of this project")
  await expect(dialog.getByRole("radio")).toHaveCount(2)
  await dialog.getByRole("radio", { name: /^Operator/ }).check()
  await expect(dialog.getByRole("button", { name: "Give access" })).toBeDisabled()
  await page.getByLabel("Server", { exact: true }).click()
  const option = page.getByRole("option").first()
  const server = (await option.textContent())!
  await option.click()
  await dialog.getByRole("button", { name: "Give access" }).click()
  await expect(row(page, `Server ${server}`).filter({ hasText: "Bob Example" })).toContainText("Operator")
  // His access to the project is another grant.
  await expect(row(page, "Bob Example")).toHaveCount(2)
})

test("access that has ended starts again only with an end somebody chose", async ({ page }) => {
  await page.goto(`${members}?tab=access`)
  const alice = row(page, "Alice Example")
  await expect(alice).toContainText("Ended")
  await alice.getByRole("button", { name: /^Change the access/ }).click()
  await expect(page.getByLabel("Ends", { exact: true })).toHaveText("Choose when it ends")
  await expect(button(page, "Save")).toBeDisabled()
  // Another level alone is no end either.
  await page.getByRole("dialog").getByRole("radio", { name: /^Viewer/ }).check()
  await expect(button(page, "Save")).toBeDisabled()
  await pick(page, "Ends", "In 7 days")
  await button(page, "Save").click()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await expect(alice).not.toContainText("Ended")
})

test("a refusal keeps the form and says its reason", async ({ page }) => {
  await page.goto(`${members}?tab=access`)
  await button(page, "Give access").click()
  await pick(page, "Person or group", "bob@example.com")
  await page.evaluate(() => {
    const mock = globalThis as Hooks
    mock.__mockFail = (call) => call === "POST /project/prj-aurora/grants" ? 403 : undefined
    mock.__mockFailMessage = "You cannot give this level"
    mock.__mockFailDetails = {
      code: "permission_missing", permission: "project:cloud_resource:read", project: { id: "prj-aurora", name: "aurora-production" },
      role: "AUDITOR", roleIn: "organization", grantedBy: ["OWNER", "ADMIN"],
    }
  })
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("button", { name: "Give access" }).click()
  await expect(dialog.getByRole("alert")).toContainText("You cannot give this level. It needs project:cloud_resource:read on the project aurora-production.")
  await expect(page.getByLabel("Person or group")).toContainText("bob@example.com")
})

test("switched off with rows left: they can only be removed", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockAccess = { grants: false, workloadIdentity: false } })
  await page.goto(`${members}?tab=access`)
  await expect(page.getByText(/The operator has switched off new access/)).toBeVisible()
  await expect(button(page, "Give access")).toHaveCount(0)
  await expect(page.getByRole("button", { name: /^Change the access/ })).toHaveCount(0)
  await page.getByRole("button", { name: "Remove the access of Bob Example" }).click()
  await button(page, "Remove access").click()
  await expect(row(page, "Bob Example")).toHaveCount(0)
  await tab(page, "Groups").click()
  await expect(row(page, "Operations")).toBeVisible()
  await expect(button(page, "New group")).toHaveCount(0)
})

test("switched off without rows: no tabs", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockAccess: { grants: false, workloadIdentity: false }, __mockAccessEmpty: true }))
  await page.goto(`${members}?tab=access`)
  await expect(tab(page, "Service accounts")).toBeVisible()
  await expect.poll(async () => (await newCalls(page)).length).toBe(3)
  await page.waitForLoadState("networkidle")
  await expect(page.getByRole("heading", { name: "Members", exact: true })).toBeVisible()
  await expect(tab(page, "Access")).toHaveCount(0)
  await expect(tab(page, "Groups")).toHaveCount(0)
})

test("an API that does not know the switch is asked nothing", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockAccess = null })
  await page.goto(members)
  await expect(tab(page, "Service accounts")).toBeVisible()
  await page.waitForTimeout(500)
  await expect(tab(page, "Access")).toHaveCount(0)
  await expect(tab(page, "Groups")).toHaveCount(0)
  expect(await newCalls(page)).toEqual([])
})

// Somebody who manages neither the project nor the organization.
for (const grants of [true, false]) {
  test(`a plain member has no Access tab, switch ${grants ? "on" : "off"}`, async ({ page }) => {
    await page.addInitScript((grants) => { (globalThis as Hooks).__mockAccess = { grants, workloadIdentity: false } }, grants)
    await openAs(page, { role: "MEMBER", permissions: ["organization:read", "project:cloud_resource:*"] })
    await expect(tab(page, "Access tokens")).toBeVisible()
    if (grants) {
      await tab(page, "Groups").click()
      await expect(row(page, "Operations")).toBeVisible()
      await expect(page.getByRole("button", { name: /^(New group|People in|Actions for the group)/ })).toHaveCount(0)
    } else await page.waitForTimeout(500)
    await expect(tab(page, "Access")).toHaveCount(0)
    expect(await newCalls(page)).toEqual(grants ? ["GET /organizations/org-acme/groups"] : [])
  })
}

// The project's menu, which also carries the switch, takes the right to read cloud resources.
for (const grants of [true, false]) {
  test(`who manages members without reading cloud resources can take access away, switch ${grants ? "on" : "off"}`, async ({ page }) => {
    await page.addInitScript((grants) => { (globalThis as Hooks).__mockAccess = { grants, workloadIdentity: false } }, grants)
    await openAs(page, { role: "PEOPLE", permissions: ["organization:read", "project:manage_members"], refuse: ["GET /init/prj-aurora"] })
    await expect(row(page, "Bob Example")).toBeVisible()
    await expect(button(page, "Give access")).toHaveCount(0)
    await expect(page.getByRole("button", { name: /^Change the access/ })).toHaveCount(0)
    await page.getByRole("button", { name: "Remove the access of Bob Example" }).click()
    await button(page, "Remove access").click()
    await expect(row(page, "Bob Example")).toHaveCount(0)
  })
}

test("the form offers only the levels the person holds", async ({ page }) => {
  await openAs(page, { role: "PEOPLE", permissions: ["organization:read", "organization:manage_members", "project:manage_members", "project:cloud_resource:read"] })
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("radio")).toHaveCount(1)
  await expect(dialog.getByRole("radio", { name: /^Viewer/ })).toBeChecked()
  // Only an owner or admin of the organization gives access to all of it.
  await page.getByLabel("Where", { exact: true }).click()
  await expect(page.getByRole("option")).toHaveText(["This project", "One server of this project"])
  await page.getByRole("option", { name: "One server of this project" }).click()
  await expect(dialog.getByRole("radio")).toHaveCount(1)
  await button(page, "Cancel").click()
  // A level above their own is not kept silently, nor lowered: another one has to be chosen.
  await page.getByRole("button", { name: "Change the access of Alice Example" }).click()
  await expect(dialog.getByRole("radio", { checked: true })).toHaveCount(0)
  await expect(button(page, "Save")).toBeDisabled()
  await button(page, "Cancel").click()
  // The organization's own list can be read and cleared.
  await pick(page, "Show access to", "Whole organization")
  await expect(page.getByRole("button", { name: "Remove the access of Operations" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Change the access of Operations" })).toHaveCount(0)
})

test("who cannot read the organization gives access to the project's people, or by user ID", async ({ page }) => {
  await openAs(page, {
    role: "PEOPLE", permissions: ["project:manage_members", "project:cloud_resource:read"],
    refuse: ["members", "roles", "groups"].map((list) => `GET /organizations/org-acme/${list}`),
  })
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Your role does not show you everybody in the organization")
  await expect(dialog).not.toContainText("Nobody else is in the organization")
  await page.getByLabel("Person or group").click()
  await expect(page.getByRole("option", { name: "alice@example.com" })).toBeVisible()
  await expect(page.getByRole("option", { name: "dev@example.com" })).toHaveCount(0)
  await page.getByRole("option", { name: "Somebody else, by user ID" }).click()
  const give = dialog.getByRole("button", { name: "Give access" })
  await expect(give).toBeDisabled()
  await page.getByLabel("User ID").fill("nobody")
  await give.click()
  await expect(dialog.getByRole("alert")).toContainText("No such person or group in this organization.")
  await page.getByLabel("User ID").fill(" user-bob ")
  await pick(page, "Ends", "No end")
  await give.click()
  await expect(dialog).toHaveCount(0)
  await expect(row(page, "Bob Example")).toContainText("No end")
  expect((await newCalls(page)).filter((c) => c.includes("/organizations/"))).toEqual([])
})

test("who cannot read the organization gives access to a group by its ID", async ({ page }) => {
  await openAs(page, {
    role: "PEOPLE", permissions: ["project:manage_members", "project:cloud_resource:read"],
    refuse: ["members", "roles", "groups"].map((list) => `GET /organizations/org-acme/${list}`),
  })
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Your role does not show you the groups of the organization.")
  await pick(page, "Person or group", "A group, by its ID")
  const give = dialog.getByRole("button", { name: "Give access" })
  await expect(give).toBeDisabled()
  await page.getByLabel("Group ID").fill(" grp_field ")
  await give.click()
  await expect(dialog).toHaveCount(0)
  await expect(row(page, "Field technicians")).toContainText("This project")
  expect((await newCalls(page)).filter((c) => c.includes("/organizations/"))).toEqual([])
})

test("who manages the organization's members without a project finds access and groups from the start page", async ({ page }) => {
  // No right to read the organization either: its people are not listed, and are named by their ID.
  await openAs(page, {
    role: "PEOPLE", permissions: ["organization:manage_members"], homeless: true,
    refuse: ["members", "roles"].map((list) => `GET /organizations/org-acme/${list}`),
  })
  await expect(page.getByText("Waiting for a project")).toBeVisible()
  await page.getByRole("link", { name: "Access and groups" }).click()
  await expect(page).toHaveURL(/\/organizations\/org-acme\/access$/)
  await expect(page.getByText("Only an owner or admin of the organization gives access to all of it.")).toBeVisible()
  await expect(button(page, "Give access")).toHaveCount(0)
  await page.getByRole("button", { name: "Remove the access of Operations" }).click()
  await button(page, "Remove access").click()
  await expect(row(page, "Operations")).toHaveCount(0)

  await tab(page, "Groups").click()
  await button(page, "People in Operations").click()
  await pick(page, "Add a person", "Somebody else, by user ID")
  await expect(button(page, "Add to group")).toBeDisabled()
  await page.getByLabel("User ID").fill("user-bob")
  await button(page, "Add to group").click()
  await expect(row(page, "Bob Example")).toBeVisible()
  const calls = await page.evaluate(() => (globalThis as Hooks).__mockCalls!)
  expect(calls.filter((c) => c.includes("/project/") || c.includes("/init/"))).toEqual([])
})

test("an owner without a project gives access to the whole organization", async ({ page }) => {
  await openAs(page, { role: "OWNER", permissions: ["organization:*", "project:*"], homeless: true })
  await page.getByRole("link", { name: "Access and groups" }).click()
  await button(page, "Give access").click()
  await pick(page, "Person or group", "bob@example.com")
  await page.getByLabel("Where", { exact: true }).click()
  await expect(page.getByRole("option")).toHaveText(["Whole organization"])
  await page.keyboard.press("Escape")
  await page.getByRole("dialog").getByRole("button", { name: "Give access" }).click()
  await expect(row(page, "Bob Example")).toContainText("Whole organization")
})

test("the members page leads to another organization whose members the person manages", async ({ page }) => {
  await page.goto("/docs")
  await page.evaluate(async () => {
    const path = "/src/mocks/fixtures/platform.ts"
    const { organizations } = await import(/* @vite-ignore */ path)
    organizations.push({ id: "org-partner", name: "Partner Ltd", currentUserRole: "PEOPLE", currentUserPermissions: ["organization:manage_members"] })
    history.pushState({}, "", "/p/prj-aurora/org/members")
    dispatchEvent(new PopStateEvent("popstate"))
  })
  await expect(page.getByText("You manage the members of Partner Ltd.")).toBeVisible()
  await expect(page.getByText("You manage the members of Example Cloud.")).toHaveCount(0) // its tabs are on this page
  await page.getByRole("link", { name: "Access and groups" }).click()
  await expect(page).toHaveURL(/\/organizations\/org-partner\/access$/)
})

// Without a project: nothing to see while the feature was never on, and the way to what is left after it was switched off.
for (const [what, access, empty, link, calls] of [
  ["an API that does not know the switch", null, false, 0, 0],
  ["switched off without rows", { grants: false, workloadIdentity: false }, true, 0, 2],
  ["switched off with rows left", { grants: false, workloadIdentity: false }, false, 1, 2],
] as const) {
  test(`the start page without a project: ${what}`, async ({ page }) => {
    await page.addInitScript(([access, empty]) => Object.assign(globalThis, { __mockAccess: access, __mockAccessEmpty: empty }), [access, empty] as const)
    await openAs(page, { role: "PEOPLE", permissions: ["organization:manage_members"], homeless: true })
    await expect(page.getByText("Waiting for a project")).toBeVisible()
    await page.waitForTimeout(500)
    await expect(page.getByRole("link", { name: "Access and groups" })).toHaveCount(link)
    expect(await newCalls(page)).toHaveLength(calls)
  })
}

test("lists that could not be loaded are not shown as empty", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockFail = (call) => /^GET .*\/members$/.test(call) || call.endsWith("/groups") ? 503 : undefined
  })
  await page.goto(`${members}?tab=access`)
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("alert").first()).toContainText("Could not load everybody to pick from")
  await expect(dialog).not.toContainText("Nobody else is in the organization")
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = undefined })
  await dialog.getByRole("button", { name: "Retry" }).first().click()
  await page.getByLabel("Person or group").click()
  await expect(page.getByRole("option", { name: "alice@example.com" })).toBeVisible()
})

test("the forms fit a narrow screen", async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 700 })
  await page.goto(`${members}?tab=access`)
  await button(page, "Give access").click()
  const dialog = page.getByRole("dialog")
  expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
  await button(page, "Cancel").click()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await tab(page, "Groups").click()
  await page.getByRole("button", { name: "People in Field technicians" }).click()
  await expect(page.getByText("Lapsed", { exact: true })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
})

test("Basic in the invitation says what it means and asks for no projects", async ({ page }) => {
  await page.goto(members)
  await button(page, "Invite to organization").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("group", { name: "Projects" })).toBeVisible()
  await page.getByLabel("Email", { exact: true }).fill("tech@example.com")
  await pick(page, "Role", "Basic")
  await expect(dialog).toContainText("Sees nothing until you give access.")
  await expect(dialog.getByRole("group", { name: "Projects" })).toHaveCount(0)
  await button(page, "Send invite").click()
  await button(page, "Done").click()
  const invite = page.getByTestId("pending-org-invites").getByRole("row").filter({ hasText: "tech@example.com" })
  await expect(invite).toContainText("Basic")
  await expect(invite).toContainText("None") // the project that is ticked for other roles is not sent

  await page.getByLabel("Role for bob@example.com", { exact: true }).click()
  await page.getByRole("option", { name: "Basic", exact: true }).click()
  await expect(row(page, "bob@example.com").first()).toContainText("Sees nothing until you give access.")
})

for (const grants of [true, false]) {
  test(`who may not list the roles ${grants ? "invites as Basic" : "is not offered Basic while access is switched off"}`, async ({ page }) => {
    await page.addInitScript((grants) => { (globalThis as Hooks).__mockAccess = { grants, workloadIdentity: false } }, grants)
    await openAs(page, { role: "PEOPLE", permissions: ["organization:manage_members"],
      refuse: ["GET /init/prj-aurora", "GET /organizations/org-acme/roles", "GET /organizations/org-acme/members"] })
    await expect(tab(page, "Access")).toBeVisible() // the switch has been read
    await tab(page, "Members").click()
    await button(page, "Invite to organization").click()
    await page.getByLabel("Email", { exact: true }).fill("tech@example.com")
    await page.getByLabel("Role", { exact: true }).click()
    await expect(page.getByRole("option")).toHaveText(["Owner", "Admin", "Member", ...(grants ? ["Basic"] : [])])
    if (!grants) return
    await page.getByRole("option", { name: "Basic", exact: true }).click()
    await button(page, "Send invite").click()
    await button(page, "Done").click()
    await expect(page.getByTestId("pending-org-invites").getByRole("row").filter({ hasText: "tech@example.com" })).toContainText("Basic")
  })
}

test("a drafted invitation as Basic is not sent once access is switched off", async ({ page }) => {
  await page.clock.install()
  await page.goto(members)
  await button(page, "Invite to organization").click()
  await page.getByLabel("Email", { exact: true }).fill("tech@example.com")
  await pick(page, "Role", "Basic")
  await expect(button(page, "Send invite")).toBeEnabled()
  // The page reads its menu again when the connection comes back.
  await page.evaluate(() => { (globalThis as Hooks).__mockAccess = { grants: false, workloadIdentity: false } })
  await page.clock.fastForward(61_000)
  await page.evaluate(() => { dispatchEvent(new Event("offline")); dispatchEvent(new Event("online")) })
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("The role Basic can no longer be given. Pick another one.")
  await expect(button(page, "Send invite")).toBeDisabled()
  // Nor after the dialog was closed in between.
  await button(page, "Cancel").click()
  await button(page, "Invite to organization").click()
  await page.getByLabel("Email", { exact: true }).fill("tech@example.com")
  await expect(button(page, "Send invite")).toBeDisabled()
  await pick(page, "Role", "Member")
  await button(page, "Send invite").click()
  await button(page, "Done").click()
  await expect(page.getByTestId("pending-org-invites").getByRole("row").filter({ hasText: "tech@example.com" })).toContainText("Member")
})

const openSso = async (page: Page) => {
  await page.getByRole("link", { name: "Single sign-on" }).click()
  await expect(page.getByLabel("Default role")).toBeVisible()
}
test("switched off, Basic stays with who has it and is no new choice", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockAccess = { grants: false, workloadIdentity: false } })
  await page.goto("/docs")
  // The API goes on listing the role while somebody has it.
  await page.evaluate(async () => {
    const path = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ path)
    db.orgMembers.find((m: { email: string }) => m.email === "bob@example.com").role = "Basic"
    history.pushState({}, "", "/p/prj-aurora/org/members")
    dispatchEvent(new PopStateEvent("popstate"))
  })
  await expect(tab(page, "Access")).toBeVisible() // the switch has been read
  const roles = async (label: string) => {
    await page.getByLabel(label, { exact: true }).click()
    const names = await page.getByRole("option").allTextContents()
    await page.keyboard.press("Escape")
    return names
  }
  expect(await roles("Role for alice@example.com")).toEqual(["Owner", "Admin", "Member", "billing-auditor"])
  await expect(page.getByLabel("Role for bob@example.com", { exact: true })).toHaveText("Basic")
  expect(await roles("Role for bob@example.com")).toContain("Basic")
  await button(page, "Invite to organization").click()
  expect(await roles("Role")).toEqual(["Owner", "Admin", "Member", "billing-auditor"])
  await button(page, "Cancel").click()
  await openSso(page)
  expect(await roles("Default role")).toEqual(["Member", "billing-auditor"])
})
const lastPut = (page: Page) => page.evaluate(() => (globalThis as Hooks).__mockSsoPuts?.at(-1))

test("SSO keeps Basic as default and mapped role, also when it can no longer be given", async ({ page }) => {
  await page.goto("/p/prj-aurora/org/sso")
  await page.getByLabel("Discovery URL").fill("https://idp.example.com/.well-known/openid-configuration")
  await pick(page, "Default role", "Basic")
  await button(page, "Add mapping").click()
  await page.getByLabel("Group name").fill("contractors")
  await pick(page, "Role for this group", "Basic")
  await button(page, "Save").click()
  await expect.poll(() => lastPut(page)).toMatchObject({ defaultRole: "Basic", groupRoleMap: { contractors: "Basic" } })

  await page.evaluate(() => {
    (globalThis as Hooks).__mockAccess = { grants: false, workloadIdentity: false }
    ;(globalThis as Hooks).__mockSsoPuts = []
  })
  // Another page for longer than the role list is fresh would do the same: have it read again.
  await page.getByRole("link", { name: "Roles" }).click()
  await page.clock.install({ time: new Date(Date.now() + 60_000) })
  await openSso(page)
  await expect(page.getByLabel("Default role")).toContainText("Basic")
  await expect(page.getByLabel("Role for this group")).toContainText("Basic")
  await button(page, "Save").click()
  await page.clock.runFor(1000)
  await expect.poll(() => lastPut(page)).toMatchObject({ defaultRole: "Basic", groupRoleMap: { contractors: "Basic" } })
})

test("a customer's own role BASIC has another name than Basic", async ({ page }) => {
  await page.goto("/docs")
  await page.evaluate(async () => {
    const path = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ path)
    db.orgRoles.push({ id: "role-own", name: "BASIC", description: "", permissions: [], expandedPermissions: [], builtIn: false })
    db.orgMembers[1].role = "BASIC"
    db.orgMembers[2].role = "Basic"
    history.pushState({}, "", "/p/prj-aurora/org/members")
    dispatchEvent(new PopStateEvent("popstate"))
  })
  await expect(page.getByLabel("Role for alice@example.com", { exact: true })).toHaveText("BASIC")
  await expect(page.getByLabel("Role for bob@example.com", { exact: true })).toHaveText("Basic")
  await expect(page.getByText("Sees nothing until you give access.")).toHaveCount(1)
  const both = async (label: string) => {
    await page.getByLabel(label, { exact: true }).click()
    for (const name of ["BASIC", "Basic"]) await expect(page.getByRole("option", { name, exact: true })).toHaveCount(1)
    await page.keyboard.press("Escape")
  }
  await button(page, "Invite to organization").click()
  await both("Role")
  await button(page, "Cancel").click()
  await openSso(page)
  await both("Default role")
})
