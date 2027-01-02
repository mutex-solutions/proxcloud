import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

// Certificates that the portal gets and renews itself, on the mock app (src/mocks/handlers/certificates.ts). The page
// shows this only where the API says that the site offers it.
const PATH = "/p/prj-aurora/certificates"
type Hooks = {
  __mockIssuing?: boolean; __mockRecordsRight?: boolean; __mockCertificates?: object; __mockDnsTokens?: object[]; __mockDnsProviders?: "multiple" | "guarded" | "legacy"
  __mockCalls?: string[]; __mockFail?: (call: string) => number | undefined; __mockFailMessage?: string
  __lbConfig?: { listeners: Array<{ port: number; certificates?: string[] }> }; __mockListeners?: object[]; __mockLatency?: (call: string) => number | undefined
}
const issuing = (page: Page) => page.addInitScript(() => { (globalThis as Hooks).__mockIssuing = true })
const cfToken = (kind: string) => kind.padEnd(40, "-")
const calls = (page: Page, part: string) => page.evaluate((p) => ((globalThis as Hooks).__mockCalls ?? []).filter((c) => c.includes(p)), part)
const names = (page: Page) => page.getByRole("dialog").getByLabel("Domain names")
const row = (page: Page, name: string) => page.getByRole("row", { name: new RegExp(`^${name}`) })
// The names are looked up before they can be ordered, and the one button does both.
const order = async (page: Page, send = "Get certificate") => {
  await page.getByRole("dialog").getByRole("button", { name: "Check the names" }).click()
  await page.getByRole("dialog").getByRole("button", { name: send }).click()
}
const axe = async (page: Page) => expect((await new AxeBuilder({ page }).exclude("[data-sonner-toaster]").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()).violations.map((v) => [v.id, v.nodes.map((n) => n.target.join(" "))])).toEqual([])

// The mock answers every call the pages make.
let unanswered: string[]
test.beforeEach(({ page }) => {
  unanswered = []
  page.on("console", (m) => { if (m.text().includes("[mock] no handler")) unanswered.push(m.text()) })
})
test.afterEach(() => expect(unanswered).toEqual([]))

test("a site that gets no certificates itself shows nothing of it", async ({ page }) => {
  await page.goto(PATH)
  await expect(row(page, "shop-2027")).toBeVisible()
  await expect.poll(() => calls(page, "GET /project/prj-aurora/dns-credentials")).toHaveLength(1)
  await page.waitForLoadState("networkidle")
  await expect(page.getByText("could not be read")).toHaveCount(0)
  for (const name of [/portal renew/, /Renew certificate/, /in a cluster/, /Add token/, /^New certificate/]) await expect(page.getByRole("button", { name })).toHaveCount(0)
  await expect(page.getByRole("heading", { name: "DNS tokens" })).toHaveCount(0)
  await page.getByRole("button", { name: "Upload certificate" }).click()
  await expect(page.getByRole("dialog").getByLabel("Private key", { exact: true })).toBeVisible()
  await expect(page.getByRole("dialog").getByRole("tab")).toHaveCount(0)
  await expect(names(page)).toHaveCount(0)
})

test("an older API without these answers: the page takes uploads and says no error", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockFail = (call) => (/certificate-options|dns-credentials/.test(call) ? 404 : undefined) })
  await page.goto(PATH)
  await expect(row(page, "shop-2027")).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect(page.getByText("could not be read")).toHaveCount(0)
  await expect(page.getByRole("heading", { name: "DNS tokens" })).toHaveCount(0)
  await page.getByRole("button", { name: "Upload certificate" }).click()
  await expect(page.getByRole("dialog").getByLabel("Private key", { exact: true })).toBeVisible()
  await expect(page.getByText("Mock failure")).toHaveCount(0)
})

// It can open a connected domain under DNS all the same, so a new value has to have a place here.
test("a token that is stored already can be replaced and deleted where the site gets no certificates", async ({ page }) => {
  await page.addInitScript(() => {
    const g = globalThis as Hooks
    g.__mockDnsProviders = "legacy"
    g.__mockDnsTokens = [{ id: "dns-old", name: "old", provider: "cloudflare", zones: [{ name: "example.net", zoneId: "z", active: true, editable: false }] }]
  })
  await page.goto(PATH)
  await expect(page.getByText("This site gets no certificates by itself. A token can still open a domain under DNS.")).toBeVisible()
  await expect(page.getByRole("button", { name: "Add token" })).toHaveCount(0)
  await page.getByRole("button", { name: "Replace token old" }).click()
  await page.getByRole("dialog").getByLabel("Cloudflare API token").fill("cf-0123456789abcdef")
  await page.getByRole("dialog").getByRole("button", { name: "Replace token" }).click()
  await expect(page.getByText("DNS token old stored")).toBeVisible()
  await expect.poll(() => calls(page, "PUT /project/prj-aurora/dns-credentials/dns-old")).toHaveLength(1)
  await page.getByRole("button", { name: "Delete token old" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Delete" }).click()
  await expect(page.getByRole("heading", { name: "DNS tokens" })).toHaveCount(0)
})

test("from the form to a certificate in service, and nothing on the way reads as expired", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("button", { name: "Check the names" })).toBeDisabled()
  await names(page).fill("New.example.org\n*.new.example.org, new.example.org.")
  await dialog.getByLabel("Name", { exact: true }).focus() // leaves the field, which starts the check
  await expect(dialog.getByTestId("certificate-check")).toContainText("new.example.org: nothing to do")
  await axe(page)
  await dialog.getByRole("button", { name: "Get certificate" }).click()
  await expect(dialog).toHaveCount(0)

  const made = row(page, "new-example-org")
  await expect(made).toContainText("Being issued")
  await expect(made).toContainText("new.example.org, *.new.example.org")
  await expect(made).toContainText("Not issued yet")
  await expect(made).not.toContainText("Expired")
  await expect(made.getByRole("button", { name: /Renew/ })).toBeDisabled()
  await expect(made).toContainText("Renews by itself, about", { timeout: 25_000 })
  await expect(made).not.toContainText("Not issued yet")
  await axe(page)
  await made.getByRole("button", { name: "Renew certificate new-example-org now" }).click()
  await expect(made).toContainText("Being issued, the one in use still serves")

  // Files of the customer's own, also while the next one is on its way: it is an upload then, and the portal renews it no more.
  await made.getByRole("button", { name: "Replace certificate new-example-org" }).click()
  await expect(dialog).toContainText("the portal no longer renews this certificate")
  await dialog.getByLabel("Certificate chain", { exact: true }).fill("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
  await dialog.getByLabel("Private key", { exact: true }).fill("-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----\n")
  await dialog.getByRole("button", { name: "Replace", exact: true }).click()
  await dialog.getByRole("checkbox", { name: "Replace it all the same" }).click()
  await dialog.getByRole("button", { name: "Replace", exact: true }).click()
  await expect(page.getByText("Certificate new-example-org replaced")).toBeVisible()
  await expect(made).not.toContainText("Being issued")
  await expect(made.getByRole("button", { name: /^Renew/ })).toHaveCount(0)
  await expect(made.getByRole("button", { name: "Let the portal renew certificate new-example-org" })).toBeVisible()
})

test("one that is held, and one whose authority is offered no more, take files of the customer's own", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCertificates = {
      "shop-2027": { source: "acme", status: "WAITING", acme: { names: ["shop.example.org"], authority: "letsencrypt" }, reason: "No DNS token reaches it",
        places: [{ kind: "load-balancer", ref: "web-lb", name: "web-lb", state: "WAITING", reason: "The certificate authority wants this certificate replaced at once" }] },
      "api-2026": { source: "acme", status: "ACTION_NEEDED", acme: { names: ["api.example.org"], authority: "gone" }, reason: "The portal gets no certificates from this authority now" },
    }
  })
  await page.goto(PATH)
  const held = row(page, "shop-2027")
  await expect(held).toContainText("wants this certificate replaced at once")
  await expect(held.getByRole("button", { name: "Renew certificate shop-2027 now" })).toBeEnabled()
  await expect(held.getByRole("button", { name: "Replace certificate shop-2027" })).toBeEnabled()
  // The API refuses a renewal of the other one. Its other way is an authority that is offered, in the form of its names.
  const gone = row(page, "api-2026")
  await expect(gone.getByRole("button", { name: /^Renew/ })).toHaveCount(0)
  await expect(gone.getByRole("button", { name: "Replace certificate api-2026" })).toBeEnabled()
  await axe(page)
  await gone.getByRole("button", { name: "Change the names of certificate api-2026" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Save" }).click()
  await expect(page.getByText("The portal gets certificate api-2026 from now on")).toBeVisible()
  await held.getByRole("button", { name: "Replace certificate shop-2027" }).click()
  await expect(page.getByRole("dialog").getByLabel("Private key", { exact: true })).toBeVisible()
})

test("a CNAME that is missing is shown with the record, the form can be sent, and it goes on when the record is there", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await names(page).fill("shop.example.com *.shop.example.com")
  await names(page).blur()
  const check = dialog.getByTestId("certificate-check")
  await expect(check).toContainText("Add one CNAME record for shop.example.com, once")
  await expect(check.getByRole("region", { name: "Target" })).toHaveText("k3v9q1.acme.apps.example.com")
  await expect(check.getByRole("button", { name: "Copy Target" })).toBeVisible()
  await expect(check.getByRole("listitem")).toHaveCount(1) // the name and its wildcard are proved with one record
  // What was found out about other names is not shown beside new ones.
  await names(page).fill("shop.example.com")
  await expect(check).not.toContainText("Add one CNAME record")
  await order(page)

  const made = row(page, "shop-example-com")
  await expect(made).toContainText("Waiting")
  const todo = page.getByRole("region", { name: "To do for certificate shop-example-com" })
  await expect(todo.getByRole("region", { name: "Name" })).toHaveText("_acme-challenge.shop.example.com")
  await page.evaluate(() => { (globalThis as Hooks).__mockRecordsRight = true })
  await page.getByRole("button", { name: "Refresh" }).click()
  await expect(todo).toHaveCount(0)
  await expect(made).toContainText("Being issued", { timeout: 15_000 }) // by itself, and not after the half minute of one that waits
  for (let i = 0; i < 3; i++) {
    await page.getByRole("button", { name: "Refresh" }).click()
    await expect(page.getByRole("button", { name: "Refresh" })).toBeEnabled()
  }
  await expect(made).toContainText("Renews by itself")
})

test("a zone that the domain does not use says so, and a token in use names the record that replaces it", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockDnsTokens = [{ id: "dns-1", name: "main", provider: "cloudflare", zones: [{ name: "example.net", zoneId: "z", active: true, editable: true, provedFor: "_acme-challenge.shop.example.net" }] }]
  })
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  const check = page.getByRole("dialog").getByTestId("certificate-check")
  await names(page).fill("idle.example.info")
  await names(page).blur()
  await expect(check).toContainText("the domain does not use its name servers")
  await expect(check).toContainText("set the name servers ns1.example.com")
  await expect(check.getByRole("region", { name: "Target" })).toBeVisible()

  await names(page).fill("other.example.net")
  await names(page).blur()
  await expect(check).toContainText("No saved proof that DNS token main can write to _acme-challenge.other.example.net (optional)")
  await expect(check).not.toContainText("Prove writing")
  await names(page).fill("shop.example.net")
  await names(page).blur()
  await expect(check).toContainText("shop.example.net: nothing to do")
  await expect(check).toContainText("Once the portal verifies the CNAME, this name no longer needs the token")
  await expect(check).toContainText("Delete the token only if no other name or connected zone uses it")
  await expect(check.getByRole("region", { name: "Target" })).toBeHidden() // only an option, and folded
  await check.getByText("Do without the token: one CNAME record").click()
  await expect(check.getByRole("region", { name: "Name" })).toHaveText("_acme-challenge.shop.example.net")
  await expect(check.getByRole("region", { name: "Target" })).toBeVisible()
  await axe(page)
  // The form detects the record. This name no longer needs the token.
  await page.evaluate(() => { (globalThis as Hooks).__mockRecordsRight = true })
  await expect(check).toContainText("The CNAME record is right", { timeout: 15_000 })
})

test("each domain says how it is proved: a zone here, a name of this cloud, a record to add, and a token as the other way", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  const dialog = page.getByRole("dialog")
  const check = dialog.getByTestId("certificate-check")
  await names(page).fill("shop.example.org shop-3f9a1c.az1.apps.example.com shop.example.com")
  await names(page).blur()
  await expect(check.getByRole("listitem")).toHaveCount(3)
  await expect(check).toContainText("example.org is a DNS zone of this project")
  await expect(check).toContainText("This cloud gave the name to this project")
  // The record is there to copy, and the token is offered below it without being in the way.
  const token = check.getByLabel("Cloudflare API token")
  await expect(check.getByRole("region")).toHaveCount(3)
  await expect(token).toBeHidden()
  const alternative = check.getByText("The domain is at Cloudflare?")
  await alternative.click()
  await token.fill(cfToken("unsaved"))
  await alternative.click()
  await expect(token).toHaveCount(0)
  await alternative.click()
  await expect(token).toHaveValue("")
  await expect(check.getByRole("button", { name: "Connect" })).toBeDisabled()
  await axe(page)

  // A name of this cloud that is not this project's, and a wildcard below one that is.
  await names(page).fill("web-a1b2c3.az1.apps.example.com")
  await names(page).blur()
  await expect(check).toContainText("is not the name of a server or load balancer of this project")
  await expect(check.getByText("The domain is at Cloudflare?")).toHaveCount(0)
  await expect(check).not.toContainText("You need not wait") // no waiting makes it this project's
  await dialog.getByRole("button", { name: "Get certificate" }).click()
  await expect(page.locator("[data-sonner-toast]")).toContainText("is not the name of a server or load balancer of this project")
  await names(page).fill("*.shop-3f9a1c.az1.apps.example.com")
  await names(page).blur()
  await expect(check).toContainText("good for itself alone")
})

test("the form looks again by itself while a record is missing", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await names(page).fill("shop.example.com")
  await names(page).blur()
  const check = page.getByTestId("certificate-check")
  await expect(check).toContainText("Add one CNAME record")
  await page.evaluate(() => { (globalThis as Hooks).__mockRecordsRight = true })
  await expect(check).toContainText("The CNAME record is right", { timeout: 15_000 })
  const asked = (await calls(page, "/certificates/check")).length
  await page.waitForTimeout(11_000)
  expect(await calls(page, "/certificates/check")).toHaveLength(asked) // and stops when nothing is left to do
})

test("a look past the limit of the API leaves what was said, and the certificate can be asked for", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await names(page).fill("shop.example.com")
  await names(page).blur()
  const check = page.getByTestId("certificate-check")
  await expect(check).toContainText("Add one CNAME record")
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = (c) => (c.endsWith("/certificates/check") ? 429 : undefined) })
  const asked = (await calls(page, "/certificates/check")).length
  await expect.poll(async () => (await calls(page, "/certificates/check")).length, { timeout: 15_000 }).toBeGreaterThan(asked)
  await page.waitForTimeout(500)
  await expect(check).toContainText("Add one CNAME record")
  await expect(check.getByRole("alert")).toHaveCount(0)
  await expect(page.getByRole("dialog").getByRole("button", { name: "Get certificate" })).toBeEnabled()
})

test("the weekly limit is said before the click", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await names(page).fill("busy.example.org")
  await names(page).blur()
  await expect(page.getByTestId("certificate-check")).toContainText("The weekly limit of example.org is used")
  await expect(page.getByTestId("certificate-check")).toContainText("Expected 27 December")
  await names(page).fill("quiet.example.org") // an answer without items: nothing is in the way
  await names(page).blur()
  await expect(page.getByTestId("certificate-check")).toHaveText("Nothing to do.")
})

test("a certificate that waits for a token takes it on the page", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await names(page).fill("*.shop.example.net")
  await order(page)
  const todo = page.getByRole("region", { name: "To do for certificate shop-example-net" })
  await todo.getByLabel("Cloudflare API token").fill(cfToken("good"))
  await todo.getByRole("button", { name: "Connect" }).click()
  await expect(todo).toHaveCount(0)
  await expect(row(page, "shop-example-net")).toContainText("Being issued", { timeout: 15_000 }) // by itself
  expect(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))).not.toContain("good")
})

test("a token that is refused says why, one that may not write is said, and a right one opens the way", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await names(page).fill("shop.example.net")
  await names(page).blur()
  const check = page.getByTestId("certificate-check")
  await expect(check).toContainText("No DNS token of this project reaches the domain of shop.example.net")
  await expect(check.getByLabel("DNS provider")).toHaveCount(0)
  await expect(check).toContainText("everybody who may manage resources in this project can change the records")
  await expect(check).toContainText("Tested against a fake API only")
  await expect(check).toContainText("The token can change all DNS records in zones where it has DNS Edit permission.")
  await expect(check.getByRole("link", { name: "Cloudflare guide" })).toHaveAttribute("href", /dns-providers\.md#cloudflare$/)
  const token = check.getByLabel("Cloudflare API token")
  await expect(token).toHaveAttribute("type", "password")
  await token.fill("short")
  await check.getByRole("button", { name: "Connect" }).click()
  await expect(check.getByRole("alert")).toContainText("Invalid field token")
  expect(await calls(page, "POST /project/prj-aurora/dns-credentials")).toHaveLength(1)
  await token.fill(` ${cfToken("refused")} `)
  await check.getByRole("button", { name: "Connect" }).click()
  await expect(check.getByRole("alert")).toContainText("Cloudflare refuses this token")
  // A role without the right for tokens: the API's sentence, at the field.
  await page.evaluate(() => { const g = globalThis as Hooks; g.__mockFailMessage = "You may not use this project's credentials"; g.__mockFail = (c) => (c.startsWith("POST") && c.endsWith("/dns-credentials") ? 403 : undefined) })
  await check.getByRole("button", { name: "Connect" }).click()
  await expect(check.getByRole("alert")).toContainText("You may not use this project's credentials")
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = undefined })
  // A slow list: the next token waits for it, or it would get the name of this one.
  await page.evaluate(() => { (globalThis as Hooks).__mockLatency = (c) => (c === "GET /project/prj-aurora/dns-credentials" ? 1500 : undefined) })
  await token.fill(cfToken("readonly-wide"))
  await check.getByRole("button", { name: "Connect" }).click()
  await expect(page.getByText("This token may not change records of example.net")).toBeVisible()
  await expect(page.getByText("This token can see 2 domains")).toBeVisible()
  await expect(check).toContainText("No DNS token of this project reaches the domain of shop.example.net") // seeing a domain proves nothing
  await expect(token).toHaveValue("")
  await token.fill(cfToken("good"))
  await check.getByRole("button", { name: "Connect" }).click()
  await expect(check).toContainText("shop.example.net: nothing to do")
  await expect(token).toHaveCount(0)
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()

  // Both tokens are on the page, each with what it proved.
  await expect(page.getByRole("listitem", { name: "shop-example-net-2", exact: true })).toContainText("Writing was proved for _acme-challenge.shop.example.net")
  const first = page.getByRole("listitem", { name: "shop-example-net", exact: true })
  await expect(first).toContainText("example.edu")
  await expect(first).not.toContainText("Writing was proved")
  await axe(page)
  await first.getByRole("button", { name: /Prove writing for example.net/ }).click()
  await expect(page.getByText("This token may not change records of example.net").last()).toBeVisible()
  await first.getByRole("button", { name: "Replace token" }).click()
  await page.getByRole("dialog").getByLabel("Cloudflare API token").fill(cfToken("good"))
  await page.getByRole("dialog").getByRole("button", { name: "Replace token" }).click()
  await expect(first).not.toContainText("example.edu")
  await first.getByRole("button", { name: /Prove writing for example.net/ }).click()
  await expect(first).toContainText("Writing was proved")
})

test("DNS provider fields, proof and replacement stay with the chosen provider", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 667 })
  await issuing(page)
  await page.addInitScript(() => { (globalThis as Hooks).__mockDnsProviders = "multiple" })
  await page.goto(PATH)
  const add = page.getByRole("button", { name: "Add token" })
  const dialog = page.getByRole("dialog")
  const provider = dialog.getByLabel("DNS provider")
  const connect = dialog.getByRole("button", { name: "Connect" })
  const zone = dialog.getByLabel("Example DNS Zone ID")
  const key = dialog.getByLabel("Example DNS Private key")
  const region = dialog.getByLabel("Example DNS Region")
  await add.click()
  await provider.selectOption("example")
  await expect(dialog).toContainText("Proven live, 2026-01-02")
  await expect(dialog).toContainText("This key can delete every domain")
  await expect(dialog).toContainText("Certificates only")
  await expect(dialog).not.toContainText("everybody who may manage resources")
  await expect(dialog).toContainText("Paste both lines")
  await expect(dialog.getByRole("link", { name: "Example DNS guide" })).toHaveAttribute("href", /dns-providers\.md#example$/)
  expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
  await zone.fill("one")
  await expect(connect).toBeDisabled()
  await key.fill("first\nsecond")
  await region.selectOption("east")
  await provider.selectOption("cloudflare")
  await expect(key).toHaveCount(0)
  await expect(dialog).not.toContainText("Proven live")
  await dialog.getByLabel("Cloudflare API token").fill(cfToken("unused"))
  await provider.selectOption("example")
  await expect(zone).toHaveValue("")
  await expect(key).toHaveValue("")
  await expect(region).toHaveValue("")
  await key.fill("discard me")
  await page.keyboard.press("Escape")
  await add.click()
  await provider.selectOption("example")
  await expect(key).toHaveValue("")
  await zone.fill("ONE")
  await key.fill("first\nsecond")
  await connect.click()
  await expect(dialog.getByRole("alert")).toContainText("Missing or invalid field: zone")
  expect(await calls(page, "POST /project/prj-aurora/dns-credentials")).toHaveLength(1)
  await zone.fill("one") // valid for Go's [[:lower:]], not the same pattern in JavaScript
  await key.fill("é".repeat(17))
  await connect.click()
  await expect(dialog.getByRole("alert")).toContainText("32 bytes")
  expect(await calls(page, "POST /project/prj-aurora/dns-credentials")).toHaveLength(1)
  await key.fill("first\nsecond")
  await region.selectOption("west")
  await axe(page)
  await connect.click()
  const stored = page.getByRole("listitem", { name: "example", exact: true })
  await expect(stored).toContainText("Example DNS")
  await expect(stored).toContainText("Seen")
  await expect(stored).toContainText("Certificates only")
  await expect(stored).toContainText("can be lost")
  await expect(stored).not.toContainText("Writing was proved")
  await stored.getByRole("button", { name: /Prove writing/ }).click()
  await expect(stored).toContainText("Writing was proved for _acme-challenge.example.net")
  await stored.getByRole("button", { name: "Replace token example" }).click()
  await expect(provider).toHaveCount(0)
  await expect(zone).toHaveValue("")
  await expect(key).toHaveValue("")
  await expect(region).toHaveValue("")
  await zone.fill("one")
  await key.fill("new\nkey") // optional choice stays unset
  await dialog.getByRole("button", { name: "Replace token" }).click()
  await expect(stored).not.toContainText("Writing was proved")
  await expect(stored).toContainText("Example DNS")
  expect(await calls(page, "PUT /project/prj-aurora/dns-credentials/")).toHaveLength(1)
})

test("the certificate guide warns about concurrent edits at the same TXT name", async ({ page }) => {
  await page.goto("/docs/guides/load-balancers")
  const warning = page.getByText("If your provider replaces the whole TXT record set without checking for changes")
  await expect(warning).toContainText("an edit at the same TXT name during a check, issue or renewal can be lost")
  await expect(page.getByText("Your own records at that name stay")).toHaveCount(0)
  await expect(page.getByText("The portal saves only the latest proof for each token and zone.")).toBeVisible()
})

test("the token list explains how each provider writes, without inventing a name for old proofs", async ({ page }) => {
  await page.addInitScript(() => {
    const g = globalThis as Hooks
    g.__mockDnsProviders = "guarded"
    g.__mockDnsTokens = [
      { id: "dns-1", name: "old", provider: "cloudflare", zones: [{ name: "example.net", zoneId: "z", active: true, editable: true }] },
      { id: "dns-2", name: "second", provider: "example", zones: [] },
    ]
  })
  await page.goto(PATH)
  const old = page.getByRole("listitem", { name: "old", exact: true })
  await expect(old).toContainText("Each TXT value has its own record")
  await expect(old).not.toContainText("_acme-challenge.example.net")
  const second = page.getByRole("listitem", { name: "second", exact: true })
  await expect(second).toContainText("Certificates only")
  await expect(second).toContainText("refuses the write")
  await expect(second).not.toContainText("can be lost")
})

test("the certificate offers a CNAME first and clears the chosen provider's fields as soon as saved", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    const g = globalThis as Hooks
    g.__mockDnsProviders = "multiple"
    g.__mockLatency = (call) => call.includes("dns-credentials/") && call.endsWith("/check") ? 1500 : undefined
    g.__mockCertificates = { "api-2026": { names: ["api.example.net"], items: [{ id: "t", kind: "dns-credential", state: "WAITING",
      title: "A DNS token was refused", values: [{ label: "Type", value: "CNAME" }, { label: "Target", value: "proof.example.org" }] }] } }
  })
  await page.goto(PATH)
  const todo = page.getByRole("region", { name: "To do for certificate api-2026" })
  await expect(todo.getByRole("region", { name: "Target" })).toBeVisible()
  await expect(todo.getByLabel("DNS provider")).toBeHidden()
  await todo.getByText(/Cloudflare or Example DNS/).click()
  await todo.getByLabel("DNS provider").selectOption("example")
  await expect(todo.getByLabel("Example DNS Private key")).toBeVisible()
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await names(page).fill("shop.example.com")
  await names(page).blur()
  const check = page.getByTestId("certificate-check")
  await expect(check.getByRole("region", { name: "Target" })).toBeVisible()
  await expect(check.getByLabel("DNS provider")).toBeHidden()
  await check.getByText(/Cloudflare or Example DNS/).click()
  await check.getByLabel("DNS provider").selectOption("example")
  await expect(check).toContainText("can be lost")
  await names(page).fill("shop.example.net")
  await names(page).blur()
  await check.getByLabel("DNS provider").selectOption("example")
  const key = check.getByLabel("Example DNS Private key")
  await check.getByLabel("Example DNS Zone ID").fill("one")
  await key.fill("readonly-marker\nsecret-line")
  await check.getByRole("button", { name: "Connect" }).click()
  await expect.poll(async () => (await calls(page, "dns-credentials/")).some((c) => c.endsWith("/check"))).toBe(true)
  await expect(key).toHaveValue("", { timeout: 800 })
  await expect(check.getByLabel("Example DNS Zone ID")).toHaveValue("")
  await expect(page.getByText("This token may not change records of example.net")).toBeVisible()
  expect(await page.evaluate(() => [document.body.innerHTML, JSON.stringify([localStorage, sessionStorage])].join())).not.toContain("readonly-marker")
})

test("the portal takes over an upload: names filled in, a lost one needs a yes, no listener is edited", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "Let the portal renew certificate shop-2027" }).click()
  const dialog = page.getByRole("dialog")
  await expect(names(page)).toHaveValue("shop.example.org\nwww.shop.example.org")
  await expect(dialog.getByTestId("certificate-check")).toContainText("shop.example.org: nothing to do")
  await names(page).fill("shop.example.org")
  const save = dialog.getByRole("button", { name: "Save" })
  await order(page, "Save")
  await expect(dialog.getByRole("alert")).toContainText("not valid for www.shop.example.org")
  await expect(save).toBeDisabled()
  await dialog.getByRole("checkbox", { name: "Replace it all the same" }).click()
  await save.click()
  await expect(dialog).toHaveCount(0)
  await expect(row(page, "shop-2027")).toContainText("Being issued, the one in use still serves")
  await expect(row(page, "shop-2027")).toContainText("www.shop.example.org") // what serves now, until the new one is there
  await expect(row(page, "shop-2027")).toContainText("Renews by itself", { timeout: 25_000 })
  expect(await page.evaluate(() => (globalThis as Hooks).__lbConfig)).toBeUndefined()
})

test("a place is never passed over: partial, delivered, and a state this console does not know", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    const place = (name: string, state: string, reason?: string) => ({ kind: "load-balancer", ref: name, name, state, reason })
    ;(globalThis as Hooks).__mockCertificates = {
      "shop-2027": { usedBy: ["lb-a"], places: [place("lb-a", "PARTIAL", "Seen on 1 of 2 appliances"), place("lb-b", "CURRENT"), place("vm-a", "DELIVERED"), place("app-a", "SOMETHING_NEW"), place("lb-c", "WAITING")] },
      "api-2026": { source: "acme", status: "RENEW_FAILED", acme: { names: ["api.example.org"], authority: "test" }, public: false, reason: "The authority does not see the record", nextTryAt: "2027-01-02T10:00:00Z" },
    }
  })
  await page.goto(PATH)
  const shop = row(page, "shop-2027")
  await expect(shop).toContainText("1 of 5 places current")
  await expect(shop).toContainText("Confirmed on some appliances")
  await expect(shop).toContainText("Delivered, not seen in service")
  await expect(shop).toContainText("app-aNot confirmed")
  await expect(shop).toContainText("Waits for the certificate")
  const api = row(page, "api-2026")
  await expect(api).toContainText("Renewal failed, the one in use still serves")
  await expect(api).toContainText("The authority does not see the record")
  await expect(api).toContainText("Next try about 02 Jan 2027")
  await expect(api).toContainText("Not publicly trusted")
})

test("a first try that failed says so and can be tried again, and an upload the portal takes over can still be replaced", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCertificates = {
      "shop-2027": { source: "acme", status: "ACTION_NEEDED", generation: 0, dnsNames: [], acme: { names: ["shop.example.org"], authority: "letsencrypt" }, reason: "The authority did not find the proof" },
      "api-2026": { source: "upload", status: "WAITING", acme: { names: ["api.example.org"], authority: "letsencrypt" }, reason: "No DNS token reaches it" },
    }
  })
  await page.goto(PATH)
  const first = row(page, "shop-2027")
  await expect(first).toContainText("Could not be issued yet")
  await expect(first).toContainText("The authority did not find the proof")
  await expect(first.getByRole("button", { name: /^Replace/ })).toHaveCount(0) // there is nothing to replace
  await first.getByRole("button", { name: "Try again to get certificate shop-2027" }).click()
  await expect(page.getByText("The portal tries again to get certificate shop-2027")).toBeVisible()
  expect(await calls(page, "/renew")).toHaveLength(1)
  const upload = row(page, "api-2026")
  await expect(upload).toContainText("Waiting, the one in use still serves")
  await expect(upload.getByRole("button", { name: "Replace certificate api-2026" })).toBeVisible()
  await expect(upload.getByRole("button", { name: "Renew certificate api-2026 now" })).toBeEnabled() // another look at once, before there is one of the portal's
  await expect(upload.getByRole("button", { name: /portal renew/ })).toHaveCount(0)
  await upload.getByRole("button", { name: "Change the names of certificate api-2026" }).click()
  await expect(page.getByRole("dialog")).toContainText("Change the names of api-2026")
})

test("the lines for a cluster name the certificate by its id", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "Use certificate shop-2027 in a cluster" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("region", { name: "lines for a Service" })).toHaveText("metadata:\n  annotations:\n    proxcloud.io/lb-certificate: c0ffee00000000000000000000000001\n    proxcloud.io/lb-tls-ports: \"443\"")
  await expect(dialog.getByRole("region", { name: "lines for a Gateway" })).toContainText("infrastructure:")
  await expect(dialog).toContainText("without TLS")
  await expect(dialog.getByRole("link", { name: "Update the cluster old-shop" })).toHaveAttribute("href", "/p/prj-aurora/kubernetes/old-shop")
})

test("a listener gets a new certificate from the load balancer's page, and nothing else of the draft is lost", async ({ page }) => {
  await issuing(page)
  await page.goto("/p/prj-aurora/load-balancers")
  await page.getByRole("link", { name: "web-lb" }).click()
  await page.getByRole("combobox", { name: "Listener protocol" }).click()
  await page.getByRole("option", { name: "HTTPS" }).click()
  await page.getByRole("spinbutton", { name: "Listener port" }).fill("443")
  const listener = page.getByTestId("listener-certificates-0")
  await listener.getByRole("button", { name: "New certificate" }).click()
  const dialog = page.getByRole("dialog")
  await expect(names(page)).toBeVisible()
  await expect(dialog.getByText("To use it, add it")).toHaveCount(0)
  await names(page).fill("new.example.org")
  await order(page)
  await expect(listener).toContainText("new-example-org")
  await expect(listener).toContainText("Not issued yet")
  await expect(listener).not.toContainText("Expired")
  await expect(page.getByRole("spinbutton", { name: "Listener port" })).toHaveValue("443")
  await page.getByRole("button", { name: "Save configuration" }).click()
  await expect(page.getByText("Configuration saved")).toBeVisible()
  const sent = await page.evaluate(() => (globalThis as Hooks).__lbConfig?.listeners[0])
  expect(sent?.port).toBe(443)
  expect(sent?.certificates).toHaveLength(1)
})

test("the order waits for what the check says, also for a click right out of the names field", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => { (globalThis as Hooks).__mockLatency = (c) => (c.endsWith("/certificates/check") ? 2000 : undefined) })
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  const dialog = page.getByRole("dialog")
  const check = dialog.getByTestId("certificate-check")
  const ordered = async () => (await calls(page, "POST /project/prj-aurora/certificates")).filter((c) => c.endsWith("/certificates")).length
  await names(page).fill("busy.example.org")
  await dialog.getByRole("button", { name: "Check the names" }).click()
  await expect(dialog.getByRole("button", { name: "Looking up…" })).toBeDisabled()
  await expect(check).toContainText("The weekly limit of example.org is used", { timeout: 10_000 })
  expect(await ordered()).toBe(0)
  await expect(dialog.getByRole("button", { name: "Get certificate" })).toBeEnabled() // it is said, and does not forbid

  // A quick answer between the press and the release of the button does not make the order of it either.
  await page.evaluate(() => { (globalThis as Hooks).__mockLatency = () => 20 })
  await names(page).fill("quiet.example.org")
  await dialog.getByRole("button", { name: "Check the names" }).hover()
  await page.mouse.down()
  await page.waitForTimeout(500)
  await page.mouse.up()
  await expect(check).toHaveText("Nothing to do.")
  expect(await ordered()).toBe(0)

  // A check that failed opens nothing, and the button asks again.
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = (c) => (c.endsWith("/certificates/check") ? 503 : undefined) })
  await names(page).fill("shop.example.org")
  await dialog.getByRole("button", { name: "Check the names" }).click()
  await expect(check.getByRole("alert")).toHaveText("Mock failure")
  await expect(dialog.getByRole("button", { name: "Get certificate" })).toHaveCount(0)
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = undefined })
  await order(page)
  await expect(dialog).toHaveCount(0)
  expect(await ordered()).toBe(1)
})

test("the form says why it cannot be sent: too many names, and an address", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => { (globalThis as Hooks).__mockCertificates = { "shop-2027": { dnsNames: ["192.0.2.10"] } } })
  await page.goto(PATH)
  await page.getByRole("button", { name: "Let the portal renew certificate shop-2027" }).click()
  const dialog = page.getByRole("dialog")
  await expect(names(page)).toHaveValue("")
  await expect(dialog).toContainText("not for 192.0.2.10")
  await names(page).fill(Array.from({ length: 21 }, (_, i) => `n${i}.example.org`).join("\n"))
  await names(page).blur()
  await expect(dialog.getByTestId("certificate-check")).toHaveText("These are 21 names. A certificate holds at most 20.")
  await expect(dialog.getByRole("button", { name: "Check the names" })).toBeDisabled()
  expect(await calls(page, "/certificates/check")).toHaveLength(0)
})

test("a token for one of two domains is right, and one for none of them is said", async ({ page }) => {
  await issuing(page)
  const check = page.getByTestId("certificate-check")
  const connect = async (token: string) => {
    await page.goto(PATH)
    await page.getByRole("button", { name: "New certificate", exact: true }).click()
    await names(page).fill("shop.example.net other.example.com")
    await names(page).blur()
    await check.getByRole("textbox", { name: "Cloudflare API token" }).fill(cfToken(token)) // the open one: beside the CNAME it is folded
    await check.getByRole("button", { name: "Connect" }).click()
  }
  await connect("elsewhere")
  await expect(page.getByText("This token does not see the domain of shop.example.net, other.example.com")).toBeVisible()
  await connect("good")
  await expect(page.getByText("DNS token shop-example-net stored")).toBeVisible()
  await page.waitForTimeout(500) // a warning would come with it, and be gone again after a while
  expect(await page.getByText("does not see the domain").count()).toBe(0)
  await expect(check).toContainText("shop.example.net: nothing to do")
})

test("a certificate the portal renews, on a site that issues none now: it is readable, and nothing is offered that fails", async ({ page }) => {
  await page.addInitScript(() => {
    const token = { id: "t", kind: "dns-credential", title: "DNS of api.example.net is at Cloudflare", state: "WAITING", required: true }
    ;(globalThis as Hooks).__mockCertificates = {
      "api-2026": { source: "acme", status: "ACTION_NEEDED", acme: { names: ["api.example.net"], authority: "letsencrypt" }, items: [token] },
      "shop-2027": { source: "acme", status: "ISSUING", generation: 0, dnsNames: [], names: ["asked.example.org"] },
    }
  })
  await page.goto(PATH)
  const api = row(page, "api-2026")
  await expect(api).toContainText("Something is to be done, the one in use still serves")
  await expect(row(page, "shop-2027")).toContainText("asked.example.org") // the names that were asked for
  await expect(page.getByRole("region", { name: "To do for certificate api-2026" })).toContainText("DNS of api.example.net")
  await page.waitForLoadState("networkidle")
  await expect(page.getByLabel("Cloudflare API token")).toHaveCount(0)
  await expect(api.getByRole("button")).toHaveCount(2)
  await expect(api.getByRole("button", { name: /^Delete/ })).toBeVisible()
  await api.getByRole("button", { name: "Replace certificate api-2026" }).click() // with files of one's own, the way on
  await expect(page.getByRole("dialog").getByLabel("Private key", { exact: true })).toBeVisible()
})

test("each authority has limits of its own, and the check is for the one that is chosen", async ({ page }) => {
  await issuing(page)
  await page.goto(PATH)
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  const dialog = page.getByRole("dialog")
  const check = dialog.getByTestId("certificate-check")
  await names(page).fill("busy.example.org")
  await names(page).blur()
  await expect(check).toContainText("The weekly limit of example.org is used")
  await dialog.getByText("Advanced").click()
  await dialog.getByRole("combobox", { name: "Authority" }).click()
  await page.getByRole("option", { name: /Test authority/ }).click()
  await expect(check).toContainText("busy.example.org: nothing to do")
  await expect(check).not.toContainText("weekly limit")
  await dialog.getByRole("combobox", { name: "Authority" }).click()
  await page.getByRole("option", { name: "Let's Encrypt" }).click()
  await expect(check).toContainText("The weekly limit of example.org is used")
})

test("a certificate that no client trusts says so until the next one takes its place", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCertificates = {
      "api-2026": { source: "acme", status: "WAITING", acme: { names: ["api.example.org"], authority: "letsencrypt" }, public: false, reason: "The weekly limit is used" },
      "shop-2027": { source: "acme", status: "ISSUING", acme: { names: ["shop.example.org"], authority: "test" }, public: true },
    }
  })
  await page.goto(PATH)
  await expect(row(page, "api-2026")).toContainText("Not publicly trusted")
  await expect(row(page, "shop-2027")).toContainText("Being issued, the one in use still serves")
  await expect(row(page, "shop-2027")).not.toContainText("Not publicly trusted")
})

test("a read that failed is said, and nothing is concluded from it", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    const g = globalThis as Hooks
    g.__mockDnsTokens = [{ id: "dns-old", name: "old", provider: "cloudflare", zones: [{ name: "example.net", zoneId: "z", active: true, editable: false }] }]
    g.__mockFail = (c) => (c.includes("dns-credentials") ? 503 : undefined)
  })
  await page.goto(PATH)
  await expect(page.getByText("The DNS tokens of this project could not be read: Mock failure")).toBeVisible()
  await expect(page.getByRole("heading", { name: "DNS tokens" })).toBeVisible()
  await expect(page.getByText("No token is stored")).toHaveCount(0)

  await page.evaluate(() => { (globalThis as Hooks).__mockFail = undefined })
  await page.getByRole("button", { name: "Try again" }).click()
  await expect(page.getByRole("listitem", { name: "old", exact: true })).toBeVisible()
  await expect(page.getByText("could not be read")).toHaveCount(0)

  // Nor from an older answer: there was no token, one is added, and the read after that fails.
  await page.getByRole("button", { name: "Delete token old" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Delete" }).click()
  await expect(page.getByText("No token is stored")).toBeVisible()
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = (c) => (c.startsWith("GET") && c.includes("dns-credentials") ? 503 : undefined) })
  await page.getByRole("button", { name: "Add token" }).click()
  await page.getByLabel("Cloudflare API token").fill(cfToken("good"))
  await page.getByRole("button", { name: "Connect" }).click()
  await expect(page.getByText("The DNS tokens of this project could not be read")).toBeVisible()
  await expect(page.getByText("No token is stored")).toHaveCount(0)
})

test("where the offer could not be read, no token is called unused", async ({ page }) => {
  await page.addInitScript(() => {
    const g = globalThis as Hooks
    g.__mockDnsTokens = [{ id: "dns-old", name: "old", provider: "cloudflare", zones: [] }]
    g.__mockFail = (c) => (c.includes("certificate-options") ? 503 : undefined)
  })
  await page.goto(PATH)
  await expect(page.getByText("What this site offers for certificates could not be read: Mock failure")).toBeVisible()
  await expect(page.getByText("Whether this site uses these tokens is not known right now")).toBeVisible()
  await expect(page.getByText("nothing uses these tokens")).toHaveCount(0)
  await axe(page)
})

test("every domain of a token can be reached, with its proof", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockDnsTokens = [{ id: "dns-many", name: "many", provider: "cloudflare",
      zones: Array.from({ length: 12 }, (_, i) => ({ name: `d${i + 1}.example.net`, zoneId: `z${i + 1}`, active: true, editable: i === 10 })) }]
  })
  await page.goto(PATH)
  const token = page.getByRole("listitem", { name: "many", exact: true })
  await expect(token.getByText("d10.example.net")).toBeVisible()
  await expect(token.getByText("d11.example.net")).toBeHidden()
  await token.getByText("and 2 more").click()
  await expect(token.getByRole("listitem").filter({ hasText: /^d11.example.net/ })).toContainText("Writing was proved")
  await token.getByRole("button", { name: "Prove writing for d12.example.net with many" }).click()
  await expect(token.getByRole("listitem").filter({ hasText: /^d12.example.net/ })).toContainText("Writing was proved")
})

test("an alarm shows on any certificate, with a mail that never went out", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCertificates = { "shop-2027": { status: "ACTIVE", alarms: [{ message: "Expires in 7 days", mail: "skipped" }, { message: "Not in service on lb-a for 24 hours", mail: "failed" }] } }
  })
  await page.goto(PATH)
  const shop = row(page, "shop-2027")
  await expect(shop).toContainText("Expires in 7 days No mail was sent: this site sends none about it.")
  await expect(shop).toContainText("Not in service on lb-a for 24 hours The mail about it could not be sent.")
  await expect(row(page, "api-2026")).not.toContainText("mail")
})

test("what is to be done for a certificate in service does not call it not ready, and an option is called one", async ({ page }) => {
  await issuing(page)
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCertificates = { "api-2026": { source: "acme", status: "ACTIVE", acme: { names: ["api.example.org"] },
      items: [{ id: "caa", kind: "caa", title: "Let only this project get certificates", state: "WAITING", required: false }] } }
  })
  await page.goto(PATH)
  const option = page.getByRole("region", { name: "To do for certificate api-2026" })
  await expect(option).toContainText("Certificate api-2026 needs nothing. This is only an option.")
  await expect(option).toContainText("Let only this project get certificates (optional)")

  await page.getByRole("button", { name: "Let the portal renew certificate shop-2027" }).click()
  await names(page).fill("shop.example.org www.shop.example.org shop.example.com")
  await order(page, "Save")
  const todo = page.getByRole("region", { name: "To do for certificate shop-2027" })
  await expect(todo).toContainText("The certificate in use of shop-2027 still serves. The next one waits for this.")
  await expect(todo).toContainText("Add one CNAME record for shop.example.com, once")
  await expect(page.getByText("is not ready")).toHaveCount(0)
})

// The page of a load balancer reads it again while nothing in it was changed. The dialog stays open over that.
const HELD = "c0ffee00000000000000000000000001"
const https = (port: number, certificates = [HELD]) => ({ port, protocol: "https", pool: "web", certificates })
const openWebLb = async (page: Page, listeners: object[]) => {
  await page.addInitScript((l) => { (globalThis as Hooks).__mockListeners = l }, listeners)
  await page.goto("/p/prj-aurora/load-balancers")
  await page.getByRole("link", { name: "web-lb" }).click()
}
const uploadWhile = async (page: Page, listeners: object[]) => {
  await page.getByTestId("listener-certificates-0").getByRole("button", { name: "New certificate" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Name", { exact: true }).fill("late")
  await dialog.getByLabel("Certificate chain", { exact: true }).fill("-----BEGIN CERTIFICATE-----")
  await dialog.getByLabel("Private key", { exact: true }).fill("-----BEGIN PRIVATE KEY-----")
  await page.evaluate((l) => { (globalThis as Hooks).__mockListeners = l }, listeners)
  await expect(page.getByTestId(`listener-certificates-0`).locator("..").getByLabel("Listener port")).toHaveValue("8443", { timeout: 25_000 })
  await dialog.getByRole("button", { name: "Upload", exact: true }).click()
  await expect(dialog).toHaveCount(0)
}

test("a new certificate goes on the listener it was made for, wherever that is in the list by then", async ({ page }) => {
  await openWebLb(page, [https(80)])
  await uploadWhile(page, [https(8443), https(80)])
  await expect(page.getByTestId("listener-certificates-1")).toContainText("late")
  await expect(page.getByTestId("listener-certificates-0")).not.toContainText("late")
})

test("a new certificate whose listener is gone goes on no other one, and is kept", async ({ page }) => {
  await openWebLb(page, [https(80)])
  await uploadWhile(page, [https(8443)])
  await expect(page.getByText("Certificate late is on no listener yet: the one on port 80 was changed meanwhile")).toBeVisible()
  await expect(page.getByTestId("listener-certificates-0")).not.toContainText("late")
  await page.getByRole("combobox", { name: "Add a certificate" }).click()
  await expect(page.getByRole("option", { name: /^late/ })).toBeVisible()
})

test("a listener with ten certificates is offered no eleventh", async ({ page }) => {
  await openWebLb(page, [https(80, [HELD, ...Array.from({ length: 9 }, (_, i) => `gone${i}`)])])
  const listener = page.getByTestId("listener-certificates-0")
  await expect(listener).toContainText("at most 10 certificates")
  await expect(listener.getByRole("button", { name: "New certificate" })).toBeDisabled()
  await expect(listener.getByRole("combobox", { name: "Add a certificate" })).toBeDisabled()
})
