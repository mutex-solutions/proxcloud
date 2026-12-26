// Send the compute provider only when the operator chooses one: another operator may have changed it since the page opened.
import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const path = "/admin/service/svc-k8s-01"
const provider = (cluster: Record<string, unknown>) => ({
  id: "svc-k8s-01", name: "Managed Kubernetes AZ1", type: "CLOUD", status: "PUBLIC",
  config: {
    provider: "kamaji", region: "az1", regions: { az1: { name: "az1" } }, services: { kubernetes: { az1: true } },
    argocd: { namespace: "argocd", project: "proxcloud-k8s", chartRepo: "ghcr.io/mutex-solutions/charts", chartName: "proxmox-kamaji-cluster", chartVersion: "0.2.0" },
    cluster: { versions: { "1.36.6": "pve1=9001" }, workerFirewall: true, ...cluster },
  },
})

test.beforeEach(async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
})

test("GPU node groups have their own offer, even before GPU support is installed", async ({ page }) => {
  const site = provider({})
  await recordCalls(page, {
    [`GET ${path}`]: { ...site, config: { ...site.config, notOffered: ["kubernetes"] } },
    [`PUT ${path}/offer`]: site,
  })
  await navigate(page, "/system/cloud-providers/svc-k8s-01")
  await page.getByRole("tab", { name: "New resources" }).click()
  await expect(page.getByRole("switch", { name: "Kubernetes clusters" })).not.toBeChecked()
  const gpu = page.getByRole("switch", { name: "GPU node groups" })
  await expect(gpu).toBeChecked()
  page.once("dialog", (dialog) => dialog.accept())
  await gpu.click()
  await expect.poll(async () => (await calls(page, "PUT", `${path}/offer`)).map((c) => c.body)).toEqual([{ service: "kubernetes-gpu", offered: false }])
})

test("choose the workers' cluster when the provider has no compute pin", async ({ page }) => {
  await page.goto("/system/taxes")
  await expect(page.getByRole("heading", { name: "Taxes", level: 1 })).toBeVisible()
  await recordCalls(page, {
    [`GET ${path}`]: provider({}), [`GET ${path}/k8s-clusters`]: { clusters: [] }, [`PUT ${path}`]: provider({ proxmoxServiceId: "second" }),
    "GET /admin/service": [provider({}), { id: "first", name: "First", config: { provider: "proxmox" } }, { id: "second", name: "Second", config: { provider: "proxmox" } }],
  })
  await navigate(page, "/system/cloud-providers/svc-k8s-01")
  await page.getByRole("combobox", { name: "Proxmox cluster" }).click()
  await expect(page.getByRole("option")).toHaveCount(2)
  await page.getByRole("option", { name: "Second" }).click()
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => calls(page, "PUT", path)).toHaveLength(1)
  expect((await calls(page, "PUT", path))[0].body.config.cluster).toMatchObject({ proxmoxServiceId: "second", workerFirewall: true })
  await page.getByLabel("Display name").fill("Renamed")
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => calls(page, "PUT", path)).toHaveLength(2)
  expect((await calls(page, "PUT", path))[1].body.config.cluster).not.toHaveProperty("proxmoxServiceId")
})

test("a URL-only save displays the returned cluster and uses it as the saved choice", async ({ page }) => {
  const before = provider({ proxmoxServiceId: "first" })
  const url = "https://example.invalid"
  await page.goto("/system/taxes")
  await expect(page.getByRole("heading", { name: "Taxes", level: 1 })).toBeVisible()
  await recordCalls(page, {
    [`GET ${path}`]: before, [`GET ${path}/k8s-clusters`]: { clusters: [] },
    [`PUT ${path}`]: provider({ proxmoxServiceId: "second", pveApiUrl: url }),
    "GET /admin/service": [before, { id: "first", name: "First", config: { provider: "proxmox" } }, { id: "second", name: "Second", config: { provider: "proxmox" } }],
  })
  await navigate(page, "/system/cloud-providers/svc-k8s-01")
  const cluster = page.getByRole("combobox", { name: "Proxmox cluster" })
  const save = page.getByRole("button", { name: "Save", exact: true })
  await expect(cluster).toHaveText("First")
  await page.getByLabel("PVE API for CAPMOX").fill(url)
  await save.click()
  await expect(cluster).toHaveText("Second")
  const [sent] = await calls(page, "PUT", path)
  expect(sent.body.config.cluster.pveApiUrl).toBe(url)
  expect(sent.body.config.cluster).not.toHaveProperty("proxmoxServiceId")
  await page.getByLabel("Display name").fill("Renamed")
  await save.click()
  await expect.poll(() => calls(page, "PUT", path)).toHaveLength(2)
  expect((await calls(page, "PUT", path))[1].body.config.cluster).not.toHaveProperty("proxmoxServiceId")
  await cluster.click()
  await page.getByRole("option", { name: "First" }).click()
  await save.click()
  await expect.poll(() => calls(page, "PUT", path)).toHaveLength(3)
  expect((await calls(page, "PUT", path))[2].body.config.cluster.proxmoxServiceId).toBe("first")
})

for (const stored of ["svc-proxmox-01", ""]) {
  test(`a save leaves out the stored Proxmox provider "${stored}"`, async ({ page }) => {
    await recordCalls(page, { [`GET ${path}`]: provider({ proxmoxServiceId: stored }), [`GET ${path}/k8s-clusters`]: { providerChartVersion: "0.2.0", clusters: [] }, [`PUT ${path}`]: provider({}) })
    await navigate(page, "/system/cloud-providers/svc-k8s-01")
    await page.getByLabel("Display name").fill("Renamed")
    await page.getByRole("button", { name: /^Save/ }).first().click()
    await expect.poll(async () => (await calls(page, "PUT", path)).length).toBe(1)
    const [sent] = await calls(page, "PUT", path) as Array<{ body: { name: string; config: { cluster: Record<string, unknown> } } }>
    expect(sent.body.name).toBe("Renamed")
    expect(sent.body.config.cluster).not.toHaveProperty("proxmoxServiceId")
    expect(sent.body.config.cluster.workerFirewall).toBe(true)
  })
}
