// What step 4 says of customers before an upgrade: what each service notices, and which clusters and databases have one
// replica. Against the mock API (src/mocks/handlers/platform.ts, whose sentences are platformlife's).
import { expect, test, type Page } from "@playwright/test"
import { navigate } from "../e2e/mock-calls.ts"

test.describe.configure({ timeout: 120_000 })

async function open(page: Page, setup: (services: { oneMember?: boolean; twoNodes?: boolean }) => Promise<void>, arg: { oneMember?: boolean; twoNodes?: boolean } = {}) {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await expect(async () => { // a cold dev server can lose a module: load again
    await page.goto("/dashboard?mock-platform=upgrade")
    await page.getByRole("link", { name: "Managed services", exact: true }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 60_000 })
  await page.evaluate(setup, arg)
  await navigate(page, "/platform")
  await expect(page.getByRole("button", { name: /^Upgrade to release/ })).toBeVisible()
}

const customers = async ({ oneMember, twoNodes }: { oneMember?: boolean; twoNodes?: boolean }) => {
  const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
  const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
  const inst = mockPlatform.installations[0], { kubernetes, database } = inst.status.providers
  if (oneMember) inst.spec.clusters[0].etcdMembers = 1
  if (twoNodes) inst.spec.clusters[0].nodeGroups[0].nodes = ["pve2"]
  const project = { id: "prj-0001", name: "acme-production" }
  db.cloudResources.push(
    { id: "k-1", type: "KUBERNETES_CLUSTER", serviceId: kubernetes, project, data: { cluster: { name: "shop", cp_replicas: 1 } } },
    { id: "k-3", type: "KUBERNETES_CLUSTER", serviceId: kubernetes, project, data: { cluster: { name: "ha-shop", cp_replicas: 3 } } },
    { id: "k-other", type: "KUBERNETES_CLUSTER", serviceId: "another-provider", project, data: { cluster: { name: "elsewhere", cp_replicas: 1 } } },
    { id: "d-1", type: "DATABASE_CLUSTER", serviceId: database, project, data: { database: { name: "orders", replicas: 1 } } },
    { id: "d-3", type: "DATABASE_CLUSTER", serviceId: database, project, data: { database: { name: "ha-orders", replicas: 3 } } },
  )
}

test("the upgrade names what customers notice and which services have one replica", async ({ page }) => {
  await open(page, customers)
  const box = page.getByRole("region", { name: /^Upgrade to release/ })
  await expect(box).not.toContainText("Tenant clusters and databases keep running")
  const effects = box.getByRole("table", { name: "What customers notice" })
  await expect(effects.getByRole("row", { name: /^Databases/ })).toContainText("no database restarts")
  await expect(effects).not.toContainText("Tell these customers first")
  const single = box.getByRole("group", { name: "Services with one replica" })
  await single.getByText("1 Kubernetes cluster with one control plane replica").click()
  await single.getByText("1 database with one instance").click()
  await expect(single.getByRole("listitem")).toHaveText(["shop in project acme-production", "orders in project acme-production"])
  await expect(single.getByRole("link", { name: "shop" })).toHaveAttribute("href", /\/clients\/cloud-resources\/k-1$/)
  await expect(single).toContainText("Turn on high availability")
  await expect(box).toContainText("A restart of that node stops every service on the platform, also those with several replicas.")
})

test("a platform with one member of etcd: these customers are told first", async ({ page }) => {
  await open(page, customers, { oneMember: true, twoNodes: true })
  const box = page.getByRole("region", { name: /^Upgrade to release/ })
  await expect(box.getByRole("row", { name: /^Kubernetes clusters/ })).toContainText("Tell these customers first. The API of every cluster stops for about 10 to 16 seconds")
  await expect(box).not.toContainText("A restart of that node stops every service")
  await expect(box).toContainText("a restart of it stops every service of that group, also those with several replicas")
})

test("no service with one replica", async ({ page }) => {
  await open(page, async () => {})
  await expect(page.getByRole("group", { name: "Services with one replica" })).toHaveText("No Kubernetes cluster and no database of a customer runs with one replica.")
})
