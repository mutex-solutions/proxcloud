import { expect, test, type Page } from "@playwright/test"

// Somebody was given access to a project as Viewer, Editor or with Full access and is not in it. /init says what they may
// do; their role in the organization does not, and the project's billing and members are not there for them (404).
type Hooks = {
  __mockCalls?: string[]
  __mockFail?: (call: string) => number | undefined
  __mockLatency?: (call: string) => number | undefined
}
const P = "/p/prj-aurora"
const calls = (page: Page, of: string) =>
  page.evaluate((of) => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => c === of).length, of)
const menu = (page: Page) => page.locator('[data-slot="sidebar-content"]')

test("Viewer with the role MEMBER: a dashboard without billing and without an error", async ({ page }) => {
  await page.goto(`${P}/dashboard?as=viewer`)
  await expect(page.getByRole("heading", { name: "aurora-production" })).toBeVisible()
  await expect(page.getByRole("link", { name: /Read the docs/ })).toBeVisible()
  await expect(page.getByText("Live usage of this project.")).toBeVisible()
  await expect(page.getByRole("region", { name: "Project cost totals" })).toHaveCount(0)
  await expect(page.getByText(/Cost by service|Top resources|Costs are not available|Project not found/)).toHaveCount(0)
  await expect(page.getByRole("link", { name: /Launch a server|Add funds|Invite a teammate/ })).toHaveCount(0)
  await expect(page.getByRole("alert")).toHaveCount(0)
  // Refused is an answer: not asked a second time.
  await page.waitForTimeout(1500)
  expect(await calls(page, "GET /project/prj-aurora/billing")).toBe(1)
})

for (const [path, row, create] of [
  ["servers", "web-01", "Create server"],
  ["volumes", "", "Create volume"],
  ["networks", "", "Create network"],
  ["object-storage", "", "Create bucket"],
  ["kubernetes", "", "Create cluster"],
  ["databases", "", "Create database"],
] as const) {
  test(`${path}: a Viewer sees the rows without the buttons, an Editor has them`, async ({ page }) => {
    await page.goto(`${P}/${path}?as=viewer`)
    const body = page.getByRole("table").locator("tbody tr")
    await expect(row ? body.filter({ hasText: row }).first() : body.first()).toBeVisible()
    await expect(page.getByRole("button", { name: /^Refresh/ })).toBeEnabled()
    await expect(page.getByRole("button", { name: /^Actions for| actions$/ })).toHaveCount(0)
    await expect(page.getByRole("main").getByText(create, { exact: true })).toHaveCount(0)
    await page.goto(`${P}/${path}?as=editor`)
    await expect(page.getByRole("main").getByText(create, { exact: true })).toBeVisible()
    await expect(page.getByRole("button", { name: /^Actions for| actions$/ }).first()).toBeVisible()
  })
}

test("Viewer: the server page shows the server and no actions", async ({ page }) => {
  await page.goto(`${P}/servers/res-server-001?as=viewer`)
  await expect(page.getByRole("heading", { name: "web-01" })).toBeVisible()
  await expect(page.getByRole("button", { name: /^(Start|Stop|Reboot|More actions|Console)$/ })).toHaveCount(0)
})

// The level decides, not the role: the Viewer is a MEMBER here, and the other two have the role Basic.
for (const [as, manage, add] of [["viewer", false, false], ["editor", true, false], ["full", true, true]] as const) {
  test(`functions: public access and custom domain with the level of ${as}`, async ({ page }) => {
    await page.addInitScript(() => Object.assign(globalThis, {
      __mockFunctionOffers: { "prj-aurora": { "svc-sandbox-1": { publicDomain: "edge.example.com", customDomains: true } } },
    }))
    await page.goto(`${P}/functions?as=${as}`)
    await page.getByRole("button", { name: "Actions for hello-api" }).click()
    await page.getByRole("menuitem", { name: "Details and deployments" }).click()
    const detail = page.getByRole("dialog", { name: "hello-api", exact: true })
    const open = detail.getByRole("button", { name: "Make public with caller token" })
    await expect(detail.getByRole("region", { name: "Public access" })).toContainText("Private")
    await expect.poll(() => calls(page, "GET /init/prj-aurora")).toBeGreaterThan(0)
    await expect(open).toHaveCount(manage ? 1 : 0)
    if (!manage) return
    await open.click()
    await expect(detail.getByRole("button", { name: "Make private" })).toBeVisible()
    await expect(detail.getByRole("button", { name: "Add domain" })).toHaveCount(add ? 1 : 0)
  })
}

test("Viewer: the registry has no token to create and no tag to delete", async ({ page }) => {
  await page.goto(`${P}/registry?as=viewer`)
  await page.getByRole("button", { name: "apps/api", exact: true }).click()
  await expect(page.getByText("1.4.0", { exact: true }).first()).toBeVisible()
  await expect(page.getByRole("button", { name: /Delete tag/ })).toHaveCount(0)
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByText("Access tokens are for project members")).toBeVisible()
  await expect(page.getByRole("button", { name: /New access token|Use in cluster/ })).toHaveCount(0)
})

test("where a button stays, the refusal names the access and not a role", async ({ page }) => {
  await page.goto(`${P}/security-groups/res-security-group-001?as=viewer`)
  await page.getByRole("button", { name: "Add rule" }).first().click()
  await page.getByRole("dialog").getByRole("button", { name: "Add rule" }).click()
  await expect(page.getByText(
    "You do not have permission to perform this action on this project. It needs project:cloud_resource:manage on the project aurora-production. " +
    "Your access here is Viewer, which does not include it. Ask somebody who manages the members.",
  ).first()).toBeVisible()
  await expect(page.getByText(/Your role in/)).toHaveCount(0)
})

test("Editor with the role Basic: manages the registry, sees no billing, organization or credentials", async ({ page }) => {
  await page.goto(`${P}/registry?as=editor`)
  await page.getByRole("button", { name: "apps/api", exact: true }).click()
  await expect(page.getByRole("button", { name: /Delete tag/ }).first()).toBeVisible()
  // No login of one's own, and the clusters that pull images stay manageable.
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByText("Access tokens are for project members")).toBeVisible()
  await expect(page.getByRole("button", { name: "New access token" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Use in cluster" })).toBeVisible()
  await expect(menu(page).getByRole("link", { name: "Servers", exact: true })).toBeVisible()
  await expect(menu(page).getByRole("link", { name: /^(Billing|Members|Settings|S3 access keys)$/ })).toHaveCount(0)
  await expect(menu(page).getByText("Organization", { exact: true })).toHaveCount(0)
})

test("Full access shows the credentials; logins of one's own are for members", async ({ page }) => {
  await page.goto(`${P}/registry?as=full`)
  await expect(menu(page).getByRole("link", { name: "S3 access keys" })).toBeVisible()
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByText("Access tokens are for project members")).toBeVisible()
  await expect(page.getByText(/for a service account/)).toBeVisible()
  await page.goto(`${P}/sandboxes?as=full`)
  await page.getByRole("tab", { name: "API keys" }).click()
  await expect(page.getByText("API keys are for project members")).toBeVisible()
})

test("Full access on top of a role that only reads: no login of one's own, clusters stay manageable", async ({ page }) => {
  await page.goto(`${P}/registry?as=reader`)
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByText("Access tokens are not part of your role")).toBeVisible()
  await expect(page.getByText(/Your role in .* is AUDITOR/)).toBeVisible()
  await expect(page.getByRole("button", { name: /New access token|Retry/ })).toHaveCount(0)
  await expect(page.getByRole("alert")).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Use in cluster" })).toBeVisible()
  await page.goto(`${P}/sandboxes?as=reader`)
  await page.getByRole("tab", { name: "API keys" }).click()
  await expect(page.getByText("API keys are not part of your role")).toBeVisible()
  await expect(page.getByRole("button", { name: "New API key" })).toHaveCount(0)
  await page.waitForTimeout(1500)
  expect(await page.evaluate(() => (globalThis as Hooks).__mockCalls!.filter((c) => c.startsWith("GET /project/prj-aurora/sandbox-api-keys")).length)).toBe(1)
})

test("no key of one's own can be made before the list has answered", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as Hooks).__mockLatency = (call) => (/^GET .*(sandbox-api-keys|registry\/tokens)/.test(call) ? 2500 : undefined)
  })
  await page.goto(`${P}/registry`)
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await expect(page.getByRole("button", { name: "Use in cluster" })).toBeVisible()
  await expect(page.getByRole("button", { name: "New access token" })).toHaveCount(0, { timeout: 1 })
  await expect(page.getByRole("button", { name: "New access token" })).toBeVisible()
  await page.goto(`${P}/sandboxes`)
  await page.getByRole("tab", { name: "API keys" }).click()
  await expect(page.getByRole("button", { name: "New API key" })).toBeDisabled({ timeout: 1000 })
  await expect(page.getByRole("button", { name: "New API key" })).toBeEnabled()
})

test("a project that is not paid: only who sees the billing is sent there", async ({ page }) => {
  const notice = page.getByTestId("project-status-notice")
  for (const as of ["viewer", "editor"]) {
    await page.goto(`${P}/volumes?as=${as}&project-inactive`)
    await expect(notice).toContainText("This project is not active")
    await expect(notice).toContainText("Ask somebody who manages the project.")
    await expect(notice).not.toContainText(/billing|payment|funds/i)
    await expect(notice.getByRole("link")).toHaveCount(0)
  }
  await page.goto(`${P}/volumes?project-inactive`)
  await expect(notice).toContainText("Add your billing details")
  await expect(notice.getByRole("link", { name: "Set up billing" })).toBeVisible()
})

test("a project that is not paid: no amounts and no payment link while the billing is not confirmed", async ({ page }) => {
  const notice = page.getByTestId("project-status-notice")
  const neutral = async () => {
    await expect(notice).toContainText("Changes are refused until it is active again.")
    await expect(notice).not.toContainText(/billing|payment|funds/i)
    await expect(notice.getByRole("link")).toHaveCount(0)
  }
  await page.addInitScript(() => {
    const at = new URLSearchParams(location.search).get("billing")
    if (at === "down") (globalThis as Hooks).__mockFail = (call) => (call === "GET /project/prj-aurora/billing" ? 503 : undefined)
    // Another organization pays: id, status and currency only.
    if (at === "elsewhere") Object.assign(globalThis, { __mockBillingSummary: { hasBillingDetails: undefined, balance: undefined } })
  })
  for (const at of ["down", "elsewhere"]) {
    await page.goto(`${P}/volumes?project-inactive&billing=${at}`)
    await neutral()
    await page.goto(`${P}/dashboard?project-inactive&billing=${at}`)
    await neutral()
    await expect(page.getByRole("link", { name: /Read the docs/ })).toBeVisible()
    await expect(page.getByRole("link", { name: /Add funds/ })).toHaveCount(0)
  }
})

test("a project that nothing pays for: its owner is not told that the billing is hidden", async ({ page }) => {
  const notice = page.getByTestId("project-status-notice")
  await page.goto(`${P}/volumes?no-payer`)
  await expect(notice).toContainText("This project has no billing profile")
  await expect(notice.getByRole("link", { name: "Organization billing" })).toBeVisible()
  for (const path of ["billing/funds", "org/billing"]) {
    await page.goto(`${P}/${path}?no-payer`)
    await expect(page.getByRole("main").getByText("Nothing pays for this project")).toBeVisible()
    await expect(page.getByText("You do not see the billing of this project")).toHaveCount(0)
  }
  await page.goto(`${P}/volumes?no-payer&as=viewer`)
  await expect(notice).toContainText("This project is not active")
  await expect(notice.getByRole("link")).toHaveCount(0)
})

test("the members page with the role Basic: no error, no retry and nobody to invite", async ({ page }) => {
  await page.goto(`${P}/org/members?as=editor`)
  await expect(page.getByText("You do not see the members of this organization")).toBeVisible()
  await expect(page.getByText(/You do not have permission/)).toHaveCount(0)
  await expect(page.getByRole("button", { name: /^Invite/ })).toHaveCount(0)
  await page.waitForTimeout(1500)
  expect(await page.evaluate(() => (globalThis as Hooks).__mockCalls!.filter((c) => /^GET \/organizations\/[^/]+\/members$/.test(c)).length)).toBe(1)
})

test("the members page leaves out what the API does not give", async ({ page }) => {
  await page.goto(`${P}/org/members?as=viewer`)
  await expect(page.getByRole("heading", { name: "Members", exact: true })).toBeVisible()
  await expect(page.getByText("alice@example.com").first()).toBeVisible()
  await expect(page.getByText(/Project members|Pending invitations|Project not found/)).toHaveCount(0)
  await expect(page.getByRole("button", { name: /^Invite/ })).toHaveCount(0)
})

test("the billing pages say why they are empty", async ({ page }) => {
  for (const path of ["billing/funds", "org/billing"]) {
    await page.goto(`${P}/${path}?as=editor`)
    await expect(page.getByText("You do not see the billing of this project")).toBeVisible()
  }
})

test("no button while the menu's answer is late", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as Hooks).__mockLatency = (call) => (call.startsWith("GET /init/") ? 3000 : undefined)
  })
  // The person is the project's owner: their role must not fill the gap.
  const create = page.getByRole("main").getByText("Create volume", { exact: true })
  await page.goto(`${P}/volumes`)
  await expect(menu(page).getByRole("link", { name: "Volumes" })).toBeVisible()
  await page.waitForTimeout(1000)
  await expect(create).toHaveCount(0, { timeout: 1 })
  await expect(menu(page).getByRole("link", { name: "S3 access keys" })).toHaveCount(0, { timeout: 1 })
  await expect(create).toBeVisible()
})

test("no button when the menu's answer failed", async ({ page }) => {
  const create = page.getByRole("main").getByText("Create volume", { exact: true })
  await page.addInitScript(() => {
    ;(globalThis as Hooks).__mockFail = (call) => (call.startsWith("GET /init/") ? 503 : undefined)
  })
  await page.goto(`${P}/volumes`)
  await expect(page.getByRole("table").locator("tbody tr").first()).toContainText("GiB")
  await page.waitForTimeout(2500) // past the one retry
  await expect(create).toHaveCount(0)
})

for (const as of ["editor", ""]) {
  test(`no button after a later menu answer failed (${as || "an API that does not say it"})`, async ({ page }) => {
    await page.clock.install()
    await page.goto(`${P}/volumes?as=${as}`)
    const create = page.getByRole("main").getByText("Create volume", { exact: true })
    await expect(create).toBeVisible()
    await page.evaluate(() => {
      ;(globalThis as Hooks).__mockFail = (call) => (call.startsWith("GET /init/") ? 503 : undefined)
    })
    // The answer is a minute old: the next page asks again, and the first one is still in the cache.
    await page.clock.fastForward(61_000)
    await menu(page).getByRole("link", { name: "Networks" }).click()
    await expect(page.getByRole("heading", { name: "Networks", exact: true })).toBeVisible()
    const asked = () => calls(page, "GET /init/prj-aurora")
    await expect.poll(async () => { await page.clock.runFor(1000); return asked() }).toBeGreaterThanOrEqual(3)
    await menu(page).getByRole("link", { name: "Volumes" }).click()
    await expect(page.getByRole("table").locator("tbody tr").first()).toContainText("GiB")
    await expect.poll(async () => { await page.clock.runFor(1000); return create.count() }).toBe(0)
  })
}

test("an API that does not say it: the roles decide, as before", async ({ page }) => {
  await page.goto(`${P}/volumes`)
  await expect(page.getByRole("main").getByText("Create volume", { exact: true })).toBeVisible()
  await expect(menu(page).getByRole("link", { name: "S3 access keys" })).toBeVisible()
  await expect(menu(page).getByRole("link", { name: "Billing" }).first()).toBeVisible()
})

// An open page asks again when the computer is back online and its answer is old.
const askAgain = async (page: Page, seconds: number) => {
  await page.clock.fastForward(seconds * 1000)
  await page.evaluate(() => { dispatchEvent(new Event("offline")); dispatchEvent(new Event("online")) })
}
const failing = (page: Page, of: string) => page.evaluate((of) => {
  ;(globalThis as Hooks).__mockFail = of ? (call) => (new RegExp(of).test(call) ? Number(of.split("#")[1] ?? 503) : undefined) : undefined
}, of)
const writes = (page: Page) =>
  page.evaluate(() => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => /^(POST|PUT|PATCH|DELETE) .*(\/cloud|sandbox-api-keys|registry)/.test(c)))
const UNCHECKED = "Your access could not be checked"
const LOST = "Your access here does not include this."

test("an open cluster form cannot be sent after a later menu answer failed, and keeps what was typed", async ({ page }) => {
  await page.clock.install()
  await page.goto(`${P}/databases?as=editor`)
  await expect(page.getByRole("heading", { name: "Databases" }).first()).toBeVisible()
  await page.evaluate(async () => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    db.cloud = db.cloud.filter((r: { type: string }) => r.type !== "NETWORK")
  })
  await menu(page).getByRole("link", { name: "Kubernetes" }).click()
  await page.getByRole("button", { name: "Create cluster" }).first().click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Name", { exact: true }).first().fill("first")
  await dialog.getByRole("combobox").filter({ hasText: "Pick a flavor" }).click()
  await page.getByRole("option").filter({ hasNot: page.locator("[data-disabled]") }).first().click()
  const create = dialog.getByRole("button", { name: "Create cluster" })
  const network = dialog.getByRole("button", { name: "Create a network for this cluster" })
  await expect(create).toBeEnabled()
  await expect(network).toBeEnabled()

  await failing(page, "^GET /init/")
  await askAgain(page, 61)
  await expect(dialog).toContainText(UNCHECKED, { timeout: 15_000 })
  for (const button of [create, network]) {
    await expect(button).toBeDisabled()
    await button.click({ force: true })
  }
  await dialog.getByLabel("Name", { exact: true }).first().press("Enter", { timeout: 1000 }).catch(() => undefined)
  expect((await writes(page)).filter((c) => c.endsWith("/cloud"))).toEqual([])

  await failing(page, "")
  await dialog.getByRole("button", { name: "Check again" }).click()
  await expect(create).toBeEnabled()
  await expect(dialog.getByLabel("Name", { exact: true }).first()).toHaveValue("first")
  await expect(dialog).not.toContainText(UNCHECKED)
  await create.click()
  await expect(page.getByText('Cluster "first" is being created')).toBeVisible()
})

for (const [path, act, confirm] of [
  ["kubernetes", "Delete", "Delete"],
  ["databases", "Delete", "Delete"],
  ["networks", "Delete", "Delete network"],
  ["volumes", "Delete", "Delete volume"],
  ["object-storage", "Delete", "Delete bucket"],
  ["servers", "Delete", "Delete"],
] as const) {
  test(`${path}: an open confirmation cannot be sent after the level went down to Viewer`, async ({ page }) => {
    await page.clock.install()
    await page.goto(`${P}/${path}?as=editor`)
    // The server of an installed app goes with its app and has no Delete.
    await page.getByRole("button", { name: /^Actions for (?!team-wiki-server)| actions$/ }).last().click()
    await page.getByRole("menuitem", { name: act }).click()
    const dialog = page.getByRole("dialog")
    const button = dialog.getByRole("button", { name: confirm, exact: true })
    await expect(button).toBeEnabled()
    await page.evaluate(async () => {
      const { menuAccess } = await import(/* @vite-ignore */ "/src/mocks/handlers/access.ts" as string)
      menuAccess.currentUserPermissions.length = 1
    })
    await askAgain(page, 61)
    await expect(dialog).toContainText(LOST)
    await expect(button).toBeDisabled()
    await button.click({ force: true })
    expect((await writes(page)).filter((c) => c.startsWith("DELETE"))).toEqual([])
    await dialog.getByRole("button", { name: "Close" }).click()
    await expect(dialog).toHaveCount(0)
  })
}

for (const [path, tab, open, send, list] of [
  ["registry", "Access tokens", "New access token", "Create token", "registry/tokens"],
  ["sandboxes", "API keys", "New API key", "Create key", "sandbox-api-keys"],
] as const) {
  for (const [status, why] of [[403, LOST], [503, UNCHECKED]] as const) {
    test(`${path}: no key is made or revoked from a dialog that is open when the list answers ${status}`, async ({ page }) => {
      await page.clock.install()
      await page.goto(`${P}/${path}`)
      await page.getByRole("tab", { name: tab }).click()
      const dialog = page.getByRole("dialog")
      // One of their own first, so that there is one to revoke.
      const make = async () => {
        await page.getByRole("button", { name: open }).click()
        await dialog.getByLabel(/^Name/).fill("ci")
      }
      await make()
      await dialog.getByRole("button", { name: send }).click()
      await dialog.getByRole("button", { name: "Done" }).click()
      const before = (await writes(page)).length
      const shut = async (button: string) => {
        await failing(page, `^GET .*${list}|#${status}`)
        await askAgain(page, 16)
        await expect(dialog).toContainText(why, { timeout: 15_000 })
        const b = dialog.getByRole("button", { name: button, exact: true })
        await expect(b).toBeDisabled()
        await b.click({ force: true })
        expect((await writes(page)).length).toBe(before)
        await dialog.getByRole("button", { name: "Close" }).click()
      }
      await page.getByRole("button", { name: /^Revoke .*ci/ }).first().click()
      await shut("Revoke")
      await failing(page, "")
      await askAgain(page, 16)
      await expect(page.getByRole("button", { name: open })).toBeEnabled()
      await make()
      await shut(send)
    })
  }
  test(`${path}: a new key stays readable when the list is refused after it`, async ({ page }) => {
    await page.goto(`${P}/${path}`)
    await page.getByRole("tab", { name: tab }).click()
    await page.getByRole("button", { name: open }).click()
    const dialog = page.getByRole("dialog")
    await dialog.getByLabel(/^Name/).fill("ci")
    await failing(page, `^GET .*${list}|#403`)
    await dialog.getByRole("button", { name: send }).click()
    await expect(page.getByText(/are not part of your role/)).toBeVisible()
    await expect(dialog.getByRole("textbox")).not.toHaveValue("")
    await expect(dialog.getByRole("button", { name: /^Copy/ }).first()).toBeEnabled()
    await expect(dialog.getByRole("button", { name: "Done" })).toBeEnabled()
  })
}
