import { expect, test } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// The Allowed API CIDRs of a running cluster: the dialog starts with the customer's list, shows the maintenance addresses that a
// save adds, sends only the customer's, and keeps what was typed when the API refuses.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }
const project = { id: "p1", name: "p1", status: "ENABLED", services: [at] }

test("the customer's list is changed, and only that is sent", async ({ page }) => {
  const sent: unknown[] = []
  let allowed_cidrs = ["192.0.2.0/24"]
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), path = request.url().slice(API.length)
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const refuse = (status: number, message: string) => route.fulfill({ status, headers: CORS, json: { errors: { code: status, message } } })
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/init/p1") return ok(MAY_ALL)
    if (path === "/project/p1") return ok(project)
    if (path === "/project/p1/service") {
      return ok([{ id: "svc", type: "CLOUD", provider: "kamaji", status: "PUBLIC", kubernetesVersions: ["1.35.10"], platform_access: { cidrs: ["198.51.100.9/32"], reason: "Configured for updates and checks." } }])
    }
    if (path === "/project/p1/resource-types") return ok([{ ...at, provider: "kamaji", resourceTypes: ["KUBERNETES_CLUSTER"] }])
    if (path === "/project/p1/resource?type=KUBERNETES_CLUSTER") {
      return ok([{ id: "k1", type: "KUBERNETES_CLUSTER", ...at, projectId: "p1", externalId: "pc-c-1",
        data: { cluster: { id: "pc-c-1", name: "prod", version: "1.35.10", status: "READY", sync_status: "Synced", endpoint: "192.0.2.5:6443", cp_replicas: 1, node_groups: [], allowed_cidrs } } }])
    }
    if (path.startsWith("/project/p1/resource?")) return ok([])
    if (path === "/project/p1/cloud/k1/action") {
      const body = request.postDataJSON()
      if (body.action !== "SET_ALLOWED_CIDRS") return ok({ result: null })
      sent.push(body.data)
      if (body.data.allowedCidrs.includes("203.0.113.7/24")) return refuse(400, "allowedCidrs: 203.0.113.7/24 has host bits set: use 203.0.113.0/24")
      allowed_cidrs = body.data.allowedCidrs
      return ok({ result: "UPDATING" })
    }
    return refuse(404, "not found")
  })
  await page.goto("/p/p1/kubernetes/k1")
  await page.getByRole("button", { name: "Allowed API CIDRs" }).click()
  const dialog = page.getByRole("dialog", { name: "Allowed API CIDRs" }), field = dialog.getByLabel("Allowed API CIDRs"), apply = dialog.getByRole("button", { name: "Apply" })
  await expect(field).toHaveValue("192.0.2.0/24")
  await expect(dialog).toContainText("Your nodes use the same address")
  await expect(dialog).toContainText("ProxCloud maintenance access: 198.51.100.9/32")

  await field.fill("203.0.113.7/24")
  await apply.click()
  await expect(page.getByText("has host bits set")).toBeVisible()
  await expect(field).toHaveValue("203.0.113.7/24")

  await field.fill("192.0.2.0/24, 203.0.113.0/24")
  await apply.click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByText("192.0.2.0/24, 203.0.113.0/24")).toBeVisible()

  await page.getByRole("button", { name: "Allowed API CIDRs" }).click()
  await field.fill("")
  await apply.click()
  await expect(page.getByText("Allowed API CIDRs: no restriction")).toBeVisible()
  expect(sent).toEqual([{ allowedCidrs: ["203.0.113.7/24"] }, { allowedCidrs: ["192.0.2.0/24", "203.0.113.0/24"] }, { allowedCidrs: [] }])

  // Rotation revokes nothing, so the dialog must not promise that it does.
  await page.getByRole("button", { name: "Rotate kubeconfig" }).click()
  const rotate = page.getByRole("dialog", { name: "Rotate kubeconfig" })
  await expect(rotate).toContainText("keep working until the certificate in them expires")
  await expect(rotate).not.toContainText("stops working")
})
