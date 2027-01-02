import { AxeBuilder } from "@axe-core/playwright"
import { expect, test } from "@playwright/test"
import { kamajiConfigBlocks, kamajiFormFromService } from "../src/pages/system/kamajiForm.ts"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

test("a kept Kubernetes provider lets the operator choose the worker cluster", () => {
  const config = { platformInstallationId: "pi-1" }
  const managed = kamajiFormFromService({ config: { ...config, cluster: { gpuNodeGroups: true } } })
  expect(managed.installed).toBe(true)
  // Saving a page opened before handover must not confirm GPU support on the new cluster.
  expect(kamajiConfigBlocks(managed).cluster).not.toHaveProperty("gpuNodeGroups")
  const kept = kamajiFormFromService({ config: { ...config, platformReplaced: true } })
  expect(kept.installed).toBe(false)
  expect(kamajiConfigBlocks({ ...kept, proxmoxServiceId: "west" }).cluster.proxmoxServiceId).toBe("west")
})

test("provider Connection Save sends the failover URLs and the cluster CA", async ({ page }) => {
  await page.goto("/system/cloud-providers/svc-proxmox-01")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await recordCalls(page, { "POST /admin/service/proxmox/auth": { version: "9" } })

  await page.getByLabel(/Other API URLs for failover/).fill("https://pve2.example:8006\nhttps://pve3.example:8006/")
  await page.getByLabel(/Cluster CA/).fill("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----")
  // The stored token goes to no new address: the form asks for it, and both buttons wait.
  const test = page.getByRole("button", { name: "Test connection" })
  const save = page.getByRole("button", { name: "Save", exact: true })
  await expect(test).toBeDisabled()
  await expect(save).toBeDisabled()
  await page.getByLabel("Token secret (enter it again for the new API URL)").fill("again")
  await test.click()
  await save.click()

  await expect.poll(() => calls(page, "PUT", "/admin/service/svc-proxmox-01")).toHaveLength(1)
  const [put] = await calls(page, "PUT", "/admin/service/svc-proxmox-01")
  expect(put.body.config.apiUrls).toEqual(["https://pve2.example:8006", "https://pve3.example:8006"])
  expect(put.body.config.caCert).toBe("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----")
  expect(put.body.secret).toEqual({ tokenSecret: "again" })
  await expect(page.getByLabel("Token secret (blank keeps the stored one)")).toBeVisible()
  // The rest of the stored network block rides along.
  expect(put.body.config.network.publicNetworks).toHaveLength(1)
  const [preview] = await calls(page, "POST", "/admin/service/proxmox/auth")
  expect.soft(preview.body.apiUrls).toEqual(put.body.config.apiUrls)
  expect(put.body).not.toHaveProperty("confirmPeerBlockedCidrs")
  await expect(page.getByRole("button", { name: "Fence these addresses" })).toHaveCount(0)
})

test("the box for customers' own gateways sends true or no key, and needs the shared zone", async ({ page }) => {
  const network = { defaultZone: "overlay", zones: { overlay: { kind: "evpn" } }, cidrPool: "10.100.0.0/16", isolation: "shared", blockedCidrs: ["192.0.2.0/24"], applyGuard: "on" }
  const svc = (more: object) => ({
    id: "svc-gw", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", tokenId: "a@pve!b", region: "az1", regions: { az1: { name: "az1" } }, network: { ...network, ...more } },
  })
  const box = page.getByRole("checkbox", { name: "Customers may run their own gateway" })
  const open = async (more: object) => {
    await page.goto("/system/cloud-providers")
    await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
    await recordCalls(page, { "GET /admin/service/svc-gw": svc(more), "PUT /admin/service/svc-gw": svc(more) })
    await navigate(page, "/system/cloud-providers/svc-gw")
    await expect(box).toBeVisible()
  }
  // The save says what the page showed when it was opened, so the API can refuse one that is out of date.
  const saved = async (opened: boolean, nth = 0) => {
    await page.getByRole("button", { name: "Save", exact: true }).click()
    await expect.poll(() => calls(page, "PUT", "/admin/service/svc-gw")).toHaveLength(nth + 1)
    const { body } = (await calls(page, "PUT", "/admin/service/svc-gw"))[nth]
    expect(body.expectedCustomerGateway).toBe(opened)
    return body.config.network
  }

  await open({})
  await expect(box).not.toBeChecked()
  await expect(box).toHaveAccessibleDescription(/every Proxmox node.*another customer.*cannot check.*proxcloud-gateway-nodes\.sh/)
  const { violations } = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(violations.map((v) => [v.id, v.nodes.map((n) => n.target.join(" "))])).toEqual([])
  await box.click()
  expect(await saved(false)).toEqual({ ...network, customerGateway: true })
  await box.click() // the same page again: what it saved is what it knows now
  expect(await saved(true, 1)).toEqual(network)

  await open({ customerGateway: true })
  await expect(box).toBeChecked()
  await box.click()
  expect(await saved(true)).toEqual(network)

  // A zone per project: not available, with the reason, and a stored setting goes.
  await open({ customerGateway: true })
  await page.getByLabel("Tenant network isolation").click()
  await page.getByRole("option", { name: "EVPN zone per project" }).click()
  await expect(box).toBeDisabled()
  await expect(box).not.toBeChecked()
  await expect(box).toHaveAccessibleDescription(/Not available with an EVPN zone per project/)
  expect(await saved(true)).toEqual({ ...network, isolation: "evpn-per-project" })
})

// A provider as the installer registers it: no apiUrls, caCert or insecureTls. The API closes ISO installs when a connection
// key changes, and an absent key that is sent as an empty one is a change.
test("a save sends only the connection keys that were edited", async ({ page }) => {
  const path = "/admin/service/svc-iso"
  const svc = {
    id: "svc-iso", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: {
      provider: "proxmox", apiUrl: "https://pve1.example:8006/", tokenId: "a@pve!b", fingerprint: "ab".repeat(32), region: "az1", regions: { az1: { name: "az1" } },
      network: { defaultZone: "overlay", zones: { overlay: { kind: "evpn" } }, isolation: "shared" }, media: { storage: "media", offered: true },
    },
  }
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { [`GET ${path}`]: svc, [`PUT ${path}`]: svc })
  await navigate(page, "/system/cloud-providers/svc-iso")
  const save = async (nth: number) => {
    await page.getByRole("button", { name: "Save", exact: true }).click()
    await expect.poll(() => calls(page, "PUT", path)).toHaveLength(nth)
    return (await calls(page, "PUT", path))[nth - 1].body
  }
  await page.getByRole("checkbox", { name: "Customers may run their own gateway" }).click()
  const first = await save(1)
  expect(first.config).toEqual({ network: { ...svc.config.network, customerGateway: true } })
  expect(first).not.toHaveProperty("secret")
  const ca = page.getByLabel(/Cluster CA/)
  await ca.fill("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----")
  expect((await save(2)).config).toMatchObject({ caCert: "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----" })
  await ca.fill("") // back to what the page was opened with, which is an edit of what it saved
  expect((await save(3)).config).toMatchObject({ caCert: "" })
  expect((await save(4)).config).not.toHaveProperty("caCert")
})

test("the network JSON beside the box never changes the setting for own gateways", async ({ page }) => {
  const path = "/admin/service/svc-gw"
  const network = { defaultZone: "overlay", zones: { overlay: { kind: "evpn" } }, isolation: "shared" }
  const svc = (more: object) => ({
    id: "svc-gw", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", tokenId: "a@pve!b", region: "az1", regions: { az1: { name: "az1" } }, network: { ...network, ...more } },
  })
  const on = { customerGateway: true }
  const box = page.getByRole("checkbox", { name: "Customers may run their own gateway" })
  const json = page.getByRole("textbox", { name: /config\.network$/ })
  const saveJSON = page.getByRole("button", { name: "Save network", exact: true })
  const sent = async () => (await calls(page, "PUT", path)).map((c) => c.body.config.network)
  for (const [before, after] of [[on, {}], [{}, on]]) {
    await page.goto("/system/cloud-providers")
    await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
    await recordCalls(page, { [`GET ${path}`]: svc(before) })
    await navigate(page, "/system/cloud-providers/svc-gw")
    await expect(json).toHaveValue(JSON.stringify(network, null, 2))
    // The box is saved, and then another key of the same block on the page that was open all the time.
    await recordCalls(page, { [`GET ${path}`]: svc(after), [`PUT ${path}`]: svc(after) })
    await box.click()
    await page.getByRole("button", { name: "Save", exact: true }).click()
    await expect.poll(sent).toEqual([{ ...network, ...after }])
    await json.fill(JSON.stringify({ ...network, applyGuard: "off" }))
    await saveJSON.click()
    await expect.poll(sent).toEqual([{ ...network, ...after }, { ...network, applyGuard: "off", ...after }])
    expect((await calls(page, "PUT", path)).map((c) => c.body.expectedCustomerGateway)).toEqual([before === on, after === on])
  }
  // The setting is on now. The JSON can neither name it nor take the shared zone away under it.
  await json.fill(JSON.stringify({ ...network, customerGateway: false }))
  await saveJSON.click()
  await expect(page.getByText(/Leave customerGateway out here/)).toBeVisible()
  await json.fill(JSON.stringify({ ...network, isolation: "evpn-per-project" }))
  await saveJSON.click()
  await expect(page.getByText(/First clear the box/)).toBeVisible()
  expect(await sent()).toHaveLength(2)
})

test("peer fence confirmation sends only the displayed list and shows a replacement after a conflict", async ({ page }) => {
  const path = "/admin/service/svc-proxmox-01/peer-fence"
  const proposal = { serviceId: "svc-proxmox-01", proposed: ["192.0.2.3/32"], current: ["192.0.2.2/32"], unfenced: ["192.0.2.3/32"], warnings: ["Left out a public range."] }
  const changed = { ...proposal, unfenced: ["192.0.2.4/32", "192.0.2.16/28"], proposed: ["192.0.2.4/32", "192.0.2.16/28"] }
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, {
    [`GET ${path}`]: proposal,
    [`PUT ${path}`]: { apiError: { status: 409, message: "The proposal changed.", details: { peerFence: changed } } },
  })
  await navigate(page, "/system/cloud-providers/svc-proxmox-01")
  const panel = page.getByRole("status").filter({ hasText: "Peer fence" })
  for (const text of ["may reach", "differs", "192.0.2.3/32", "192.0.2.2/32", "Left out a public range."]) await expect(panel).toContainText(text)
  const fence = page.getByRole("button", { name: "Fence these addresses" })
  await fence.click()
  await expect(panel).toContainText("The proposal changed.")
  await expect(panel).toContainText(changed.proposed.join(", "))
  expect((await calls(page, "PUT", path)).map((c) => c.body)).toEqual([{ confirmPeerBlockedCidrs: proposal.proposed }])
  await recordCalls(page, { [`GET ${path}`]: { ...changed, current: changed.proposed, unfenced: [] }, [`PUT ${path}`]: {} })
  await fence.click()
  await expect(fence).toHaveCount(0)
  expect((await calls(page, "PUT", path))[0].body).toEqual({ confirmPeerBlockedCidrs: changed.proposed })
  await page.getByRole("button", { name: "Remove peer fence" }).click()
  expect((await calls(page, "PUT", path))[1].body).toEqual({ confirmPeerBlockedCidrs: [] })
})

// The services cluster locks ArgoCD's `default` project (installer stage 50), so a Kubernetes provider must never
// fall back to it: a blank AppProject, or a stored provider without one, means the guardrail project proxcloud-k8s,
// as in kamaji.BuildApplication.
test("a new Kubernetes provider with a blank AppProject goes to proxcloud-k8s", async ({ page }) => {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page)
  await page.getByRole("button", { name: "Add provider" }).click()
  await page.getByRole("button", { name: "Kubernetes", exact: true }).click()
  await page.getByLabel("Display name").fill("Managed Kubernetes AZ1")
  await page.getByLabel(/Management-cluster kubeconfig/).fill("apiVersion: v1\nkind: Config")
  await page.getByLabel("Chart version (pinned)").fill("0.1.0")
  await page.getByLabel(/Kubernetes versions/).fill("1.35.4=9001")
  await page.getByLabel("ArgoCD AppProject").fill("")
  await page.getByRole("button", { name: "Create provider" }).click()

  await expect.poll(() => calls(page, "POST", "/admin/service")).toHaveLength(1)
  const [post] = await calls(page, "POST", "/admin/service")
  expect(post.body.config.argocd.project).toBe("proxcloud-k8s")
})

test("a stored Kubernetes provider without an AppProject saves proxcloud-k8s", async ({ page }) => {
  const svc = {
    id: "svc-k8s-01", name: "Managed Kubernetes AZ1", type: "CLOUD", status: "ACTIVE",
    config: {
      provider: "kamaji", region: "az1", regions: { az1: { name: "az1" } }, services: { kubernetes: { az1: true } },
      argocd: { namespace: "argocd", chartRepo: "ghcr.io/mutex-solutions/charts", chartName: "proxmox-kamaji-cluster", chartVersion: "0.1.0" },
      cluster: { versions: { "1.35.4": "9001" } },
    },
  }
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-k8s-01": svc, "PUT /admin/service/svc-k8s-01": svc })
  await navigate(page, "/system/cloud-providers/svc-k8s-01")
  await expect(page.getByLabel("ArgoCD AppProject")).toHaveValue("proxcloud-k8s")
  await page.getByRole("button", { name: "Save", exact: true }).click()

  await expect.poll(() => calls(page, "PUT", "/admin/service/svc-k8s-01")).toHaveLength(1)
  const [put] = await calls(page, "PUT", "/admin/service/svc-k8s-01")
  expect(put.body.config.argocd.project).toBe("proxcloud-k8s")
})

// The services sync stores what it read about the site's firewall on the provider (config.firewallEnforced). A site
// that is not enforcing is a red row on the provider's page with the reason; an enforcing site, and one no sync has
// read yet, show nothing.
test("a provider whose site firewall is not enforcing says so, with the reason", async ({ page }) => {
  const reason = "the datacenter firewall is switched off (Datacenter > Firewall > Options): no security group, address filter or tenant isolation rule is enforced"
  const svc = (firewallEnforced?: object) => ({
    id: "svc-fw", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", region: "az1", regions: { az1: { name: "az1" } }, ...(firewallEnforced ? { firewallEnforced } : {}) },
  })
  const row = page.getByRole("alert").filter({ hasText: "The firewall of this site is not enforcing" })
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()

  await recordCalls(page, { "GET /admin/service/svc-fw": svc({ ok: false, reason, at: "2026-11-30T10:00:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-fw")
  await expect(row).toContainText(reason)

  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-fw": svc({ ok: true, at: "2026-11-30T10:15:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-fw")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await expect(row).toHaveCount(0)

  await navigate(page, "/system/cloud-providers/svc-proxmox-01") // the fixture: never read
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await expect(row).toHaveCount(0)
})

// The sync stores why a RustFS store gave no size for a bucket (config.bucketSizes). A store that gives them all shows nothing.
test("a store that does not count its buckets says so and since when", async ({ page }) => {
  const reason = "The store has not counted the bucket photos yet."
  const svc = (bucketSizes?: object) => ({
    id: "svc-s3", name: "Store one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "rustfs", s3Endpoint: "https://s3.example", region: "us-east-1", regions: { az1: { name: "az1" } }, bucketSizes },
  })
  const row = page.getByRole("alert").filter({ hasText: "Bucket sizes are not measured since" })
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-s3": svc({ reason, since: "2027-01-01T08:00:00Z", at: "2027-01-01T10:00:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-s3")
  await expect(row).toContainText(reason)

  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-s3": svc() })
  await navigate(page, "/system/cloud-providers/svc-s3")
  await expect(page.getByText("RustFS (S3) connection")).toBeVisible()
  await expect(row).toHaveCount(0)
})

// #1167: the sync stores whether a network change would be refused (config.networkChanges). Paused is a red row with
// the reason and what to run; a site where changes go through shows nothing.
test("a provider whose network changes are paused says why and what to run", async ({ page }) => {
  const reason = 'Proxmox reports "error plat140" on node pve1: a leg added by hand. Run the node leg command on that node (Managed services, step 3)'
  const svc = (networkChanges: object) => ({
    id: "svc-net", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", region: "az1", regions: { az1: { name: "az1" } }, networkChanges },
  })
  const row = page.getByRole("alert").filter({ hasText: "Network changes are paused on this site" })
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-net": svc({ ok: false, reason, at: "2026-12-22T10:00:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-net")
  await expect(row).toContainText(reason)
  await expect(row).toContainText('applyGuard: "off"')

  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-net": svc({ ok: true, at: "2026-12-22T10:15:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-net")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await expect(row).toHaveCount(0)
})

// #1167: after a network apply the state sync looks whether tenant clusters' workers still reach their API servers
// (config.tenantPath). Lost is a red row with what to run; a path that works shows nothing.
test("a provider whose tenants lost the platform after a network change says what to run", async ({ page }) => {
  const reason = "after the network change of 2026-12-24 10:00 UTC the workers of tenant clusters on node pve1 stopped reporting to their API servers. Run the node leg command on that node (Managed services, step 3)"
  const svc = (tenantPath: object) => ({
    id: "svc-path", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", region: "az1", regions: { az1: { name: "az1" } }, tenantPath },
  })
  const row = page.getByRole("alert").filter({ hasText: "Tenants may be cut off from the platform" })
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-path": svc({ ok: false, nodes: ["pve1"], reason, at: "2026-12-24T10:02:15Z" }) })
  await navigate(page, "/system/cloud-providers/svc-path")
  await expect(row).toContainText(reason)

  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-path": svc({ ok: true, at: "2026-12-24T10:09:15Z" }) })
  await navigate(page, "/system/cloud-providers/svc-path")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await expect(row).toHaveCount(0)
})

// A rule of the product's that names an IP set that is gone is skipped by Proxmox alone: the site still enforces, so
// it is a note on the provider's page, not the red row.
test("a provider whose firewall skips a rule of the product says which, as a note", async ({ page }) => {
  const warning = "rule 1 of the security group g1abc names the IP set g1abc-m, which the cluster does not hold: Proxmox skips that rule"
  const svc = (firewallEnforced: object) => ({
    id: "svc-fw", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", region: "az1", regions: { az1: { name: "az1" } }, firewallEnforced },
  })
  const note = page.getByRole("status").filter({ hasText: "Proxmox skips a rule of this product" })
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()

  await recordCalls(page, { "GET /admin/service/svc-fw": svc({ ok: true, warning, at: "2026-11-30T10:00:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-fw")
  await expect(note).toContainText(warning)
  await expect(page.getByRole("alert").filter({ hasText: "The firewall of this site is not enforcing" })).toHaveCount(0)

  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-fw": svc({ ok: true, at: "2026-11-30T10:15:00Z" }) })
  await navigate(page, "/system/cloud-providers/svc-fw")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await expect(note).toHaveCount(0)
})

// A copy that was cut off leaves a VM that only root can remove: the page names it with the commands.
test("a provider names the unfinished VM of an interrupted copy", async ({ page }) => {
  const unfinishedClones = "VM 119 (donor) on node pve1: qm unlock 119, then qm destroy 119"
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-fw": {
    id: "svc-fw", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", region: "az1", regions: { az1: { name: "az1" } }, firewallEnforced: { ok: true, unfinishedClones, at: "2027-01-02T10:00:00Z" } },
  } })
  await navigate(page, "/system/cloud-providers/svc-fw")
  await expect(page.getByRole("status").filter({ hasText: "A copy was interrupted" })).toContainText(unfinishedClones)
})

// Spike V8: the size of the site's shared firewall file, not one project's limits, decides how fast a firewall change
// is enforced. The Quota tab shows it, and warns above the line the API sends.
test("the Quota tab shows the firewall file's size", async ({ page }) => {
  await page.goto("/system/cloud-providers/svc-proxmox-01")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await page.getByRole("tab", { name: "Quota" }).click()
  await expect(page.getByText(/The shared firewall file of this site holds/)).toContainText("1,240 rules and set entries")
  await expect(page.getByRole("alert").filter({ hasText: "firewall change" })).toHaveCount(0)
})

test("the Quota tab warns when the firewall file is above the line", async ({ page }) => {
  await page.goto("/system/cloud-providers/svc-proxmox-01")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-proxmox-01/firewall-size": { lines: 6200, warnAbove: 5000 } })
  await page.getByRole("tab", { name: "Quota" }).click()
  await expect(page.getByText(/The shared firewall file of this site holds/)).toContainText("6,200 rules and set entries")
  await expect(page.getByRole("alert").filter({ hasText: "Above 5,000 a firewall change" })).toBeVisible()
})

// Test connection of a PowerDNS provider: a row for each check, and the reason when the API cannot be used at all.
test("a PowerDNS provider is tested with its stored key, name servers included", async ({ page }) => {
  const svc = { id: "svc-dns", name: "DNS", type: "CLOUD", status: "PUBLIC", config: { provider: "powerdns", apiUrl: "http://dns.example:8081", nameservers: ["ns1.example.net", "ns2.example.net"], region: "az1" } }
  const checks = [
    { id: "api", status: "ok", message: "PowerDNS 4.9.18 answers and accepts the key." },
    { id: "name-server:ns1.example.net", status: "ok", message: "ns1.example.net answers for example.org. with serial 2026122501." },
    { id: "name-server:ns2.example.net", status: "fail", message: "ns2.example.net does not serve example.org." },
  ]
  const open = async (answer: unknown) => {
    await page.goto("/system/cloud-providers")
    await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
    await recordCalls(page, { "GET /admin/service/svc-dns": svc, "POST /admin/service/svc-dns/test-dns": answer })
    await navigate(page, "/system/cloud-providers/svc-dns")
    await page.getByRole("button", { name: "Test connection" }).click()
  }
  await open({ version: "4.9.18", checks })
  const rows = page.getByRole("list", { name: "Connection checks" }).getByRole("listitem")
  await expect(rows).toHaveCount(3)
  await expect(rows.nth(2)).toContainText("ns2.example.net does not serve example.org.")
  expect(await calls(page, "POST", "/admin/service/svc-dns/test-dns")).toHaveLength(1)

  await open({ apiError: { status: 400, message: "PowerDNS check failed: the server refuses the API key (HTTP 401)" } })
  await expect(page.getByRole("alert").filter({ hasText: "refuses the API key" })).toBeVisible()
  await expect(rows).toHaveCount(0)
})

// A provider of zones at Cloudflare shows the site zone and the domain that holds it.
test("a provider of zones at Cloudflare shows its site zone", async ({ page }) => {
  const config = { provider: "dns-hosted", region: "az1", siteZone: "apps.example.net", credentialId: "cred-1", siteDomain: { zoneId: "z1", name: "example.net" } }
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/service/svc-hosted": { id: "svc-hosted", name: "Cloudflare", type: "CLOUD", status: "PUBLIC", config } })
  await navigate(page, "/system/cloud-providers/svc-hosted")
  await expect(page.getByText("apps.example.net", { exact: true })).toBeVisible()
  await expect(page.getByText("example.net", { exact: true })).toBeVisible()
  await expect(page.getByText(/Unknown provider type/)).toHaveCount(0)
})

test("server imports are opt-in, separately from ordinary servers", async ({ page }) => {
  await page.goto("/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("tab", { name: "New resources" }).click()
  const files = page.locator("#offer-server-import")
  await expect(files).not.toBeChecked()
  await files.click()
  await expect(files).toBeChecked()
  await expect(page.locator("#offer-compute")).toBeChecked()
  page.once("dialog", (dialog) => dialog.accept())
  await files.click()
  await expect(files).not.toBeChecked()
})

test("HTTP routing is a separate Proxmox opt-in that survives a provider refresh", async ({ page }) => {
  const path = "/admin/service/svc-proxmox-01"
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page)
  await navigate(page, "/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("tab", { name: "New resources" }).click()
  const routing = page.getByRole("switch", { name: "HTTP routing and cookie sessions" })
  const reads = () => calls(page, "GET", path)
  await expect(routing).not.toBeChecked()
  expect((await reads())[0].response.config).not.toHaveProperty("lbHttpRouting")

  await routing.click()
  await expect(routing).toBeChecked()
  await expect.poll(async () => (await reads()).at(-1)?.response?.config.lbHttpRouting).toBe(true)
  await expect(page.getByRole("switch", { name: "Load balancers", exact: true })).toBeChecked()

  page.once("dialog", (dialog) => dialog.accept())
  await routing.click()
  await expect(routing).not.toBeChecked()
  await expect.poll(async () => (await reads()).at(-1)?.response?.config.lbHttpRouting).toBe(false)
  expect((await calls(page, "PUT", `${path}/offer`)).map((call) => call.body)).toEqual([
    { service: "load-balancer-http", offered: true },
    { service: "load-balancer-http", offered: false },
  ])

  await navigate(page, "/system/cloud-providers/svc-ceph-01")
  await expect(page.getByRole("heading", { name: "Ceph Object Store" })).toBeVisible()
  await page.getByRole("tab", { name: "New resources" }).click()
  await expect(page.getByRole("switch", { name: "Buckets" })).toBeChecked()
  await expect(routing).toHaveCount(0)
})
