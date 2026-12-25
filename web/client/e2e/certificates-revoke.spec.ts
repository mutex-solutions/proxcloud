import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

// The revocation of certificates that the portal got, on the mock app (src/mocks/handlers/certificates.ts).
const PATH = "/p/prj-aurora/certificates"
type Hooks = { __mockIssuing?: boolean; __mockCertificates?: object; __mockRenewed?: object[]; __mockLatency?: (call: string) => number | undefined; __mockFail?: (call: string) => number | undefined }
const row = (page: Page, name: string) => page.getByRole("row", { name: new RegExp(`^${name}`) })
const panel = (page: Page, name: string) => page.getByRole("region", { name: `Revocation of certificate ${name}` })
const sent = (page: Page) => page.evaluate(() => (globalThis as Hooks).__mockRenewed ?? [])
const axe = async (page: Page) => {
  // A button that was just enabled fades in, and its colours are not those that stay.
  await page.evaluate(() => Promise.all(document.getAnimations().filter((a) => a.effect?.getTiming().iterations !== Infinity).map((a) => a.finished.catch(() => undefined))))
  expect((await new AxeBuilder({ page }).exclude("[data-sonner-toaster]").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()).violations.map((v) => [v.id, v.nodes.map((n) => n.target.join(" "))])).toEqual([])
}
const place = (name: string, state: string, reason?: string, kind = "load-balancer") => ({ kind, ref: name, name, state, reason })
// One the portal got, with content of the third generation, and what laid says beside that.
const got = (laid: object) => ({ source: "acme", status: "ACTIVE", public: true, generation: 3, acme: { names: ["shop.example.org"], authority: "letsencrypt" }, renewAt: "2027-06-01T00:00:00Z", ...laid })
async function open(page: Page, laid: object, issuing = true) {
  await page.addInitScript(([certs, on]) => { Object.assign(globalThis, { __mockIssuing: on, __mockCertificates: certs }) }, [laid, issuing] as const)
  await page.goto(PATH)
  await expect(row(page, "shop-2027")).toBeVisible()
}

// What another read of the list says from now on, and that read.
async function next(page: Page, laid: object) {
  await page.evaluate((certs) => { Object.assign(globalThis, { __mockCertificates: certs }) }, laid)
  await page.evaluate(() => document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')!.click()) // it is behind the dialog
}

test("renew and revoke, from the click to the word that the old one is revoked", async ({ page }) => {
  await open(page, {})
  await page.getByRole("button", { name: "New certificate", exact: true }).click()
  await page.getByRole("dialog").getByLabel("Domain names").fill("leak.example.org")
  await page.getByRole("dialog").getByRole("button", { name: "Check the names" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Get certificate" }).click()
  const cert = row(page, "leak-example-org")
  await expect(cert.getByRole("button", { name: /^Revoke/ })).toHaveCount(0) // there is none yet
  await expect(cert).toContainText("Renews by itself, about", { timeout: 25_000 })
  await cert.getByRole("button", { name: "Revoke certificate leak-example-org" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("waits until the new certificate was seen in service everywhere, for 24 hours at most")
  await expect(dialog).toContainText("Nothing was seen that still serves the old one")
  await axe(page)
  await dialog.getByRole("button", { name: "Renew and revoke" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page)).toEqual([{ revokeOld: true, generation: 1 }])
  await expect(cert).toContainText("This certificate is to be revoked")
  await expect(panel(page, "leak-example-org")).toContainText("The certificate of leak-example-org that is in use is revoked when the new one is in service everywhere")
  await expect(panel(page, "leak-example-org").getByRole("listitem")).toHaveText(["The new certificate"])
  await expect(cert.getByRole("button", { name: "Revoke certificate leak-example-org" })).toHaveCount(0) // asked for already
  // Deleting it does not take back what was asked for.
  await cert.getByRole("button", { name: "Delete certificate leak-example-org" }).click()
  await expect(dialog).toContainText("The revocation that was asked for happens all the same")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  // The page looks again by itself until it is done.
  await expect(cert).toContainText("The certificate before was revoked on", { timeout: 25_000 })
  await expect(cert.getByRole("button", { name: "Revoke certificate leak-example-org" })).toBeVisible()
  await expect(panel(page, "leak-example-org")).toHaveCount(0)
})

test("revoke now names every place that will break before the click", async ({ page }) => {
  await open(page, { "shop-2027": got({ places: [place("web-lb", "CURRENT"), place("shop app", "CURRENT", undefined, "app")], mayServe: [place("old-lb", "BEHIND", "It may still serve a certificate that its listeners named before")] }) })
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("listitem")).toHaveText(["web-lb", "shop app", "old-lb: It may still serve a certificate that its listeners named before"])
  await expect(dialog.getByRole("button", { name: "Revoke now" })).toBeEnabled()
  await expect(dialog).not.toContainText("held up")
  await axe(page)
  await dialog.getByRole("button", { name: "Cancel" }).click()
  expect(await sent(page)).toEqual([])
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  await dialog.getByRole("button", { name: "Revoke now" }).click()
  await expect(page.getByText("The revocation of the old certificate of shop-2027 was requested. This page says when the authority has done it")).toBeVisible()
  expect(await sent(page)).toEqual([{ revokeNow: true, generation: 3 }])
})

test("what a revocation waits for is on the page, and the wait can be ended for the old one alone", async ({ page }) => {
  await open(page, { "shop-2027": got({
    places: [place("web-lb", "PARTIAL", "Seen on 1 of 2 appliances"), place("api-lb", "CURRENT")],
    revocation: { state: "WAITING", generation: 2, askedAt: "2027-01-01T10:00:00Z", revokeAt: "2027-01-02T10:00:00Z", waitsFor: [place("web-lb", "PARTIAL", "Seen on 1 of 2 appliances"), place("old-lb", "BEHIND")] },
  }) })
  const shop = panel(page, "shop-2027")
  await expect(shop).toContainText("The certificate that shop-2027 had before is revoked when the new one is in service everywhere, on 02 Jan 2027")
  await expect(shop.getByRole("listitem")).toHaveText(["web-lb: Seen on 1 of 2 appliances", "old-lb"])
  await expect(row(page, "shop-2027")).toContainText("The certificate before is to be revoked")
  await expect(row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" })).toHaveCount(0)
  await axe(page)
  await shop.getByRole("button", { name: "Revoke the old certificate of shop-2027 now" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("listitem")).toHaveText(["web-lb: Seen on 1 of 2 appliances", "old-lb"])
  await expect(dialog.getByRole("button", { name: "Renew and revoke" })).toHaveCount(0)
  await axe(page)
  await dialog.getByRole("button", { name: "Revoke now" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page)).toEqual([{ revokeNow: true, generation: 2 }])
})

test("ending the wait before the new one is there names the places that serve the old one, also those that are current", async ({ page }) => {
  await open(page, { "shop-2027": got({
    status: "WAITING", reason: "No DNS token reaches it", places: [place("web-lb", "CURRENT"), place("api-lb", "CURRENT")], mayServe: [place("old-lb", "BEHIND")],
    revocation: { state: "WAITING", generation: 3, askedAt: "2027-01-01T10:00:00Z", revokeAt: "2027-01-02T10:00:00Z", waitsFor: [place("The new certificate", "WAITING", "It is not there yet", "certificate"), place("old-lb", "BEHIND")] },
  }) })
  await panel(page, "shop-2027").getByRole("button", { name: "Revoke the old certificate of shop-2027 now" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("listitem")).toHaveText(["web-lb", "api-lb", "old-lb"])
  await expect(dialog).not.toContainText("Nothing was seen")
  await expect(dialog).toContainText("The new certificate is held up at the moment, and what is revoked breaks until it is there. No DNS token reaches it")
})

test("a question that is open goes on asking about what was clicked, and is taken back when that has changed", async ({ page }) => {
  const at = { askedAt: "2027-01-01T10:00:00Z", revokeAt: "2027-01-02T10:00:00Z" }
  const waits = got({ status: "RENEW_FAILED", reason: "No DNS token reaches it", revocation: { state: "WAITING", generation: 2, ...at, waitsFor: [place("web-lb", "PARTIAL")] } })
  const dialog = page.getByRole("dialog")
  const gone = async () => {
    await expect(dialog.getByRole("alert")).toContainText("This certificate changed while the question was open, so nothing was requested")
    await expect(dialog.getByRole("button", { name: /evoke/ })).toHaveCount(0)
    await axe(page)
    await dialog.getByRole("button", { name: "Cancel" }).click()
    expect(await sent(page)).toEqual([])
  }
  await open(page, { "shop-2027": waits })
  // The wait for the one before ends by itself: the certificate that serves is not what the question was about.
  await panel(page, "shop-2027").getByRole("button", { name: "Revoke the old certificate of shop-2027 now" }).click()
  await expect(dialog.getByRole("button", { name: "Revoke now" })).toBeEnabled()
  await expect(dialog).not.toContainText("held up") // the one that takes its place is there
  await next(page, { "shop-2027": got({ revocation: { state: "REVOKING", generation: 2, ...at } }) })
  await gone()
  // The certificate in use gets a successor.
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  await expect(dialog.getByRole("button", { name: "Renew and revoke" })).toBeEnabled()
  await next(page, { "shop-2027": got({ generation: 4 }) })
  await gone()
  // Another read that says the same takes nothing back.
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  await next(page, { "shop-2027": got({ generation: 4, places: [place("web-lb", "CURRENT")] }) })
  await expect(dialog.getByRole("listitem")).toHaveText(["web-lb"])
  await dialog.getByRole("button", { name: "Revoke now" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page)).toEqual([{ revokeNow: true, generation: 4 }])
})

test("nothing can be clicked before it is known what holds up the new certificate, and a check that fails is said", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockLatency = (call) => (call.endsWith("/certificates/check") ? 1500 : undefined)
  })
  await open(page, { "shop-2027": got({ acme: { names: ["busy.example.org"], authority: "letsencrypt" } }) })
  const dialog = page.getByRole("dialog")
  const ask = () => row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  await ask()
  await expect(dialog.getByRole("status")).toHaveText("Checking whether anything holds up the new certificate…")
  await expect(dialog.getByRole("button", { name: "Revoke now" })).toBeDisabled()
  await expect(dialog.getByRole("button", { name: "Renew and revoke" })).toBeDisabled()
  await axe(page)
  await expect(dialog).toContainText("The weekly limit of example.org is used")
  await expect(dialog.getByRole("button", { name: "Renew and revoke" })).toBeEnabled()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  // A key that leaked can be revoked all the same.
  await page.evaluate(() => { (globalThis as Hooks).__mockFail = (call) => (call.endsWith("/certificates/check") ? 503 : undefined) })
  await ask()
  await expect(dialog).toContainText("Whether anything holds up the new certificate could not be checked: Mock failure. If something does, what is revoked breaks until it is there.")
  await dialog.getByRole("button", { name: "Revoke now" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page)).toEqual([{ revokeNow: true, generation: 3 }])
})

test("a check that is not answered holds nothing up for long", async ({ page }) => {
  await page.clock.install()
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockLatency = (call) => (call.endsWith("/certificates/check") ? 3_600_000 : undefined)
  })
  await page.clock.resume()
  await open(page, { "shop-2027": got({}) })
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("button", { name: "Revoke now" })).toBeDisabled()
  await page.clock.fastForward(16_000)
  await expect(dialog).toContainText("could not be checked: no answer came")
  await expect(dialog.getByRole("button", { name: "Revoke now" })).toBeEnabled()
})

test("on a phone the last place and the buttons of a long list can be reached", async ({ page }) => {
  const places = Array.from({ length: 12 }, (_, i) => place(`balancer-${i + 1}`, "BEHIND", "It was not seen with the new certificate yet. Save the load balancer once more to have it tried again"))
  await open(page, { "shop-2027": got({ places }) })
  await page.setViewportSize({ width: 390, height: 700 }) // the list has no rows there
  await page.getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("listitem")).toHaveCount(12)
  for (const what of [dialog.getByRole("listitem").last(), dialog.getByRole("button", { name: "Cancel" }), dialog.getByRole("heading"), dialog.getByRole("button", { name: "Renew and revoke" })]) {
    await what.scrollIntoViewIfNeeded()
    await expect(what).toBeInViewport({ ratio: 1 })
  }
  await dialog.getByRole("button", { name: "Renew and revoke" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await sent(page)).toEqual([{ revokeOld: true, generation: 3 }])
})

test("the one in use is revoked, and one of before is not yet: both are said", async ({ page }) => {
  const at = { askedAt: "2027-01-01T10:00:00Z", revokeAt: "2027-01-01T10:00:00Z" }
  const both = { revoked: true, status: "WAITING", reason: "No DNS token reaches it", revocation: { state: "REVOKING", generation: 2, ...at, message: "The certificate authority refused the revocation" } }
  await open(page, { "shop-2027": got({ ...both, places: [place("web-lb", "CURRENT")] }), "api-2026": got({ revoked: true, revocation: { state: "REVOKED", generation: 3, ...at, revokedAt: at.askedAt } }) })
  const shop = panel(page, "shop-2027")
  await expect(shop).toContainText("Certificate shop-2027 is revoked, and may still be in use. Clients that check it refuse the connection until the new one is there.")
  await expect(shop).toContainText("No DNS token reaches it")
  await expect(shop).toContainText("The authority is asked to revoke the certificate that shop-2027 had before.")
  await expect(shop).toContainText("The certificate authority refused the revocation")
  await expect(row(page, "shop-2027")).toContainText("This certificate is revoked")
  await expect(row(page, "shop-2027").getByRole("button", { name: /^Revoke/ })).toHaveCount(0)
  await axe(page)
  // One that no listener names is revoked, and not in use.
  await expect(panel(page, "api-2026")).toContainText("Certificate api-2026 is revoked.")
  await expect(panel(page, "api-2026")).not.toContainText("in use")
})

test("an authority that does not answer is said, and one in use that is revoked too", async ({ page }) => {
  const at = { askedAt: "2027-01-01T10:00:00Z", revokeAt: "2027-01-02T10:00:00Z" }
  await open(page, {
    "shop-2027": got({ revocation: { state: "REVOKING", generation: 2, ...at, message: "The certificate authority could not be asked", nextTryAt: "2027-01-02T10:05:00Z" } }),
    "api-2026": got({ status: "WAITING", reason: "No DNS token reaches it", places: [place("web-lb", "CURRENT")], revoked: true, revocation: { state: "REVOKED", generation: 3, ...at, revokedAt: "2027-01-02T10:01:00Z" } }),
  })
  const shop = panel(page, "shop-2027")
  await expect(shop).toContainText("The authority is asked to revoke the certificate that shop-2027 had before")
  await expect(shop).toContainText("The certificate authority could not be asked")
  await expect(shop).toContainText("Next try about 02 Jan 2027")
  await expect(shop.getByRole("button", { name: /^Revoke the old/ })).toHaveCount(0)
  await expect(panel(page, "api-2026")).toContainText("Certificate api-2026 is revoked, and may still be in use. Clients that check it refuse the connection until the new one is there.")
  await expect(panel(page, "api-2026")).toContainText("No DNS token reaches it")
  await expect(row(page, "api-2026")).toContainText("This certificate is revoked")
  await expect(row(page, "api-2026").getByRole("button", { name: /^Revoke/ })).toHaveCount(0)
  await axe(page)
})

test("a new certificate that is held up is said before a revocation breaks the places", async ({ page }) => {
  await open(page, { "shop-2027": got({ status: "RENEW_FAILED", reason: "No DNS token reaches it", places: [place("web-lb", "CURRENT")] }) })
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("The new certificate is held up at the moment, and what is revoked breaks until it is there. No DNS token reaches it")
})

test("a limit that only the next certificate would meet is said as well", async ({ page }) => {
  await open(page, { "shop-2027": got({ acme: { names: ["busy.example.org"], authority: "letsencrypt" } }) })
  await row(page, "shop-2027").getByRole("button", { name: "Revoke certificate shop-2027" }).click()
  await expect(page.getByRole("dialog")).toContainText("until it is there. The weekly limit of example.org is used. Expected 27 December")
})

test("an upload cannot be revoked here, and the page says whom to ask; nor one whose authority is offered no more", async ({ page }) => {
  await open(page, { "api-2026": got({ acme: { names: ["api.example.org"], authority: "gone" } }) })
  await expect(row(page, "api-2026")).toBeVisible()
  await expect(page.getByRole("button", { name: /^Revoke/ })).toHaveCount(0)
  await expect(page.getByTestId("cert-replace-note")).toContainText("ask the authority that issued it")
})
