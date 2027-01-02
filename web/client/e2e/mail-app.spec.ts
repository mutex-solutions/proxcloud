import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

const APPS = "/p/prj-aurora/apps"
const MAIL = `${APPS}/res-app-002`
const NEW = `${APPS}/new/mail`
const install = (page: Page) => page.getByRole("button", { name: "Install", exact: true })
const dns = (page: Page) => page.getByRole("region", { name: "DNS records and certificate" })
const advanced = (page: Page) => page.getByText("Advanced", { exact: true })
const gateway = (page: Page) => page.getByLabel("Name of the mail gateway")
const choose = async (page: Page, label: string, value: string) => {
  await page.getByLabel(label).click()
  await page.getByRole("option", { name: value, exact: true }).click()
}
async function enterDomain(page: Page, value: string) {
  const domain = page.getByLabel("Domain", { exact: true })
  await domain.fill(value)
  await domain.blur()
}
const creates = (page: Page) => page.evaluate(() => {
  const calls = (globalThis as { __mockAppBodies?: { call: string; body: unknown }[] }).__mockAppBodies ?? []
  return calls.filter((c) => c.call === "create").map((c) => c.body)
})

test("the offered app starts with a domain and mailbox; its advanced defaults follow edits", async ({ page }) => {
  await page.goto(APPS)
  await page.getByRole("link", { name: "Install Mail server", exact: true }).click()
  await expect(page.getByLabel("Domain", { exact: true })).toBeVisible()
  await expect(page.getByLabel("First mailbox")).toHaveValue("admin")
  await expect(install(page)).toBeEnabled()
  await expect(gateway(page)).toBeHidden()
  await expect(page.getByLabel("Relay", { exact: true })).toHaveCount(0)
  await advanced(page).click()
  await expect(page.getByLabel("Disk of gateway (GiB)")).toBeVisible()

  const domain = page.getByLabel("Domain", { exact: true })
  await domain.fill("first.example.org")
  await expect(gateway(page)).toHaveValue("mx.first.example.org")
  await domain.fill("next.example.org")
  await expect(gateway(page)).toHaveValue("mx.next.example.org")
  await gateway(page).fill("mx2.next.example.org")
  await enterDomain(page, "last.example.org")
  await expect(gateway(page)).toHaveValue("mx2.next.example.org")
  await expect(page.getByLabel("Name of the webmail")).toHaveValue("mail.last.example.org")
  await expect(dns(page)).toContainText("MX record last.example.org")

  const results = await new AxeBuilder({ page }).exclude("[data-sonner-toaster]").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(results.violations.map((v) => [v.id, v.nodes.map((n) => n.target)])).toEqual([])
})

test("relay fields are required only for a relay and are omitted after switching back", async ({ page }) => {
  await page.goto(NEW)
  await enterDomain(page, "new.example.org")
  await choose(page, "Outgoing mail", "relay")
  await page.getByLabel("Port of the relay").click()
  await expect(page.getByRole("option")).toHaveText(["587", "2525"])
  await page.keyboard.press("Escape")
  await install(page).click()
  const alert = page.getByRole("alert")
  for (const label of ["Relay", "User at the relay", "Password at the relay", "SPF entry of the relay"]) {
    await expect(alert).toContainText(`${label}: This field is required`)
    await expect(page.getByLabel(label, { exact: true })).toHaveAttribute("aria-required", "true")
  }
  expect(await creates(page)).toEqual([])
  await page.getByLabel("Relay", { exact: true }).fill("smtp.example.net")
  await page.getByLabel("User at the relay").fill("example-user")
  const password = page.getByLabel("Password at the relay")
  await expect(password).toHaveAttribute("type", "password")
  await password.fill("mock-relay-password")
  await page.getByLabel("SPF entry of the relay").fill("include:spf.example.net")
  await choose(page, "Port of the relay", "2525")
  await choose(page, "Outgoing mail", "direct")
  await expect(page.getByLabel("Relay", { exact: true })).toHaveCount(0)
  await expect(dns(page)).toContainText("MX record new.example.org")
  await install(page).click()
  await expect(page).toHaveURL(/\/apps\/res-new/)
  expect(await creates(page)).toMatchObject([{ app: "mail", values: { domain: "new.example.org", outgoing: "direct" } }])
  const [body] = await creates(page) as { values: Record<string, unknown> }[]
  expect(body.values).toEqual({ domain: "new.example.org", outgoing: "direct" })
  // A managed domain has no external records to list.
  await page.getByRole("button", { name: "Delete", exact: true }).click()
  await expect(page.getByRole("dialog")).toContainText("all mailboxes and all their mail")
  await expect(page.getByRole("dialog")).not.toContainText("Remove these records yourself")
})

test("an MX target that receives mail today opens Advanced and is refused at the field", async ({ page }) => {
  await page.goto(NEW)
  await expect(gateway(page)).toBeHidden()
  await enterDomain(page, "current.example.org")
  const message = "Mail for current.example.org goes to mx.current.example.org today. Choose another name for the gateway under Advanced"
  await expect(gateway(page)).toBeVisible()
  await expect(gateway(page)).toHaveAccessibleDescription(message)
  await install(page).click()
  await expect(page.getByRole("alert")).toContainText(message)
  await advanced(page).click()
  await page.getByRole("alert").getByRole("button", { name: /Name of the mail gateway/ }).click()
  await expect(gateway(page)).toBeFocused()
  await gateway(page).fill("mx2.current.example.org")
  await gateway(page).blur()
  await expect(dns(page)).toContainText("10 mx2.current.example.org.")
})

test("MX and SPF conflicts show exactly what Replace consents to", async ({ page }) => {
  await page.goto(NEW)
  await enterDomain(page, "cutover.example.org")
  for (const [kind, value] of [["MX", "10 old-mail.example.net."], ["SPF", "v=spf1 -all"]]) {
    const item = dns(page).getByRole("listitem").filter({ hasText: `${kind} record cutover.example.org` })
    await expect(item).toContainText(value)
    const replace = item.getByRole("checkbox", { name: new RegExp(`Replace the ${kind} record`) })
    await expect(replace).not.toBeChecked()
    await replace.check()
  }
  await install(page).click()
  await expect(page).toHaveURL(/\/apps\/res-new/)
  expect(await creates(page)).toMatchObject([{ replace: { mx: ["10 old-mail.example.net."], spf: ["v=spf1 -all"] } }])
})

test("a running app with pending sending and reverse DNS lists what remains", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockMailGrant: "ASKED" }))
  await page.goto(MAIL)
  await expect(page.getByRole("region", { name: "Status" })).toContainText("running, with things left to do")
  const todo = page.getByRole("region", { name: "Left for you to do" })
  await expect(todo).toContainText("Waiting for your operator")
  await expect(todo).toContainText("203.0.113.54")
  await expect(todo).toContainText("mx.example.net")
  await expect(todo.getByRole("button", { name: "Copy Address" })).toBeVisible()
  await expect(todo.getByRole("button", { name: "Copy Reverse name" })).toBeVisible()

  await page.getByRole("button", { name: "Delete", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("all mailboxes and all their mail")
  await expect(dialog).toContainText("Remove any MX record")
  await expect(dialog).toContainText("an address that is no longer yours")
  await expect(dialog).toContainText("held until no DNS record points to it")
  await expect(dialog).toContainText("MX example.net 10 mx.example.net.")
})

test("deleting a mail server warns about its mail, also when it is not offered any more and its domain is managed here", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockApps: "none", __mockMailGrant: "ALLOWED", __mockMailManaged: true, __mockRecordsRight: true }))
  await page.goto(MAIL)
  await page.getByRole("button", { name: "Delete", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("all mailboxes and all their mail")
  await expect(dialog).toContainText("Remove any MX record")
  await expect(dialog).not.toContainText("Remove these records yourself")
})

test("a refused request preserves the reason and Settings offers a relay", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockMailGrant: "REFUSED" }))
  await page.goto(MAIL)
  await expect(page.getByRole("region", { name: "Left for you to do" })).toContainText("This site needs a relay. Choose a relay in Settings.")
  await page.getByRole("button", { name: "Settings" }).click()
  await expect(gateway(page)).toBeHidden()
  await advanced(page).click()
  await expect(gateway(page)).toBeDisabled()
  await choose(page, "Outgoing mail", "relay")
  await expect(page.getByLabel("Password at the relay")).toBeVisible()
})

test("an allowed request and matching reverse name are done", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockMailGrant: "ALLOWED", __mockRecordsRight: true }))
  await page.goto(MAIL)
  const done = page.getByRole("region", { name: "Done" })
  await expect(done).toContainText("Your operator allowed direct sending.")
  await expect(done).toContainText("Outgoing mail, done")
  await expect(done).toContainText("The reverse name matches.")
  await expect(page.getByRole("region", { name: "Status" })).not.toContainText("things left to do")
})

test("no mail install form without an offer, and other app fields keep their place", async ({ page }) => {
  await page.goto("/p/prj-staging/apps/new/mail")
  await expect(page.getByLabel("Domain", { exact: true })).toHaveCount(0)
  await expect(install(page)).toHaveCount(0)
  await page.goto(`${APPS}/new/web-server`)
  await expect(page.getByLabel("Site address")).toBeVisible()
  await expect(page.getByLabel("Disk of server (GiB)")).toBeHidden()
  await advanced(page).click()
  await expect(page.getByLabel("Disk of server (GiB)")).toBeVisible()
  await expect(gateway(page)).toHaveCount(0)
})
