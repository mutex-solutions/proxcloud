import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// The registry page and retained access tokens on the production build. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }
const SECRET = `pcr_${"0a".repeat(20)}`

// failing: the status of a call that is not to be answered. It may hold the call first.
type Failing = (call: string) => number | undefined | Promise<number | undefined>
async function open(page: Page, registry: object | undefined, path = "/p/p1/registry", failing: Failing = () => undefined, others: Record<string, unknown> = {}) {
  const asked: string[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  const token = { id: "t1", name: "ci-runner-of-the-orders-team", hint: "pcr_0a0a…0a0a", push: true, createdAt: "2026-01-01T00:00:00Z", expiresAt: "2027-01-01T00:00:00Z", lastUsedAt: "2026-02-01T00:00:00Z" }
  const answers: Record<string, unknown> = {
    "GET /user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "GET /project": [{ id: "p1", name: "p1", status: "ENABLED", services: [at] }],
    "GET /project/p1": { id: "p1", name: "p1", status: "ENABLED", services: [at] },
    "GET /project/p1/service": [{ id: "svc", type: "CLOUD", status: "PUBLIC", provider: "proxmox" }],
    "GET /project/p1/resource-types": [{ ...at, provider: "proxmox", resourceTypes: ["SERVER"] }],
    "POST /project/p1/init": {},
    "GET /init/p1": { id: "p1", menu: { items: { compute: { enabled: true, newMenuItem: false }, ...(registry ? { registry } : {}) } } },
    "GET /project/p1/registry": { host: "registry.example.com", prefix: "p1", state: "READY", usedBytes: 0, quotaGiB: 10 },
    "GET /project/p1/registry/repositories": [],
    "GET /project/p1/registry/tags": [{ name: "1.0", digest: `sha256:${"a".repeat(64)}`, sizeBytes: 1024, createdAt: "2026-01-01T00:00:00Z" }],
    "DELETE /project/p1/registry/tags": { imageDeleted: false, cleanupPending: true },
    "GET /project/p1/registry/tokens": [token],
    "GET /project/p1/registry/attachments": [],
    "POST /project/p1/registry/tokens": { ...token, token: SECRET },
    "POST /project/p1/resource": [{ id: "row-1", externalId: "pc-c-1", type: "KUBERNETES_CLUSTER", data: { cluster: { name: "prod" } } }],
    "POST /project/p1/registry/cluster-access": { namespace: "shop", secretName: "proxcloud-registry", tokenId: "t2", tokenName: "prod / shop" },
    ...others,
  }
  await page.route(`${API}/**`, async (route) => {
    const call = `${route.request().method()} ${route.request().url().slice(API.length).split("?")[0]}`
    if (call.startsWith("OPTIONS")) return route.fulfill({ status: 204, headers: CORS })
    asked.push(call)
    const status = await failing(call)
    if (status) return route.fulfill({ status, headers: CORS, json: { errors: { code: status, message: "try again" } } })
    const data = call === "GET /init/p1" ? { ...MAY_ALL, ...(answers[call] as object) } : answers[call]
    return data ? route.fulfill({ headers: CORS, json: { data } }) : route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto(path)
  return asked
}
const entry = (page: Page) => page.getByRole("link", { name: "Container registry", exact: true })

for (const [site, item, path] of [
  ["a site without a registry", undefined],
  ["a site without a registry, its address in other letters", undefined, "/p/p1/Registry"],
  ["a site without a registry, its address escaped", undefined, "/p/p1/%72egistry/"],
  ["a site whose own menu has a link called Registry", { enabled: true, newMenuItem: true, displayName: "Registry", url: "https://images.example.com" }],
] as const) {
  test(`${site}: no menu entry, no page, no call`, async ({ page }) => {
    const asked = await open(page, item, path)
    await expect(page.getByText("Container registry is not available in this project")).toBeVisible()
    await expect(page.getByRole("link", { name: "Servers", exact: true })).toBeVisible()
    await expect(entry(page)).toHaveCount(0)
    expect(asked).toContain("GET /init/p1")
    expect(asked.filter((c) => c.includes("/registry"))).toEqual([])
  })
}

for (const disabled of [true, false]) {
  test(`the last registry was ${disabled ? "disabled" : "detached"} before the first push: the token can still be revoked`, async ({ page }) => {
    const items = disabled ? {} : { registry: { enabled: true } }
    const menu = { items, retainedRegistryTokens: true }
    const tokens = [{ id: "t1", registryId: "reg", name: "runner", hint: "old", push: false, createdAt: "2026-01-01T00:00:00Z" }]
    const asked = await open(page, undefined, "/p/p1", (call) => call === "GET /project/p1/registry" ? 404 : undefined, {
      "GET /init/p1": { menu },
      "GET /project/p1/service": disabled ? [{ id: "reg", provider: "registry", status: "DISABLED" }] : [],
      "GET /project/p1/resource-types": disabled ? [] : [{ ...at, provider: "proxmox", resourceTypes: ["SERVER"] }],
      "GET /project/p1/resources/counts": { TOTAL: 0 },
      "GET /project/p1/registry/tokens": tokens,
      "DELETE /project/p1/registry/tokens/t1": {},
    })
    await entry(page).click()
    await expect(page.getByRole("heading", { name: "Access tokens" })).toBeVisible()
    await expect(page.getByRole("tab", { name: "Images" })).toHaveCount(0)
    await expect(page.getByRole("button", { name: /New access token|Use in cluster/ })).toHaveCount(0)
    await page.getByRole("button", { name: /Revoke access token runner/ }).click()
    tokens.length = 0
    menu.retainedRegistryTokens = false
    await page.getByRole("button", { name: "Revoke", exact: true }).click()
    await expect.poll(() => asked).toContain("DELETE /project/p1/registry/tokens/t1")
    await expect(page.getByRole("row", { name: /runner/ })).toHaveCount(0)
    if (disabled) await expect(entry(page)).toHaveCount(0)
  })
}

test("a site-wide hide wins even with retained registry tokens", async ({ page }) => {
  const asked = await open(page, undefined, undefined, undefined, {
    "GET /init/p1": { menu: { items: {}, hiddenServices: ["registry"], retainedRegistryTokens: true } },
  })
  await expect(page.getByText("Container registry is not available in this project")).toBeVisible()
  await expect(entry(page)).toHaveCount(0)
  expect(asked.filter((c) => c.includes("/registry"))).toEqual([])
})

test("the menu cannot be read: no entry and no call, but nothing is said about the operator, and Retry brings the page", async ({ page }) => {
  let down = true
  const asked = await open(page, { enabled: true, newMenuItem: false }, undefined, (call) => (down && call === "GET /init/p1" ? 503 : undefined))
  await expect(page.getByText("This project's menu could not be loaded")).toBeVisible()
  await expect(page.getByText(/not available|your operator/)).toHaveCount(0)
  await expect(page.getByRole("link", { name: "Servers", exact: true })).toBeVisible()
  await expect(entry(page)).toHaveCount(0)
  expect(asked.filter((c) => c.includes("/registry"))).toEqual([])

  down = false
  await page.getByRole("button", { name: "Retry" }).click()
  await expect(entry(page)).toBeVisible()
  await expect(page.getByText("No repositories yet")).toBeVisible()
})

// POST /project/{id}/init attaches a new project, and the registry answers 404 until then.
for (const late of [false, true]) {
  test(`a new project, opened while it is being attached: nothing is said about the operator, and the page comes by itself${late ? ", also when the last 404 arrives after the attach" : ""}`, async ({ page }) => {
    let attached = false
    let attach = () => {}
    const init = new Promise<void>((done) => { attach = done })
    let release = () => {}
    const afterAttach = new Promise<void>((done) => { release = done })
    const asked = await open(page, { enabled: true, newMenuItem: false }, "/p/p1", async (call) => {
      if (call === "POST /project/p1/init") return void (await init)
      if (!call.includes("/registry") || attached) return undefined
      if (late && asks() > 1) await afterAttach
      return 404
    })
    const asks = () => asked.filter((c) => c === "GET /project/p1/registry").length
    await entry(page).click()
    await expect.poll(asks).toBe(2) // the call and its one retry
    if (!late) await expect(page.getByText("Loading container registry")).toBeVisible()
    await expect(page.getByText(/not available|your operator/)).toHaveCount(0)

    attached = true
    attach()
    if (late) {
      await expect.poll(() => asked.filter((c) => c === "GET /init/p1").length).toBeGreaterThan(1) // the init is done
      release()
    }
    await expect(page.getByText("No repositories yet")).toBeVisible()
    await expect(page.getByText(/not available|Could not load/)).toHaveCount(0)
  })
}

// Billing that is missing ends the call with 409, and the operator has nothing to do with it.
test("a new project whose set-up was refused: the page names no cause that a 404 does not prove", async ({ page }) => {
  await open(page, { enabled: true, newMenuItem: false }, undefined, (call) =>
    call === "POST /project/p1/init" ? 409 : call.includes("/registry") ? 404 : undefined)
  await expect(page.getByText("It is not set up for this project. If it should be, ask your operator.")).toBeVisible()
  await expect(page.getByText("has not enabled")).toHaveCount(0)
})

test("a site with a registry: the tokens fit their columns, and a new one is shown once", async ({ page }) => {
  await open(page, { enabled: true, newMenuItem: false })
  await expect(entry(page)).toBeVisible()
  await expect(page.getByText("No repositories yet")).toBeVisible()
  await page.getByRole("tab", { name: "Access tokens" }).click()
  const row = page.getByRole("row", { name: /ci-runner/ })
  await expect(row).toBeVisible()
  await page.evaluate(() => document.fonts.ready)
  expect(await row.getByRole("cell").evaluateAll((cells) => cells.filter((c) => c.scrollWidth > c.clientWidth + 1).map((c) => c.textContent))).toEqual([])

  await page.getByRole("button", { name: "New access token" }).click()
  await page.getByLabel("Name", { exact: true }).fill("laptop")
  await page.getByRole("button", { name: "Create token" }).click()
  await expect(page.getByLabel("Access token", { exact: true })).toHaveValue(SECRET)
  await page.getByRole("button", { name: "Done" }).click()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  expect(await page.content()).not.toContain(SECRET)
})

// Until the portal's first count, and while the site's job scheduler is off, 0 beside images that are there would be a lie.
test("what was not measured yet is not called 0", async ({ page }) => {
  const registry = { host: "registry.example.com", prefix: "p1", state: "READY", usedBytes: 0, quotaGiB: 10 }
  await open(page, { enabled: true, newMenuItem: false }, undefined, undefined, { "GET /project/p1/registry/repositories": ["apps/api"] })
  await expect(page.getByText("Not measured yet. The quota is 10 GiB.")).toBeVisible()
  await expect(page.getByText("about ten minutes after the first push: refresh this page then.")).toBeVisible() // it does not read again by itself
  await expect(page.getByText(/\b0 B\b|remaining/)).toHaveCount(0)
  await expect(page.getByRole("meter")).toHaveCount(0)
  await page.route(`${API}/project/p1/registry`, (route) => route.fulfill({ headers: CORS, json: { data: { ...registry, measuredAt: new Date().toISOString() } } }))
  await page.getByRole("button", { name: "Refresh registry" }).click()
  await expect(page.getByText("0 B used of 10 GiB")).toBeVisible() // a count that found nothing
  await expect(page.getByText("Not measured yet")).toHaveCount(0)
})

test("use in cluster: the only cluster is chosen, its id and the namespace are sent, and the pod's lines are shown", async ({ page }) => {
  await open(page, { enabled: true, newMenuItem: false })
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await page.getByRole("button", { name: "Use in cluster" }).click()
  await page.getByRole("button", { name: "Other ways: a pull Secret in a namespace" }).click()
  await expect(page.getByLabel("Cluster", { exact: true })).toHaveText("prod (pc-c-1)")
  await page.getByLabel("Namespace", { exact: true }).fill(" shop ")
  const sent = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith("/registry/cluster-access"))
  await page.getByRole("button", { name: "Give access" }).click()
  expect((await sent).postDataJSON()).toEqual({ clusterId: "row-1", namespace: "shop" })
  const made = page.getByRole("dialog", { name: "The cluster can pull" })
  await expect(made.getByRole("region", { name: "pod settings" })).toContainText("imagePullSecrets")
  await expect(made).toContainText('"prod / shop" of pc-c-1')
})

test("use in cluster: of two clusters with one name, the id tells which gets a login and which loses it", async ({ page }) => {
  const twin = (n: number) => ({ id: `row-${n}`, externalId: `pc-c-${n}`, type: "KUBERNETES_CLUSTER", data: { cluster: { name: "prod" } } })
  const token = (n: number) => ({ id: `t-${n}`, name: "prod / shop", hint: "pcr_0a0a…0a0a", push: false, refId: `pc-c-${n}`, createdAt: "2026-01-01T00:00:00Z" })
  await open(page, { enabled: true, newMenuItem: false }, undefined, undefined, {
    "POST /project/p1/resource": [twin(1), twin(2)],
    "GET /project/p1/registry/tokens": [token(1), token(2)],
    "DELETE /project/p1/registry/tokens/t-2": {},
  })
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await page.getByRole("button", { name: "Use in cluster" }).click()
  await page.getByRole("button", { name: "Other ways: a pull Secret in a namespace" }).click()
  await page.getByLabel("Cluster", { exact: true }).click()
  await page.getByRole("option", { name: "prod (pc-c-2)", exact: true }).click()
  const sent = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith("/registry/cluster-access"))
  await page.getByRole("button", { name: "Give access" }).click()
  expect((await sent).postDataJSON()).toEqual({ clusterId: "row-2", namespace: "default" })
  await expect(page.getByRole("dialog")).toContainText('"prod / shop" of pc-c-2')
  await page.getByRole("button", { name: "Done" }).click()

  await expect(page.getByRole("row", { name: /pc-c-/ })).toHaveCount(2)
  await page.getByRole("button", { name: "Revoke access token prod / shop (pc-c-2)", exact: true }).click()
  await expect(page.getByRole("dialog")).toContainText('"prod / shop (pc-c-2)"')
  const gone = page.waitForRequest((r) => r.method() === "DELETE")
  await page.getByRole("button", { name: "Revoke", exact: true }).click()
  expect((await gone).url()).toMatch(/\/tokens\/t-2$/)
})

test("use in cluster: the locations cannot be read, and the dialog stays and lists the clusters", async ({ page }) => {
  const asked = await open(page, { enabled: true, newMenuItem: false }, undefined, (call) => (call === "GET /project/p1/resource-types" ? 503 : undefined))
  await page.getByRole("tab", { name: "Access tokens" }).click()
  const locations = asked.filter((c) => c === "GET /project/p1/resource-types").length
  await page.getByRole("button", { name: "Use in cluster" }).click()
  await page.getByRole("button", { name: "Other ways: a pull Secret in a namespace" }).click()
  await expect(page.getByLabel("Cluster", { exact: true })).toHaveText("prod (pc-c-1)")
  await page.getByRole("button", { name: "Give access" }).click()
  await expect(page.getByRole("dialog", { name: "The cluster can pull" })).toBeVisible()
  expect(asked.filter((c) => c === "GET /project/p1/resource-types")).toHaveLength(locations)
})

test("the registry failed after a tag was deleted: the page says that the image is still there", async ({ page }) => {
  await open(page, { enabled: true, newMenuItem: false })
  await expect(page.getByText("No repositories yet")).toBeVisible()
  await page.route(`${API}/project/p1/registry/repositories?**`, (route) => route.fulfill({ headers: CORS, json: { data: ["apps/api"] } }))
  await page.getByRole("button", { name: "Refresh registry" }).click()
  await page.getByRole("button", { name: "apps/api", exact: true }).click()
  await expect(page.getByText("Created", { exact: true })).toBeVisible()
  await expect(page.getByText(/Last pulled|Pull history since/)).toHaveCount(0)
  await page.getByRole("button", { name: "Delete tag 1.0" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Delete tag" }).click()
  await expect(page.getByText("Tag deleted, its image is not yet", { exact: true })).toBeVisible()
  // Nothing tries again while the site's job scheduler is off, and the registry's own clean-up goes on all the same.
  await expect(page.getByText(/tries again within minutes where your operator runs its scheduled jobs\. In any case .* 7 days ago\. Until then the image can still be pulled by its digest/)).toBeVisible()
  await expect(page.getByText(/goes on by itself/)).toHaveCount(0)
})

test("tag dates distinguish a push from first sight and leave deletion unchanged", async ({ page }) => {
  const digest = `sha256:${"a".repeat(64)}`
  const pullsSince = "2026-02-03T12:00:00Z"
  await open(page, { enabled: true }, undefined, undefined, {
    "GET /project/p1/registry/repositories": ["apps/api"],
    "GET /project/p1/registry/tags": [
      { name: "old", digest, pullsSince, firstSeen: true, pushedAt: pullsSince, lastPulledAt: "2026-02-05T12:00:00Z" },
      { name: "new", digest, pullsSince, pushedAt: "2026-02-04T12:00:00Z", lastPulledAt: "2026-02-05T12:00:00Z" },
      { name: "moved", digest: `sha256:${"b".repeat(64)}`, pullsSince },
    ],
  })
  await page.getByRole("button", { name: "apps/api", exact: true }).click()
  await expect(page.getByText(/Pull history since 03 Feb 2026/)).toBeVisible()
  await expect(page.getByText(/checks for activity every five minutes\. Refresh the registry to see updates\./)).toBeVisible()
  await expect(page.getByText(/at most once an hour per manifest digest/)).toBeVisible()
  await expect(page.getByText("First seen", { exact: true })).toBeVisible()
  await expect(page.getByText("Pushed", { exact: true })).toHaveCount(2)
  await expect(page.getByText("Last pulled", { exact: true })).toHaveCount(3)
  await expect(page.getByText("Not known yet", { exact: true })).toHaveCount(2)
  await expect(page.getByText(/04 Feb 2026/)).toBeVisible()
  await expect(page.getByText(/05 Feb 2026/)).toHaveCount(2)
  await expect(page.getByText("Created", { exact: true })).toHaveCount(0)
  await page.getByRole("button", { name: "Delete tag new" }).click()
  const request = page.waitForRequest((r) => r.method() === "DELETE" && r.url().includes("/registry/tags"))
  await page.getByRole("dialog").getByRole("button", { name: "Delete tag" }).click()
  const deletion = await request
  expect(deletion.headers()).not.toHaveProperty("if-match")
  expect(deletion.headers()).not.toHaveProperty("seen")
  expect(new URL(deletion.url()).searchParams.has("revision")).toBe(false)

  await expect(page.getByText("Tag deleted, its image is not yet", { exact: true })).toBeVisible()
  await page.route(`${API}/project/p1/registry/tags?**`, (route) => route.fulfill({ headers: CORS, json: { data: [{ name: "old", digest }] } }))
  await page.getByRole("button", { name: "Refresh registry" }).click()
  await expect(page.getByText("Created", { exact: true })).toBeVisible()
  await expect(page.getByText(/Last pulled|Pull history since/)).toHaveCount(0)
})

test("anonymous pulls turned off: a mirror without a login says so and takes one, registry.k8s.io is switched off", async ({ page }) => {
  const mirror = { host: "ghcr.io", updatedAt: "2026-01-01T00:00:00Z", state: "ready" }
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [at], memberships: [{ sub: "u-1", role: "OWNER" }] }
  await open(page, { enabled: true }, undefined, undefined, {
    "GET /project": [project],
    "GET /project/p1": project,
    "GET /project/p1/registry": { host: "registry.example.com", prefix: "p1", state: "READY", usedBytes: 0, quotaGiB: 10, mirrors: true },
    "GET /project/p1/registry/mirrors": {
      settings: { enabled: true, hosts: ["ghcr.io", "quay.io", "registry.k8s.io"], anyPublic: false, anonymous: false, max: 5 },
      mirrors: [mirror, { ...mirror, host: "quay.io", username: "puller" }, { ...mirror, host: "registry.k8s.io" }],
    },
    "PUT /project/p1/registry/mirrors/ghcr.io": { ...mirror, username: "octo" },
  })
  await page.getByRole("tab", { name: "Mirrors" }).click()
  const card = (host: string) => page.locator("section").filter({ has: page.getByRole("heading", { name: host }) })
  const refused = /turned anonymous mirrors off/, off = /has switched this mirror off/, change = { name: "Change login" }
  await expect(card("registry.k8s.io").getByText(off)).toBeVisible()
  await expect(card("registry.k8s.io").getByText(refused)).toHaveCount(0)
  await expect(card("registry.k8s.io").getByRole("button", change)).toHaveCount(0)
  await expect(card("registry.k8s.io").getByRole("button", { name: "Remove mirror" })).toBeVisible()
  await expect(card("quay.io").getByText(/automatic cleanup is paused/i)).toHaveCount(0)
  await expect(card("ghcr.io").getByText(off)).toHaveCount(0)
  await expect(card("ghcr.io").getByText(refused)).toBeVisible()

  await card("ghcr.io").getByRole("button", change).click()
  await page.getByLabel("User", { exact: true }).fill("octo")
  await page.getByLabel("Access token", { exact: true }).fill("example")
  await page.getByLabel("Test image").fill("owner/app:v1")
  const request = page.waitForRequest((r) => r.method() === "PUT")
  await page.getByRole("button", { name: "Save mirror" }).click()
  expect((await request).postDataJSON()).toEqual({ username: "octo", password: "example", testImage: "owner/app:v1" })
  await expect(page.getByText("Mirror saved")).toBeVisible()
})

test("protected tags are typed key by key, commas included", async ({ page }) => {
  const document = { policies: [{ repositories: "*", protect: ["latest", "v*"], rules: [{ tags: "*", olderThanDays: 30 }] }] }
  await open(page, { enabled: true, newMenuItem: false }, "/p/p1/registry", undefined, {
    "GET /project/p1": { id: "p1", name: "p1", status: "ENABLED", services: [at], memberships: [{ sub: "u-1", role: "OWNER" }] },
    "GET /project": [{ id: "p1", name: "p1", status: "ENABLED", services: [at], memberships: [{ sub: "u-1", role: "OWNER" }] }],
    "GET /project/p1/registry/lifecycle": { document, revision: 1 },
    "GET /project/p1/registry/lifecycle/runs": [],
  })
  await page.getByRole("tab", { name: "Life cycle", exact: true }).click()
  const field = page.getByRole("textbox", { name: "Protected tags", exact: true })
  await field.press("End")
  await field.pressSequentially(", stable")
  await expect(field).toHaveValue("latest, v*, stable")
  const preview = page.waitForRequest((request) => request.method() === "POST" && request.url().includes("/registry/lifecycle/preview"))
  await page.getByRole("button", { name: /^Preview/ }).click()
  expect((await preview).postDataJSON().document.policies[0].protect).toEqual(["latest", "v*", "stable"])
})
