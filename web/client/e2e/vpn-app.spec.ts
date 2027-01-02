import { expect, test, type Page } from "@playwright/test"

const SITE = "/p/prj-aurora"
const DETAIL = `${SITE}/apps/res-app-vpn`
const TAILSCALE = "vpn-tailscale", HEADSCALE = "vpn-headscale"
const SIGN_IN = "Sign in at Tailscale"
const CANARY = "TransientLink42"
type VpnHooks = {
  __mockVpnOffers?: string[]; __mockVpnInstalled?: "ready" | "busy" | "stale-network"
  __mockAppVersion?: string; __mockVpnIsolationOff?: boolean
  __mockVpnState?: "needs_login" | "joined"; __mockVpnPending?: boolean; __mockVpnBadLink?: boolean; __mockVpnFirewallOff?: boolean
  __mockHeadscaleReady?: boolean; __mockHeadscaleInstalled?: "ready" | "no-rule" | "stale-dns"; __mockNoPublicNetwork?: boolean
  __mockCloudEnding?: string
}
type Hooks = VpnHooks & {
  __mockCalls?: string[]
  __mockAppBodies?: { call: string; body: Record<string, unknown> }[]
  __openedOfficial?: boolean; __openedOwn?: string[]; __tabClosed?: boolean; __release?: () => void
  __mockFail?: (call: string) => number | undefined
}
const seed = (page: Page, flags: VpnHooks) => page.addInitScript((flags) => void Object.assign(globalThis, flags), flags)
const set = (page: Page, flags: VpnHooks) => page.evaluate((flags) => void Object.assign(globalThis, flags), flags)
const sent = (page: Page, call: string) => page.evaluate((name) => ((globalThis as Hooks).__mockAppBodies ?? []).filter((x) => x.call === name).map((x) => x.body), call)
const reads = (page: Page) => page.evaluate(() => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => c.endsWith("/vpn/status")).length)
const go = (page: Page, path: string) => page.evaluate((next) => { history.pushState({}, "", next); dispatchEvent(new PopStateEvent("popstate")) }, path)
// Takes rights away without a reload, which would bring them back.
const permissions = (page: Page, granted: string[]) => page.evaluate(async (granted) => {
  const platform = "/src/mocks/fixtures/platform.ts", data = "/src/mocks/db.ts"
  const [{ organizations }, { db }] = await Promise.all([import(/* @vite-ignore */ platform), import(/* @vite-ignore */ data)])
  organizations[0].currentUserPermissions = granted
  for (const p of db.projects) p.memberships = []
}, granted)
const choose = async (page: Page, field: string, option: string | RegExp) => {
  await page.getByRole("combobox", { name: field }).click()
  await page.getByRole("option", { name: option }).click()
}
const detail = (page: Page) => page.getByRole("region", { name: "VPN", exact: true })

async function popups(page: Page) {
  // Never navigate to the external provider in a fixture. Check the tab setup and the final click instead.
  await page.addInitScript((canary) => {
    window.open = (path) => {
      if (path !== "about:blank") throw new Error("Unexpected popup destination")
      const tab = {
        opener: window as Window | null, closed: false, close: () => { tab.closed = (globalThis as Hooks).__tabClosed = true },
        document: { createElement: () => ({
          href: "", rel: "", click() {
            const safe = tab.opener === null && this.rel === "noopener noreferrer"
            ;(globalThis as Hooks).__openedOfficial = safe && this.href === `https://login.tailscale.com/a/${canary}`
            if (safe && this.href.startsWith("https://vpn.example.net/")) ((globalThis as Hooks).__openedOwn ??= []).push(this.href)
          },
        }) },
      }
      return tab as unknown as Window
    }
  }, CANARY)
}

test("VPN card is absent by default and stays visible for an installed VPN", async ({ page }) => {
  await page.goto(`${SITE}/apps`)
  await expect(page.getByRole("heading", { name: "Team wiki" })).toBeVisible()
  await expect(page.getByRole("heading", { name: "VPN", exact: true })).toHaveCount(0)
  await seed(page, { __mockVpnInstalled: "ready" })
  await page.reload()
  await expect(page.getByRole("heading", { name: "VPN", exact: true })).toHaveCount(1)
  await expect(page.getByRole("link", { name: "Install VPN" })).toHaveCount(0)
  await expect(page.getByRole("link", { name: "project-vpn" })).toBeVisible()
})

test("single VPN form defaults to an available option and shows readiness separately", async ({ page }) => {
  await seed(page, { __mockVpnOffers: [HEADSCALE] })
  await page.goto(`${SITE}/apps/new/vpn`)
  const headscale = page.getByRole("radio", { name: /Host it yourself/ })
  await expect(headscale).toBeChecked()
  await expect(page.getByRole("radio", { name: /Connect to Tailscale/ })).toBeDisabled()
  await expect(page.getByText(/No routed public IPv4/)).toBeVisible()
  await expect(page.getByText(/operator has not enabled this option/)).toBeVisible()
  await seed(page, { __mockVpnOffers: [TAILSCALE, HEADSCALE] })
  await page.goto(`${SITE}/apps`)
  await expect(page.getByRole("heading", { name: "VPN", exact: true })).toHaveCount(1)
  await page.getByRole("link", { name: "Install VPN" }).click()
  await expect(page.getByRole("radio", { name: /Connect to Tailscale/ })).toBeChecked()
  await expect(page.getByText(/Missing image: debian-13/).last()).toBeVisible()
  await headscale.check()
  await expect(headscale).toBeChecked()
  await expect(page).toHaveURL(/\/apps\/new\/vpn$/)
})

test("VPN uses the same wizard, sends target row IDs and never refills a key", async ({ page }) => {
  await seed(page, { __mockVpnOffers: [TAILSCALE] })
  await page.goto(`${SITE}/apps/new/vpn`)
  const select = page.getByRole("combobox", { name: "Attached private network" })
  await select.click()
  await expect(page.getByRole("option", { name: "customer gateway" })).toHaveCount(0)
  await page.getByRole("option", { name: "net-private" }).click()
  await expect(page.getByText(/not be reachable: node-b/)).toBeVisible()
  const install = page.getByRole("button", { name: "Install", exact: true })
  await install.click()
  await expect(page.getByRole("alert")).toContainText("Choose networks in this project")
  expect(await sent(page, "create")).toHaveLength(0)
  const office = page.getByRole("checkbox", { name: /office.*198\.51\.100\.0\/24/ })
  await office.focus()
  await page.keyboard.press("Space")
  await expect(office).toBeChecked()
  const join = page.getByRole("combobox", { name: "How the router joins your account" })
  await expect(join).toContainText(SIGN_IN)
  const key = page.getByLabel(/^Auth key/)
  await expect(key).toHaveCount(0)
  await join.click()
  await page.getByRole("option", { name: /Use an auth key/ }).click()
  await expect(key).toHaveAttribute("type", "password")
  await expect(key).toHaveAccessibleDescription(/can enroll more devices until revoked/)
  await key.fill("tskey-client-TestCanary")
  await join.click()
  await page.getByRole("option", { name: SIGN_IN }).click()
  await join.click()
  await page.getByRole("option", { name: /Use an auth key/ }).click()
  await expect(key).toHaveValue("")
  await join.click()
  await page.getByRole("option", { name: SIGN_IN }).click()
  await page.getByLabel("Use a prepared account rule").check()
  await expect(page.getByText(/Do not replace the policy/)).toBeVisible()
  await expect(page.getByText(/"autoApprovers"/)).toBeVisible()
  await expect(page.getByRole("region", { name: "What will be made" })).toContainText(/Total.*\/mo/)
  await expect(async () => { await install.click({ timeout: 700 }); await expect(page).toHaveURL(/\/apps\/res-new/, { timeout: 500 }) }).toPass()
  expect(await sent(page, "create")).toEqual([expect.objectContaining({ app: TAILSCALE, networkId: "net-priv-1", values: { join: "signIn", networks: ["res-vpn-office"], prepared: true } })])
})

test("VPN installer reports the operator action required by check and create", async ({ page }) => {
  await seed(page, { __mockVpnOffers: [TAILSCALE], __mockVpnIsolationOff: true })
  await page.goto(`${SITE}/apps/new/vpn`)
  await page.getByRole("combobox", { name: "Attached private network" }).click()
  await page.getByRole("option", { name: "net-private" }).click()
  const install = page.getByRole("button", { name: "Install", exact: true })
  const isolation = "VPNs need enforced tenant network isolation at this location. Ask your operator."
  await expect(page.getByRole("alert")).toHaveText(isolation)
  expect(await sent(page, "create")).toHaveLength(0)

  await set(page, { __mockVpnIsolationOff: false })
  await install.click()
  await page.getByRole("checkbox", { name: /^office/ }).check()
  await expect(page.getByText("Review the selected networks and price, then press Install.")).toBeVisible()
  await set(page, { __mockVpnIsolationOff: true })
  await install.click()
  await expect(page.getByRole("alert")).toHaveText(isolation)
  expect(await sent(page, "create")).toHaveLength(1)
})

test("sign-in is click-only, validates its one-time destination, and supports fallback and account confirmation", async ({ page }) => {
  await seed(page, { __mockVpnInstalled: "ready", __mockVpnBadLink: true })
  await popups(page)
  await page.clock.install()
  await page.goto(DETAIL)
  const signIn = page.getByRole("button", { name: SIGN_IN, exact: true })
  await expect(signIn).toBeVisible()
  expect(await sent(page, "sign-in")).toEqual([])
  await signIn.click()
  await expect(detail(page).getByRole("alert")).toContainText("sign-in could not be opened")
  expect(await page.evaluate(() => (globalThis as Hooks).__openedOfficial)).toBeUndefined()
  await set(page, { __mockVpnBadLink: false })
  await page.getByRole("button", { name: "Renew sign-in link" }).click()
  await expect.poll(() => page.evaluate(() => (globalThis as Hooks).__openedOfficial)).toBe(true)
  await page.getByRole("button", { name: "Sign in without the prepared rule" }).click()
  await expect.poll(() => sent(page, "sign-in")).toEqual(["open", "renew", "without-rule"].map((mode) => expect.objectContaining({ mode, operationId: expect.any(String) })))
  const retained = await page.evaluate(() => [location.href, document.body.innerHTML, JSON.stringify(localStorage), JSON.stringify(sessionStorage), JSON.stringify((globalThis as Hooks).__mockAppBodies)].join(" "))
  expect(retained.includes(CANARY)).toBe(false)
  await expect(page.getByRole("region", { name: "Logins" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Show log" })).toBeVisible()

  await set(page, { __mockVpnState: "joined" })
  await page.clock.fastForward(5_000)
  await page.getByRole("button", { name: "Use another account" }).click()
  await expect(page.getByRole("dialog")).toContainText("Remove the old device yourself")
  expect(await sent(page, "sign-in")).toHaveLength(3)
  await page.getByRole("button", { name: "Sign out and switch account" }).click()
  await expect.poll(async () => (await sent(page, "sign-in")).at(-1)).toMatchObject({ mode: "other-account", expectedNodeId: "node-1" })
  await go(page, `${SITE}/apps`)
  await expect(detail(page)).toHaveCount(0)
  const before = await reads(page)
  await page.clock.fastForward(20_000)
  expect(await reads(page)).toBe(before)
})

test("the real sign-in tab sends no console referrer and has no opener", async ({ page, context }) => {
  await seed(page, { __mockVpnInstalled: "ready" })
  const expected = `https://login.tailscale.com/a/${CANARY}`
  await context.route(expected, async (route) => {
    await route.fulfill({ contentType: "text/html", body: "<title>Mock Tailscale</title>", headers: { "Cache-Control": "no-store" } })
  })
  await page.goto(DETAIL)
  const [tab, request] = await Promise.all([
    context.waitForEvent("page"),
    context.waitForEvent("request", { predicate: (r) => r.url() === expected }),
    page.getByRole("button", { name: SIGN_IN, exact: true }).click(),
  ])
  await expect(tab).toHaveTitle("Mock Tailscale")
  expect(await tab.evaluate(() => window.opener)).toBeNull()
  expect(await request.headerValue("referer")).toBeNull()
  await tab.close()
})

test("polling pauses when hidden and stops when approved, even without expiry", async ({ page }) => {
  await seed(page, { __mockVpnInstalled: "ready", __mockVpnState: "joined", __mockVpnPending: true })
  await page.clock.install()
  await page.goto(DETAIL)
  const vpn = detail(page)
  await expect(vpn).toContainText("Approval pending")
  await expect(vpn).toContainText("Disabled")
  const before = await reads(page)
  await page.evaluate(() => { Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true }); document.dispatchEvent(new Event("visibilitychange")) })
  await set(page, { __mockVpnPending: false })
  await page.clock.fastForward(20_000)
  expect(await reads(page)).toBe(before)
  await page.evaluate(() => { Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true }); document.dispatchEvent(new Event("visibilitychange")) })
  await page.clock.fastForward(5_100)
  await expect(vpn).toContainText("192.0.2.0/24: Approved")
  await expect(vpn.getByRole("link", { name: /Manage devices/ })).toHaveAttribute("href", "https://login.tailscale.com/admin/machines/100.64.0.1")
  const after = await reads(page)
  await page.clock.fastForward(30_000)
  expect(await reads(page)).toBe(after)
  await page.getByRole("button", { name: "Delete", exact: true }).click()
  await expect(page.getByRole("dialog")).toContainText("Access through this VPN ends immediately")
  await expect(page.getByRole("dialog")).toContainText("Remove the old device")
})

test("a degraded firewall is reported in the words of the API alone", async ({ page }) => {
  await seed(page, { __mockVpnInstalled: "ready", __mockVpnFirewallOff: true })
  await page.goto(DETAIL)
  await expect(detail(page).getByRole("alert")).toHaveText("Firewall enforcement is degraded. Stop the VPN and ask your operator to restore enforcement.")
})

test("readers cannot sign in; busy and inactive VPNs do not read live status", async ({ page }) => {
  await seed(page, { __mockVpnInstalled: "busy" })
  await page.goto(DETAIL)
  await expect(detail(page)).toContainText("after the app finishes its run")
  expect(await reads(page)).toBe(0)
  await seed(page, { __mockVpnInstalled: "ready" })
  await page.goto(`${DETAIL}?project-inactive`)
  await expect(page.getByTestId("project-status-notice")).toBeVisible()
  await expect(detail(page)).toContainText("project is inactive")
  expect(await reads(page)).toBe(0)

  await page.goto("/docs/guides/apps")
  await permissions(page, ["project:cloud_resource:read"])
  await go(page, DETAIL)
  await expect(detail(page)).toContainText("Sign-in needed")
  await expect(page.getByRole("button", { name: SIGN_IN, exact: true })).toHaveCount(0)
  expect(await sent(page, "sign-in")).toHaveLength(0)
})

for (const [scenario, flags] of [
  ["the offer is off", { __mockVpnOffers: [] }],
  ["a newer version is offered", { __mockVpnOffers: [TAILSCALE], __mockAppVersion: "1.1.0" }],
] satisfies [string, VpnHooks][]) {
  test(`VPN settings can change target networks when ${scenario}`, async ({ page }) => {
    await seed(page, { __mockVpnInstalled: "ready", ...flags })
    await page.goto(DETAIL)
    await page.getByRole("button", { name: "Settings" }).click()
    const dialog = page.getByRole("dialog")
    await expect(dialog.getByLabel(/^Auth key/)).toHaveCount(0)
    const attached = dialog.getByRole("checkbox", { name: /^net-private/ })
    await expect(attached).toBeChecked()
    await expect(dialog.getByRole("checkbox", { name: /customer gateway|remote office/ })).toHaveCount(0)
    await dialog.getByRole("checkbox", { name: /^office.*198\.51\.100\.0\/24, 203\.0\.113\.0\/24/ }).check()
    await attached.uncheck()
    await dialog.getByRole("button", { name: "Save" }).click()
    await expect(dialog).toHaveCount(0)
    expect(await sent(page, "SET_VALUES")).toEqual([{ values: { join: "key", prepared: true, networks: ["res-vpn-office"] } }])
    expect(await sent(page, "check")).toHaveLength(0)
  })
}

test("VPN update can replace a rejected target network", async ({ page }) => {
  await seed(page, { __mockVpnInstalled: "stale-network", __mockVpnOffers: [TAILSCALE], __mockAppVersion: "1.1.0" })
  await page.goto(DETAIL)
  const update = { name: "Update to 1.1.0" }
  await page.getByRole("button", update).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("button", update).click()
  await expect(dialog.getByRole("alert")).toContainText("Choose networks in this project.")
  await dialog.getByRole("button", { name: "Remove unavailable selections" }).click()
  await dialog.getByRole("checkbox", { name: /^office/ }).check()
  await dialog.getByRole("button", update).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "UPDATE")).toEqual([
    { version: "1.1.0" },
    { version: "1.1.0", values: { join: "key", prepared: true, networks: ["res-vpn-office"] } },
  ])
})

test("the VPN VM keeps power and read actions, not console or backup writes", async ({ page }) => {
  await seed(page, { __mockVpnInstalled: "ready" })
  await page.goto(`${SITE}/servers/res-vpn-router`)
  await expect(page.getByRole("link", { name: "project-vpn" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Console", exact: true })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Reboot", exact: true })).toBeVisible()
  await page.getByRole("tab", { name: "Backups" }).click()
  await expect(page.getByRole("button", { name: "Create backup" })).toHaveCount(0)
  await page.getByRole("tab", { name: "Security" }).click()
  await expect(page.getByRole("button", { name: "Add group" })).toHaveCount(0)
  await go(page, `${SITE}/servers/res-server-001`)
  await expect(page.getByRole("button", { name: "Console", exact: true })).toBeVisible()
})

const OWN = `${SITE}/apps/res-app-headscale`
const headscaleForm = async (page: Page, flags: VpnHooks = {}) => {
  await seed(page, { __mockVpnOffers: [HEADSCALE], __mockHeadscaleReady: true, ...flags })
  await page.goto(`${SITE}/apps/new/vpn`)
  await expect(page.getByRole("radio", { name: /Host it yourself/ })).toBeChecked()
}
const install = async (page: Page) => {
  const button = page.getByRole("button", { name: "Install", exact: true })
  await expect(async () => { await button.click({ timeout: 700 }); await expect(page).toHaveURL(/\/apps\/res-new/, { timeout: 500 }) }).toPass()
}

test("Headscale installs with a name of this cloud, no provider and the user's own address", async ({ page }) => {
  await headscaleForm(page, { __mockCloudEnding: "apps.example.net" })
  await page.getByRole("combobox", { name: "Attached private network" }).click()
  await expect(page.getByRole("option", { name: "dhcp office" })).toHaveCount(0)
  await page.getByRole("option", { name: "net-private" }).click()
  await page.getByRole("checkbox", { name: /^office/ }).check()
  await expect(page.getByRole("combobox", { name: "Sign-in provider" })).toContainText("None")
  await expect(page.getByLabel("Administrator email")).toHaveValue("dev@example.com")
  for (const label of ["Client ID", "Client secret", "Allowed email addresses"]) await expect(page.getByLabel(label)).toHaveCount(0)
  await expect(page.locator("input[type=password]")).toHaveCount(0)
  await expect(page.getByRole("group", { name: "Redirect address" })).toHaveCount(0)
  await expect(page.getByText(/its devices and policy are lost/)).toBeVisible()
  await page.getByLabel("Use a name of this cloud").check()
  await expect(page.getByLabel("VPN hostname")).toHaveCount(0)
  await expect(page.getByRole("region", { name: "What will be made" })).toContainText("Public address")
  await install(page)
  expect(await sent(page, "create")).toEqual([expect.objectContaining({
    app: HEADSCALE, networkId: "net-priv-1", publicNetworkId: "net-public-ext", cloudName: true, values: { networks: ["res-vpn-office"], adminEmail: "dev@example.com" },
  })])
})

test("Headscale shows the exact redirect address and only the fields of the chosen provider", async ({ page }) => {
  await headscaleForm(page, { __mockCloudEnding: "apps.example.net" })
  await page.getByLabel("Use a name of this cloud").check()
  await choose(page, "Sign-in provider", "Google")
  // The name of this cloud is not known before the install, so it cannot be registered.
  await expect(page.getByLabel("Use a name of this cloud")).toHaveCount(0)
  const redirect = page.getByRole("group", { name: "Redirect address" })
  await expect(redirect).toContainText("after your hostname is checked")
  const host = page.getByLabel("VPN hostname")
  await host.fill("vpn.example.org")
  await host.blur()
  await expect(redirect.locator("code")).toHaveText("https://vpn.example.org/dex/callback")
  await host.fill("other.example.org")
  await expect(redirect.locator("code")).toHaveCount(0)
  await host.blur()
  await expect(redirect.locator("code")).toHaveText("https://other.example.org/dex/callback")

  const only: Record<string, string> = { Google: "Google hosted domain", Microsoft: "Tenant ID", GitHub: "GitHub organization", "OpenID Connect (OIDC)": "Issuer URL" }
  for (const [provider, field] of Object.entries(only)) {
    await choose(page, "Sign-in provider", provider)
    await expect(page.getByLabel("Client secret")).toHaveAttribute("type", "password")
    await expect(redirect).toBeVisible()
    for (const label of Object.values(only)) await expect(page.getByLabel(label)).toHaveCount(label === field ? 1 : 0)
  }
})

test("Microsoft takes named people only, and a secret is never carried to another provider", async ({ page }) => {
  await headscaleForm(page)
  await choose(page, "Attached private network", "net-private")
  await page.getByRole("checkbox", { name: /^office/ }).check()
  await page.getByLabel("VPN hostname").fill("vpn.example.org")
  await choose(page, "Sign-in provider", "Google")
  await page.getByLabel("Client ID").fill("google-client")
  await page.getByLabel("Client secret").fill("google-canary")
  await choose(page, "Who may join", /at a domain/)
  await page.getByLabel("Allowed email domain").fill("example.org")
  await choose(page, "Sign-in provider", "Microsoft")
  await expect(page.getByLabel("Client ID")).toHaveValue("")
  await expect(page.getByLabel("Client secret")).toHaveValue("")
  await expect(page.getByLabel("Allowed email domain")).toHaveCount(0)
  const who = page.getByRole("combobox", { name: "Who may join" })
  await expect(who).toContainText("Only the people listed")
  await who.click()
  await expect(page.getByRole("option")).toHaveCount(1)
  await page.keyboard.press("Escape")
  await expect(page.getByText(/assign only named members of the tenant/)).toBeVisible()

  await page.getByRole("button", { name: "Install", exact: true }).click()
  await expect(page.getByRole("alert")).toContainText("Allowed user principal names: This field is required")
  await expect(page.getByRole("alert")).toContainText("Tenant ID: This field is required")
  expect(await sent(page, "create")).toHaveLength(0)
  await page.getByLabel("Client ID").fill("entra-client")
  await page.getByLabel("Client secret").fill("entra-canary")
  await page.getByLabel("Tenant ID").fill("11111111-2222-4333-8444-555555555555")
  await page.getByLabel("Allowed user principal names").fill("anna@example.org")
  await install(page)
  expect((await sent(page, "create")).map((b) => b.values)).toEqual([{
    hostname: "vpn.example.org", networks: ["res-vpn-office"], signIn: "microsoft", clientId: "entra-client", clientSecret: "sent",
    tenant: "11111111-2222-4333-8444-555555555555", people: "anna@example.org", adminEmail: "dev@example.com",
  }])
  await expect(page.getByLabel("Client secret")).toHaveCount(0)
  const kept = await page.evaluate(() => [location.href, document.body.innerHTML, JSON.stringify(localStorage), JSON.stringify(sessionStorage), JSON.stringify((globalThis as Hooks).__mockAppBodies)].join(" "))
  expect(kept).not.toMatch(/google-canary|entra-canary/)
})

test("Headscale needs a public network and cloud resource API access", async ({ page }) => {
  await headscaleForm(page, { __mockNoPublicNetwork: true })
  await expect(page.getByText("This project has no public network here. Ask your operator for one.")).toBeVisible()
  await page.getByRole("button", { name: "Install", exact: true }).click()
  await expect(page.getByRole("alert")).toContainText("Public network: Choose a public network")
  expect(await sent(page, "create")).toHaveLength(0)

  await seed(page, { __mockHeadscaleInstalled: "ready", __mockVpnOffers: [TAILSCALE, HEADSCALE] })
  await page.goto("/docs/guides/apps")
  await permissions(page, ["project:cloud_resource:read", "project:cloud_resource:manage"])
  await go(page, `${SITE}/apps/new/vpn`)
  await expect(page.getByRole("radio", { name: /Connect to Tailscale/ })).toBeChecked()
  await expect(page.getByRole("radio", { name: /Host it yourself/ })).toBeDisabled()
  await expect(page.getByText(/also needs cloud resource API access/)).toBeVisible()
  await go(page, OWN)
  await expect(page.getByRole("region", { name: "Logins" }).getByRole("button", { name: "Show" })).toBeDisabled()
  await expect(page.getByRole("button", { name: "Show log" })).toBeDisabled()
  expect(await sent(page, "reveal")).toHaveLength(0)
  // Nor a change, which the API would refuse. A delete needs no more than manage.
  await expect(page.getByText("To change, repair or update this app you need the permission project:cloud_resource:api_access in this project.")).toBeVisible()
  for (const name of ["Settings", "Repair"]) {
    await expect(page.getByRole("button", { name })).toBeDisabled()
    await expect(page.getByRole("button", { name })).toHaveAccessibleDescription(/project:cloud_resource:api_access/)
  }
  await expect(page.getByRole("button", { name: "Delete", exact: true })).toBeEnabled()
})

test("a missing access rule keeps the Headscale links, wrong DNS hides them", async ({ page }) => {
  await seed(page, { __mockHeadscaleInstalled: "no-rule" })
  await page.goto(OWN)
  const vpn = detail(page)
  await expect(vpn.getByRole("list", { name: "Access rules" })).toContainText("192.0.2.0/24: No access rule")
  await expect(vpn).toContainText("Add one in the Dashboard")
  await expect(vpn).toContainText("https://vpn.example.net/dex/callback")
  await expect(vpn).toContainText("There is no backup of this VPN")
  const links = page.getByRole("region", { name: "Links" })
  await expect(links.getByRole("button", { name: /^Dashboard/ })).toBeVisible()
  await expect(links.getByRole("button", { name: /^Connect/ })).toBeVisible()
  expect(await reads(page)).toBe(0)

  await seed(page, { __mockHeadscaleInstalled: "stale-dns" })
  await page.reload()
  await expect(vpn).toContainText("Dashboard and Connect are hidden")
  await expect(links).toHaveCount(0)
  await expect(page.getByRole("region", { name: "Left for you to do" })).toContainText("A record vpn.example.net")
})

test("an open Headscale page checks its name again before it opens a link", async ({ page }) => {
  await popups(page)
  await seed(page, { __mockHeadscaleInstalled: "ready" })
  await page.goto(OWN)
  const links = page.getByRole("region", { name: "Links" })
  const dashboard = links.getByRole("button", { name: /^Dashboard/ }), connect = links.getByRole("button", { name: /^Connect/ })
  const opened = () => page.evaluate(() => (globalThis as Hooks).__openedOwn ?? [])
  const closed = () => page.evaluate(() => (globalThis as Hooks).__tabClosed === true)
  await dashboard.click()
  await expect.poll(opened).toEqual(["https://vpn.example.net/admin"])
  expect(await closed()).toBe(false)

  await set(page, { __mockHeadscaleInstalled: "stale-dns" })
  await dashboard.click()
  await expect(links).toHaveCount(0)
  await expect(page.getByText(/Dashboard was not opened/)).toBeVisible()
  await expect(detail(page)).toContainText("Dashboard and Connect are hidden")
  expect(await closed()).toBe(true)
  // The page finds out by itself that the record is right again.
  await set(page, { __mockHeadscaleInstalled: "ready" })
  await expect(connect).toBeVisible({ timeout: 10_000 })

  await page.evaluate(() => void ((globalThis as Hooks).__mockFail = (call) => (call.endsWith("/apps/res-app-headscale") ? 503 : undefined)))
  await connect.click()
  await expect(links).toHaveCount(0)
  await expect(detail(page)).toContainText("Dashboard and Connect are hidden")
  expect(await opened()).toHaveLength(1)
  await page.evaluate(() => void ((globalThis as Hooks).__mockFail = undefined))
  await expect(connect).toBeVisible({ timeout: 10_000 })
  await connect.click()
  await expect.poll(opened).toEqual(["https://vpn.example.net/admin", "https://vpn.example.net/connect"])
})

for (const second of ["finds wrong DNS", "fails"]) {
  test(`a Headscale link never uses a check from before its click when its own check ${second}`, async ({ page }) => {
    await popups(page)
    await seed(page, { __mockHeadscaleInstalled: "ready" })
    await page.goto(OWN)
    const links = page.getByRole("region", { name: "Links" })
    await expect(links).toBeVisible()
    // Keeps the next good answer back after it was made.
    await page.evaluate(async () => {
      const api = "/src/lib/api.ts", router = "/src/mocks/router.ts"
      const [{ setMockHandler }, { dispatch }] = await Promise.all([import(/* @vite-ignore */ api), import(/* @vite-ignore */ router)])
      const hooks = globalThis as Hooks
      setMockHandler(async (path: string, opts: object) => {
        const answer = await dispatch(path, opts)
        if (path.endsWith("/apps/res-app-headscale") && !hooks.__release) await new Promise<void>((done) => { hooks.__release = done })
        return answer
      })
    })
    await links.getByRole("button", { name: /^Dashboard/ }).click()
    await expect.poll(() => page.evaluate(() => !!(globalThis as Hooks).__release)).toBe(true)

    if (second === "fails") await page.evaluate(() => void ((globalThis as Hooks).__mockFail = (call) => (call.endsWith("/apps/res-app-headscale") ? 503 : undefined)))
    else await set(page, { __mockHeadscaleInstalled: "stale-dns" })
    await links.getByRole("button", { name: /^Connect/ }).click()
    await expect(links).toHaveCount(0)
    await expect(page.getByText(/Dashboard was not opened/)).toBeVisible()
    await expect(page.getByText(/Connect was not opened/)).toBeVisible()

    await page.evaluate(() => (globalThis as Hooks).__release!())
    await page.waitForTimeout(500)
    await expect(links).toHaveCount(0)
    expect(await page.evaluate(() => (globalThis as Hooks).__openedOwn ?? [])).toEqual([])
  })
}

test("Headscale shows its login on request, can renew it and says what a delete loses", async ({ page }) => {
  await seed(page, { __mockHeadscaleInstalled: "ready" })
  await page.goto(OWN)
  const logins = page.getByRole("region", { name: "Logins" })
  await expect(logins).toContainText("dev@example.com")
  await expect(logins).not.toContainText("mock-vpn-password-1")
  await logins.getByRole("button", { name: "Show" }).click()
  await expect(logins).toContainText("mock-vpn-password-1")
  await logins.getByRole("button", { name: "Hide" }).click()
  await page.getByRole("button", { name: "Show log" }).click()
  await expect(page.getByRole("region", { name: "Log", exact: true })).toBeVisible()
  expect(await sent(page, "reveal")).toEqual([{ what: "logins" }, { what: "log" }])

  await page.getByRole("button", { name: "Delete", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("all enrolled devices and the access policy")
  await expect(dialog).toContainText("Remove any external identity provider registration")
  await page.evaluate(() => Object.assign(globalThis, { __mockFail: (call: string) => (call.startsWith("DELETE ") ? 403 : undefined), __mockFailMessage: "Permission required" }))
  await dialog.getByLabel(/^Type own-vpn/).fill("own-vpn")
  await dialog.getByRole("button", { name: "Delete", exact: true }).click()
  await expect(dialog.getByRole("alert")).toHaveText("Permission required")
  await dialog.getByRole("button", { name: "Cancel" }).click()

  await page.getByRole("button", { name: "Settings" }).click()
  await expect(dialog.getByLabel("VPN hostname")).toBeDisabled()
  await expect(dialog.getByLabel("Use a name of this cloud")).toHaveCount(0)
  await expect(dialog.getByLabel("Client secret")).toHaveValue("")
  await dialog.getByLabel("Allowed email addresses").fill("ben@example.net")
  await dialog.getByLabel("Make a new administrator password").check()
  await dialog.getByRole("button", { name: "Save" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page, "SET_VALUES")).toEqual([{ regenerate: ["adminPassword"], values: {
    hostname: "vpn.example.net", networks: [expect.any(String)], signIn: "google", clientId: "client-1", who: "list", people: "ben@example.net", adminEmail: "dev@example.com", expiryDays: 90,
  } }])
})
