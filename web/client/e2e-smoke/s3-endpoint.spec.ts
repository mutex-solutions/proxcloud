import { expect, test } from "@playwright/test"

// The dashboard on the production build shows the region S3 requests are signed with, which for a store installed by
// Managed services is not the key of its location. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }

test.beforeEach(async ({ page }) => {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  const store = { provider: "rustfs", resourceTypes: ["BUCKET"] }
  const answers: Record<string, unknown> = {
    "/user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "/project": [{ id: "p1", name: "p1", status: "ENABLED", services: [] }],
    "/project/p1": { id: "p1", name: "p1", status: "ENABLED", services: [] },
    "/init/p1": { id: "p1", menu: { items: { "object-store": { enabled: true } } } },
    "/project/p1/resource-types": [
      { ...store, serviceId: "a", serviceName: "Lab", region: "sg1", s3Region: "us-east-1", s3Endpoint: "https://s3.lab.example.test" },
      { ...store, serviceId: "b", serviceName: "Older", region: "east", s3Endpoint: "https://s3.example.test" },
    ],
  }
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), path = new URL(request.url()).pathname.slice("/api/v1".length)
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path in answers) return route.fulfill({ headers: CORS, json: { data: answers[path] } })
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
})

test("phone: the S3 command wraps, a double click sends one create and Docs has a named return link", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  let creates = 0
  await page.route(`${API}/project/p1/s3-*`, (route) => {
    const request = route.request()
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const credentials = { s3Endpoint: "https://object-storage-in-this-region.example.test", region: "east", accessKey: "id", secretKey: "fixture" }
    if (request.method() === "POST") creates++
    return route.fulfill({ headers: CORS, json: { data: request.url().endsWith("credentials") ? credentials : [] } })
  })
  await page.goto("/p/p1/s3-keys")
  const command = page.locator("pre").filter({ hasText: "aws --endpoint-url" })
  await expect(command).toBeVisible()
  expect(await command.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
  await page.getByRole("button", { name: "Create access key" }).first().click()
  await page.getByLabel("Name", { exact: true }).fill("backup-app")
  await page.getByRole("button", { name: "Create key" }).evaluate((button: HTMLButtonElement) => { button.click(); button.click() })
  await expect(page.getByRole("dialog")).toHaveCount(0)
  expect(creates).toBe(1)
  await page.getByRole("link", { name: "Docs", exact: true }).click()
  await expect(page.getByRole("link", { name: "Console", exact: true })).toBeVisible()
})

test("an S3 endpoint is shown with its signing region", async ({ page }) => {
  await page.goto("/p/p1/dashboard")
  const stores = page.getByRole("region", { name: "Object storage connections" })
  await expect(stores).toContainText("Lab · Region: us-east-1", { timeout: 15_000 })
  await expect(stores).toContainText("Older · Region: east")
})
