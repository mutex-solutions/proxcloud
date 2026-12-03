import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

// The console's firewall (v0.14.0, against the mock app): rules by group, ICMP type and code, the protocols added,
// a group's description, the project's limits, the outbound switch of a server, and the banner of a site whose
// firewall is not enforcing. Screenshots of each page go to e2e/shots/firewall-*.png.

const P = "/p/prj-aurora"

async function axe(page: Page, scope?: string) {
  // A page is scanned once its toasts are gone: the app's success toast is not part of the page under test.
  if (!scope) await expect(page.locator("[data-sonner-toast]")).toHaveCount(0, { timeout: 10_000 })
  let builder = new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
  if (scope) builder = builder.include(scope)
  // The white-on-brand primary button is the one documented contrast exception (e2e/a11y.spec.ts): excluded by node.
  const results = await builder.exclude('button[class*="bg-primary"]').exclude('a[class*="bg-primary"]').analyze()
  expect(results.violations.map((v) => ({ id: v.id, nodes: v.nodes.map((n) => n.target) }))).toEqual([])
}

async function choose(page: Page, box: string, option: string) {
  await page.getByRole("dialog").getByRole("combobox", { name: box, exact: true }).click()
  await page.getByRole("option", { name: option, exact: true }).click()
}

// What the page sent with its last ADD_RULE or UPDATE_RULE (the mock keeps it).
const lastRule = (page: Page) => page.evaluate(() => (globalThis as { __lastRuleData?: Record<string, unknown> }).__lastRuleData)

async function shot(page: Page, name: string, theme: string) {
  await page.waitForTimeout(300)
  await page.screenshot({ path: `e2e/shots/firewall-${name}-${theme}.png`, animations: "disabled", fullPage: true })
}

const noSideScroll = async (page: Page) =>
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(1)

for (const theme of ["light", "dark"]) {
  test.describe(`[${theme}]`, () => {
    test.beforeEach(async ({ page }) => {
      await page.emulateMedia({ reducedMotion: "reduce" })
      await page.addInitScript((value) => localStorage.setItem("proxcloud.theme", value), theme)
    })

    test("a group has a description; rules by group, by ICMP type and code, and the new protocols", async ({ page }) => {
      await page.goto(`${P}/security-groups`)
      await expect(page.getByRole("row", { name: /db/ })).toContainText("PostgreSQL from the web servers")
      await page.getByRole("button", { name: "Create security group" }).first().click()
      const create = page.getByRole("dialog")
      await create.getByLabel("Name").fill("cache")
      await create.getByLabel("Description (optional)").fill("Valkey for the web servers")
      await axe(page, '[role="dialog"]')
      await create.getByRole("button", { name: "Create security group" }).click()
      await expect(create).not.toBeVisible()
      await expect(page.getByRole("row", { name: /cache/ })).toContainText("Valkey for the web servers")
      await shot(page, "groups", theme)

      // The rules as they are: ping only, and a DROP the operator made in Proxmox, which can be deleted, not edited.
      await page.getByRole("link", { name: "web-ingress" }).click()
      const ping = page.getByRole("row", { name: /ping/ })
      await expect(ping).toContainText("ICMP")
      await expect(ping).toContainText("echo-request")
      const drop = page.getByRole("row", { name: /no RDP/ })
      await expect(drop).toContainText("Drop")
      await expect(drop.getByRole("button", { name: "Edit rule" })).toBeDisabled()
      await expect(drop.getByRole("button", { name: "Delete rule" })).toBeEnabled()

      // A rule from the servers of another group, for one ICMP type and code.
      await page.getByRole("button", { name: "Add rule" }).click()
      const dialog = page.getByRole("dialog")
      await dialog.getByRole("combobox", { name: "Protocol" }).click()
      for (const name of ["IP in IP", "OSPF", "UDP-Lite"]) await expect(page.getByRole("option", { name, exact: true })).toBeVisible()
      await page.getByRole("option", { name: "ICMP", exact: true }).click()
      await choose(page, "ICMP type", "Fragmentation needed")
      await choose(page, "Source", "The servers of a security group")
      // Which networks qualify, by name.
      await expect(dialog.getByTestId("rule-group-networks")).toContainText("in this project, net-private.")
      await expect(dialog.getByRole("button", { name: "Add rule" })).toBeDisabled()
      await choose(page, "Security group", "db")
      await dialog.getByLabel("Description (optional)").fill("path MTU from db")
      await axe(page, '[role="dialog"]')
      await shot(page, "rule-by-group", theme)
      await dialog.getByRole("button", { name: "Add rule" }).click()
      await expect(dialog).not.toBeVisible()
      expect(await lastRule(page)).toEqual({ direction: "ingress", protocol: "icmp", icmpType: 3, icmpCode: 4, remoteGroupId: "sg-2", description: "path MTU from db" })
      const mtu = page.getByRole("row", { name: /path MTU from db/ })
      await expect(mtu).toContainText("servers of db")
      await expect(mtu).toContainText("fragmentation-needed")

      // UPDATE_RULE replaces the whole rule: an edit sends the ICMP type, the code and the group back, or it would
      // store a rule for every ICMP type from anywhere.
      await mtu.getByRole("button", { name: "Edit rule" }).click()
      await expect(dialog.getByRole("combobox", { name: "ICMP type" })).toContainText("Fragmentation needed")
      await dialog.getByLabel("Description (optional)").fill("path MTU from the database")
      await dialog.getByRole("button", { name: "Save rule" }).click()
      await expect(dialog).not.toBeVisible()
      expect(await lastRule(page)).toMatchObject({ protocol: "icmp", icmpType: 3, icmpCode: 4, remoteGroupId: "sg-2", description: "path MTU from the database" })
      await ping.getByRole("button", { name: "Edit rule" }).click()
      await expect(dialog.getByRole("combobox", { name: "ICMP type" })).toContainText("Echo request (ping)")
      await dialog.getByLabel("Description (optional)").fill("ping from the project")
      await dialog.getByRole("button", { name: "Save rule" }).click()
      await expect(dialog).not.toBeVisible()
      const edited = await lastRule(page)
      expect(edited).toEqual({ direction: "ingress", protocol: "icmp", icmpType: 8, remoteIpPrefix: "10.0.0.0/24", description: "ping from the project", ruleId: "sgr-3" })
      await expect(page.getByRole("row", { name: /ping from the project/ })).toContainText("echo-request")

      // An outbound rule: the answer says where it is enforced, and no page says it restricts nothing.
      await page.getByRole("button", { name: "Add rule" }).click()
      await choose(page, "Direction", "Outbound")
      await dialog.getByLabel("Port from").fill("443")
      await dialog.getByLabel(/Destination range/).fill("198.51.100.0/24")
      await dialog.getByRole("button", { name: "Add rule" }).click()
      await expect(page.getByTestId("sg-egress-enforced")).toContainText("Enforced on 1 of 2 servers that use this group")
      expect(await lastRule(page)).toEqual({ direction: "egress", protocol: "tcp", portRangeMin: 443, remoteIpPrefix: "198.51.100.0/24" })
      await expect(page.getByTestId("sg-egress-note")).toContainText("applies only on a server whose outbound traffic is filtered")
      await expect(page.getByText(/restricts nothing/)).toHaveCount(0)
      await axe(page)
      await noSideScroll(page)
      await shot(page, "rules", theme)

      // The link to the remote group keeps this page mounted: that group's page shows its own outbound note and no
      // "Enforced on" number of the group the rule was saved in. Its rule made in Proxmox with a protocol number
      // cannot be edited (the form would store TCP on every port), only deleted.
      await page.getByRole("row", { name: /path MTU from the database/ }).getByRole("link", { name: "servers of db" }).click()
      await expect(page.getByRole("row", { name: /package mirror/ })).toBeVisible()
      await expect(page.getByTestId("sg-egress-note")).toBeVisible()
      await expect(page.getByTestId("sg-egress-enforced")).toHaveCount(0)
      const byNumber = page.getByRole("row", { name: /ssh by number/ })
      await expect(byNumber.getByRole("button", { name: "Edit rule" })).toBeDisabled()
      await expect(byNumber.getByRole("button", { name: "Delete rule" })).toBeEnabled()
    })

    test("the project's limits and a member on a network with DHCP are refused in the dialog", async ({ page }) => {
      // The project holds two groups and seven rules of its own (the cluster's group is the platform's).
      await page.addInitScript(() => {
        ;(globalThis as { __mockSgLimits?: unknown }).__mockSgLimits = { groups: 2, rules: 7 }
      })
      await page.goto(`${P}/security-groups`)
      await page.getByRole("button", { name: "Create security group" }).first().click()
      const dialog = page.getByRole("dialog")
      await dialog.getByLabel("Name").fill("one-too-many")
      await dialog.getByRole("button", { name: "Create security group" }).click()
      await expect(dialog.getByRole("alert")).toHaveText("Quota exceeded for securityGroups: 2 in use, 1 requested, limit 2")
      await expect(dialog.getByLabel("Name")).toHaveValue("one-too-many")
      await axe(page, '[role="dialog"]')
      await dialog.getByRole("button", { name: "Cancel" }).click()

      await page.getByRole("link", { name: "web-ingress" }).click()
      await page.getByRole("button", { name: "Add rule" }).click()
      await dialog.getByLabel("Port from").fill("8080")
      await dialog.getByRole("button", { name: "Add rule" }).click()
      await expect(dialog.getByRole("alert")).toHaveText("Quota exceeded for securityGroupRules: 7 in use, 1 requested, limit 7")
      await expect(dialog.getByLabel("Port from")).toHaveValue("8080")
      await axe(page, '[role="dialog"]')
      await shot(page, "rule-limit", theme)
      await dialog.getByRole("button", { name: "Cancel" }).click()

      // A server of the named group sits on a network with DHCP: the rule is refused with the server's name.
      await page.evaluate(() => {
        ;(globalThis as { __mockSgLimits?: unknown; __mockDhcpMember?: string }).__mockSgLimits = undefined
        ;(globalThis as { __mockDhcpMember?: string }).__mockDhcpMember = "web-02"
      })
      await page.getByRole("button", { name: "Add rule" }).click()
      await choose(page, "Source", "The servers of a security group")
      await choose(page, "Security group", "db")
      await dialog.getByRole("button", { name: "Add rule" }).click()
      await expect(dialog.getByRole("alert")).toContainText("Server web-02 uses security group db and is on a network with DHCP")
      await expect(dialog).toBeVisible()
    })

    test("a server's outbound traffic is switched from the Security tab, with the sentence on DNS", async ({ page }) => {
      await page.goto(`${P}/servers/res-server-001`)
      await page.getByRole("tab", { name: "Security" }).click()
      const card = page.getByTestId("server-outbound")
      const toggle = card.getByRole("switch", { name: "Filter outbound traffic" })
      await expect(toggle).not.toBeChecked()
      await expect(card.getByTestId("server-outbound-state")).toContainText("Open: this server can send to any address")
      await expect(card).toContainText("DNS answers every name")
      await toggle.click()
      await expect(toggle).toBeChecked()
      await expect(card.getByTestId("server-outbound-state")).toContainText("Filtered: this server reaches only what the outbound rules")
      await axe(page)
      await noSideScroll(page)
      await shot(page, "server-outbound", theme)
      await toggle.click()
      await expect(toggle).not.toBeChecked()

      // Set to deny, and its last check did not find it filtered: the page does not call it filtered.
      await page.goto(`${P}/servers/res-server-002`)
      await page.getByRole("tab", { name: "Security" }).click()
      await expect(page.getByRole("switch", { name: "Filter outbound traffic" })).toBeChecked()
      await expect(page.getByTestId("server-outbound-state")).toContainText("Asked to be filtered, not confirmed")
      await expect(page.getByTestId("server-outbound-state")).not.toContainText("Filtered:")
      await expect(page.getByTestId("server-outbound-not-enforced")).toContainText("treat this server's outbound traffic as open")
      await axe(page)
      await shot(page, "server-outbound-not-enforced", theme)
    })

    test("a site whose firewall is not enforcing: a banner on the group and server pages, and no filter switched on", async ({ page }) => {
      await page.addInitScript(() => {
        ;(globalThis as { __mockFirewallNotEnforcing?: boolean }).__mockFirewallNotEnforcing = true
      })
      for (const path of ["security-groups", "security-groups/res-security-group-002", "servers", "servers/res-server-001"]) {
        await page.goto(`${P}/${path}`)
        await expect(page.getByTestId("firewall-not-enforcing")).toContainText("This site's firewall is not enforcing")
      }
      await page.getByRole("tab", { name: "Security" }).click()
      await expect(page.getByRole("switch", { name: "Filter outbound traffic" })).toBeDisabled()
      await expect(page.getByTestId("server-outbound")).toContainText("cannot be switched on while this site's firewall is not enforcing")
      await axe(page)
      await noSideScroll(page)
      await shot(page, "banner", theme)
    })
  })
}

test("a site whose firewall enforces shows no banner", async ({ page }) => {
  for (const path of ["security-groups", "servers/res-server-001"]) {
    await page.goto(`${P}/${path}`)
    await expect(page.getByRole("heading").first()).toBeVisible()
    await page.waitForLoadState("networkidle")
    await expect(page.getByTestId("firewall-not-enforcing")).toHaveCount(0)
  }
})

test("a phone-width rule dialog does not scroll sideways", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto(`${P}/security-groups/res-security-group-002`)
  await page.getByRole("button", { name: "Add rule" }).click()
  await choose(page, "Source", "The servers of a security group")
  const dialog = page.getByRole("dialog")
  expect(await dialog.evaluate((node) => node.scrollWidth - node.clientWidth)).toBeLessThanOrEqual(1)
  await noSideScroll(page)
})
