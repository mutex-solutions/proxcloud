// The container registry in the settings of managed services, against the mock API (src/mocks/handlers/platform.ts, which
// refuses what the API refuses). The preset "registry" is a platform whose release has a registry, as from 0.18.0 on.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

test.describe.configure({ timeout: 120_000 })
const RUN = 45_000
const form = (page: Page) => page.getByRole("form", { name: "Container registry settings" })
const box = (page: Page) => form(page).getByRole("checkbox", { name: "Offer a container registry" })
const input = (page: Page, name: string) => form(page).getByLabel(name, { exact: true })
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const saves = async (page: Page) => (await calls(page, "PUT", /\/installations\/pi-[0-9a-f]+$/)).map((c) => c.body)
const priceRules = (page: Page) => page.evaluate(async () => {
  const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
  return db.pricePlanRules.filter((r: { resourceType: string }) => r.resourceType === "registry")
})
const OLD = "1e0d9c8b7a6f5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a2f1e0d"
const PRICE = "Price per GB-month (USD)"
const RULE = { id: "rule-reg", pricePlanId: "pp-0001", name: "Images", resourceType: "registry", timeUnit: "hour", applyMethod: "ADD_TO_TOTAL", prices: [{ attributeName: "size_gb", tiers: [{ value: "0.0002" }] }] }
const BUILT = { host: "registry.lab.example.org", address: "10.90.0.145", sizeGiB: 200, defaultQuotaGiB: 10, applied: true }

const TOKEN = { mode: "acme-dns-cloudflare", acmeEmail: "ops@example.org" }
const block = (enabled: boolean, tls: object = TOKEN) => ({ registry: { enabled, host: BUILT.host, address: BUILT.address, sizeGiB: 200, defaultQuotaGiB: 10, portalURL: "https://cloud.example.org", tls } })
const wildcard = { registryCert: { subject: "CN=*.lab.example.org", issuer: "CN=Example public issuer", dnsNames: ["*.lab.example.org"], notAfter: "2027-06-01T00:00:00Z" } }

// scoped: the site's only public plan stays as the fixture has it, for two providers. plans: more price plans. provider: the
// registry's, as a run recorded it.
type State = { installation?: object; status?: object; secrets?: object; rules?: object[]; plans?: object[]; currency?: string; scoped?: boolean; provider?: { id: string } }
async function load(page: Page, preset: string) {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await expect(async () => { // a cold dev server can lose a module and leave the page blank
    await page.goto(`/dashboard?mock-platform=${preset}`)
    await page.getByRole("link", { name: "Managed services", exact: true }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 60_000 })
}
async function open(page: Page, preset: string, state: State = {}, overrides: Record<string, unknown> = {}) {
  await load(page, preset)
  await page.evaluate(async (st) => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    const row = mockPlatform.installations[0]
    Object.assign(row.spec, st.installation)
    Object.assign(row.status, st.status)
    if (st.provider) {
      db.services.push(st.provider)
      row.status.providers.registry = st.provider.id
    }
    Object.assign((mockPlatform.secrets[row.id] ??= {}), st.secrets)
    db.pricePlanRules.push(...(st.rules ?? []))
    db.pricePlans.push(...(st.plans ?? []))
    if (!st.scoped) db.pricePlans[0].serviceProviders = [] // the fixture's plan is for two providers only
    if (st.currency) db.billingConfiguration.baseCurrency = st.currency
  }, state)
  await recordCalls(page, overrides)
  await navigate(page, "/platform")
  await expect(button(page, "Save settings")).toBeVisible()
}

async function fill(page: Page) {
  await box(page).check()
  await input(page, "Registry address").fill("10.90.0.145")
  await input(page, "Registry size (GiB)").fill("200")
  await input(page, "Contact email of the registry").fill("ops@example.org")
}
// Done when the page has read the settings again: until then the button says Saving, and what is typed would be lost.
const save = async (page: Page) => {
  const before = (await saves(page)).length
  await button(page, "Save settings").click()
  await expect.poll(async () => (await saves(page)).length).toBe(before + 1)
  await expect(button(page, "Save settings")).toBeEnabled({ timeout: 10_000 })
  await expect(page.getByText("Settings saved").first()).toBeVisible()
}
const expectAccessible = async (page: Page) => {
  await expect(page.locator("[data-sonner-toast]")).toHaveCount(0, { timeout: 10_000 })
  const found = await new AxeBuilder({ page }).include("form[aria-label='Container registry settings']").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(found.violations.map((v) => ({ id: v.id, nodes: v.nodes.map((n) => n.target) }))).toEqual([])
}

test("a release without a registry: one switch that is off, its reason, and a save that says nothing of a registry", async ({ page }) => {
  await open(page, "ready")
  await expect(box(page)).toBeDisabled()
  await expect(box(page)).not.toBeChecked()
  await expect(form(page)).toContainText("Release 0.7.0, which this platform runs or installs, has no container registry, so there is nothing to switch on yet.")
  await expect(form(page).getByRole("textbox")).toHaveCount(0)
  await expect(form(page).getByText("Settings of the registry")).toHaveCount(0)
  await page.getByRole("radio", { name: /^New projects only/ }).check()
  await save(page)
  const [body] = await saves(page)
  expect("registry" in body.spec || "registryPrice" in body).toBe(false)
  expect(await calls(page, "GET", /^\/admin\/price-plan/)).toHaveLength(0) // nor is a price asked for
  await expectAccessible(page)
})

test("the reason follows what the API answers: a newer release has a registry; the contents were not read", async ({ page }) => {
  await open(page, "registry", { status: { bom: { release: "0.6.0", sha256: OLD } } })
  await expect(box(page)).toBeDisabled()
  await expect(form(page)).toContainText("The platform runs release 0.6.0, which has no container registry. Upgrade it to release 0.7.0 in step 4 first")
  const installed = (await calls(page, "GET", new RegExp(`/platform/bom\\?sha256=${OLD}`)))[0].response
  await open(page, "registry", {}, { "GET /admin/platform/bom": { apiError: { status: 500, message: "no" } } })
  await expect(form(page)).toContainText("whether it has a container registry is not known")
  await expect(box(page)).toBeDisabled()
  // The page asks for the newest release's contents only after the installed one's: that read fails here.
  await open(page, "registry", { status: { bom: { release: "0.6.0", sha256: OLD } } }, { [`GET /admin/platform/bom?sha256=${OLD}`]: installed, "GET /admin/platform/bom": { apiError: { status: 500, message: "no" } } })
  await expect(form(page)).toContainText("Whether this ProxCloud's newest release has one was not read")
})

test("a block that was saved switched off shows no more than the switch while the release has no registry, and a save keeps it", async ({ page }) => {
  await open(page, "ready", { installation: block(false) })
  await expect(box(page)).toBeDisabled()
  await expect(form(page).getByText("Settings of the registry")).toHaveCount(0)
  await expect(form(page).getByRole("textbox")).toHaveCount(0)
  await page.getByRole("radio", { name: /^New projects only/ }).check()
  await save(page)
  expect((await saves(page))[0].spec.registry).toEqual(block(false).registry)
})

test("a release with older charts offers neither issuer option", async ({ page }) => {
  await open(page, "registry")
  await expect(box(page)).toBeEnabled()
  const old = (await calls(page, "GET", /platform\/bom/))[0].response
  for (const c of old.components) {
    if (c.name === "registry") c.chart.version = "0.1.0"
    if (c.name === "services-gateway") c.chart.version = "0.4.2"
  }
  await open(page, "registry", {}, { "GET /admin/platform/bom": old })
  await expect(box(page)).toBeEnabled()
  await fill(page)
  await expect(form(page).getByRole("radio", { name: /Existing issuer/ })).toHaveCount(0)
  const s3 = page.getByRole("form", { name: "Managed S3 settings" })
  await s3.getByRole("checkbox", { name: "Enable the tenant and internal stores together" }).check()
  await s3.getByRole("combobox", { name: "Certificate source" }).click()
  await expect(page.getByRole("option", { name: "internal", exact: true })).toBeVisible()
  await expect(page.getByRole("option", { name: "issuer", exact: true })).toHaveCount(0)
})

test("existing issuers: both forms save and restore the reference without a token or upload", async ({ page }) => {
  await open(page, "registry")
  await fill(page)
  await form(page).getByRole("radio", { name: /Existing issuer/ }).check()
  await expect(input(page, "Contact email of the registry")).toHaveCount(0)
  await input(page, "Issuer name").fill("bad/name")
  await button(page, "Save settings").click()
  await expect(input(page, "Issuer name")).toHaveAttribute("aria-invalid", "true")
  await input(page, "Issuer name").fill("public-ca")
  const s3 = page.getByRole("form", { name: "Managed S3 settings" })
  await s3.getByRole("checkbox", { name: "Enable the tenant and internal stores together" }).check()
  await s3.getByLabel("Capacity (GiB)", { exact: true }).fill("50")
  await s3.getByLabel("Gateway address (IPv4)").fill("10.90.0.144")
  await s3.getByRole("combobox", { name: "Certificate source" }).click()
  await page.getByRole("option", { name: "issuer", exact: true }).click()
  await s3.getByLabel("Issuer kind").selectOption("Issuer")
  await expect(s3.getByLabel("Issuer name")).toHaveAttribute("aria-invalid", "true")
  await s3.getByLabel("Issuer name").fill("site")
  await expect(input(page, PRICE)).toHaveValue("0.10")
  await save(page)
  const [body] = await saves(page)
  expect(body.spec.registry.tls).toEqual({ mode: "issuer", issuerRef: { kind: "ClusterIssuer", name: "public-ca" } })
  expect(body.spec.objectStore.tls).toEqual({ mode: "issuer", issuerRef: { kind: "Issuer", name: "site" } })
  await expect(input(page, "Issuer name")).toHaveValue("public-ca")
  await expect(s3.getByLabel("Issuer kind")).toHaveValue("Issuer")
  await expect(s3.getByLabel("Issuer name")).toHaveValue("site")
})

test("switched on with the gateway's Cloudflare token: what is sent, the price beside it, the Check rows, and what is fixed after the apply", async ({ page }) => {
  await open(page, "registry", { secrets: { storeAcme: true } })
  await expect(box(page)).toBeEnabled()
  await expect(input(page, "Registry address")).toBeHidden()
  await fill(page)
  await expect(form(page)).toContainText("The Cloudflare token of the S3 gateway is used.")
  await expect(input(page, "Quota of a project (GiB)")).toHaveValue("10")
  await expect(input(page, PRICE)).toHaveValue("0.10")
  await expect(form(page)).toContainText("0.000136986 per GB-hour in the plan “Public standard”")
  const name = await input(page, "Registry name").inputValue()
  expect(name).toMatch(/^registry\.[a-z0-9.-]+$/)
  await expectAccessible(page)
  await save(page)
  const [body] = await saves(page)
  expect(body.spec.registry).toEqual({ enabled: true, host: name, address: "10.90.0.145", sizeGiB: 200, defaultQuotaGiB: 10, portalURL: "", portalCA: "", tls: { mode: "acme-dns-cloudflare", acmeEmail: "ops@example.org" } })
  expect(body.registryPrice).toMatchObject({ resourceType: "registry", pricePlanId: "pp-0001", timeUnit: "hour", prices: [{ attributeName: "size_gb", tiers: [{ value: "0.000136986" }] }] })
  expect(await priceRules(page)).toHaveLength(1)
  await expect(input(page, PRICE)).toHaveCount(0) // now there is a rule: shown, not a field
  await expect(form(page).getByLabel("Price of the registry")).toContainText("about 0.1 USD per GB-month: the rule “Container registry (per GB)” of the plan “Public standard”")

  await button(page, "Check").click()
  await expect(page.getByText("not in DNS as the portal's machine reads it")).toBeVisible()

  await button(page, "Apply this release").click()
  await expect(box(page)).toBeDisabled({ timeout: RUN })
  await expect(form(page)).toContainText("This release does not switch one off")
  for (const label of ["Registry name", "Registry address", "Registry size (GiB)"]) await expect(input(page, label)).toHaveAttribute("readonly")
  const reports = input(page, "Image report claim (optional)")
  await reports.fill("image-reports")
  await save(page)
  await expect(reports).toHaveValue("image-reports")
  await input(page, "Quota of a project (GiB)").fill("20")
  await save(page)
  const last = (await saves(page)).at(-1)
  expect(last.spec.registry.defaultQuotaGiB).toBe(20)
  expect(last.spec.registry.imageReportClaim).toBe("image-reports")
  expect("registryPrice" in last).toBe(false) // the rule that is there is kept
  await button(page, "Check").click()
  await expect(page.getByText("85 % of the registry's 200 GiB are in use.")).toBeVisible()
})

test("a save that is refused writes neither the settings nor the price", async ({ page }) => {
  await open(page, "registry", { secrets: { storeAcme: true } })
  await fill(page)
  await expect(input(page, PRICE)).toHaveValue("0.10")
  // The price is refused: another operator priced the registry after this page had read the plans.
  await page.evaluate(async (rule) => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    db.pricePlanRules.push(rule)
  }, RULE)
  await button(page, "Save settings").click()
  await expect(page.getByRole("alert").filter({ hasText: "The settings were not saved" })).toContainText("a second one would be charged on top of it")
  await expect(form(page).getByLabel("Price of the registry")).toContainText("the rule “Images”") // read again
  const stored = () => page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    return mockPlatform.installations[0].spec.registry
  })
  expect(await stored()).toBeUndefined()
  expect(await priceRules(page)).toHaveLength(1)
  // The second try keeps that rule and sends none.
  await save(page)
  expect("registryPrice" in (await saves(page)).at(-1)).toBe(false)
  expect((await stored()).enabled).toBe(true)
})

test("a refusal of the server stands at its input, and no price was written", async ({ page }) => {
  const problem = "spec.registry.address 10.90.0.145 is already the address of another service: the registry needs an address of its own in the load balancer range"
  await open(page, "registry", { secrets: { registryAcme: true } }, { "PUT /admin/platform/installations/pi-00000001": { apiError: { status: 400, message: "The installation is not valid", details: { code: "invalid_installation", problems: [problem] } } } })
  await fill(page)
  await button(page, "Save settings").click()
  await expect(input(page, "Registry address")).toHaveAccessibleDescription(new RegExp(problem))
  expect(await priceRules(page)).toHaveLength(0)
  expect(await calls(page, "POST", /price-plan/)).toHaveLength(0) // the price travels with the save, never on its own
})

test("the price: 0 is taken, an empty field and words are not, a rule that is there is kept, and other currencies get no proposal", async ({ page }) => {
  await open(page, "registry", { secrets: { storeAcme: true } })
  await fill(page)
  for (const wrong of ["", "-1", "cheap", "0.12345"]) {
    await input(page, PRICE).fill(wrong)
    await button(page, "Save settings").click()
    await expect(input(page, PRICE)).toHaveAccessibleDescription(/Registry price: an amount per GB-month/)
  }
  expect(await saves(page)).toHaveLength(0)
  await input(page, PRICE).fill("0")
  await save(page)
  expect((await saves(page))[0].registryPrice.prices[0].tiers).toEqual([{ value: "0" }])

  await open(page, "registry", { secrets: { storeAcme: true }, rules: [RULE] })
  await fill(page)
  await expect(form(page).getByLabel("Price of the registry")).toContainText("0.0002 USD per GB-hour, about 0.146 USD per GB-month: the rule “Images”")
  await save(page)
  expect("registryPrice" in (await saves(page))[0]).toBe(false)
  expect(await priceRules(page)).toEqual([RULE])

  await open(page, "registry", { secrets: { storeAcme: true }, currency: "VND" })
  await fill(page)
  await expect(input(page, "Price per GB-month (VND)")).toHaveValue("")

  // A plan for named providers does not price one that is not registered yet.
  await open(page, "registry", { secrets: { storeAcme: true }, scoped: true })
  await fill(page)
  await expect(form(page).getByLabel("Price of the registry")).toContainText("There is no public rate: no enabled public price plan covers the registry.")
  await expect(form(page).getByLabel("Price of the registry")).not.toContainText("free")
  await save(page)
  expect("registryPrice" in (await saves(page))[0]).toBe(false)
})

test("every rule that is charged is shown: two that add up, one with a filter, and the plan of single customers", async ({ page }) => {
  const own = { id: "pp-own", name: "Partner", enabled: true, accessMode: "SCOPED" }
  await open(page, "registry", { secrets: { storeAcme: true }, plans: [own, { id: "pp-too", name: "Extra", enabled: true, accessMode: "PUBLIC" }, { id: "pp-off", name: "Old plan", enabled: false, accessMode: "PUBLIC" }],
    rules: [RULE, { ...RULE, id: "rule-2", name: "Disk", pricePlanId: "pp-too", filters: [{ attributeName: "region", operator: "eq", value: "lab" }] }, { ...RULE, id: "rule-3", name: "Own", pricePlanId: "pp-own" }, { ...RULE, id: "rule-4", name: "Gone", pricePlanId: "pp-off" }] })
  await fill(page)
  const price = form(page).getByRole("group", { name: "Price of the registry" })
  await expect(price).toContainText("2 rules price the registry. All that match are charged, one on top of the other")
  await expect(price.getByRole("listitem")).toHaveText([/0\.146 USD per GB-month: the rule “Images”/, /0\.146 USD per GB-month, only where its filters match: the rule “Disk” of the plan “Extra”/])
  await expect(form(page).getByRole("group", { name: "Prices of single customers" }).getByRole("listitem")).toHaveText([/the rule “Own” of the plan “Partner”/])
  await expect(form(page)).not.toContainText("Gone")
  await expectAccessible(page)

  // Only the customers with that plan pay: nothing here says the storage is free.
  await open(page, "registry", { secrets: { storeAcme: true }, scoped: true, plans: [own], rules: [{ ...RULE, pricePlanId: "pp-own" }] })
  await fill(page)
  await expect(form(page)).toContainText("There is no public rate")
  await expect(form(page).getByRole("group", { name: "Prices of single customers" })).toContainText("0.146 USD per GB-month")
})

test("price plans that were not read: no first switch-on and no new price, a retry, and other settings of a running registry are saved", async ({ page }) => {
  const failing = (on: boolean) => page.evaluate((v) => { (window as unknown as { __planFails: boolean }).__planFails = v }, on)
  const broken = async () => {
    await page.evaluate(async () => {
      const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
      const plans = db.pricePlans
      Object.defineProperty(db, "pricePlans", { configurable: true, get: () => { if ((window as unknown as { __planFails: boolean }).__planFails) throw new Error("no plans"); return plans } })
    })
    await failing(true)
  }
  await open(page, "registry", { secrets: { storeAcme: true }, rules: [RULE] })
  await broken()
  await fill(page)
  await expect(form(page)).toContainText("The price plans were not read (no plans)")
  await button(page, "Save settings").click()
  await expect(page.getByRole("alert").filter({ hasText: "One setting needs correcting" })).toContainText("the price plans were not read")
  expect(await saves(page)).toHaveLength(0)
  await failing(false)
  await button(page, "Read the price plans again").click()
  await expect(form(page).getByLabel("Price of the registry")).toContainText("the rule “Images”")
  await save(page)
  expect((await saves(page))[0].spec.registry.enabled).toBe(true)

  await open(page, "registry", { secrets: { registryAcme: true }, installation: block(true), status: { registry: BUILT } })
  await input(page, PRICE).fill("0.3")
  await broken()
  await input(page, "Cloudflare API token (write-only)").fill("cf-registry-0123456789abcdef") // storing one reads the prices again
  await button(page, "Save token").click()
  await expect(form(page)).toContainText("Settings other than the price can be saved")
  await button(page, "Save settings").click()
  await expect(page.getByRole("alert").filter({ hasText: "One setting needs correcting" })).toBeVisible()
  expect(await saves(page)).toHaveLength(0) // the price that was typed is not dropped without a word
  await failing(false)
  await button(page, "Read the price plans again").click()
  await expect(input(page, PRICE)).toHaveValue("0.3")
  await save(page)
  expect((await saves(page))[0].registryPrice.prices[0].tiers).toEqual([{ value: "0.000410959" }])

  // Nor does a rule of this form about the stored settings stop a save of others.
  await open(page, "registry", { secrets: { registryAcme: true }, installation: block(true, { ...TOKEN, acmeEmail: "ops@lab" }), status: { registry: BUILT } })
  await broken()
  await input(page, "Cloudflare API token (write-only)").fill("cf-registry-0123456789abcdef")
  await button(page, "Save token").click()
  await expect(form(page)).toContainText("The price plans were not read")
  await page.getByRole("radio", { name: /^New projects only/ }).check()
  await save(page)
  expect("registryPrice" in (await saves(page))[0]).toBe(false)
})

test("an answer that got lost: the page says that it does not know, and reads what is stored", async ({ page }) => {
  await open(page, "registry", { secrets: { storeAcme: true } })
  await fill(page)
  const reads = async () => (await calls(page, "GET", /\/installations$/)).length
  const before = await reads()
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const row = mockPlatform.installations[0]
    let rev = row.rev // stored, and then the connection is lost
    Object.defineProperty(row, "rev", { configurable: true, enumerable: true, get: () => rev, set: (v) => { rev = v; Object.defineProperty(row, "rev", { configurable: true, enumerable: true, writable: true, value: v }); throw new TypeError("Failed to fetch") } })
  })
  await button(page, "Save settings").click()
  await expect(page.getByText("No clear answer to the save came back")).toBeVisible()
  await expect(page.getByText("The settings were not saved")).toHaveCount(0)
  await expect.poll(reads).toBeGreaterThan(before)
  await expect(box(page)).toBeChecked()
  await expect(form(page).getByLabel("Price of the registry")).toContainText("the rule “Container registry (per GB)”")
})

test("a wildcard certificate serves the name: the registry goes on with it, and other settings are saved while it runs", async ({ page }) => {
  await open(page, "registry", { secrets: wildcard, installation: block(false, { mode: "upload" }) })
  await box(page).check()
  await save(page)
  expect((await saves(page))[0].spec.registry.enabled).toBe(true)

  await open(page, "registry", { secrets: wildcard, installation: block(true, { mode: "upload" }), status: { registry: BUILT } })
  await page.getByRole("radio", { name: /^New projects only/ }).check()
  await save(page)
  expect(await saves(page)).toHaveLength(1)

  // One label only, as the API decides it: its refusal stands at the certificate.
  await open(page, "registry", { secrets: wildcard, installation: { registry: { ...block(false, { mode: "upload" }).registry, host: "a.registry.lab.example.org" } } })
  await box(page).check()
  await button(page, "Save settings").click()
  await expect(form(page).getByRole("alert").filter({ hasText: "does not name a.registry.lab.example.org" })).toBeVisible()
})

test("a registry that runs without a price gets none by itself, only when somebody enters one", async ({ page }) => {
  const reg = { enabled: true, host: BUILT.host, address: BUILT.address, sizeGiB: 200, defaultQuotaGiB: 10, portalURL: "https://cloud.example.org", tls: { mode: "acme-dns-cloudflare", acmeEmail: "ops@example.org" } }
  await open(page, "registry", { secrets: { registryAcme: true }, installation: { registry: reg }, status: { registry: BUILT } })
  await expect(input(page, PRICE)).toHaveValue("")
  await page.getByRole("radio", { name: /^New projects only/ }).check()
  await save(page)
  expect((await saves(page))[0].spec.registry).toEqual(reg)
  expect("registryPrice" in (await saves(page))[0]).toBe(false)
  await input(page, PRICE).fill("0.2")
  await save(page)
  expect((await saves(page)).at(-1).registryPrice.prices[0].tiers).toEqual([{ value: "0.000273973" }])
})

test("an uploaded certificate: the name is saved with the registry off, then the upload, then the switch", async ({ page }) => {
  await open(page, "registry")
  await form(page).getByText("Settings of the registry").first().click()
  await input(page, "Registry name").fill("Registry.lab.example.org")
  await form(page).getByRole("radio", { name: /^Yours/ }).check()
  await expect(form(page)).toContainText("leave the registry off and save")
  await expect(form(page).getByText("Upload a registry certificate")).toHaveCount(0)
  await save(page)
  expect((await saves(page))[0].spec.registry).toMatchObject({ enabled: false, host: "registry.lab.example.org", tls: { mode: "upload" } })
  expect("registryPrice" in (await saves(page))[0]).toBe(false)

  await fill2(page)
  await button(page, "Save settings").click()
  await expect(form(page).getByRole("alert").filter({ hasText: "Registry certificate: none is stored" })).toBeVisible()
  expect(await saves(page)).toHaveLength(1)
  await form(page).getByText("Upload a registry certificate").click()
  await input(page, "Certificate chain (PEM)").fill("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----")
  await input(page, "Private key (PEM, no passphrase)").fill("-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----")
  await button(page, "Upload certificate").click()
  await expect(form(page).getByLabel("Stored registry certificate")).toContainText("registry.lab.example.org")
  await expect(input(page, "Registry address")).toHaveValue("10.90.0.145") // the upload kept what was typed
  await save(page)
  expect((await saves(page)).at(-1).spec.registry).toMatchObject({ enabled: true, tls: { mode: "upload" } })
})
async function fill2(page: Page) {
  await box(page).check()
  await input(page, "Registry address").fill("10.90.0.145")
  await input(page, "Registry size (GiB)").fill("200")
}

test("the registry's own token goes to its own endpoint; the form's rules name each input", async ({ page }) => {
  await open(page, "registry")
  await box(page).check()
  await input(page, "Registry name").fill("registry")
  await input(page, "Registry address").fill("10.90.0.20")
  await input(page, "Registry size (GiB)").fill("15")
  await button(page, "Save settings").click()
  for (const [label, why] of [["Registry name", /a DNS name/], ["Registry address", /inside the load balancer range/], ["Quota of a project (GiB)", /half of the registry's 15 GiB/], ["Contact email of the registry", /needs a valid address/]] as const) {
    await expect(input(page, label)).toHaveAccessibleDescription(why)
  }
  await expect(form(page).getByRole("alert").filter({ hasText: "no Cloudflare token is stored" })).toBeVisible()
  expect(await saves(page)).toHaveLength(0)
  await input(page, "Cloudflare API token (write-only)").fill("cf-registry-0123456789abcdef")
  await button(page, "Save token").click()
  await expect(form(page).getByRole("alert").filter({ hasText: "no Cloudflare token is stored" })).toHaveCount(0)
  expect((await calls(page, "PUT", /\/store-acme-token$/)).map((c) => c.body)).toEqual([{ provider: "cloudflare", token: "cf-registry-0123456789abcdef", use: "registry" }])
  await page.setViewportSize({ width: 360, height: 800 })
  expect(await form(page).evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
  await expectAccessible(page)
})

test("a Check row of the registry that fails says what to do", async ({ page }) => {
  const checks = ["registry-namespace", "registry-address", "registry-space"].map((id) => ({ id, status: "fail", message: `${id} is in the way` }))
  await open(page, "registry", {}, { "POST /admin/platform/installations/pi-00000001/preflight": { ok: false, checks } })
  await button(page, "Check").click()
  const todo = page.getByRole("list", { name: "What to do" })
  for (const text of ["switch the registry off in step 1", "Choose another free address of the load balancer range for the registry", "choose a smaller size in step 1"]) await expect(todo).toContainText(text)
})

test("a removal says that the images go and asks for the approval, also when only the server knows of the registry", async ({ page }) => {
  await open(page, "registry", { status: { registry: BUILT } })
  await expect(page.getByText("for the images of the container registry")).toBeVisible()
  await button(page, "Remove managed services").click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("deleted with every image of every project")
  await expect(dialog).not.toContainText("managed S3 stores")
  // The first press is refused with the functions that run the images, and opens the field.
  const press = dialog.getByRole("button", { name: "Remove", exact: true }), approval = dialog.getByLabel("Type delete the data to approve it")
  await expect(approval).toHaveCount(0)
  await dialog.getByLabel("Type remove lab to confirm").fill("remove lab")
  await press.click()
  await expect(dialog).toContainText("These functions run its images: resize (project prj-0001)")
  await expect(press).toBeDisabled()
  // The approval is for all data, so it says so, whatever this page has read.
  await expect(dialog).toContainText("also what this window does not list yet: the S3 stores with the database backups, and every image of a container registry")
  await approval.fill("delete the data")
  await press.click()
  await expect.poll(async () => (await calls(page, "POST", /\/runs$/)).map((c) => c.body)).toEqual([{ kind: "remove" }, { kind: "remove", deleteData: "delete the data" }])

  await open(page, "registry")
  await button(page, "Remove managed services").click()
  await expect(dialog.getByLabel("Type delete the data to approve it")).toHaveCount(0)
  await page.evaluate(async (built) => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    mockPlatform.installations[0].status = { ...mockPlatform.installations[0].status, registry: built }
  }, BUILT)
  await dialog.getByLabel("Type remove lab to confirm").fill("remove lab")
  await dialog.getByRole("button", { name: "Remove", exact: true }).click()
  await expect(dialog.getByLabel("Type delete the data to approve it")).toBeVisible()
})

test("back on the page, the settings of the last visit are not shown while they are read again", async ({ page }) => {
  await open(page, "registry")
  await navigate(page, "/dashboard")
  await expect(form(page)).toHaveCount(0)
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const { setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    mockPlatform.installations.length = 0
    const read = new Promise<void>((answer) => Object.assign(window, { answer }))
    setMockHandler(async (path: string, opts: object) => {
      if (path === "/admin/platform/installations") await read
      return dispatch(path, opts)
    })
  })
  await navigate(page, "/platform")
  await expect(page.getByRole("heading", { name: "Managed services", level: 1 })).toBeVisible()
  await expect(form(page)).toHaveCount(0) // what is typed there now would be gone with the answer
  await expect(page.locator("[data-platform-state]")).toHaveCount(0)
  await page.evaluate(() => (window as unknown as { answer: () => void }).answer())
  await expect(button(page, "Save draft")).toBeVisible()
  await box(page).check()
  await expect(box(page)).toBeChecked()
})

test("a read of the settings that the page was left before is ended", async ({ page }) => {
  await open(page, "registry")
  await navigate(page, "/dashboard")
  await expect(form(page)).toHaveCount(0)
  await page.evaluate(async () => {
    const { setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    setMockHandler(async (path: string, opts: { signal?: AbortSignal }) => {
      if (path !== "/admin/platform/installations") return dispatch(path, opts)
      Object.assign(window, { signal: opts.signal })
      return new Promise(() => {})
    })
  })
  const aborted = () => page.evaluate(() => (window as unknown as { signal?: AbortSignal }).signal?.aborted)
  await navigate(page, "/platform")
  await expect.poll(aborted).toBe(false)
  await navigate(page, "/dashboard")
  await expect.poll(aborted).toBe(true)
})

test("back on the page after a read that fails, the state of the last visit is not shown", async ({ page }) => {
  await open(page, "registry")
  await expect(page.locator("[data-platform-state]")).toHaveAttribute("data-platform-state", "ready")
  await navigate(page, "/dashboard")
  await expect(form(page)).toHaveCount(0)
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    mockPlatform.enabled = false
  })
  await navigate(page, "/platform")
  await expect(page.getByText("Managed services are off on this install")).toBeVisible()
  await expect(page.locator("[data-platform-state]")).toHaveCount(0)
})

test("a read that the page was left before does not fill the form of the next visit", async ({ page }) => {
  await load(page, "registry")
  // Each read of the list takes its answer at once and hands it out when the test says so.
  await page.evaluate(async () => {
    const { setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    const reads: { signal?: AbortSignal; taken: boolean; answer: () => void }[] = []
    Object.assign(window, { reads })
    setMockHandler(async (path: string, opts: { signal?: AbortSignal }) => {
      if (path !== "/admin/platform/installations") return dispatch(path, opts)
      const read = { signal: opts.signal, taken: false, answer: () => {} }
      const held = new Promise<void>((answer) => (read.answer = answer))
      reads.push(read)
      const taken = structuredClone(await dispatch(path, {}))
      read.taken = true
      await held
      return taken
    })
  })
  type Read = { signal?: AbortSignal; taken: boolean; answer: () => void }
  const reads = () => page.evaluate(() => (window as unknown as { reads: Read[] }).reads.map((r) => ({ taken: r.taken, ended: !!r.signal?.aborted })))
  const answer = (from: number, to?: number) => page.evaluate(([a, b]) => (window as unknown as { reads: Read[] }).reads.slice(a, b).forEach((r) => r.answer()), [from, to] as const)

  await navigate(page, "/platform")
  await expect(page.getByRole("heading", { name: "Managed services", level: 1 })).toBeVisible()
  await expect.poll(async () => (await reads()).at(-1)?.taken).toBe(true)
  await navigate(page, "/dashboard")
  await expect(page.getByRole("heading", { name: "Managed services", level: 1 })).toHaveCount(0)
  const before = await reads()
  expect(before.every((r) => r.ended)).toBe(true)
  // Another tab saves.
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const row = mockPlatform.installations[0]
    row.rev += 1
    row.spec.registry = { ...row.spec.registry, enabled: true, sizeGiB: 321 }
  })
  await navigate(page, "/platform")
  await expect.poll(async () => (await reads()).slice(before.length).at(-1)?.taken).toBe(true)
  await answer(0, before.length)
  await page.waitForTimeout(500) // the old answer has had its time to show
  await expect(form(page)).toHaveCount(0)
  await answer(before.length)
  await expect(input(page, "Registry size (GiB)")).toHaveValue("321")
  await input(page, "Registry size (GiB)").fill("400")
  // The last run is read now, and its end reads the list once more: the same settings, so what was typed stays.
  await expect.poll(async () => (await reads()).length).toBeGreaterThan(before.length + 1)
  await answer(before.length)
  await page.waitForTimeout(500)
  await expect(input(page, "Registry size (GiB)")).toHaveValue("400")
  // Without the mock the signal goes on to the browser's fetch: the request itself is ended.
  expect(await page.evaluate(async () => {
    const { apiFetch, setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    setMockHandler(null)
    return apiFetch("/ended", { signal: AbortSignal.abort() }).then(() => "answered", (e: Error) => e.name)
  })).toBe("AbortError")
})

test("a first install that is not saved: both places name one order for the token", async ({ page }) => {
  const order = "Leave the registry off and save, store the token here, then switch the registry on and save again."
  await open(page, "registry")
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    mockPlatform.installations.length = 0
  })
  await navigate(page, "/dashboard")
  await expect(form(page)).toHaveCount(0) // away and back in one render would read the page as it was
  await navigate(page, "/platform")
  await expect(form(page)).toHaveCount(1) // the answer brings the form; a tick before it would be lost
  await box(page).check()
  await expect(form(page).getByText(`A token is stored for a saved installation. ${order}`)).toBeVisible()
  await input(page, "Cloudflare API token (write-only)").fill("cf-registry-0123456789abcdef")
  await expect(button(page, "Save token")).toBeDisabled()
  await button(page, "Save draft").click()
  const refusal = form(page).getByRole("alert").filter({ hasText: "no Cloudflare token is stored" })
  await expect(refusal).toContainText(order)
  await expect(refusal).not.toContainText("Store one below first")
})

test("the finished card says who gets the registry, and its provider has a page", async ({ page }) => {
  await open(page, "registry", { secrets: { storeAcme: true } })
  const item = page.getByRole("list", { name: "Providers" }).getByRole("listitem").filter({ hasText: "lab Registry" })
  await expect(item).toHaveCount(0)
  await fill(page)
  await page.getByRole("radio", { name: /^All projects/ }).check()
  await expect(page.getByText("where they are built, object storage, the container registry and sandboxes")).toBeVisible()
  await save(page)
  await button(page, "Apply this release").click()
  await expect(item).toContainText("New projects get this provider. “All projects” was applied last.", { timeout: RUN })
  await item.getByRole("link", { name: "lab Registry" }).click()
  await expect(page.getByText("Unknown provider type")).toHaveCount(0)
  await expect(page.getByRole("tabpanel", { name: "Connection" })).toContainText(/Registry nameregistry\.[a-z0-9.-]+Quota of a project \(GiB\)10Functions can run its imagesNo/)
  await expect(page.getByRole("tab", { name: "Projects" })).toBeVisible()
})

// What the card says is read from the provider and from what the registry took itself (status.registryAttach): a run can write
// the policy and still not attach the projects that exist, and an operator can disable or rename the provider at any time.
const HELD = "New projects do not get this provider. A project that has it keeps it."
const GETS = "New projects get this provider."
const OFF = "Disabled: new projects do not get this provider"
const MISSED = "is not applied to this provider yet"
for (const [what, choice, took, provider, says, not] of [
  ["disabled by the operator", "all", "all", { status: "DISABLED", on: true }, [OFF], [GETS, MISSED]],
  ["None after All projects", "none", "none", { status: "PUBLIC", on: false }, [HELD], ["no project", MISSED]],
  ["a choice that only the others took", "all", undefined, { status: "PUBLIC", on: true },
    [GETS, "A project that was opened before and lacks it is attached on the provider's Projects tab.", `“All projects” ${MISSED}`], ["was applied last"]],
  ["All projects", "all", "all", { status: "PUBLIC", on: true }, [`${GETS} “All projects” was applied last.`], [MISSED, "started"]],
] as const) {
  test(`the finished card says what is so of the registry's provider: ${what}`, async ({ page }) => {
    await open(page, "registry", {
      installation: { ...block(true), tenants: { attach: choice } },
      status: { registry: BUILT, tenantsAttach: choice, registryAttach: took },
      provider: { id: "svc-reg", name: "Images", status: provider.status, type: "CLOUD", config: { provider: "registry", attachToNewProjects: provider.on } } as { id: string },
    })
    const item = page.getByRole("list", { name: "Providers" }).getByRole("listitem").filter({ has: page.getByRole("link", { name: "Images", exact: true }) })
    for (const text of says) await expect(item).toContainText(text)
    for (const text of not) await expect(item).not.toContainText(text)
    await expect(page.getByText("That is not applied yet")).toHaveCount(0) // the line for the two others
  })
}

test("the operator can hide the registry from customers, as the other managed services", async ({ page }) => {
  await open(page, "registry")
  await navigate(page, "/system/configuration")
  await page.getByRole("switch", { name: "Container registry" }).click()
  await button(page, "Save platform configuration").click()
  await expect.poll(async () => (await calls(page, "PUT", /platform-configuration/)).map((c) => c.body.hiddenServices)).toEqual([["registry"]])
})
