import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// A machine of a Kubernetes cluster in the project's server list, on the production build: it names its cluster and offers
// nothing that would take it or its disk away from it. A server, and a machine whose cluster is gone, are deleted as ever.
// The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }

const server = (id: string, name: string, k8sCluster?: string) => ({
  id, ...at, type: "SERVER", projectId: "p1", externalId: `10${id.slice(1)}`, data: { server: { name, status: "ACTIVE", ...(k8sCluster ? { k8sCluster } : {}) } },
})
const servers = [server("s1", "pc-c-1-workers-abcde-fghij", "pc-c-1"), server("s2", "web"), server("s3", "pc-c-9-workers-abcde-fghij", "pc-c-9")]
const clusterOf = (id: string, externalId: string, name: string) => ({
  id, ...at, type: "KUBERNETES_CLUSTER", projectId: "p1", externalId, data: { cluster: { id: externalId, name, status: "READY" } },
})
const cluster = clusterOf("k1", "pc-c-1", "prod")

// serve answers the console's calls and returns the types it asked lists of. clusters null: they cannot be read; ready holds
// their answer back.
async function serve(page: Page, rows = servers, clusters: object[] | null = [cluster], ready = async () => {}) {
  const listed: (string | null)[] = []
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
    if (path === "/project") return ok([{ id: "p1", name: "p1", status: "ENABLED", services: [at] }])
    if (path === "/project/p1") return ok({ id: "p1", name: "p1", status: "ENABLED", services: [at] })
    if (path === "/init/p1") {
      return ok({ ...MAY_ALL, id: "p1", menu: { items: { compute: { enabled: true } } }, features: { svc: ["serverRebuild", "serverDiskSnapshots", "serverBackups"] } })
    }
    if (path === "/project/p1/resource-types") return ok([{ ...at, provider: "proxmox", resourceTypes: ["SERVER"] }])
    if (path.startsWith("/project/p1/resource?")) {
      const type = new URLSearchParams(path.split("?")[1]).get("type")
      listed.push(type)
      if (type === "KUBERNETES_CLUSTER") {
        await ready()
        return clusters ? ok(clusters) : refuse(500, "internal.error")
      }
      return ok(type === "SERVER" ? rows : [])
    }
    if (path.endsWith("/action")) {
      const { action } = request.postDataJSON()
      return ok({ result: action === "LIST_SNAPSHOTS" ? [{ name: "half", state: "incomplete" }, { name: "before", latest: true }] : action === "LIST_BACKUPS" ? [{ id: "b1", createdAt: 1790000000 }] : [] })
    }
    const row = servers.find((s) => path === `/project/p1/cloud/${s.id}`)
    return row ? ok(row) : refuse(404, "Resource not found")
  })
  return listed
}

const item = (page: Page, name: string) => page.getByRole("menuitem", { name, exact: true })
async function menuOf(page: Page, name: string) {
  await page.keyboard.press("Escape")
  await page.getByRole("button", { name: `Actions for ${name}` }).click()
  await expect(item(page, "Reboot")).toBeVisible()
}

test("the server list names the cluster of its machine and offers no Delete for it", async ({ page }) => {
  await serve(page)
  await page.goto("/p/p1/servers")
  const row = (name: string) => page.getByRole("row").filter({ hasText: name })
  await expect(row("pc-c-1-workers")).toContainText("Machine of Kubernetes cluster prod")
  await expect(row("web")).not.toContainText("Machine of")
  await expect(row("pc-c-9-workers")).not.toContainText("Machine of")
  await menuOf(page, servers[0].data.server.name)
  await expect(item(page, "Stop")).toBeEnabled()
  await expect(item(page, "Delete")).toHaveCount(0)
  for (const left of [servers[1], servers[2]]) { // a server, and what is left of a cluster that is gone
    await menuOf(page, left.data.server.name)
    await expect(item(page, "Delete")).toBeVisible()
  }
  await page.keyboard.press("Escape")
  await row("pc-c-1-workers").getByRole("link", { name: "prod" }).click()
  await expect(page).toHaveURL(/\/p\/p1\/kubernetes\/k1$/)
})

test("the page of a cluster's machine links the cluster and offers no delete, rebuild or restore", async ({ page }) => {
  await serve(page)
  const more = page.getByRole("button", { name: "More actions" })
  for (const [id, offered] of [["s1", 0], ["s2", 1], ["s3", 1]] as const) {
    await page.goto(`/p/p1/servers/${id}`)
    await expect(page.getByText("lower the count of its node group")).toHaveCount(1 - offered)
    if (!offered) await expect(page.getByRole("link", { name: "prod" })).toHaveAttribute("href", "/p/p1/kubernetes/k1")
    await more.click()
    await expect(item(page, "Hard reboot")).toBeVisible()
    await expect(item(page, "Delete")).toHaveCount(offered)
    await expect(item(page, "Rebuild")).toHaveCount(offered)
    await page.keyboard.press("Escape")
    await page.getByRole("tab", { name: "Snapshots" }).click()
    await expect(page.getByRole("button", { name: "Delete snapshot before" })).toBeVisible()
    await expect(page.getByRole("button", { name: "Roll back" })).toHaveCount(offered)
    await page.getByRole("tab", { name: "Backups" }).click()
    await expect(page.getByRole("button", { name: /^Delete backup of/ })).toBeVisible()
    await expect(page.getByRole("button", { name: "Restore" })).toHaveCount(offered)
    await expect(page.getByText(`You can still ${offered ? "restore or delete" : "delete"} backups listed here.`)).toBeVisible()
  }
})

test("while the clusters cannot be read, a machine keeps its cluster's id and gets no Delete", async ({ page }) => {
  const listed = await serve(page, servers, null)
  await page.goto("/p/p1/servers")
  await expect.poll(() => listed.filter((t) => t === "KUBERNETES_CLUSTER").length).toBeGreaterThan(1) // asked again after the error
  await expect(page.getByRole("row").filter({ hasText: "pc-c-9-workers" })).toContainText("Machine of Kubernetes cluster pc-c-9")
  await menuOf(page, servers[2].data.server.name)
  await expect(item(page, "Delete")).toHaveCount(0)
})

test("a project without a cluster's machine never asks for its clusters", async ({ page }) => {
  const listed = await serve(page, [servers[1]])
  await page.goto("/p/p1/servers")
  await menuOf(page, "web")
  await expect(item(page, "Delete")).toBeVisible()
  expect(listed).toContain("SERVER")
  expect(listed).not.toContain("KUBERNETES_CLUSTER")
})

test("a cluster that comes or goes elsewhere is seen at Refresh, and Delete waits for the answer", async ({ page }) => {
  const rows = [servers[0]], clusters = [cluster]
  let answer = () => {}
  let held: Promise<void> | undefined
  await serve(page, rows, clusters, async () => held)
  await page.goto("/p/p1/servers")
  const second = servers[2].data.server.name
  const row = (name: string) => page.getByRole("row").filter({ hasText: name })
  await expect(row(servers[0].data.server.name)).toContainText("Machine of Kubernetes cluster prod")

  rows.push(servers[2])
  clusters.push(clusterOf("k9", "pc-c-9", "second"))
  held = new Promise((done) => { answer = done })
  await page.getByRole("button", { name: "Refresh" }).click()
  await expect(row(second)).toContainText("Machine of Kubernetes cluster pc-c-9") // not known yet
  await menuOf(page, second)
  await expect(item(page, "Delete")).toHaveCount(0)
  answer()
  await expect(row(second)).toContainText("Machine of Kubernetes cluster second")
  await expect(item(page, "Delete")).toHaveCount(0)

  clusters.length = 0
  await page.keyboard.press("Escape")
  await page.getByRole("button", { name: "Refresh" }).click()
  await expect(row(second)).not.toContainText("Machine of")
  await menuOf(page, second)
  await expect(item(page, "Delete")).toBeVisible()

  // The page of a server asks for itself.
  clusters.push(cluster)
  await page.keyboard.press("Escape")
  await page.getByRole("link", { name: servers[0].data.server.name }).click()
  await expect(page.getByText("Machine of Kubernetes cluster prod")).toBeVisible()
  await page.getByRole("button", { name: "More actions" }).click()
  await expect(item(page, "Hard reboot")).toBeVisible()
  await expect(item(page, "Delete")).toHaveCount(0)
})
