import { expect, test, type Page } from "@playwright/test"
import type { CloudResource, NetworkPeering } from "../src/lib/types.ts"

const pid = "prj-aurora"
const networkId = "res-network-001"
const path = `/p/${pid}/networks/${networkId}`
const api = `/project/${pid}/network-peerings`
const local = { networkId, name: "net-private", serviceId: "svc-proxmox-1", cidrs: ["10.0.0.0/24"] }
const peer = { projectId: "prj-peer", projectName: "Peer project", organizationName: "Peer organization", networkId: "net-peer", name: "Peer network", serviceId: "svc-proxmox-1", cidrs: ["10.1.0.0/24"] }
const incoming: NetworkPeering = { id: "incoming-1", direction: "incoming", status: "waiting", local, peer, sameLocation: true }

type Mock = { items: NetworkPeering[]; canManage?: boolean; networks?: CloudResource[]; consent?: unknown }
const calls = (page: Page) => page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
const readMock = (page: Page) => page.evaluate(() => (globalThis as unknown as { __mockNetworkPeering: Mock }).__mockNetworkPeering)

async function openConnections(page: Page, mock: Mock = { items: [] }) {
  await page.addInitScript((value) => Object.assign(globalThis, { __mockNetworkPeering: value }), mock)
  await page.goto(path)
  await page.getByRole("tab", { name: "Connections" }).click()
  await expect(page.getByRole("heading", { name: "Connections", exact: true })).toBeVisible()
}

test("feature absent leaves the page and API untouched", async ({ page }) => {
  await page.goto(`${path}?tab=connections`)
  await expect(page.getByText("Other projects cannot reach them.")).toBeVisible()
  await expect(page.getByRole("tab", { name: "Connections" })).toHaveCount(0)
  expect((await calls(page)).filter((call) => call.includes(api))).toEqual([])
})

test("share row IDs and ask another project without revealing its network", async ({ page }) => {
  await openConnections(page)
  await expect(page.getByRole("button", { name: "Copy Project ID" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Copy Network ID" })).toBeVisible()
  await expect(page.getByText(networkId, { exact: true })).toBeVisible()
  await expect(page.getByText("Give these to the person who wants to connect to this network.")).toBeVisible()
  const open = page.getByRole("button", { name: "Connect a network" })
  await open.click()
  const dialog = page.getByRole("dialog", { name: "Connect a network" })
  await dialog.getByRole("radio", { name: "A network in another project" }).check()
  await dialog.getByLabel("Other project ID").fill("project-typed")
  await dialog.getByLabel("Other network ID").fill("network-typed")
  await expect(dialog.getByText("What is open at once")).toBeVisible()
  await expect(dialog.getByText(/30000 to 32767/)).toBeVisible()
  await expect(dialog.getByText(/If these IDs are right/)).toBeVisible()
  await expect(dialog.getByText("10.0.0.0/24", { exact: true })).toBeVisible()
  await dialog.getByRole("button", { name: "Send request" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(open).toBeFocused()
  await expect(page.getByText("Waiting for the other side")).toBeVisible()
  expect((await readMock(page)).items[0].peer).toEqual({ projectId: "project-typed", networkId: "network-typed" })
})

test("own-project picker offers only networks at a different location", async ({ page }) => {
  await openConnections(page, { items: [], networks: [
    { id: "net-near", name: "Same location network", type: "NETWORK", serviceId: "svc-proxmox-1" },
    { id: "net-far", name: "Remote network", type: "NETWORK", serviceId: "svc-proxmox-2", data: { network: { cidr: "10.2.0.0/24" } } },
    { id: "net-public", name: "Public network", type: "NETWORK", serviceId: "svc-proxmox-2", data: { network: { shared: true } } },
  ] })
  await page.getByRole("button", { name: "Connect a network" }).click()
  const dialog = page.getByRole("dialog")
  const picker = dialog.getByLabel("Other network", { exact: true })
  await expect(dialog.getByText(/same location are connected already/)).toBeVisible()
  await expect(picker.locator("option")).toHaveText(["Choose a network", /Remote network/])
  await picker.selectOption("net-far")
  await expect(dialog.getByText(/Nothing is open until you add a rule/)).toBeVisible()
  await dialog.getByRole("button", { name: "Connect network" }).click()
  await expect(page.getByText("Connecting", { exact: true })).toBeVisible()
  expect((await readMock(page)).items[0].peer).toMatchObject({ projectId: pid, networkId: "net-far" })
})

test("changed ranges require a second explicit acceptance", async ({ page }) => {
  await openConnections(page, { items: [{ ...incoming, id: "outgoing-1", direction: "outgoing", peer: { projectId: "typed-project", networkId: "typed-network" } }, incoming] })
  await expect(page.getByRole("listitem").filter({ has: page.getByText("Waiting for you", { exact: true }) })).toContainText("Peer organization")
  await expect(page.getByRole("heading", { name: "Peer network" })).toBeVisible()
  const accept = page.getByRole("button", { name: "Accept", exact: true })
  await accept.click()
  const dialog = page.getByRole("dialog", { name: "Accept connection" })
  await expect(dialog.getByText("10.0.0.0/24", { exact: true })).toBeVisible()
  await expect(dialog.getByText("10.1.0.0/24", { exact: true })).toBeVisible()
  await expect(dialog.getByText(/subnets cannot be changed while connected/)).toBeVisible()
  await expect(dialog.getByText("What is open at once")).toBeVisible()
  await page.evaluate(() => {
    const { items } = (globalThis as unknown as { __mockNetworkPeering: Mock }).__mockNetworkPeering
    items.find((p) => p.id === "incoming-1")!.local.cidrs = ["10.0.4.0/24", "10.0.5.0/24"]
  })
  await dialog.getByRole("button", { name: "Accept", exact: true }).click()
  await expect(dialog.getByRole("alert")).toContainText("The networks changed since they were shown. Look at them again")
  await expect(dialog.getByText("10.0.4.0/24, 10.0.5.0/24", { exact: true })).toBeVisible()
  const first = { localNetworkId: networkId, localCidrs: ["10.0.0.0/24"], peerNetworkId: "net-peer", peerCidrs: ["10.1.0.0/24"] }
  expect((await readMock(page)).consent).toEqual(first)
  expect((await calls(page)).filter((call) => call.endsWith("/accept"))).toHaveLength(1)
  await dialog.getByRole("button", { name: "Accept", exact: true }).click()
  await expect(dialog).toHaveCount(0)
  expect((await readMock(page)).consent).toEqual({ ...first, localCidrs: ["10.0.4.0/24", "10.0.5.0/24"] })
  await expect(page.getByRole("heading", { name: "Connections", exact: true })).toBeFocused()
})

test("firewall refusal does not ask to confirm the ranges again", async ({ page }) => {
  const message = "Cannot confirm that the firewall can end the connection. Ask your provider to check the firewall rules"
  await page.addInitScript(({ path, message }) => Object.assign(globalThis, {
    __mockFail: (call: string) => call === `POST ${path}` ? 409 : undefined,
    __mockFailMessage: message,
  }), { path: `${api}/${incoming.id}/accept`, message })
  await openConnections(page, { items: [incoming] })
  await page.getByRole("button", { name: "Accept", exact: true }).click()
  const dialog = page.getByRole("dialog", { name: "Accept connection" })
  await dialog.getByRole("button", { name: "Accept", exact: true }).click()
  await expect(dialog.getByRole("alert")).toHaveText(message)
})

test("reject an incoming request", async ({ page }) => {
  await openConnections(page, { items: [incoming] })
  await page.getByRole("button", { name: "Reject", exact: true }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Reject request" }).click()
  await expect(page.getByText("No connections or requests.")).toBeVisible()
  expect(await calls(page)).toContain(`POST ${api}/incoming-1/reject`)
})

test("poll connecting and ending rows, show health and setup guidance", async ({ page }) => {
  await page.clock.install()
  await openConnections(page, { items: [
    { ...incoming, status: "connecting" },
    { ...incoming, id: "unreachable", status: "tunnel_down" },
    { ...incoming, id: "unknown", status: "unconfirmed" },
  ] })
  const connecting = page.getByRole("listitem").filter({ has: page.getByText("Connecting", { exact: true }) })
  await expect(connecting).toBeVisible()
  await expect(page.getByText("No answer between the locations")).toBeVisible()
  await expect(page.getByText("Cannot be confirmed")).toBeVisible()
  await expect(page.getByText("Your provider has to check this location.")).toBeVisible()
  await page.evaluate(() => {
    const { items } = (globalThis as unknown as { __mockNetworkPeering: Mock }).__mockNetworkPeering
    items[0].status = "connected"
  })
  await page.clock.fastForward(5_000)
  await expect(page.getByText("What to check")).toBeVisible()
  await expect(page.getByRole("link", { name: "security group", exact: true })).toHaveAttribute("href", `/p/${pid}/security-groups`)
  await expect(page.getByText("sudo ip route add <range> via <gateway of this network>")).toBeVisible()
  const connected = page.getByRole("listitem").filter({ has: page.getByText("Connected", { exact: true }) })
  await connected.getByRole("button", { name: "End connection" }).click()
  const dialog = page.getByRole("dialog", { name: "End connection" })
  await expect(dialog.getByText(/no guaranteed cutoff time/)).toBeVisible()
  await dialog.getByRole("button", { name: "End connection" }).click()
  await expect(page.getByText("Ending", { exact: true })).toBeVisible()
  expect(await calls(page)).toContain(`DELETE ${api}/incoming-1`)
  await page.evaluate(() => {
    const mock = (globalThis as unknown as { __mockNetworkPeering: Mock }).__mockNetworkPeering
    mock.items = []
  })
  await page.clock.fastForward(30_000)
  await expect(page.getByText("No connections or requests.")).toBeVisible()
  const before = (await calls(page)).filter((call) => call.startsWith(`GET ${api}`)).length
  await page.clock.fastForward(30_000)
  expect((await calls(page)).filter((call) => call.startsWith(`GET ${api}`))).toHaveLength(before)
})

test("read permission shows connections without management buttons", async ({ page }) => {
  await openConnections(page, { items: [incoming], canManage: false })
  await expect(page.getByText("Waiting for you")).toBeVisible()
  await expect(page.getByRole("tabpanel").getByRole("button")).toHaveCount(0)
})

test("request API errors stay in the dialog", async ({ page }) => {
  await page.addInitScript((prefix) => Object.assign(globalThis, {
    __mockFail: (call: string) => call === `POST ${prefix}` ? 409 : undefined,
    __mockFailMessage: "Network peering is not enabled at this location",
  }), api)
  await openConnections(page)
  await page.getByRole("button", { name: "Connect a network" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("radio", { name: "A network in another project" }).check()
  await dialog.getByLabel("Other project ID").fill("project-typed")
  await dialog.getByLabel("Other network ID").fill("network-typed")
  await dialog.getByRole("button", { name: "Send request" }).click()
  await expect(dialog.getByRole("alert")).toHaveText("Network peering is not enabled at this location")
})

test("subnet and network delete conflicts link back to Connections", async ({ page }) => {
  const resource = `/project/${pid}/cloud/${networkId}`
  await page.addInitScript((url) => Object.assign(globalThis, {
    __mockFail: (call: string) => [`POST ${url}/action`, `DELETE ${url}`].includes(call) ? 409 : undefined,
    __mockFailMessage: "Network is connected to another network (peering incoming-1). End the connection first",
  }), resource)
  await openConnections(page, { items: [{ ...incoming, status: "connected" }] })
  await page.getByRole("tab", { name: "Subnets" }).click()
  await page.getByRole("button", { name: "Add subnet" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("button", { name: "Add subnet" }).click()
  await dialog.getByRole("link", { name: "Open Connections" }).click()
  await expect(page.getByText("Connected", { exact: true })).toBeVisible()
  await page.goto(`/p/${pid}/networks`)
  await page.getByRole("button", { name: "Actions for net-private" }).click()
  await page.getByRole("menuitem", { name: "Delete" }).click()
  await dialog.getByRole("button", { name: "Delete network" }).click()
  await dialog.getByRole("link", { name: "Open Connections" }).click()
  await expect(page.getByText("Connected", { exact: true })).toBeVisible()
})

test("an ID that cannot be right is told at its field", async ({ page }) => {
  await openConnections(page)
  await page.getByRole("button", { name: "Connect a network" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("radio", { name: "A network in another project" }).check()
  const project = dialog.getByLabel("Other project ID"), network = dialog.getByLabel("Other network ID")
  const send = dialog.getByRole("button", { name: "Send request" })
  await project.fill("project-typed")
  await network.fill(networkId)
  await expect(network).toHaveAccessibleDescription(/This is the ID of this network/)
  await expect(send).toBeDisabled()
  await network.fill("network-typed")
  await expect(network).not.toHaveAttribute("aria-invalid", "true")
  await expect(send).toBeEnabled()
  await project.fill(pid)
  await expect(project).toHaveAccessibleDescription(/This is the ID of this project/)
  await project.fill("my project!")
  await expect(project).toHaveAccessibleDescription(/only letters, digits, hyphens and underscores/)
  await expect(send).toBeDisabled()
})

test("Enter creates a network, and a refusal stays in the dialog", async ({ page }) => {
  await page.addInitScript((create) => Object.assign(globalThis, {
    __mockFail: (call: string) => call === create ? 400 : undefined, __mockFailMessage: "The range is outside the operator's pool",
  }), `POST /project/${pid}/cloud`)
  await page.goto(`/p/${pid}/networks`)
  await page.getByRole("button", { name: "Create network" }).click()
  const dialog = page.getByRole("dialog", { name: "Create network" })
  await dialog.getByLabel("Name").fill("lab")
  await dialog.getByLabel("Subnet CIDR (optional)").fill("192.0.2.0/24")
  await page.keyboard.press("Enter")
  await expect(dialog.getByRole("alert")).toHaveText("The range is outside the operator's pool")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "Create network" }).click()
  await expect(dialog.getByRole("alert")).toHaveCount(0)
  await page.evaluate(() => Object.assign(globalThis, { __mockFail: undefined }))
  await dialog.getByLabel("Name").press("Enter")
  await expect(dialog).toHaveCount(0)
})
