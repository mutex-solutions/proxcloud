import { expect, test, type Page } from "@playwright/test"

// The email domains of single sign-on, and the messages they end in, on the production build. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }

async function open(page: Page) {
  const deletes: string[] = []
  const project = { id: "p1", name: "p1", status: "ENABLED", organizationId: "o1", services: [] }
  const domains = ["example.com", "example.org"].map((domain) => ({ domain, verified: true, recordName: "", recordValue: "" }))
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), path = request.url().slice(API.length).split("?")[0]
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (request.method() === "DELETE") {
      deletes.push(path)
      await new Promise((resolve) => setTimeout(resolve, 500))
      const at = domains.findIndex((d) => path.endsWith(`/${d.domain}`))
      if (at < 0) return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not claimed" } } })
      domains.splice(at, 1)
      return ok(null)
    }
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/init/p1") return ok({ features: {} })
    if (path === "/organizations") return ok([{ id: "o1", name: "Acme", currentUserRole: "OWNER", currentUserPermissions: ["organization:manage_roles"] }])
    if (path === "/organizations/o1/sso") return ok({
      configured: false, alias: "a", redirectUri: "https://auth.example.com/a", spMetadataUrl: "https://auth.example.com/b", hasSecret: false, groupRoleMap: {},
      defaultProjectIds: [], autoProvision: true, trustEmail: true, enabled: true, enforceSso: false, breakGlassSubs: [], domains,
    })
    if (path === "/organizations/o1/sso/test") return ok({ ok: true })
    return ok([])
  })
  await page.goto("/p/p1/org/sso")
  return deletes
}

test("a domain is removed once, and only after a question", async ({ page }) => {
  const deletes = await open(page)
  const remove = page.getByRole("button", { name: "Remove example.com" })
  const dialog = page.getByRole("dialog", { name: "Remove domain?" })
  await remove.click()
  await expect(dialog).toContainText("example.com")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(dialog).toBeHidden()
  expect(deletes).toEqual([])
  await remove.click()
  await dialog.getByRole("button", { name: "Remove domain" }).dblclick({ delay: 30 })
  await expect(dialog).toBeHidden()
  await expect(remove).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Remove example.org" })).toBeEnabled()
  expect(deletes).toEqual(["/organizations/o1/sso/domains/example.com"])
})

for (const theme of ["light", "dark"] as const) {
  test(`messages follow the ${theme} theme and can be read`, async ({ page }) => {
    await page.addInitScript((value) => localStorage.setItem("proxcloud.theme", value), theme)
    await open(page)
    await page.getByLabel("Discovery URL").fill("https://idp.example.com/.well-known/openid-configuration")
    await page.getByRole("button", { name: "Test", exact: true }).click()
    const toast = page.locator("[data-sonner-toast]")
    await expect(toast).toHaveText("Metadata looks valid")
    await expect(page.locator("[data-sonner-toaster]")).toHaveAttribute("data-sonner-theme", theme)
    // Every kind of message takes its colors from the same element.
    const contrast = await toast.evaluate((el) => {
      const canvas = document.createElement("canvas").getContext("2d", { willReadFrequently: true })!
      const luminance = (color: string) => {
        canvas.fillStyle = color
        canvas.fillRect(0, 0, 1, 1)
        const [r, g, b] = [...canvas.getImageData(0, 0, 1, 1).data].map((c) => (c / 255 <= 0.04045 ? c / 255 / 12.92 : ((c / 255 + 0.055) / 1.055) ** 2.4))
        return 0.2126 * r + 0.7152 * g + 0.0722 * b
      }
      return ["success", "error", "warning", "info"].map((type) => {
        el.setAttribute("data-type", type)
        const { color, backgroundColor } = getComputedStyle(el)
        const [low, high] = [luminance(color), luminance(backgroundColor)].sort((a, b) => a - b)
        return { type, color, backgroundColor, ratio: (high + 0.05) / (low + 0.05) }
      })
    })
    for (const { ratio, ...kind } of contrast) expect(ratio, JSON.stringify(kind)).toBeGreaterThanOrEqual(4.5)
  })
}
