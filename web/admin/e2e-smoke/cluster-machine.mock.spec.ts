// A cluster machine names its cluster. Every resource links to its project for sync.
import { expect, test, type Page } from "@playwright/test"
import { navigate, recordCalls } from "../e2e/mock-calls.ts"

const row = (id: string, name: string, k8sCluster?: string) => ({
  id, type: "SERVER", externalId: id, projectId: "p-1", project: { id: "p-1", name: "shop" }, data: { server: { name, status: "ACTIVE", ...(k8sCluster ? { k8sCluster } : {}) } },
})
const cluster = (id: string, externalId: string, project: string, name = "prod") => ({
  id, type: "KUBERNETES_CLUSTER", externalId, serviceId: "svc-k8s", project: { id: project, name: project }, data: { cluster: { name, status: "READY" } },
})
// answer has the API hold these resources and clusters from now on. clusters null: they cannot be read.
const answer = (page: Page, rows: ReturnType<typeof row>[], clusters: ReturnType<typeof cluster>[] | null) =>
  recordCalls(page, {
    "GET /admin/cloud-resource": rows,
    "GET /admin/cloud-resource?type=KUBERNETES_CLUSTER": clusters ?? { apiError: { status: 500, message: "internal.error" } },
    ...Object.fromEntries(rows.map((r) => [`GET /admin/cloud-resource/${r.id}`, r])),
  })

test("a cluster's machine links its cluster and offers no Delete", async ({ page }) => {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  const rows = [row("s1", "pc-c-1-workers-a", "pc-c-1"), row("s2", "web"), row("s3", "pc-c-9-workers-a", "pc-c-9")]
  await answer(page, rows, [cluster("k1", "pc-c-1", "p-1"), cluster("k9", "pc-c-9", "p-2")])
  await navigate(page, "/clients/cloud-resources")
  const line = (name: string) => page.locator("table").getByRole("row").filter({ hasText: name })
  await expect(line("pc-c-1-workers-a")).toContainText("Machine of Kubernetes cluster prod")
  await expect(line("pc-c-1-workers-a").getByRole("link", { name: "prod" })).toHaveAttribute("href", "/clients/cloud-resources/k1")
  for (const name of ["web", "pc-c-9-workers-a"]) await expect(line(name)).not.toContainText("Machine of")

  for (const r of rows) {
    await navigate(page, `/clients/cloud-resources/${r.id}`)
    await expect(page.getByRole("heading", { level: 1, name: r.data.server.name })).toBeVisible()
    await expect(page.getByText("Machine of Kubernetes cluster")).toHaveCount(r === rows[0] ? 1 : 0)
    await expect(page.getByRole("button", { name: /^(Sync|Delete)$/ })).toHaveCount(0)
    await expect(page.getByRole("link", { name: "Open project to sync" })).toHaveAttribute("href", "/clients/projects/p-1")
    if (r === rows[0]) await expect(page.getByRole("link", { name: "provider's page" })).toHaveAttribute("href", "/system/cloud-providers/svc-k8s")
  }
})

test("a cluster that comes or goes is seen at Refresh and on the machine's page", async ({ page }) => {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  const first = row("s1", "pc-c-1-workers-a", "pc-c-1"), second = row("s2", "pc-c-2-workers-a", "pc-c-2")
  const k1 = cluster("k1", "pc-c-1", "p-1"), k2 = cluster("k2", "pc-c-2", "p-1", "second")
  await answer(page, [first], [k1])
  await navigate(page, "/clients/cloud-resources")
  const line = (name: string) => page.locator("table").getByRole("row").filter({ hasText: name })
  const refresh = page.getByRole("button", { name: "Refresh" })
  await expect(line("pc-c-1-workers-a")).toContainText("Machine of Kubernetes cluster prod")

  await answer(page, [first, second], null) // the clusters read before do not say that the second is gone
  await refresh.click()
  await expect(line("pc-c-2-workers-a")).toContainText("Machine of Kubernetes cluster pc-c-2")

  await answer(page, [first, second], [k1, k2])
  await refresh.click()
  await expect(line("pc-c-2-workers-a")).toContainText("Machine of Kubernetes cluster second")

  await answer(page, [first, second], [k1])
  await refresh.click()
  await expect(line("pc-c-2-workers-a")).not.toContainText("Machine of")
  await expect(line("pc-c-1-workers-a")).toContainText("Machine of Kubernetes cluster prod")

  await navigate(page, "/clients/cloud-resources/s2")
  await expect(page.getByRole("heading", { level: 1, name: second.data.server.name })).toBeVisible()
  await expect(page.getByText("Machine of Kubernetes cluster")).toHaveCount(0)
  await answer(page, [first, second], [k1, k2])
  await navigate(page, "/clients/cloud-resources")
  await expect(refresh).toBeVisible()
  await navigate(page, "/clients/cloud-resources/s2")
  await expect(page.getByText("Machine of Kubernetes cluster second")).toBeVisible()
})
