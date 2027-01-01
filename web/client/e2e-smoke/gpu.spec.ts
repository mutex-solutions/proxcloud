import { expect, test, type Page } from "@playwright/test"
import { MAY_ALL } from "./may-all"

// Servers and node groups with a GPU, on the production build: which sizes and images the forms offer, what they say and
// what they send. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }, compute = { serviceId: "pve", region: "r1" }
// A second pair of services, for a project at two locations. The workers of svc go to pve2 there, and those of svc2 to pve.
const at2 = { serviceId: "svc2", region: "r2" }, compute2 = { serviceId: "pve2", region: "r2" }

const flavor = (id: string, gpu?: { model: string; count: number; for?: string[] }) => ({ externalId: id, data: {
  id, name: id, vcpus: 2, ram: 4096, disk: 20, ...(gpu ? { extra_specs: { "pci_passthrough:alias": `${gpu.model}:${gpu.count}` }, gpuFor: gpu.for } : {}),
} })
const flavors = [
  flavor("medium"),
  flavor("both-3090", { model: "nvidia-3090", count: 1, for: ["server", "kubernetes"] }),
  flavor("both-3090x2", { model: "nvidia-3090", count: 2, for: ["server", "kubernetes"] }),
  flavor("server-a6000", { model: "nvidia-a6000", count: 1, for: ["server"] }),
  flavor("node-h100", { model: "nvidia-h100", count: 1, for: ["kubernetes"] }),
  flavor("old-p40", { model: "nvidia-p40", count: 1 }), // as an API from before the split of the cards answers
  flavor("named-p100", { model: "tesla-p100", count: 1, for: ["server"] }), // the operator's own name for the model
]
const flavors2 = [flavor("medium"), flavor("there-l40s", { model: "nvidia-l40s", count: 1, for: ["server", "kubernetes"] })]
const capacity = [
  // Every card for servers is taken and two are free for nodes, on two hosts.
  { model: "nvidia-3090", available: 0, total: 1, maxPerServer: 0, kubernetes: { available: 2, total: 3, maxPerServer: 1 } },
  { model: "nvidia-a6000", available: 1, total: 1, maxPerServer: 1 },
  { model: "nvidia-h100", available: 0, total: 0, maxPerServer: 0, kubernetes: { available: 4, total: 4, maxPerServer: 4 } },
]
const capacity2 = [{ model: "nvidia-l40s", available: 1, total: 1, maxPerServer: 1, kubernetes: { available: 1, total: 2, maxPerServer: 1 } }]
const image = (id: string, min_disk = 5) => ({ id, name: id, os_distro: "ubuntu", min_disk, status: "active" })
const images = [image("ubuntu-2404"), image("ubuntu-2404-nvidia", 30), image("ubuntu-2604"), image("ubuntu-2604-nvidia", 30), image("ours-cuda")]
const workers = { name: "workers", flavor_id: "medium", root_volume_gib: 30, count: 1, replicas: 1, ready_replicas: 1, phase: "Running" }
const gpuGroup = { ...workers, name: "gpu", flavor_id: "both-3090", image_variant: "nvidia", gpu_model: "nvidia-3090", gpu_count: 1 }
const metric = { used: 0, reserved: 0, limit: -1 }

// refuse: what a write is answered with 409. wait: an answer that comes only when its promise is resolved, by the end of the
// path or the action. asked: "service what" of each read that depends on the service.
type Site = {
  cluster: Record<string, any>; gpu: Record<string, unknown>; flavors: unknown[]; capacity: unknown[]; capacityVisible: boolean
  groups: object; two: boolean; bound: boolean; servers: unknown[]; refuse?: string; wait: Record<string, Promise<void>>; writes: any[]; asked: string[]
}
const gate = () => {
  let open = () => {}
  return { closed: new Promise<void>((resolve) => { open = resolve }), open: () => open() }
}
async function open(page: Page, path: string, change: Partial<Site> = {}) {
  const site: Site = {
    cluster: { id: "k1", name: "prod", version: "1.36.3", chart_version: "0.3.3", status: "READY", sync_status: "Synced", endpoint: "10.0.0.5:6443", addons: { metricsServer: true }, node_groups: [workers, gpuGroup] },
    gpu: { limits: {}, usage: {}, usageAvailable: true }, flavors, capacity, capacityVisible: true, groups: { imageGroups: [], imageCategories: [] },
    two: false, bound: true, servers: [], wait: {}, writes: [], asked: [], ...change,
  }
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, async (route) => {
    const request = route.request(), url = request.url().slice(API.length), service = request.headers()["x-service-id"] ?? ""
    const ok = (data: unknown) => route.fulfill({ headers: CORS, json: { data } })
    const project = { id: "p1", name: "p1", status: "ENABLED", services: site.two ? [at, compute, at2, compute2] : [at, compute], gpuCapacityVisible: true, publicNetworksVisible: true }
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const action = request.method() === "POST" ? request.postDataJSON()?.action ?? "" : ""
    await site.wait[action || url.split("/").at(-1)!]
    if (/quota-usage|gpu-capacity/.test(url) || action === "LIST_FLAVORS") site.asked.push(`${service} ${action || url.split("/").at(-1)}`)
    if (url === "/groups/images") return ok(site.groups)
    if (url === "/flavor-categories") return ok([])
    if (url === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (url === "/project") return ok([project])
    if (url === "/project/p1") return ok(project)
    if (url === "/init/p1") return ok({ ...MAY_ALL, features: { pve: ["serverRebuild"] } })
    if (url === "/project/p1/service") {
      return ok([
        // The provider names a variant of its own for the version that runs and none for the next one, so the image of a GPU group is in no list.
        { id: "svc", type: "CLOUD", provider: "kamaji", status: "PUBLIC", kubernetesVersions: ["1.36.3", "1.37.4"], kubernetesPlatformVersion: "0.3.4", kubernetesImageVariants: { "1.36.3": ["hardened"] } },
        { id: "pve", type: "CLOUD", provider: "proxmox", status: "PUBLIC" },
        ...(site.two ? [{ id: "svc2", type: "CLOUD", provider: "kamaji", status: "PUBLIC", kubernetesVersions: ["1.36.3"] }, { id: "pve2", type: "CLOUD", provider: "proxmox", status: "PUBLIC" }] : []),
      ])
    }
    if (url === "/project/p1/resource-types") {
      const [k8s, pve] = [{ provider: "kamaji", resourceTypes: ["KUBERNETES_CLUSTER"] }, { provider: "proxmox", resourceTypes: ["SERVER", "NETWORK"] }]
      if (!site.two) return ok([{ ...at, ...k8s }, { ...compute, ...pve }])
      const to = (id: string) => (site.bound ? { computeServiceId: id } : {})
      return ok([
        { ...at, ...k8s, displayName: "Clusters one", ...to("pve2") }, { ...compute, ...pve, displayName: "Servers one" },
        { ...at2, ...k8s, displayName: "Clusters two", ...to("pve") }, { ...compute2, ...pve, displayName: "Servers two" },
      ])
    }
    if (url === "/project/p1/quota-usage") return ok({ ...compute, compute: { instances: metric, cores: metric, ramMb: metric }, storage: { gigabytes: metric, volumes: metric }, gpu: site.gpu, warnings: [] })
    if (url === "/project/p1/gpu-capacity") {
      return ok({ visible: site.capacityVisible, region: "r1", warnings: [], capacity: service === "pve2" ? capacity2 : site.capacity })
    }
    if (url === "/project/p1/resource?type=KUBERNETES_CLUSTER") return ok([{ id: "k", type: "KUBERNETES_CLUSTER", ...at, projectId: "p1", externalId: "k1", data: { cluster: site.cluster } }])
    if (url === "/project/p1/resource?type=NETWORK") return ok([{ id: "n", type: "NETWORK", ...compute, projectId: "p1", externalId: "v1", data: { network: { id: "v1", name: "net" } } }])
    if (url === "/project/p1/resource?type=IMAGE") return ok([{ id: "i", type: "IMAGE", ...compute, projectId: "p1", externalId: "105", data: { image: { id: "105", name: "from-web", status: "active" } } }])
    if (url.split("&")[0] === "/project/p1/resource?type=SERVER") return ok(site.servers)
    if (url.startsWith("/project/p1/resource?")) return ok([])
    if (url === "/project/p1/cloud/s1") return ok(site.servers[0] ?? { id: "s1", type: "SERVER", ...compute, projectId: "p1", externalId: "101", data: { server: { name: "web", status: "ACTIVE", flavor: { original_name: "medium", extra_specs: {} } } } })
    if (url === "/project/p1/cloud/action") {
      if (service === "pve2" && action === "LIST_FLAVORS" && request.postDataJSON().data?.resizeServerId === "s1") {
        return ok({ result: [flavor("larger", { model: "nvidia-3090", count: 1, for: [] })] })
      }
      return ok({ result: action === "LIST_FLAVORS" ? (service === "pve2" ? flavors2 : site.flavors) : action === "PUBLIC_IMAGES" ? images : action === "LIST_VOLUME_TYPES" ? [{ name: "std", default: true }] : [] })
    }
    if (url === "/project/p1/cloud" || url === "/project/p1/cloud/k/action") {
      const body = request.postDataJSON()
      if (action === "GET_LOAD_BALANCER") return ok({ result: null })
      site.writes.push(body)
      if (action === "SET_ADDONS") site.cluster = { ...site.cluster, addons: { ...site.cluster.addons, ...body.data.addons } } // what is not named stays
      await site.wait.write
      if (site.refuse) return route.fulfill({ status: 409, headers: CORS, json: { errors: { code: 409, message: site.refuse } } })
      return ok({ result: "UPDATING" })
    }
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto(path)
  return site
}
const DETAIL = "/p/p1/kubernetes/k"
const DISK = "Persistent volumes are kept; what is on the own disk of a replaced node is lost."
const pickFlavor = (page: Page) => page.getByRole("dialog").getByRole("combobox").filter({ hasText: "Pick a flavor" }).last()

test("a new cluster: the sizes with GPUs that nodes can get, by the cards that nodes can get, and what is sent", async ({ page }) => {
  const site = await open(page, "/p/p1/kubernetes")
  await page.getByRole("button", { name: "Create cluster" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Name", { exact: true }).first().fill("first")
  await expect(dialog.getByText("Node image", { exact: true })).toBeVisible()
  await expect(dialog.getByRole("switch", { name: "NVIDIA device plugin" })).toHaveCount(0)
  await pickFlavor(page).click()
  // Not server-a6000, whose cards are for servers alone. No server card of the 3090 is free, and that stops no node.
  await expect(page.getByRole("option")).toHaveText([/^medium/, /^both-3090 .*1 × nvidia-3090$/, /^both-3090x2 .*not enough free GPUs$/, /^node-h100/])
  await expect(page.getByRole("option", { name: /both-3090x2/ })).toBeDisabled()
  await page.getByRole("option", { name: /^both-3090 / }).click()
  const text = dialog.getByTestId("ng-gpu-0")
  await expect(text).toContainText("Each node gets 1 × nvidia-3090. The NVIDIA driver is in the node image. 2 of 3 GPUs for Kubernetes nodes are free now.")
  await expect(text).toContainText("no node group without GPUs, so its nodes take every pod")
  await expect(dialog.getByText("Node image", { exact: true })).toHaveCount(0)
  await dialog.getByRole("switch", { name: "Autoscale" }).click()
  await expect(dialog.getByText("The GPUs for all of them are held from the start and count in your GPU quota (5).")).toBeVisible()
  await dialog.getByRole("switch", { name: "Autoscale" }).click()

  await dialog.getByRole("button", { name: "Add group" }).click()
  await expect(text).toContainText("take only pods with a limit on nvidia.com/gpu")
  await pickFlavor(page).click()
  await page.getByRole("option", { name: /medium/ }).click()
  await dialog.getByRole("switch", { name: "NVIDIA device plugin" }).click()
  await dialog.getByRole("button", { name: "Create cluster" }).click()
  await expect(dialog).toHaveCount(0)
  expect(site.writes[0].data.nodeGroups).toEqual([
    { name: "workers", flavorId: "both-3090", count: 1, rootVolumeGiB: 30 }, { name: "pool-2", flavorId: "medium", count: 1, rootVolumeGiB: 30 },
  ])
  expect(site.writes[0].data.addons).toEqual({ metricsServer: true, certManager: false, nginxGatewayFabric: false, nvidiaDevicePlugin: false })
})

test("a picked node image goes when the group gets a size with a GPU, and a cluster without one names no device plugin", async ({ page }) => {
  const site = await open(page, "/p/p1/kubernetes")
  for (const [size, sent] of [["medium", { imageVariant: "hardened" }], ["both-3090", {}]] as const) {
    await page.getByRole("button", { name: "Create cluster" }).click()
    const dialog = page.getByRole("dialog")
    await dialog.getByLabel("Name", { exact: true }).first().fill("first")
    await dialog.getByRole("combobox").filter({ hasText: "Default" }).click()
    await page.getByRole("option", { name: "hardened" }).click()
    await pickFlavor(page).click()
    await page.getByRole("option", { name: new RegExp(`^${size} `) }).click()
    await dialog.getByRole("button", { name: "Create cluster" }).click()
    await expect(dialog).toHaveCount(0)
    const { data } = site.writes.at(-1)
    expect(data.nodeGroups).toEqual([{ name: "workers", flavorId: size, ...sent, count: 1, rootVolumeGiB: 30 }])
    expect("nvidiaDevicePlugin" in data.addons).toBe(size !== "medium")
  }
})

test("groups that run keep having GPUs or none: only a new group gets a size with one", async ({ page }) => {
  const site = await open(page, DETAIL)
  await expect(page.getByRole("cell", { name: "1 × nvidia-3090 per node" })).toHaveCount(1)
  await page.getByRole("button", { name: "Edit node groups" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByTestId("ng-gpu-1")).toContainText("The group keeps this flavor")
  await expect(dialog.getByRole("combobox").filter({ hasText: "both-3090" })).toBeDisabled()
  await dialog.getByRole("combobox").filter({ hasText: "medium" }).click()
  await expect(page.getByRole("option", { name: /both-3090 .*only for a new node group/ })).toBeDisabled()
  await page.keyboard.press("Escape")

  await dialog.getByRole("button", { name: "Add group" }).click()
  await pickFlavor(page).click()
  await page.getByRole("option", { name: /node-h100/ }).click()
  await expect(dialog.getByTestId("ng-gpu-2")).toContainText("4 of 4 GPUs for Kubernetes nodes are free now")
  expect(await dialog.evaluate((d) => d.scrollWidth - d.clientWidth)).toBe(0) // a size's line is longer with its GPU
  await dialog.getByRole("button", { name: "Apply changes" }).click()
  await expect(dialog).toHaveCount(0)
  expect(site.writes[0].data.nodeGroups).toEqual(
    [["workers", "medium"], ["gpu", "both-3090"], ["pool-3", "node-h100"]].map(([name, flavorId]) => ({ name, flavorId, count: 1, rootVolumeGiB: 30 })))
  // Before the cluster is read again the groups are known as what was sent.
  await page.getByRole("button", { name: "Edit node groups" }).click()
  for (const i of [1, 2]) await expect(dialog.getByTestId(`ng-gpu-${i}`)).toContainText("The group keeps this flavor")
  await expect(dialog.getByText("Node image", { exact: true })).toHaveCount(1)
})

test("a running group shows the GPUs it has, not what its flavor says now or what is free", async ({ page }) => {
  // The operator gave the flavor a second GPU, no GPU is free for nodes, and the group's own one fills the limit.
  await open(page, DETAIL, {
    flavors: [flavor("medium"), flavor("both-3090", { model: "nvidia-3090", count: 2, for: ["kubernetes"] })],
    capacity: [{ model: "nvidia-3090", available: 0, total: 0, kubernetes: { available: 0, total: 1, maxPerServer: 0 } }],
    gpu: { limits: { "nvidia-3090": 1 }, usage: { "nvidia-3090": 1 }, usageAvailable: true },
  })
  await page.getByRole("button", { name: "Edit node groups" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("combobox").filter({ hasText: "medium" })).toBeVisible()
  await expect(dialog.getByRole("combobox").filter({ hasText: "both-3090" })).toHaveText("both-3090")
  await expect(dialog.getByTestId("ng-gpu-1")).toContainText("Each node gets 1 × nvidia-3090.")
  await expect(dialog).not.toContainText(/not enough free GPUs|exceeds project quota/)
  await expect(dialog).not.toContainText("NVIDIA device plugin")
  // For a new group both count.
  await dialog.getByRole("button", { name: "Add group" }).click()
  await pickFlavor(page).click()
  await expect(page.getByRole("option", { name: /both-3090 .*2 × nvidia-3090 exceeds project quota/ })).toBeDisabled()
})

test("a group with GPUs says that the cluster's device plugin is off", async ({ page }) => {
  const site = await open(page, DETAIL)
  site.cluster.addons = { metricsServer: true, nvidiaDevicePlugin: false }
  await page.reload()
  await page.getByRole("button", { name: "Edit node groups" }).click()
  await expect(page.getByRole("dialog").getByTestId("ng-gpu-1")).toContainText("The NVIDIA device plugin of this cluster is off (Manage add-ons)")
})

test("sizes, quota and free GPUs are those of the Proxmox that gets the location's nodes", async ({ page }) => {
  const site = await open(page, "/p/p1/kubernetes", { two: true })
  await page.getByRole("button", { name: "Create cluster" }).click()
  const dialog = page.getByRole("dialog")
  await pickFlavor(page).click()
  await expect(page.getByRole("option")).toHaveText([/^medium/, /^there-l40s .*1 × nvidia-l40s$/])
  expect(new Set(site.asked)).toEqual(new Set(["pve2 LIST_FLAVORS", "pve2 quota-usage", "pve2 gpu-capacity"]))
  await page.getByRole("option", { name: /there-l40s/ }).click()
  await expect(dialog.getByTestId("ng-gpu-0")).toContainText("1 of 2 GPUs for Kubernetes nodes are free now")
  await dialog.getByRole("combobox").filter({ hasText: "Clusters one" }).click()
  await page.getByRole("option", { name: /Clusters two/ }).click()
  await expect(dialog.getByRole("combobox").filter({ hasText: "Clusters two" })).toBeVisible()
  await expect(page.getByTestId("ng-gpu-0")).toHaveCount(0) // the pick went with the location
  await pickFlavor(page).click()
  await expect(page.getByRole("option", { name: /node-h100/ })).toBeEnabled()
  await expect(page.getByRole("option", { name: /there-l40s/ })).toHaveCount(0)
  // Where the API names none of several, a create is refused, so nothing is offered in its place.
  site.bound = false
  await page.goto("/p/p1/kubernetes")
  await page.getByRole("button", { name: "Create cluster" }).click()
  await expect(page.getByRole("dialog").getByText("No flavors available")).toBeVisible()
})

test("a cluster that runs is offered the sizes of the Proxmox its nodes are on", async ({ page }) => {
  const node = (on: object) => ({ id: "s2", type: "SERVER", ...on, projectId: "p1", externalId: "102", data: { server: { name: "k1-workers-abcde-fghij", status: "ACTIVE" } } })
  const site = await open(page, DETAIL, { two: true })
  // The location's own while no node is known, the nodes' whatever the location names for new clusters, or names nothing.
  for (const [bound, servers, size] of [[true, [], /there-l40s/], [true, [node(compute)], /node-h100/], [false, [node(compute2)], /there-l40s/]] as const) {
    Object.assign(site, { bound, servers })
    await page.reload()
    await page.getByRole("button", { name: "Edit node groups" }).click()
    await page.getByRole("dialog").getByRole("button", { name: "Add group" }).click()
    await pickFlavor(page).click()
    await expect(page.getByRole("option", { name: size })).toBeEnabled()
    await expect(page.getByRole("option", { name: size.source === "node-h100" ? /there-l40s/ : /node-h100/ })).toHaveCount(0)
  }
})

test("free GPUs are not told where the operator does not show them", async ({ page }) => {
  await open(page, "/p/p1/kubernetes", { capacityVisible: false })
  await page.getByRole("button", { name: "Create cluster" }).click()
  await pickFlavor(page).click()
  await page.getByRole("option", { name: /^both-3090x2 / }).click()
  await expect(page.getByTestId("ng-gpu-0")).toContainText("Each node gets 2 × nvidia-3090")
  await expect(page.getByTestId("ng-gpu-0")).not.toContainText("free now")
})

test("what node groups hold counts in the GPU quota of a new cluster and of a server, not of an edit", async ({ page }) => {
  await open(page, "/p/p1/kubernetes", { gpu: { limits: { "nvidia-h100": 2, "nvidia-a6000": 1 }, usage: { "nvidia-h100": 1 }, reserved: { "nvidia-h100": 1, "nvidia-a6000": 1 }, usageAvailable: true } })
  await page.getByRole("button", { name: "Create cluster" }).click()
  await pickFlavor(page).click()
  await expect(page.getByRole("option", { name: /node-h100 .*exceeds project quota/ })).toBeDisabled()
  await page.goto(DETAIL)
  await page.getByRole("button", { name: "Edit node groups" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Add group" }).click()
  await pickFlavor(page).click()
  await expect(page.getByRole("option", { name: /node-h100/ })).toBeEnabled()
  await page.goto("/p/p1/servers/new")
  await page.getByRole("button", { name: /server-a6000/ }).click()
  await expect(page.getByText("GPU nvidia-a6000: 1 in use/reserved + 1 requested exceeds the 1 limit.")).toBeVisible()
})

test("an upgrade is offered though no list has the driver image, and says that GPU nodes go first", async ({ page }) => {
  const site = await open(page, DETAIL)
  await page.getByRole("button", { name: "Upgrade", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByTestId("k8s-gpu-nodes-replaced")).toContainText("the old node goes first")
  await expect(dialog.getByTestId("k8s-gpu-nodes-replaced")).toContainText("Without it the upgrade is refused")
  await expect(dialog).toContainText("In a group without GPUs a new node comes up and is drained into before the old one is removed, so the project needs temporary capacity for one extra instance per such group;")
  await expect(dialog).toContainText(DISK)
  await dialog.getByRole("combobox").click()
  await expect(page.getByRole("option")).toHaveText(["1.37.4"])
  await page.keyboard.press("Escape")
  await dialog.getByRole("button", { name: "Cancel" }).click()

  await page.getByRole("button", { name: "Apply platform update" }).click() // it replaces nodes too, where their template changed
  await expect(dialog.getByTestId("k8s-gpu-nodes-replaced")).toContainText("the old node goes first")
  await expect(dialog).toContainText("worker nodes are replaced, those without GPUs one at a time within each node group on each host (a new node comes up and is drained into before the old one is removed). Groups and hosts do not wait for each other, so several nodes can be replaced at the same time.")
  await expect(dialog).toContainText(DISK)
  await dialog.getByRole("button", { name: "Cancel" }).click()

  // On until somebody turned it off, also where the cluster's stored add-ons do not name it.
  await expect(page.getByText("NVIDIA device plugin")).toBeVisible()
  await page.getByRole("button", { name: "Manage add-ons" }).click()
  await dialog.getByRole("switch", { name: "NVIDIA device plugin" }).click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(site.writes[0]).toEqual({ action: "SET_ADDONS", data: { addons: { nvidiaDevicePlugin: false } } })
  await expect(page.getByText("NVIDIA device plugin")).toHaveCount(0)
})

test("a cluster whose nodes all have GPUs is told of no node that comes before the old one goes", async ({ page }) => {
  const site = await open(page, DETAIL)
  site.cluster.node_groups = [gpuGroup]
  await page.reload()
  const dialog = page.getByRole("dialog")
  for (const [button, says] of [["Upgrade", "Then all node groups rotate to the new version's image at once."], ["Apply platform update", "if the node template changed, worker nodes are replaced."]]) {
    await page.getByRole("button", { name: button, exact: true }).click()
    await expect(dialog).toContainText(says)
    await expect(dialog.getByTestId("k8s-gpu-nodes-replaced")).toContainText("the old node goes first")
    await expect(dialog).not.toContainText(/comes up|extra instance|untouched/)
    await expect(dialog).toContainText(DISK)
    await dialog.getByRole("button", { name: "Cancel" }).click()
  }
})

test("Manage add-ons sends what was changed there, and keeps what somebody else changed meanwhile", async ({ page }) => {
  const site = await open(page, DETAIL)
  await expect(page.getByText("NVIDIA device plugin")).toBeVisible()
  await page.getByRole("button", { name: "Manage add-ons" }).click()
  const dialog = page.getByRole("dialog"), certs = dialog.getByRole("switch", { name: "cert-manager" })
  await certs.click()
  await certs.click()
  await expect(certs).not.toBeChecked()
  await expect(dialog.getByRole("button", { name: "Apply" })).toBeDisabled()
  await certs.click()
  site.cluster.addons = { metricsServer: true, nvidiaDevicePlugin: false } // from another console
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(site.writes).toEqual([{ action: "SET_ADDONS", data: { addons: { certManager: true } } }])
  await expect(page.getByText("NVIDIA device plugin")).toHaveCount(0)
  await expect(page.getByText("cert-manager")).toBeVisible()
})

test("a cluster without GPUs reads as before", async ({ page }) => {
  const site = await open(page, DETAIL)
  site.cluster.node_groups = [workers]
  site.cluster.addons = { metricsServer: true, nvidiaDevicePlugin: true } // as an edit of its add-ons stores them
  await page.reload()
  await expect(page.getByText("Metrics Server")).toBeVisible()
  await expect(page.getByText("NVIDIA device plugin")).toHaveCount(0)
  await page.getByRole("button", { name: "Upgrade", exact: true }).click()
  await expect(page.getByRole("dialog")).toContainText("at once. A new node comes up and is drained into before the old one is removed, so the project needs temporary capacity for one extra instance per node group;")
  await expect(page.getByTestId("k8s-gpu-nodes-replaced")).toHaveCount(0)
  await page.keyboard.press("Escape")
  await page.getByRole("button", { name: "Manage add-ons" }).click()
  await expect(page.getByRole("dialog").getByRole("switch")).toHaveCount(3)
})

test("the quota tiles name the cards for nodes apart, and what node groups hold as reserved", async ({ page }) => {
  await open(page, "/p/p1/dashboard", { gpu: { limits: { "nvidia-3090": 4 }, usage: { "nvidia-3090": 1 }, reserved: { "nvidia-3090": 2, "nvidia-h100": 1 }, usageAvailable: true } })
  await expect(page.getByRole("meter", { name: "GPU / nvidia-3090 quota" })).toHaveAttribute("aria-valuetext", "3 used of 4")
  await expect(page.getByText("1 remaining | 1 used + 2 reserved")).toBeVisible()
  await expect(page.getByText("2 of 3 free for Kubernetes nodes", { exact: true })).toBeVisible()
  // Only nodes get this model, so the servers' "0 of 0" is not the whole of it.
  await expect(page.getByRole("meter", { name: "GPU / nvidia-h100 quota" })).toHaveAttribute("aria-valuemax", "4")
  await expect(page.getByText("Free: 0 of 0 for servers, 4 of 4 for Kubernetes nodes", { exact: true })).toBeVisible()
  await expect(page.getByText("You're using 0 and hold 1 for node groups", { exact: true })).toBeVisible()
})

test("a limited model that only nodes get is no \"0 of 0\", and one that is only held for nodes has a tile", async ({ page }) => {
  await open(page, "/p/p1/dashboard", { gpu: { limits: { "nvidia-h100": 2 }, usage: {}, reserved: { "nvidia-l4": 1 }, usageAvailable: true } })
  await expect(page.getByRole("meter", { name: "GPU / nvidia-h100 quota" })).toHaveAttribute("aria-valuetext", "0 used of 2")
  await expect(page.getByText("4 of 4 free for Kubernetes nodes", { exact: true })).toBeVisible()
  await expect(page.getByText("0 of 0 free in region")).toHaveCount(0)
  await expect(page.getByText("GPU / nvidia-l4", { exact: true })).toBeVisible()
})

const card = (page: Page, id: string) => page.getByRole("button", { name: new RegExp(`^${id} `) })

test("a server with an NVIDIA GPU starts on the image with the driver, and any other can be picked", async ({ page }) => {
  await open(page, "/p/p1/servers/new")
  const preview = page.locator("pre", { hasText: '"type": "SERVER"' }), note = page.getByTestId("driver-image-note")
  await expect(card(page, "medium")).toBeVisible()
  await expect(card(page, "node-h100")).toHaveCount(0) // only node groups get it
  await expect(card(page, "old-p40")).toBeVisible()
  await expect(page.getByText("With the NVIDIA driver")).toHaveCount(0)

  await card(page, "server-a6000").click()
  await expect(page.getByText("With the NVIDIA driver", { exact: true })).toBeVisible()
  await expect(card(page, "ubuntu-2604-nvidia")).toHaveAttribute("aria-pressed", "true")
  await expect(page.getByText("Image: ubuntu-2604-nvidia, picked for the GPU of this flavor.")).toBeVisible()
  await expect(preview).toContainText('"imageId": "ubuntu-2604-nvidia"')
  await expect(page.getByLabel("Size (GiB)")).toHaveValue("30") // the image's own minimum, above the flavor's 20
  await expect(note.getByRole("link", { name: "NVIDIA's licence" })).toHaveAttribute("href", "https://www.nvidia.com/en-us/drivers/nvidia-license/")
  await expect(note).not.toContainText("has no GPU")

  await card(page, "ubuntu-2604").click()
  await expect(page.getByText("This image has no GPU driver.")).toBeVisible()
  await card(page, "ours-cuda").click() // by its name it may have one
  await expect(page.getByText("This image has no GPU driver.")).toHaveCount(0)
  await card(page, "from-web").click() // nobody but the project knows what is in its own image
  await expect(card(page, "from-web")).toHaveAttribute("aria-pressed", "true")
  await expect(page.getByText("This image has no GPU driver.")).toHaveCount(0)
  await card(page, "ubuntu-2404").click()
  await page.getByRole("button", { name: "Use ubuntu-2604-nvidia" }).click()
  await expect(card(page, "ubuntu-2604-nvidia")).toHaveAttribute("aria-pressed", "true")
  await card(page, "medium").click()
  await expect(note).toContainText("This server has no GPU, so the driver has nothing to do.")
})

test("no image is picked for a flavor without a GPU, and one that was picked stays", async ({ page }) => {
  await open(page, "/p/p1/servers/new")
  await card(page, "server-a6000").click()
  await card(page, "medium").click() // the form's own pick goes with the GPU
  await expect(page.getByText("Still needed: an image,")).toBeVisible()
  await card(page, "ubuntu-2404").click()
  await card(page, "server-a6000").click()
  await expect(card(page, "ubuntu-2404")).toHaveAttribute("aria-pressed", "true")
})

for (const refuse of [
  "The operator of this site has not turned on the driver image for GeForce cards. Use an image without the driver, or another GPU model.",
  "The driver image does not support this card. Use an image without the driver, or another GPU model.",
]) {
  test(`a card the driver image does not go with: ${refuse.slice(0, 40)}`, async ({ page }) => {
    const site = await open(page, "/p/p1/servers/new", { refuse })
    await card(page, "server-a6000").click()
    await page.getByRole("checkbox").first().click()
    await page.getByLabel("Server name").fill("train")
    const create = page.getByRole("button", { name: "Create server" })
    await create.click()
    await expect(page.getByRole("alert").filter({ hasText: "No image with the NVIDIA driver for nvidia-a6000" })).toContainText(refuse)
    for (const id of ["ubuntu-2604-nvidia", "ubuntu-2404-nvidia"]) await expect(card(page, id)).toBeDisabled()
    await expect(page.getByText("Still needed: an image.")).toBeVisible()
    expect(site.writes).toHaveLength(1)
    // It was about that model alone.
    await card(page, "both-3090").click()
    await expect(card(page, "ubuntu-2604-nvidia")).toHaveAttribute("aria-pressed", "true")
    await card(page, "server-a6000").click()
    await card(page, "ubuntu-2604").click()
    await expect(page.getByText("This image has no GPU driver.")).toHaveCount(0)
    site.refuse = undefined
    await create.click()
    await expect.poll(() => site.writes.at(-1).data.imageId).toBe("ubuntu-2604")
  })
}

const NO_CARD = "The driver image does not support this card. Use an image without the driver, or another GPU model."
const fill = async (page: Page) => {
  await page.getByRole("checkbox").first().click()
  await page.getByLabel("Server name").fill("train")
}

test("a refused driver image cannot be sent by picking it on another flavor first", async ({ page }) => {
  const site = await open(page, "/p/p1/servers/new", { refuse: NO_CARD })
  const preview = page.locator("pre", { hasText: '"type": "SERVER"' }), create = page.getByRole("button", { name: "Create server" })
  await card(page, "server-a6000").click()
  await fill(page)
  await create.click()
  await expect(card(page, "ubuntu-2404-nvidia")).toBeDisabled()
  await card(page, "medium").click()
  await card(page, "ubuntu-2404-nvidia").click()
  await expect(preview).toContainText('"imageId": "ubuntu-2404-nvidia"')
  await card(page, "server-a6000").click()
  await expect(card(page, "ubuntu-2404-nvidia")).toHaveAttribute("aria-pressed", "false")
  await expect(preview).not.toContainText("imageId")
  await expect(page.getByText("Still needed: an image.")).toBeVisible()
  await expect(create).toBeDisabled()
  expect(site.writes).toHaveLength(1)
  await card(page, "medium").click() // where it was picked it stays
  await expect(card(page, "ubuntu-2404-nvidia")).toHaveAttribute("aria-pressed", "true")
})

test("a refusal holds for a model the operator did not name nvidia-", async ({ page }) => {
  await open(page, "/p/p1/servers/new", { refuse: NO_CARD })
  await card(page, "named-p100").click()
  await expect(page.getByText("With the NVIDIA driver", { exact: true })).toHaveCount(0) // the name does not say whose GPU it is
  await card(page, "ubuntu-2604-nvidia").click()
  await fill(page)
  await page.getByRole("button", { name: "Create server" }).click()
  await expect(page.getByRole("alert").filter({ hasText: "No image with the NVIDIA driver for tesla-p100" })).toContainText(NO_CARD)
  for (const id of ["ubuntu-2604-nvidia", "ubuntu-2404-nvidia"]) await expect(card(page, id)).toBeDisabled()
  await expect(page.getByText("Still needed: an image.")).toBeVisible()
})

test("a late refusal is about the location it was sent to, and takes away no newer pick", async ({ page }) => {
  const answer = gate()
  await open(page, "/p/p1/servers/new", { two: true, refuse: NO_CARD, wait: { write: answer.closed }, flavors: flavors2 })
  await card(page, "there-l40s").click()
  await fill(page)
  await page.getByRole("button", { name: "Create server" }).click()
  await expect(page.getByRole("button", { name: "Creating…" })).toBeVisible()
  await page.getByRole("button", { name: /Servers two/ }).click()
  await card(page, "there-l40s").click()
  await card(page, "ubuntu-2404-nvidia").click()
  answer.open()
  await expect(page.getByText(NO_CARD)).toBeVisible() // the toast
  await expect(card(page, "ubuntu-2404-nvidia")).toHaveAttribute("aria-pressed", "true")
  await expect(card(page, "ubuntu-2604-nvidia")).toBeEnabled()
  await page.getByRole("button", { name: /Servers one/ }).click()
  await card(page, "there-l40s").click()
  await expect(card(page, "ubuntu-2604-nvidia")).toBeDisabled()
})

test("no image is picked before it is known which ones are offered", async ({ page }) => {
  const groups = gate()
  await open(page, "/p/p1/servers/new", {
    wait: { images: groups.closed }, groups: { imageCategories: [], imageGroups: [{ id: "g", name: "Approved", enabled: true, images: [{ name: "ubuntu-2604" }] }] },
  })
  const preview = page.locator("pre", { hasText: '"type": "SERVER"' })
  await card(page, "server-a6000").click()
  await fill(page)
  await expect(page.getByText("Still needed: an image.")).toBeVisible()
  await expect(preview).not.toContainText("imageId")
  groups.open()
  await expect(card(page, "ubuntu-2604")).toBeVisible()
  await expect(page.getByText("Still needed: an image.")).toBeVisible()
  await expect(card(page, "ubuntu-2604-nvidia")).toHaveCount(0)
})

test("the boot disk follows an image that is known only after the flavor was picked", async ({ page }) => {
  const catalog = gate()
  const site = await open(page, "/p/p1/servers/new", { wait: { PUBLIC_IMAGES: catalog.closed } })
  await card(page, "server-a6000").click()
  await fill(page)
  await expect(page.getByText("Still needed: an image.")).toBeVisible()
  catalog.open()
  await expect(card(page, "ubuntu-2604-nvidia")).toHaveAttribute("aria-pressed", "true")
  await expect(page.getByLabel("Size (GiB)")).toHaveValue("30")
  await page.getByRole("button", { name: "Create server" }).click()
  await expect.poll(() => site.writes[0]?.data).toMatchObject({ imageId: "ubuntu-2604-nvidia", rootVolume: { sizeGiB: 30 } })
})

test("a typed boot disk grows with the image and does not shrink", async ({ page }) => {
  await open(page, "/p/p1/servers/new")
  const size = page.getByLabel("Size (GiB)")
  await card(page, "medium").click()
  await card(page, "ubuntu-2604").click()
  await expect(size).toHaveValue("20")
  await size.fill("25")
  await card(page, "ubuntu-2404").click()
  await expect(size).toHaveValue("25")
  await card(page, "ubuntu-2604-nvidia").click()
  await expect(size).toHaveValue("30")
  await card(page, "ubuntu-2604").click()
  await expect(size).toHaveValue("30")
})

test("resize offers a larger size after the server's GPU mapping is removed", async ({ page }) => {
  const server = { name: "web", status: "ACTIVE", flavor: flavor("old", { model: "NVIDIA_3090", count: 1 }).data }
  await open(page, "/p/p1/servers/new", { two: true, servers: [{ id: "s1", type: "SERVER", ...compute2, projectId: "p1", externalId: "101", data: { server } }] })
  // The location's create list is still cached when the resize dialog opens.
  await page.getByRole("button", { name: /Servers two/ }).click()
  await expect(card(page, "there-l40s")).toBeVisible()
  await page.getByRole("link", { name: "Cancel" }).click()
  await page.getByRole("link", { name: "web", exact: true }).click()
  await page.getByRole("button", { name: "More actions" }).click()
  await page.getByRole("menuitem", { name: "Resize" }).click()
  await page.getByRole("dialog").getByRole("combobox").click()
  await expect(page.getByRole("option")).toHaveText([/^larger/])
})

test("a rebuild with the driver image links the licence and says that the server has no GPU", async ({ page }) => {
  await open(page, "/p/p1/servers/s1")
  await page.getByRole("button", { name: "More actions" }).click()
  await page.getByRole("menuitem", { name: "Rebuild" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "ubuntu-2604", exact: true }).click()
  await expect(dialog.getByTestId("driver-image-note")).toHaveCount(0)
  await dialog.getByRole("combobox").click()
  await page.getByRole("option", { name: "ubuntu-2604-nvidia" }).click()
  await expect(dialog.getByTestId("driver-image-note")).toContainText("This server has no GPU")
})
