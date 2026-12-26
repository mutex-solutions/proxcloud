import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

// "Add NVIDIA driver": the dialog asks for the licence once, shows the GeForce switch only on a site with such a card, and
// posts what was picked. The table says how far each image is, why one failed, and what still uses one. No GitHub integration.
const PATH = "/admin/template-updates/nvidia"
const provider = { id: "svc-proxmox-01", name: "Helium Proxmox", type: "CLOUD", status: "ACTIVE", config: { provider: "proxmox" } }
const card = "pve1 0000:01:00.0 (gpu-pve1-0100)"
const lines = [
  { line: "ubuntu-2604", os: "ubuntu-2604", variant: "os", nodes: ["pve1", "pve2"] },
  { line: "ubuntu-2404", os: "ubuntu-2404", variant: "os", nodes: ["pve1"] },
  { line: "ubuntu-2604-k8s-1.37.4", os: "ubuntu-2604", variant: "kubernetes", kubernetesVersion: "1.37.4", nodes: ["pve1"] },
]
const view = (over: Record<string, unknown> = {}) => ({
  serviceId: provider.id, vmUpdatesEnabled: true, geforce: { on: false, cards: [card], silentNodes: [] }, lines, images: [], ...over,
})
const image = (id: string, over: Record<string, unknown>) => ({
  id, line: "ubuntu-2604", node: "pve1", state: "offered", step: "succeeded", vmid: 9310, templateName: "ubuntu-2604-nvidia-202612261200", driver: "620.70.06",
  packages: ["nvidia-utils-620-server=620.70.06-0ubuntu0.26.04.1"], baseName: "pc-ubuntu-2604-202612200000", requestedBy: "admin@example.com", createdAt: "2026-12-26T10:00:00Z", users: [], ...over,
})

async function open(page: Page, v: unknown, overrides: Record<string, unknown> = {}) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, {
    "GET /admin/template-updates/status": { configured: false, vmUpdatesEnabled: true, sandboxMirrorEnabled: false }, "GET /admin/service": [provider], [`GET ${PATH}`]: v, ...overrides,
  })
  await navigate(page, "/system/template-updates")
  const region = page.getByRole("region", { name: "Images with the NVIDIA driver" })
  await expect(region).toBeVisible()
  return region
}

test("the first image: the licence is asked, the GeForce switch is off, and every server line is picked", async ({ page }) => {
  const region = await open(page, view(), { [`POST ${PATH}`]: { jobs: [{ id: "a", line: "ubuntu-2604", node: "pve1" }, { id: "b", line: "ubuntu-2604-k8s-1.37.4", node: "pve1" }] } })
  await expect(region).toContainText("It follows new Kubernetes versions only after you make a Kubernetes node image with the driver.")
  await region.getByRole("button", { name: "Add NVIDIA driver" }).click()
  const dialog = page.getByRole("dialog")
  const add = dialog.getByRole("button", { name: "Add driver" })
  await expect(add).toBeDisabled()
  for (const name of ["Ubuntu 26.04 server on pve1, pve2", "Ubuntu 24.04 server on pve1"]) {
    await expect(dialog.getByRole("checkbox", { name })).toBeChecked()
  }
  // What it takes, and why a node image is not picked by itself.
  await expect(dialog).toContainText("3 images, one after the other: about five minutes each and up to 10 GiB")
  const node = dialog.getByRole("checkbox", { name: "Kubernetes 1.37.4 node (Ubuntu 26.04) on pve1" })
  await expect(node).not.toBeChecked()
  await expect(dialog).toContainText("Node groups with a GPU flavor start from the Kubernetes node image")
  await node.click()
  await expect(dialog.getByRole("link", { name: "read it" })).toHaveAttribute("href", "https://www.nvidia.com/en-us/drivers/nvidia-license/")
  await expect(dialog.getByRole("switch", { name: "Offer the images for GeForce cards too" })).not.toBeChecked()
  await expect(dialog).toContainText(card)
  await dialog.getByRole("checkbox", { name: "Ubuntu 24.04 server on pve1" }).click()
  await dialog.getByRole("switch").click()
  await expect(add).toBeDisabled()
  await dialog.getByRole("checkbox", { name: /NVIDIA's licence applies to you, who run this site/ }).click()
  await add.click()
  await expect(dialog.getByRole("status")).toContainText("2 images are being made")
  await expect(dialog.getByRole("status")).toContainText("nvidia-smi")
  const posted = await calls(page, "POST", PATH)
  expect(posted.map((c) => c.body)).toEqual([{ serviceId: provider.id, lines: ["ubuntu-2604", "ubuntu-2604-k8s-1.37.4"], acceptLicence: true, geforce: true }])
})

test("the licence is not asked again, and a site without a GeForce card sees no switch", async ({ page }) => {
  const region = await open(page, view({ licence: { by: "admin@example.com", at: "2026-12-26T10:00:00Z" }, geforce: { on: false, cards: [], silentNodes: [] } }), { [`POST ${PATH}`]: { jobs: [{ id: "a", line: "ubuntu-2604", node: "pve1" }] } })
  await region.getByRole("button", { name: "Add NVIDIA driver" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Confirmed by admin@example.com")
  await expect(dialog.getByRole("switch")).toHaveCount(0)
  await expect(dialog.getByRole("checkbox")).toHaveCount(3)
  await dialog.getByRole("button", { name: "Add driver" }).click()
  await expect(dialog.getByRole("status")).toContainText("One image is being made")
  expect((await calls(page, "POST", PATH))[0].body).toEqual({ serviceId: provider.id, lines: ["ubuntu-2604", "ubuntu-2404"] })
})

// The switch is also on the provider's GPU tab. Neither page takes back what the other one saved: an untouched switch is not
// sent, and each shows what the site has by now.
test("the GeForce switch is one, here and on the provider's GPU tab", async ({ page }) => {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/template-updates/status": { configured: false, vmUpdatesEnabled: true, sandboxMirrorEnabled: false } })
  const name = "Offer the images for GeForce cards too"
  const tab = async (on: boolean) => {
    await navigate(page, `/system/cloud-providers/${provider.id}`)
    await page.getByRole("tab", { name: "GPU" }).click()
    await expect(page.getByRole("switch", { name })).toBeChecked({ checked: on })
  }
  const dialog = page.getByRole("dialog")
  const add = async (on: boolean, turn: boolean) => {
    await navigate(page, "/system/template-updates")
    await page.getByRole("button", { name: "Add NVIDIA driver" }).click()
    await expect(dialog.getByRole("switch", { name })).toBeChecked({ checked: on })
    if (turn) await dialog.getByRole("switch", { name }).click()
    const licence = dialog.getByRole("checkbox", { name: /NVIDIA's licence applies to you/ })
    if (await licence.count()) await licence.click()
    await dialog.getByRole("button", { name: "Add driver" }).click()
    await expect(dialog.getByRole("status")).toBeVisible()
    await dialog.getByRole("button", { name: "Close" }).first().click()
  }
  await tab(false)
  await add(false, true)
  await tab(true)
  await page.getByRole("switch", { name }).click()
  await expect(page.getByRole("switch", { name })).not.toBeChecked()
  await add(false, false)
  await tab(false)
  expect((await calls(page, "POST", PATH)).map((c) => c.body.geforce)).toEqual([true, undefined])
})

// A poll can remove the switch when a silent node answers and reports no GeForce cards.
test("a GeForce switch that goes away while the dialog is open is not sent", async ({ page }) => {
  await page.clock.install()
  const site = (silentNodes: string[]) => view({
    licence: { by: "admin@example.com", at: "2026-12-26T10:00:00Z" }, geforce: { on: false, cards: [], silentNodes },
    images: [image("run", { state: "running", step: "installing", vmid: undefined, templateName: undefined, driver: undefined })],
  })
  const region = await open(page, site(["pve1"]))
  await region.getByRole("button", { name: "Add NVIDIA driver" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("switch").click()
  await expect(dialog.getByRole("switch")).toBeChecked()
  await recordCalls(page, { "GET /admin/service": [provider], [`GET ${PATH}`]: site([]), [`POST ${PATH}`]: { jobs: [{ id: "a", line: "ubuntu-2604", node: "pve1" }] } })
  await page.clock.fastForward(10_000)
  await expect(dialog.getByRole("switch")).toHaveCount(0)
  await dialog.getByRole("button", { name: "Add driver" }).click()
  await expect(dialog.getByRole("status")).toContainText("One image is being made")
  expect((await calls(page, "POST", PATH)).map((c) => c.body)).toEqual([{ serviceId: provider.id, lines: ["ubuntu-2604", "ubuntu-2404"] }])
})

test("a site whose cards Proxmox does not name can set the switch too", async ({ page }) => {
  const region = await open(page, view({ geforce: { on: true, cards: [], silentNodes: ["all nodes"] } }))
  await region.getByRole("button", { name: "Add NVIDIA driver" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("switch", { name: "Offer the images for GeForce cards too" })).toBeChecked()
  await expect(dialog).toContainText("because they do not answer: all nodes")
  await expect(dialog).not.toContainText("The cards:")
})

test("the table shows the progress, the reason of a failure and what uses an image; a refused delete stays in the dialog", async ({ page }) => {
  const message = "Template 9311 on pve1 is still named by: cluster k8s-abc of project p1, node group gpu. New machines would be cloned from it: move them to another image first"
  const region = await open(page, view({
    images: [
      image("run", { state: "running", step: "installing", vmid: undefined, templateName: undefined, driver: undefined, line: "ubuntu-2604-k8s-1.37.4" }),
      image("bad", { state: "failed", step: "failed", vmid: undefined, templateName: undefined, driver: undefined, node: "pve2", code: "archive_unreachable", message: "The smoke-test network cannot reach Ubuntu's archive" }),
      image("used", { vmid: 9309, templateName: "ubuntu-2604-nvidia-kube-v1.36.8-202612261200", line: "ubuntu-2604-k8s-1.36.8", users: ["cluster k8s-abc of project p1, node group gpu"] }),
      image("free", { vmid: 9311, requestedBy: "system:plain-image" }),
      image("spare", { vmid: 9312, templateName: "ubuntu-2604-nvidia-kube-v1.37.4-202612261200", line: "ubuntu-2604-k8s-1.37.4", warnings: ["Proxmox removed VM 9201 but these volumes of it are left: local-zfs:vm-9201-disk-0"] }),
    ],
  }), { [`DELETE ${PATH}/free`]: { apiError: { status: 409, message, details: { code: "template_in_use" } } } })
  const row = (text: string) => region.getByRole("row").filter({ hasText: text })
  await expect(row("Installing the driver")).toContainText("Kubernetes 1.37.4 node")
  await expect(row("VM 9312")).toContainText("local-zfs:vm-9201-disk-0")
  // What ends the follow-up is said for the kind: a server line, or all node images together.
  await row("VM 9312").getByRole("button", { name: "Delete…" }).click()
  await expect(page.getByRole("dialog")).toContainText("When no Kubernetes node image with the driver is left on any node, of any version")
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await expect(row("pve2")).toContainText("archive_unreachable: The smoke-test network cannot reach Ubuntu's archive")
  await expect(row("VM 9309")).toContainText("In use: cluster k8s-abc of project p1, node group gpu")
  await expect(row("VM 9309").getByRole("button", { name: "Delete…" })).toBeDisabled()
  await expect(row("VM 9311")).toContainText("by itself, for a newer plain image")
  await expect(region).toContainText("run nvidia-smi on it")
  await row("VM 9311").getByRole("button", { name: "Delete…" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("template VM 9311 on pve1")
  await expect(dialog).toContainText("servers made from it are not touched. When no image of Ubuntu 26.04 server with the driver is left on any node")
  await dialog.getByRole("button", { name: "Delete template" }).click()
  await expect(dialog.getByRole("alert")).toContainText(message)
})

test("an unreadable cluster blocks only node image deletion, including a confirmation already open", async ({ page }) => {
  await page.clock.install()
  const problem = "The clusters could not be read. A node group may use this image."
  const site = (usageProblem?: string) => view({ images: [
    image("node", { vmid: 9309, line: "ubuntu-2604-k8s-1.37.4", usageProblem }),
    image("server", { vmid: 9311 }),
    image("run", { state: "running", vmid: undefined, templateName: undefined }),
  ] })
  const region = await open(page, site())
  const node = region.getByRole("row").filter({ hasText: "VM 9309" })
  await node.getByRole("button", { name: "Delete…" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("button", { name: "Delete template" })).toBeEnabled()
  await recordCalls(page, { "GET /admin/service": [provider], [`GET ${PATH}`]: site(problem) })
  await page.clock.fastForward(10_000)
  await expect(dialog.getByRole("button", { name: "Delete template" })).toBeDisabled()
  await expect(dialog).toContainText(problem)
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(node.getByRole("button", { name: "Delete…" })).toBeDisabled()
  await expect(node).toContainText(problem)
  await expect(region.getByRole("row").filter({ hasText: "VM 9311" }).getByRole("button", { name: "Delete…" })).toBeEnabled()
  await expect(region.getByRole("button", { name: "Add NVIDIA driver" })).toBeEnabled()
})

test("a site that cannot make one says why, and the button is off", async ({ page }) => {
  const region = await open(page, view({ networkProblem: "The provider has no smoke-test network: set config.templateSmoke" }))
  await expect(region.getByRole("alert")).toContainText("The provider has no smoke-test network")
  await expect(region.getByRole("button", { name: "Add NVIDIA driver" })).toBeDisabled()
})
