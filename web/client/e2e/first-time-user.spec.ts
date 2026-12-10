import { expect, test, type Page } from "@playwright/test"

// What was left of the production acceptance on v0.8.0 for a first-time user: invitations that could be neither seen
// nor taken back (D11), a key-only server nobody could reach, menu entries a site cannot serve, the security group
// form, hard reboot, and a network create that sat on "Creating…". Runs on the mock app. prj-aurora is a site with
// mail and a public network; prj-staging has neither, and no image for a load balancer.
const SITE = "/p/prj-aurora"
const BARE = "/p/prj-staging"

test("D11: a pending invitation is listed and can be revoked", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  const pending = page.getByTestId("pending-invites")
  await expect(pending.getByRole("cell", { name: "pending@example.com", exact: true })).toBeVisible()
  // Mail is configured here, and the link is still offered: a mail that was sent has not always arrived.
  await expect(page.getByTestId("no-mail-notice")).toHaveCount(0)
  await expect(pending.getByRole("button", { name: "Copy link" })).toBeVisible()

  await pending.getByRole("button", { name: "Revoke the invitation of pending@example.com" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Revoke invitation" }).click()
  await expect(page.getByText("Invitation revoked")).toBeVisible()
  await expect(pending.getByText("No pending invitations.")).toBeVisible()

  // A new invitation shows up in the list.
  await page.getByRole("button", { name: "Invite by email" }).click()
  await page.getByRole("textbox", { name: "Email" }).fill("new@example.com")
  await page.getByRole("button", { name: "Send invite" }).click()
  await expect(page.getByText("Invitation sent to new@example.com")).toBeVisible()
  await expect(pending.getByRole("cell", { name: "new@example.com", exact: true })).toBeVisible()
})

test("D11: on a site without mail the invitation link is shown to copy, and the page says no mail is sent", async ({ page }) => {
  await page.goto(`${BARE}/org/members`)
  await expect(page.getByTestId("no-mail-notice")).toContainText("This site sends no email")
  await page.getByRole("button", { name: "Invite by email" }).click()
  await page.getByRole("textbox", { name: "Email" }).fill("teammate@example.com")
  await page.getByRole("button", { name: "Send invite" }).click()
  // Not "Invitation sent": nothing was sent.
  const link = page.getByTestId("invite-link")
  await expect(link).toContainText("no email was sent")
  await expect(link).toContainText("/join-project?invite-token=")
  await expect(page.getByText("Invitation sent to")).toHaveCount(0)
  await page.getByRole("dialog").getByRole("button", { name: "Done" }).click()
  const row = page.getByTestId("pending-invites").getByRole("row", { name: /teammate@example.com/ })
  await expect(row.getByRole("button", { name: "Copy link" })).toBeVisible()
})

test("T5: an organization invitation names the projects ticked, is listed and can be revoked", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  await page.getByRole("button", { name: "Invite to organization" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("textbox", { name: "Email" }).fill("kate@example.com")
  // The project of the page is ticked; the others are not, and every project is no longer the default.
  await expect(dialog.getByRole("checkbox", { name: "aurora-production" })).toBeChecked()
  await dialog.getByRole("checkbox", { name: "icarus-sandbox" }).click()
  await dialog.getByRole("button", { name: "Send invite" }).click()
  await dialog.getByRole("button", { name: "Done" }).click()
  const row = page.getByTestId("pending-org-invites").getByRole("row", { name: /kate@example.com/ })
  await expect(row).toContainText("aurora-production, icarus-sandbox")
  await expect(row.getByRole("button", { name: "Copy link" })).toBeVisible()
  await row.getByRole("button", { name: "Revoke the organization invitation of kate@example.com" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Revoke invitation" }).click()
  await expect(page.getByText("Invitation revoked")).toBeVisible()
  await expect(page.getByTestId("pending-org-invites")).toContainText("No pending invitations.")
})

test("#592: inviting to the organization makes an invitation the person accepts, not a member", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  await page.getByRole("button", { name: "Invite to organization" }).click()
  await page.getByRole("textbox", { name: "Email" }).fill("someone@example.com")
  await page.getByRole("button", { name: "Send invite" }).click()
  await expect(page.getByTestId("org-invite-link")).toContainText("/join-organization?invite-token=")
  await page.getByRole("dialog").getByRole("button", { name: "Done" }).click()
  // Not a member: the address is in the pending organization invitations only.
  const someone = { name: "someone@example.com", exact: true }
  await expect(page.getByTestId("pending-org-invites").getByRole("cell", someone)).toBeVisible()
  await expect(page.getByRole("cell", someone)).toHaveCount(1)

  await page.goto("/join-organization?invite-token=tok-org")
  await expect(page.getByText("Join organization")).toBeVisible()
  await expect(page.getByText("Partner Labs")).toBeVisible()
  await page.getByRole("button", { name: "Accept invite" }).click()
  await expect(page.getByText("Invite accepted — welcome to the organization")).toBeVisible()
})

test("#592: the start page lets the invited person decline, not only accept", async ({ page }) => {
  await page.goto("/?no-projects&invited")
  await expect(page.getByText("Pending invitations")).toBeVisible()
  const row = page.locator("div.border", { hasText: "Partner Labs" }).last() // the row, not the card around it
  await row.getByRole("button", { name: "Decline" }).click()
  await expect(page.getByText("Invitation declined")).toBeVisible()
})

// How often the page has asked for the organization's pending invitations since it loaded.
const ORG_INVITES = "^GET /organizations/[^/]+/invites$"
const orgInviteReads = (page: Page) =>
  page.evaluate((re) => ((globalThis as { __mockCalls?: string[] }).__mockCalls ?? []).filter((c) => new RegExp(re).test(c)).length, ORG_INVITES)

// Runs in the page: from then on the mock refuses the list, as the API does to a caller without
// organization:manage_members.
const refuseOrgInvites = (re: string) => {
  ;(globalThis as { __mockLatency?: (call: string) => number | undefined }).__mockLatency = (call) => {
    if (new RegExp(re).test(call)) throw new Error("list refused")
    return undefined
  }
}

test("#798: the link of a pending organization invitation can be copied again after the dialog is closed", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"])
  await page.goto(`${SITE}/org/members`)
  await expect(page.getByTestId("pending-org-invites")).toContainText("No pending invitations.")
  expect(await orgInviteReads(page)).toBe(1)
  await page.getByRole("button", { name: "Invite to organization" }).click()
  await page.getByRole("textbox", { name: "Email" }).fill("kate@example.com")
  await page.getByRole("button", { name: "Send invite" }).click()
  const link = (await page.getByTestId("org-invite-link").getByText(/\/join-organization\?invite-token=/).textContent()) ?? ""
  expect(link).toContain("/join-organization?invite-token=tok-")
  // The list is read again once the invitation is made, not only when the page opens.
  await expect.poll(() => orgInviteReads(page)).toBe(2)
  await page.getByRole("dialog").getByRole("button", { name: "Done" }).click()

  const row = page.getByTestId("pending-org-invites").getByRole("row", { name: /kate@example.com/ })
  await expect(row).toContainText("Member")
  await row.getByRole("button", { name: "Copy link" }).click()
  await expect(page.getByText("Invitation link copied")).toBeVisible()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(link)
})

test("#798: a member the list is refused to sees no organization invitations section and no error", async ({ page }) => {
  await page.addInitScript(refuseOrgInvites, ORG_INVITES)
  await page.goto(`${SITE}/org/members`)
  await expect(page.getByTestId("pending-invites").getByRole("cell", { name: "pending@example.com", exact: true })).toBeVisible()
  await expect.poll(() => orgInviteReads(page)).toBe(1)
  // A refused list is asked once: the client's default is one more try after a second.
  await page.waitForTimeout(2500)
  expect(await orgInviteReads(page)).toBe(1)
  await expect(page.getByTestId("pending-org-invites")).toHaveCount(0)
  await expect(page.getByText("list refused")).toHaveCount(0)
})

// The dialog of "Invite to organization", from the button to Done.
async function sendOrgInvite(page: Page, address: string) {
  await page.getByRole("button", { name: "Invite to organization" }).click()
  await page.getByRole("textbox", { name: "Email" }).fill(address)
  await page.getByRole("button", { name: "Send invite" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Done" }).click()
}

// Invites the address and waits for the good reread: the section shows the new row.
async function inviteToOrg(page: Page, address: string) {
  await sendOrgInvite(page, address)
  await expect(page.getByTestId("pending-org-invites").getByRole("cell", { name: address, exact: true })).toBeVisible()
}

test("#822: the organization invitations leave the page when the list is refused on coming back to it", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  await inviteToOrg(page, "kate@example.com")
  expect(await orgInviteReads(page)).toBe(2)

  await page.evaluate(refuseOrgInvites, ORG_INVITES)
  // Away and back once the list is older than the 15 s it counts as fresh for (staleTime, main.tsx): it is read again.
  await page.getByRole("link", { name: "Roles", exact: true }).click()
  await expect(page.getByRole("heading", { name: "Roles", level: 1 })).toBeVisible()
  await page.clock.setFixedTime(Date.now() + 16_000)
  await page.getByRole("link", { name: "Members", exact: true }).click()
  await expect.poll(() => orgInviteReads(page)).toBe(3)
  await expect(page.getByTestId("pending-org-invites")).toHaveCount(0)
  // No message for the refusal, and the rest of the page is there.
  await expect(page.getByText("list refused")).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Invite to organization" })).toBeVisible()
})

test("#822: the organization invitations leave the page when the list is refused right after an invite", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  await inviteToOrg(page, "kate@example.com")
  expect(await orgInviteReads(page)).toBe(2)

  await page.evaluate(refuseOrgInvites, ORG_INVITES)
  await sendOrgInvite(page, "lee@example.com")
  await expect.poll(() => orgInviteReads(page)).toBe(3)
  await expect(page.getByTestId("pending-org-invites")).toHaveCount(0)
  await expect(page.getByText("list refused")).toHaveCount(0)
})

test("#822: an open Revoke confirmation closes when a background read of the list fails, and stays closed", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  await inviteToOrg(page, "kate@example.com")
  await page.getByRole("button", { name: "Revoke the organization invitation of kate@example.com" }).click()
  const confirm = page.getByRole("dialog").filter({ hasText: "Revoke the organization invitation of kate@example.com?" })
  await expect(confirm).toBeVisible()

  // The network comes back once the list is stale: the list is read again behind the open dialog, and refused.
  const reconnect = () =>
    page.evaluate(() => {
      window.dispatchEvent(new Event("offline"))
      window.dispatchEvent(new Event("online"))
    })
  await page.evaluate(refuseOrgInvites, ORG_INVITES)
  await page.clock.setFixedTime(Date.now() + 16_000)
  await reconnect()
  await expect.poll(() => orgInviteReads(page)).toBe(3)
  await expect(page.getByTestId("pending-org-invites")).toHaveCount(0)
  await expect(confirm).toHaveCount(0)

  // The list is readable again: the section comes back, the confirmation does not.
  await page.evaluate(() => {
    ;(globalThis as { __mockLatency?: unknown }).__mockLatency = undefined
  })
  await page.clock.setFixedTime(Date.now() + 32_000)
  await reconnect()
  await expect.poll(() => orgInviteReads(page)).toBe(4)
  await expect(page.getByTestId("pending-org-invites").getByRole("cell", { name: "kate@example.com", exact: true })).toBeVisible()
  await expect(page.getByRole("dialog")).toHaveCount(0)
})

// The mock API itself, asked as the page asks it: what a person who tries the Members page in mock mode gets.
const mockOrgInvites = (page: Page, addresses: string[]) =>
  page.evaluate(
    async ([api, addresses]) => {
      const { apiFetch } = await import(/* @vite-ignore */ api as string)
      const made: string[] = []
      for (const email of addresses) {
        made.push((await apiFetch("/organizations/org-acme/member", { method: "POST", body: { email, role: "MEMBER" } })).inviteUrl)
      }
      const listed: { email: string; inviteUrl: string }[] = await apiFetch("/organizations/org-acme/invites")
      return { made, listed: listed.map(({ email, inviteUrl }) => ({ email, inviteUrl })) }
    },
    ["/src/lib/api.ts", addresses] as const,
  )

test("#822: the mock replaces an organization invitation of the same address, as the API does", async ({ page }) => {
  await page.goto(`${SITE}/org/members`)
  await expect(page.getByTestId("pending-org-invites")).toContainText("No pending invitations.")
  const { made, listed } = await mockOrgInvites(page, ["kate@example.com", " Kate@Example.com "])
  // One address, whatever its case and the spaces around it: one row, with the link of the second invitation.
  expect(made).toHaveLength(2)
  expect(listed).toEqual([{ email: "kate@example.com", inviteUrl: made[1] }])
})

test("UX 1: the create form says a key-only server cannot be reached where there is no public network", async ({ page }) => {
  await page.goto(`${BARE}/servers/new`)
  const note = page.getByTestId("no-public-network")
  await expect(note).toContainText("a key pair alone only lets you in from another server on the same network")
  await expect(note).toContainText("Set password")
  await page.getByRole("button", { name: "Password", exact: true }).click()
  await expect(note).toContainText("Log in with this password in Console")
  // UX 8: what applies when no group is ticked.
  await expect(page.getByTestId("default-group-hint")).toContainText("allows traffic only from this project's own networks")

  // A site with a public network says nothing.
  await page.goto(`${SITE}/servers/new`)
  await expect(page.getByTestId("default-group-hint")).toBeVisible()
  await expect(page.getByTestId("no-public-network")).toHaveCount(0)
})

test("UX 1: the server page says how to get in, by what the site offers", async ({ page }) => {
  await page.goto(`${BARE}/servers/res-server-001`)
  const access = page.getByTestId("server-access")
  await expect(access).toContainText("This site gives this project no public network")
  await expect(access).toContainText("More actions → Set password, then More actions → Console")

  await page.goto(`${SITE}/servers/res-server-001`)
  await expect(page.getByTestId("server-access")).not.toContainText("no public network")
})

test("UX 1: a failed public network lookup is not shown as a site without a public network", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as { __mockLatency?: (call: string) => number | undefined }).__mockLatency = (call) => {
      if (call.startsWith("GET /project/prj-staging/public-networks")) throw new Error("lookup failed")
      return undefined
    }
  })
  await page.goto(`${BARE}/servers/res-server-001`)
  await expect(page.getByRole("button", { name: /more actions/i })).toBeVisible()
  // The lookup is tried twice (one retry) before the page gives up on it.
  await expect
    .poll(() => page.evaluate(() => ((globalThis as { __mockCalls?: string[] }).__mockCalls ?? []).filter((c) => c.includes("/public-networks")).length))
    .toBeGreaterThanOrEqual(2)
  await page.waitForTimeout(500)
  await expect(page.getByTestId("server-access")).toHaveCount(0)
})

test("UX 10: hard reboot is offered and asks first", async ({ page }) => {
  await page.goto(`${SITE}/servers/res-server-001`)
  await page.getByRole("button", { name: /more actions/i }).click()
  await page.getByRole("menuitem", { name: "Hard reboot" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("unsaved data in the guest is lost")
  await dialog.getByRole("button", { name: /confirm|hard reboot/i }).last().click()
  await expect(page.getByText("Hard reboot requested")).toBeVisible()
  const calls = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
  expect(calls.some((c) => c.startsWith("POST /project/prj-aurora/cloud/res-server-001/action"))).toBe(true)
})

test("UX 3: the load balancer page says what the operator must enable instead of failing at create", async ({ page }) => {
  await page.goto(`${BARE}/load-balancers`)
  const warning = page.getByTestId("lb-site-warning")
  await expect(warning).toContainText("No public network is available to this project")
  await expect(warning).toContainText("debian-13, is not in this site's image catalog")
  for (const button of await page.getByRole("button", { name: "Create load balancer" }).all()) {
    await expect(button).toBeDisabled()
  }

  await page.goto(`${SITE}/load-balancers`)
  await expect(page.getByRole("button", { name: "Create load balancer" }).first()).toBeEnabled()
  await expect(page.getByTestId("lb-site-warning")).toHaveCount(0)
})

test("UX 3: the file shares page warns before the create dialog is opened", async ({ page }) => {
  await page.goto(`${SITE}/file-shares`)
  await expect(page.getByTestId("share-site-warning")).toContainText("cannot reach the file server 192.0.2.100")
})

test("UX 5: the rule form has a protocol list, a description, says its direction, and edits a rule in one action", async ({ page }) => {
  await page.goto(`${SITE}/security-groups`)
  await page.getByRole("link", { name: "web-ingress" }).click()
  await expect(page.getByRole("cell", { name: "HTTPS", exact: true })).toBeVisible()

  await page.getByRole("button", { name: "Add rule" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("combobox", { name: "Direction" })).toContainText("Inbound")
  // Protocol is a list of what the API takes; one without ports closes the port fields.
  await dialog.getByRole("combobox", { name: "Protocol" }).click()
  for (const name of ["TCP", "UDP", "SCTP", "ICMP", "GRE", "ESP", "AH", "IP in IP", "OSPF", "UDP-Lite", "Any protocol"]) {
    await expect(page.getByRole("option", { name, exact: true })).toBeVisible()
  }
  await page.getByRole("option", { name: "GRE", exact: true }).click()
  await expect(dialog.getByLabel("Port from")).toBeDisabled()
  await dialog.getByRole("combobox", { name: "Protocol" }).click()
  await page.getByRole("option", { name: "TCP", exact: true }).click()
  await dialog.getByLabel("Port from").fill("22")
  await dialog.getByLabel(/Source range/).fill("203.0.113.0/24")
  await dialog.getByLabel("Description (optional)").fill("ssh, office")
  await dialog.getByRole("button", { name: "Add rule" }).click()
  await expect(page.getByText("Rule added")).toBeVisible()
  const row = page.getByRole("row", { name: /ssh, office/ })
  await expect(row).toContainText("203.0.113.0/24")

  // A cancelled attempt leaves nothing in the form.
  await page.getByRole("button", { name: "Add rule" }).click()
  await page.getByRole("dialog").getByLabel("Port from").fill("9999")
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "Add rule" }).click()
  await expect(page.getByRole("dialog").getByLabel("Port from")).toHaveValue("")
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()

  // Edit: the form opens on the rule, and one save replaces it.
  await row.getByRole("button", { name: "Edit rule" }).click()
  const edit = page.getByRole("dialog")
  await expect(edit.getByLabel("Port from")).toHaveValue("22")
  await expect(edit.getByLabel("Description (optional)")).toHaveValue("ssh, office")
  await edit.getByLabel("Port from").fill("2222")
  await edit.getByRole("button", { name: "Save rule" }).click()
  await expect(page.getByText("Rule changed")).toBeVisible()
  await expect(page.getByRole("row", { name: /ssh, office/ })).toContainText("2222")
  await expect(page.getByRole("row", { name: /ssh, office/ })).toHaveCount(1)
})

test("UX 9: a network create says what it is waiting for", async ({ page }) => {
  // The create waits for the network to be applied on the nodes, as on a real site.
  await page.addInitScript(() => {
    ;(globalThis as { __mockLatency?: (call: string) => number | undefined }).__mockLatency = (call) =>
      call === "POST /project/prj-aurora/cloud" ? 2500 : undefined
  })
  await page.goto(`${SITE}/networks`)
  await page.getByRole("button", { name: /create network/i }).first().click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Name").fill("t-net")
  await dialog.getByRole("button", { name: "Create network" }).click()
  await expect(dialog.getByTestId("network-create-progress")).toContainText("applying it on every node")
  await expect(page.getByText('Network "t-net" created')).toBeVisible()
})
