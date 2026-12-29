// The provider's GPU tab: the cards for Kubernetes nodes beside those for servers, and the operator's switch for GeForce cards.
// The dashboard and a project's Quota tab count both kinds, and what node groups hold.
import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const path = "/admin/service/svc-proxmox-01"

test.beforeEach(async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
})

test("the GPU tab shows the cards for Kubernetes nodes, and turns the GeForce switch by its own call", async ({ page }) => {
  const provider = (config: object, id = "svc-proxmox-01", name = "Proxmox") => ({
    id, name, type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", region: "az1", regions: { az1: { name: "az1" } }, ...config },
  })
  const gpus = { "k8s-l40s": { alias: "nvidia-l40s", kubernetes: true } }
  await recordCalls(page, { [`GET ${path}`]: provider({ gpus }), [`PUT ${path}/nvidia-driver`]: provider({ gpus, nvidiaDriver: { geforce: true } }) })
  await navigate(page, "/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("tab", { name: "GPU" }).click()

  const pools = page.getByRole("table", { name: "GPUs for Kubernetes nodes" })
  const sound = pools.getByRole("row", { name: /pve3 k8s-l40s/ })
  await expect(sound.getByRole("cell")).toHaveText([
    /0000:01:00\.0, 0000:21:00\.0/, "nvidia-l40s", "3", "1", "4", "pc-c-train-gpu-x7k2p (231) × 2a node of cluster pc-c-train that has none yet", "",
  ])
  const faulty = pools.getByRole("row", { name: /pve4 k8s-l40s/ })
  await expect(faulty.getByRole("cell").nth(3)).toHaveText("0")
  await expect(faulty).toContainText("It is in one IOMMU group with 0000:02:00.0")

  const geforce = page.getByRole("switch", { name: "Offer the images for GeForce cards too" })
  await expect(geforce).not.toBeChecked()
  const licence = page.getByText("NVIDIA licenses GeForce software for cards you own and not for data centres")
  await expect(licence).toBeVisible()
  await expect(licence).toContainText("no node group of a Kubernetes cluster can be made with one")
  await geforce.click()
  // Nothing but the switch is sent: the rest of the provider may have been saved by somebody else since this page read it.
  await expect.poll(async () => (await calls(page, "PUT", /./)).map(({ path, body }) => ({ path, body }))).toEqual([{ path: `${path}/nvidia-driver`, body: { geforce: true } }])

  // A provider without GPUs has nothing to turn on.
  await recordCalls(page, { "GET /admin/service/svc-no-gpus": provider({}, "svc-no-gpus", "Without GPUs") })
  await navigate(page, "/system/cloud-providers/svc-no-gpus")
  await expect(page.getByRole("heading", { name: "Without GPUs" })).toBeVisible()
  await page.getByRole("tab", { name: "GPU" }).click()
  await expect(page.getByText("GPU capacity for servers")).toBeVisible()
  await expect(geforce).toHaveCount(0)
})

// Every RTX 3090 is for nodes and in use; of the L40S servers and nodes have some each; the A100 are for servers only.
const pool = { node: "pve1", addresses: [], holders: [], problems: [] }
const gpuInfo = [{
  region: "az1", gpus: [{ name: "nvidia-3090", total: 0, inUse: 0 }, { name: "nvidia-a100", total: 4, inUse: 1 }, { name: "nvidia-l40s", total: 24, inUse: 6 }],
  kubernetes: [
    { ...pool, mapping: "k8s-3090", model: "nvidia-3090", total: 1, inUse: 1, free: 0 },
    { ...pool, mapping: "k8s-l40s", model: "nvidia-l40s", total: 4, inUse: 1, free: 3 },
    { ...pool, node: "pve2", mapping: "k8s-l40s", model: "nvidia-l40s", total: 2, inUse: 0, free: 0, problems: ["It was not scanned"] },
  ],
}]

test("the GPU tab says when no card is set apart for Kubernetes nodes", async ({ page }) => {
  const card = { node: "pve1", mapping: "gpu1", address: "0000:3b:00.0", model: "nvidia-3080", holders: [], problems: [] }
  await recordCalls(page, { [`GET ${path}/gpu-info`]: [{ region: "az1", gpus: [{ name: "nvidia-3080", total: 1, inUse: 0 }], cards: [card], kubernetes: [] }] })
  await navigate(page, "/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("tab", { name: "GPU" }).click()
  await expect(page.getByText("No card is set apart for Kubernetes nodes, so customers see no GPU flavor for a node group.")).toBeVisible()
  await expect(page.getByRole("table", { name: "GPUs for Kubernetes nodes" })).toHaveCount(0)
})

test("the dashboard counts the cards for Kubernetes nodes too", async ({ page }) => {
  await recordCalls(page, { [`GET ${path}/gpu-info`]: gpuInfo })
  await navigate(page, "/")
  const row = (model: string) => page.getByRole("meter", { name: `${model} GPUs in use in az1` }).locator("..")
  await expect(row("nvidia-3090")).toHaveText(/Used: 1 of 1 for Kubernetes nodes1\/1 used/)
  await expect(row("nvidia-3090")).not.toContainText("servers")
  await expect(row("nvidia-l40s")).toHaveText(/Used: 6 of 24 for servers, 3 of 6 for Kubernetes nodes9\/30 used/)
  await expect(row("nvidia-a100")).toHaveText("nvidia-a100 · az11/4 used")
})

test("a project's Quota tab counts what node groups hold, and the cards for Kubernetes nodes", async ({ page }) => {
  const project = (id: string) => ({ id, name: id, status: "ENABLED", services: [{ serviceId: "svc-proxmox-01", provider: "proxmox" }], quota: { gpu: { "nvidia-3090": 3 } } })
  const usage = { usage: { "nvidia-3090": 1 }, usageAvailable: true }
  await recordCalls(page, {
    [`GET ${path}/gpu-info`]: gpuInfo,
    "GET /admin/project/p-held": project("p-held"), "GET /admin/project/p-held/gpu-usage": { ...usage, reserved: { "nvidia-3090": 2 }, reservedAvailable: true },
    "GET /admin/project/p-away": project("p-away"), "GET /admin/project/p-away/gpu-usage": { ...usage, reserved: {}, reservedAvailable: false },
  })
  await navigate(page, "/clients/projects/p-held?tab=quota")
  const held = page.getByTestId("gpu-status-nvidia-3090")
  await expect(held).toContainText("Used1")
  await expect(held).toContainText("2 more held for node groups")
  await expect(held).toContainText("Quota exhausted")
  await expect(held).not.toContainText("remaining")
  const l40s = page.getByTestId("gpu-status-nvidia-l40s")
  await expect(l40s).toContainText("Region free21 / 30")
  await expect(l40s).toContainText("Free: 18 of 24 for servers, 3 of 6 for Kubernetes nodes")
  await expect(page.getByText("enforced when servers or node groups with GPUs are created or enlarged")).toBeVisible()
  const unknown = page.getByRole("status").filter({ hasText: "The GPUs that node groups of clusters hold could not be read" })
  await expect(unknown).toHaveCount(0)

  // What cannot be read is not nothing: no number of what remains.
  await navigate(page, "/clients/projects/p-away?tab=quota")
  await expect(unknown).toBeVisible()
  await expect(held).toContainText("Exact model limit")
  await expect(held).not.toContainText("remaining")
})
