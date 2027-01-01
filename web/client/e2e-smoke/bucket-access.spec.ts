import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// What the console says about a bucket that somebody can use without a key, on the production build. The session and the
// API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const closed = { state: "private", read: "no", list: "no", write: "no", statements: [] as string[] }
const own = { state: "public", read: "yes", list: "no", write: "no", statements: ["Everybody", "statement 2 (no Sid)"] }

/** Opens the bucket with this access (null = the store does not say); returns the actions the page sent. */
async function openBucket(page: Page, access: typeof closed | null, refusal?: string) {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  const sent: string[] = []
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [] }
  const bucket = { id: "b1", type: "BUCKET", externalId: "photos", serviceId: "s3", region: "sg1", data: { bucketName: "photos" } }
  const answers: Record<string, unknown> = {
    "/user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "/project": [project],
    "/project/p1": project,
    "/init/p1": { ...MAY_ALL, id: "p1", menu: { items: { "object-store": { enabled: true } } } },
    "/project/p1/resource-types": [{ provider: "rustfs", resourceTypes: ["BUCKET"], serviceId: "s3", serviceName: "Store", region: "sg1" }],
    "/project/p1/resource": [bucket],
    "/project/p1/cloud/b1": bucket,
  }
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), path = new URL(request.url()).pathname.slice("/api/v1".length)
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const fail = (status: number, message: string) => route.fulfill({ status, headers: CORS, json: { errors: { code: status, message } } })
    if (path === "/project/p1/cloud/b1/action") {
      const { action } = request.postDataJSON() as { action: string }
      sent.push(action)
      if (action === "LIST_OBJECTS") return route.fulfill({ headers: CORS, json: { data: { result: [] } } })
      if (action === "GET_SETTINGS") return route.fulfill({ headers: CORS, json: { data: { result: {
        versioning: "Disabled", quota: { enabled: false, maxSizeBytes: 0, maxObjects: 0 }, lifecycle: [], cors: [], tags: {}, grants: [], ...(access ? { access } : {}),
      } } } })
      if (action === "MAKE_BUCKET_PRIVATE") {
        if (refusal) return fail(409, refusal)
        access = closed
      }
      if (!access) return fail(503, "The object store did not say who can use this bucket without a key. Try again")
      return route.fulfill({ headers: CORS, json: { data: { result: access.state !== "private", access } } })
    }
    if (path in answers) return route.fulfill({ headers: CORS, json: { data: answers[path] } })
    return fail(404, "not found")
  })
  await page.goto("/p/p1/object-storage/b1")
  return sent
}
const toggle = (page: Page) => page.getByRole("switch", { name: "Toggle public access" })

test("a bucket opened by the customer's own policy is public, and private asks first and lists what goes", async ({ page }) => {
  const sent = await openBucket(page, own)
  await expect(page.getByText("Public: read", { exact: true })).toBeVisible()
  await expect(toggle(page)).toBeChecked()
  await toggle(page).click()
  await expect(page.getByRole("list", { name: "Removed from the bucket" }).getByRole("listitem")).toHaveText(own.statements)
  expect(sent).not.toContain("MAKE_BUCKET_PRIVATE")
  await page.getByRole("button", { name: "Make private" }).click()
  await expect(page.getByText("Private", { exact: true })).toBeVisible()
  await expect(toggle(page)).not.toBeChecked()
  expect(sent).toContain("MAKE_BUCKET_PRIVATE")
})

test("a refused private keeps the bucket public and shows the statement", async ({ page }) => {
  await openBucket(page, own, "the bucket may still be public: these statements are still there: Everybody")
  await toggle(page).click()
  await page.getByRole("button", { name: "Make private" }).click()
  await expect(page.getByText("these statements are still there: Everybody")).toBeVisible()
  await expect(page.getByText("Public: read", { exact: true })).toBeVisible()
})

test("a policy that cannot be judged is not shown as private", async ({ page }) => {
  await openBucket(page, { ...closed, state: "custom", read: "maybe", statements: ["Office"] })
  await expect(page.getByText("Custom policy, may be public")).toBeVisible()
  await expect(toggle(page)).toBeChecked()
})

test("a store that does not answer is unknown, not private", async ({ page }) => {
  await openBucket(page, null)
  await expect(page.getByText("Access unknown")).toBeVisible()
  await expect(page.getByText("Private", { exact: true })).toHaveCount(0)
  await expect(toggle(page)).toBeDisabled()
})

for (const [name, access, text] of [
  ["public", own, "Without a key, by: Everybody, statement 2 (no Sid)."],
  ["unknown", null, "Access unknown"],
] as const) {
  test(`the settings of a bucket say that its access is ${name}`, async ({ page }) => {
    await openBucket(page, access)
    await page.getByRole("link", { name: "Object storage" }).last().click()
    await page.getByRole("button", { name: "Actions for photos" }).click()
    await page.getByRole("menuitem", { name: "Settings" }).click()
    await expect(page.getByRole("dialog").getByText(text)).toBeVisible()
  })
}
