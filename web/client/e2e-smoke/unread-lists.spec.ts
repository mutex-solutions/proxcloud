import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// A list the server could not read is an error with a retry, never an empty list: a customer who reads "nothing here" makes
// it again, deletes what holds it, or pays twice. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }
const row = (id: string, type: string, data: object) => ({ id, ...at, type, projectId: "p1", externalId: id, data })
const SETTINGS = {
  versioning: "Disabled", objectLock: { enabled: false }, quota: { enabled: false, maxSizeBytes: -1, maxObjects: -1 }, cors: [], lifecycle: [],
  tags: {}, grants: [], policyJson: "", website: null,
}

test.describe.configure({ mode: "parallel" })

// serve answers everything; what broken names ("TYPE", "ACTION" or a path) is refused until it is taken out of the set.
async function serve(page: Page, broken: Set<string>, message: string, results: Record<string, unknown> = {}) {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  const project = { id: "p1", name: "p1", status: "ENABLED", organizationId: "o1", services: [at] }
  const items = Object.fromEntries(["compute", "volumev3", "object-store", "shares", "network", "dns"].map((k) => [k, { enabled: true }]))
  const answers: Record<string, unknown> = {
    "/user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "/project": [project],
    "/project/p1": project,
    "/init/p1": {
      ...MAY_ALL, id: "p1", organizationId: "o1", menu: { items, codingTasks: true },
      features: { svc: ["serverEvents", "serverDiskSnapshots", "serverSnapshots", "serverBackups", "ports", "volumeSnapshots"] },
    },
    "/project/p1/resource-types": [{
      ...at, provider: "proxmox", resourceTypes: ["SERVER", "VOLUME", "VOLUME_SNAPSHOT", "PORT", "SECURITY_GROUP", "KEYPAIR", "BUCKET", "SHARE", "DNS_ZONE", "NETWORK"],
    }],
    "/project/p1/cloud/s1": row("s1", "SERVER", { server: { name: "web", status: "ACTIVE" } }),
    "/project/p1/cloud/b1": row("b1", "BUCKET", { bucketName: "photos" }),
    "/project/p1/billing": { id: "bp", currency: "USD", status: "ACTIVE", hasBillingDetails: true, balance: 0, accountCredit: 0, promotionalCredit: 0 },
    "/bill/bp/b1": { id: "b1", status: "OPEN", invoiceCurrency: "USD", items: [{ name: "Compute instance", resourceType: "SERVER" }] },
    "/organizations": [{ id: "o1", name: "Org" }],
    "/project/p1/apps": { apps: [] },
    "/project/p1/coding/options": {
      agents: [{ id: "a", title: "Agent", keyKinds: [] }], repositories: [{ id: 1, fullName: "acme/web" }], places: [{ ...at, agents: ["a"] }], keyKinds: [],
    },
    "/bill/bp/cost-info": {},
  }
  const LIST = /^\/project\/p1\/(resource|s3-keys|coding\/keys|coding\/tasks)$|^\/organizations\/o1\/|^\/(card|payment|bill|collect-transactions)\b/
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname.slice("/api/v1".length)
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const action = path.endsWith("/action") ? request.postDataJSON().action as string : ""
    const key = action || (path === "/project/p1/resource" ? url.searchParams.get("type")! : path)
    if (broken.has(key)) return route.fulfill({ status: 409, headers: CORS, json: { errors: { code: 409, message } } })
    if (action) return route.fulfill({ headers: CORS, json: { data: { result: results[action] ?? (action === "IS_BUCKET_PUBLIC" ? false : []) } } })
    const data = results[key] ?? answers[path] ?? (LIST.test(path) ? [] : null)
    return data ? route.fulfill({ headers: CORS, json: { data } }) : route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
}

// what: the subject the error names. broken: the read that fails. empty: what the page says when there is nothing.
const LISTS: { what: string; broken: string; at: string; tab?: string; empty: string | RegExp }[] = [
  { what: "volumes", broken: "VOLUME", at: "volumes", empty: "No volumes yet" },
  { what: "snapshots", broken: "VOLUME_SNAPSHOT", at: "snapshots", empty: "No snapshots yet" },
  { what: "buckets", broken: "BUCKET", at: "object-storage", empty: "No buckets yet" },
  { what: "file shares", broken: "SHARE", at: "file-shares", empty: "No file shares" },
  { what: "servers", broken: "SERVER", at: "servers", empty: "No servers yet" },
  { what: "DNS zones", broken: "DNS_ZONE", at: "dns", empty: "No DNS zones" },
  { what: "ports", broken: "PORT", at: "servers/s1", tab: "Network", empty: "No ports attached to this server." },
  { what: "security groups", broken: "LIST_SECURITY_GROUPS", at: "servers/s1", tab: "Security", empty: "No security groups attached to this server." },
  { what: "volumes", broken: "VOLUME", at: "servers/s1", tab: "Volumes", empty: "No volumes attached to this server." },
  { what: "events", broken: "LIST_EVENTS", at: "servers/s1", tab: "Events", empty: "No events recorded for this server." },
  { what: "snapshots", broken: "LIST_SNAPSHOTS", at: "servers/s1", tab: "Snapshots", empty: "No snapshots of this server yet." },
  { what: "images", broken: "IMAGE", at: "servers/s1", tab: "Images", empty: "No images made from this server yet." },
  { what: "key pairs", broken: "KEYPAIR", at: "servers/new", empty: /No key pairs in this project/ },
  { what: "security groups", broken: "SECURITY_GROUP", at: "servers/new", empty: /No security groups in this project/ },
  { what: "images", broken: "PUBLIC_IMAGES", at: "servers/new", empty: "No images available." },
  { what: "your images", broken: "IMAGE", at: "servers/new", empty: "No images available." },
  { what: "flavors", broken: "LIST_FLAVORS", at: "servers/new", empty: "No flavors available." },
  { what: "keys", broken: "/project/p1/coding/keys", at: "coding", empty: "Next, add a key" },
  { what: "payment methods", broken: "/payment/bp/gateway", at: "billing/funds", empty: "No payment gateway is configured for deposits." },
  { what: "saved cards", broken: "/card/bp", at: "billing/funds", empty: /No saved cards/ },
  { what: "payments", broken: "/collect-transactions/bp/bill/b1", at: "billing/history/bills/b1", empty: "No payments recorded for this bill." },
]

for (const c of LISTS) {
  test(`${c.at}${c.tab ? ` (${c.tab})` : ""}: ${c.what} that could not be read are an error with a retry`, async ({ page }) => {
    const broken = new Set([c.broken])
    await serve(page, broken, "The store is away.")
    await page.goto(`/p/p1/${c.at}`)
    if (c.tab) await page.getByRole("tab", { name: c.tab, exact: true }).click()
    const alert = page.getByRole("alert").filter({ hasText: `Could not load ${c.what}: The store is away.` })
    await expect(alert).toBeVisible({ timeout: 15_000 })
    await expect(page.getByText(c.empty)).toHaveCount(0)
    broken.clear()
    await alert.getByRole("button", { name: `Retry ${c.what}` }).click()
    await expect(page.getByText(c.empty).first()).toBeVisible()
    await expect(alert).toHaveCount(0)
  })
}

// These pages show no sentence of their own for "nothing": the error is there, and a retry takes it away.
const NAMED: { what: string; broken: string; at: string; has?: Record<string, unknown> }[] = [
  { what: "bank transfers", broken: "/payment/bp/bank-transfers", at: "billing/funds" },
  { what: "bank transfers", broken: "/payment/bp/bank-transfers", at: "billing/history", has: { "/bill/bp": [{ id: "b1", status: "UNPAID", invoiceCurrency: "USD" }] } },
  { what: "billing", broken: "/project/p1/billing", at: "billing/funds" },
  { what: "spend", broken: "/bill/bp/cost-info", at: "org/billing" },
  { what: "apps on offer", broken: "/project/p1/apps", at: "apps", has: { APP: [row("a1", "APP", { app: { name: "wiki", app: "wiki", title: "Wiki", status: "RUNNING" } })] } },
]

for (const c of NAMED) {
  test(`${c.at}: ${c.what} that could not be read are named, and a retry reads them again`, async ({ page }) => {
    const broken = new Set([c.broken])
    await serve(page, broken, "The store is away.", c.has)
    await page.goto(`/p/p1/${c.at}`)
    const alert = page.getByRole("alert").filter({ hasText: `Could not load ${c.what}: The store is away.` })
    await expect(alert).toBeVisible({ timeout: 15_000 })
    broken.clear()
    await alert.getByRole("button", { name: `Retry ${c.what}` }).click()
    await expect(alert).toHaveCount(0)
  })
}

test("the project's own images stay when only the catalog could not be read", async ({ page }) => {
  await serve(page, new Set(["PUBLIC_IMAGES"]), "The store is away.", { IMAGE: [row("9001", "IMAGE", { image: { id: "9001", name: "my-golden", status: "active" } })] })
  await page.goto("/p/p1/servers/new")
  await expect(page.getByRole("alert").filter({ hasText: "Could not load images: The store is away." })).toBeVisible({ timeout: 15_000 })
  await expect(page.getByRole("button", { name: /my-golden/ })).toBeVisible()
})

test("the install form of an app does not send for a network or a larger size when they could not be read", async ({ page }) => {
  const broken = new Set(["NETWORK", "/project/p1/public-networks", "LIST_FLAVORS"])
  await serve(page, broken, "The store is away.", {
    "/project/p1/apps": { cloudEnding: "", apps: [{
      name: "wiki", version: "1", title: "Wiki", summary: "A wiki", stability: "stable", cloudNameField: "", locations: [{ serviceId: "svc", ready: true, why: "" }],
      roles: [{ name: "server", public: true, certificate: false, size: { vcpu: 1, memoryMiB: 1024, diskGiB: 10 } }],
    }] },
    "/project/p1/apps/check": { problems: [], items: [], roles: [] },
  })
  await page.goto("/p/p1/apps/new/wiki")
  const failed = (what: string) => page.getByRole("alert").filter({ hasText: `Could not load ${what}: The store is away.` })
  const none = [page.getByText("The app's servers need a network of this project."), page.getByText("This project has no public network here."), page.getByText("No size is large enough")]
  await expect(failed("networks")).toBeVisible({ timeout: 15_000 })
  await expect(failed("public networks")).toBeVisible({ timeout: 15_000 })
  await page.getByText("Advanced", { exact: true }).click()
  await expect(failed("sizes")).toBeVisible({ timeout: 15_000 })
  for (const text of none) await expect(text).toHaveCount(0)
  broken.clear()
  for (const what of ["networks", "public networks", "sizes"]) await page.getByRole("button", { name: `Retry ${what}`, exact: true }).click()
  for (const text of none) await expect(text).toBeVisible()
})

test("the form of a cluster does not say that there is no flavor or network when they could not be read", async ({ page }) => {
  const broken = new Set(["NETWORK", "LIST_FLAVORS"])
  await serve(page, broken, "The store is away.", {
    "/init/p1": MAY_ALL,
    "/project/p1/resource-types": [{ serviceId: "k", region: "r1", provider: "kamaji", resourceTypes: ["KUBERNETES_CLUSTER"] }, { ...at, provider: "proxmox", resourceTypes: ["SERVER", "NETWORK"] }],
    "/project/p1/service": [{ id: "k", type: "CLOUD", provider: "kamaji", status: "PUBLIC", kubernetesVersions: ["1.35.10"], kubernetesPlatformVersion: "0.1.20" }],
  })
  await page.goto("/p/p1/kubernetes")
  await page.getByRole("button", { name: "Create cluster" }).first().click()
  const dialog = page.getByRole("dialog")
  for (const what of ["networks", "flavors"]) await expect(dialog.getByRole("alert").filter({ hasText: `Could not load ${what}: The store is away.` })).toBeVisible({ timeout: 15_000 })
  const none = [dialog.getByText("This project has no network yet."), dialog.getByText("No flavors available")]
  for (const text of none) await expect(text).toHaveCount(0)
  broken.clear()
  for (const what of ["networks", "flavors"]) await dialog.getByRole("button", { name: `Retry ${what}` }).click()
  for (const text of none) await expect(text).toBeVisible()
})

test("a bucket whose key the store refuses says so, and never that it is empty", async ({ page }) => {
  const refused = "The object store refused the project's S3 key. Rotate the project's S3 key and try again."
  const broken = new Set(["LIST_OBJECTS"])
  await serve(page, broken, refused)
  await page.goto("/p/p1/object-storage/b1")
  await expect(page.getByRole("alert")).toContainText(`Could not load objects: ${refused}`, { timeout: 15_000 })
  await expect(page.getByText("This bucket is empty")).toHaveCount(0)
  broken.clear()
  await page.getByRole("button", { name: "Retry objects" }).click()
  await expect(page.getByText("This bucket is empty")).toBeVisible()
})

test("bucket settings the store did not answer for cannot be changed from a blank", async ({ page }) => {
  await serve(page, new Set(), "", {
    BUCKET: [row("b1", "BUCKET", { bucketName: "photos" })],
    GET_SETTINGS: { ...SETTINGS, unread: ["versioning", "cors", "policyJson", "grants"] },
  })
  await page.goto("/p/p1/object-storage")
  await page.getByRole("button", { name: "Actions for photos" }).click()
  await page.getByRole("menuitem", { name: "Settings" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("alert").filter({ hasText: "Could not load all settings" })).toContainText("the object store did not answer for versioning, CORS rules, policy, keys with access.")
  await expect(dialog.getByRole("switch", { name: "Versioning" })).toBeDisabled()
  for (const [tab, what] of [["CORS", "CORS rules"], ["Policy", "policy"], ["Access", "keys with access"]]) {
    await dialog.getByRole("tab", { name: tab }).click()
    await expect(dialog.getByText(`The ${what} of this bucket could not be read`)).toBeVisible()
  }
})

test("a new role does not offer an empty set of permissions when they could not be read", async ({ page }) => {
  const broken = new Set(["/organizations/o1/roles/permissions"])
  await serve(page, broken, "The store is away.")
  await page.goto("/p/p1/org/roles")
  await page.getByRole("button", { name: "Create role" }).first().click()
  const alert = page.getByRole("dialog").getByRole("alert")
  await expect(alert).toContainText("Could not load permissions: The store is away.")
  broken.clear()
  await alert.getByRole("button", { name: "Retry permissions" }).click()
  await expect(alert).toHaveCount(0)
})
