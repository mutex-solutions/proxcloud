// The provider's GPU tab: the cards for Kubernetes nodes beside those for servers, and the operator's switch for GeForce cards.
import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const path = "/admin/service/svc-proxmox-01"

test("the GPU tab shows the cards for Kubernetes nodes, and turns the GeForce switch by its own call", async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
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
  await expect(page.getByText("NVIDIA licenses GeForce software for cards you own and not for data centres")).toContainText("no node group of a Kubernetes cluster can be made with one")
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
