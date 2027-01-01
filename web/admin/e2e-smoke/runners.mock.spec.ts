// The operator page of GitHub runners: each state of a site names its next step, the App is registered for runners, a draft
// is a proposal that goes away with a change, and an operator who may only read gets no way to change anything.
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const FLEET = "GET /admin/runners/fleet", APPS = "GET /admin/integrations/type/GitHubApp"
const DRAFT = "/admin/runners/site-draft", PREPARE = "/admin/runners/prepare", id = "svc-proxmox-01"
const empty = { pools: [], nodesByService: {}, live: 0, sites: {} }
const app = { id: "github-app-runners", thirdParty: "GitHubApp", config: { purpose: "runners", appId: 7, clientId: "Iv1", slug: "example-runners" } }

async function open(page: Page, overrides: Record<string, unknown>) {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("heading", { level: 1 }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  await recordCalls(page, overrides)
  await navigate(page, "/system/runners")
}
const next = (page: Page) => page.getByRole("status").filter({ hasText: "Next step:" })

async function fillNetwork(page: Page) {
  await page.getByLabel("Provider", { exact: true }).selectOption(id)
  await page.getByLabel("Nodes", { exact: true }).fill("pve1, pve2 pve1")
  await page.getByLabel("Network", { exact: true }).fill("10.35.2.0/24")
  await page.getByLabel("Gateway", { exact: true }).fill("10.35.2.1")
}
const network = { serviceId: id, nodes: ["pve1", "pve2"], cidr: "10.35.2.0/24", gateway: "10.35.2.1" }

test("an unconfigured site starts with the App, registered for runners", async ({ page }) => {
  await open(page, { [FLEET]: empty, [APPS]: [{ ...app, id: "github-app-builds", config: { purpose: "builds", slug: "example-builds" } }] })
  await expect(next(page)).toContainText("Register the GitHub App for runners")
  await expect(page.getByText("example-builds")).toHaveCount(0) // the App of another purpose does not count
  await page.getByRole("button", { name: "Register the App" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByLabel("Purpose")).toContainText("Runners")
  const save = dialog.getByRole("button", { name: "Install" })
  await dialog.getByLabel("App ID").fill("7")
  await dialog.getByLabel("Client ID").fill("Iv1.example")
  await dialog.getByLabel("App slug").fill("example-runners")
  await dialog.getByLabel("Client secret").fill("fixture-secret")
  await expect(save).toBeDisabled()
  await dialog.getByLabel("Private key (PEM)").fill("fixture-key")
  await save.click()
  await expect(dialog).toHaveCount(0)
  expect((await calls(page, "POST", "/admin/integrations")).map((c) => c.body)).toEqual([{
    thirdParty: "GitHubApp", name: "GitHubApp", config: { purpose: "runners", appId: 7, clientId: "Iv1.example", slug: "example-runners" },
    secret: { clientSecret: "fixture-secret", privateKey: "fixture-key" },
  }])
  await expect.poll(async () => (await calls(page, "GET", APPS.slice(4))).length).toBeGreaterThan(1)
  await expect(page.locator("body")).not.toContainText("fixture-")
})

test("the network is prepared only after a confirmation", async ({ page }) => {
  await open(page, { [FLEET]: empty, [APPS]: [app] })
  await expect(next(page)).toContainText("Prepare its network")
  await fillNetwork(page)
  const prepare = page.getByRole("button", { name: "Prepare the network" })
  page.once("dialog", (d) => void d.dismiss())
  await prepare.click()
  expect(await calls(page, "POST", PREPARE)).toEqual([])
  page.once("dialog", (d) => void d.accept())
  await prepare.click()
  await expect(page.getByText("Ready on every node: pool proxcloud-runners")).toBeVisible()
  expect((await calls(page, "POST", PREPARE)).map((c) => c.body)).toEqual([network])
})

test("a site that waits for its image and cases says so in the order of the work", async ({ page }) => {
  await open(page, { [FLEET]: empty, [APPS]: [app], [`POST ${DRAFT}`]: { problems: [
    { check: "case", message: "S4: it is missing" }, { check: "later-check", message: "A check this page does not know" },
    { check: "image", message: "node pve1 has no published runner image" },
  ] } })
  await fillNetwork(page)
  await page.getByRole("button", { name: "Check and draft" }).click()
  const missing = page.getByRole("region", { name: "What is missing" })
  await expect(missing.getByRole("status")).toHaveText("Next step: Bring in the runner image.")
  await expect(missing.getByRole("heading")).toHaveText(["Bring in the runner image", "Complete the cases"])
  await expect(missing.getByRole("listitem")).toHaveText(["node pve1 has no published runner image", "S4: it is missing", "A check this page does not know"])
  await expect(missing.getByRole("link", { name: "Open Template updates" })).toBeVisible()
  await expect(page.getByRole("button", { name: /^Copy / })).toHaveCount(0)
})

test("a complete draft is a proposal, and a change of a value takes it away", async ({ page }) => {
  const commitment = `sha256:${"a".repeat(64)}`
  await open(page, { [FLEET]: empty, [APPS]: [app], [`POST ${DRAFT}`]: { problems: [], commitment, siteFile: { Schema: 1, Sites: [{ Service: id }] } } })
  await fillNetwork(page)
  await page.getByLabel("DNS server").fill("9.9.9.9")
  await page.getByLabel("Networks a job must not reach").fill("198.51.100.0/24, 203.0.113.0/24")
  await page.getByLabel("GitHub organizations").fill("example-org")
  await page.getByLabel("Where the results are kept").fill("qualification/2027-01")
  await page.getByLabel("Result of S0", { exact: true }).selectOption("pass")
  await page.getByLabel("S0 measured on").fill("2026-12-01")
  await expect(page.getByLabel("S0 valid until")).toHaveValue("2027-03-01")
  await page.getByLabel("Result of S4", { exact: true }).selectOption("trial")
  await page.getByLabel("S4 measured on", { exact: true }).fill("2026-12-20")
  await page.getByLabel("Reference of S4", { exact: true }).fill("review/s4")
  await page.getByRole("button", { name: "Check and draft" }).click()
  const record = page.getByRole("region", { name: "Site record" })
  await expect(record).toContainText("The site is not admitted yet")
  await expect(record.getByLabel("commitment", { exact: true })).toHaveText(commitment)
  await expect(record.getByRole("button", { name: "Copy site file" })).toBeVisible()
  expect((await calls(page, "POST", DRAFT)).map((c) => c.body)).toEqual([{
    ...network, resolver: "9.9.9.9", deny: ["198.51.100.0/24", "203.0.113.0/24"], organizations: ["example-org"], poolLimit: 4, siteLimit: 8, maxCreating: 1,
    cases: [
      { id: "S0", result: "pass", reviewRef: "qualification/2027-01", measuredAt: "2026-12-01T00:00:00Z", validUntil: "2027-03-01T00:00:00Z" },
      { id: "S4", result: "trial", reviewRef: "review/s4", measuredAt: "2026-12-20T00:00:00Z", validUntil: "2027-01-03T00:00:00Z" },
    ],
  }])
  await page.getByLabel("Most VMs on the site").fill("9")
  await expect(record).toHaveCount(0)
})

const approved = {
  live: 3, nodesByService: { [id]: { pve1: 2, pve2: 1 } }, sites: { [id]: { evidence: "trial", trialUntil: "2099-01-14T00:00:00Z" } },
  pools: [
    { id: "p1", name: "linux-build", projectId: "prj-0001", serviceId: id, state: "ACTIVE", minIdle: 1, max: 4, assignedWaiting: 2, counts: { BUSY: 2, IDLE: 1 }, bootFailures: 0, drainReason: "" },
    { id: "p2", name: "linux-test", projectId: "prj-0002", serviceId: id, state: "DRAINING", minIdle: 0, max: 2, assignedWaiting: 0, counts: null, bootFailures: 3, drainReason: "github_public_group" },
  ],
}

test("an approved site shows its trial, its pools and the failed boots", async ({ page }) => {
  await open(page, { [FLEET]: approved, [APPS]: [app] })
  const site = page.getByRole("row", { name: /Helium Proxmox On trial/ })
  await expect(site).toContainText("pve1: 2, pve2: 1")
  await expect(page.getByRole("row", { name: /linux-build/ })).toContainText("2 busy, 1 idle")
  const failed = page.getByRole("row", { name: /linux-test/ })
  await expect(failed).toContainText("3 in a row. New VMs are delayed.")
  await expect(failed).toContainText("The runner group allows public repositories.")
  await expect(next(page)).toHaveCount(0)
})

const held = { ...approved, unproven: [{ id: "slot-1", poolId: "p1", serviceId: id, node: "pve2", vmid: 9007, name: "pc-runner-slot-1", since: "2026-12-20T10:00:00Z" }] }

test("a held slot is released only after a confirmation that names its VM and node", async ({ page }) => {
  await open(page, { [FLEET]: held, [APPS]: [app], "DELETE /admin/runners/slots/slot-1": {} })
  await expect(page.getByRole("row", { name: /pc-runner-slot-1/ })).toContainText("9007")
  const release = page.getByRole("button", { name: "Release pc-runner-slot-1" }), path = "/admin/runners/slots/slot-1"
  page.once("dialog", (d) => void d.dismiss())
  await release.click()
  expect(await calls(page, "DELETE", path)).toEqual([])
  const asked: string[] = []
  page.once("dialog", (d) => { asked.push(d.message()); void d.accept() })
  const reads = (await calls(page, "GET", FLEET.slice(4))).length
  await release.click()
  await expect.poll(async () => (await calls(page, "DELETE", path)).length).toBe(1)
  expect(asked[0]).toContain("pve2 has no VM with this name")
  await expect.poll(async () => (await calls(page, "GET", FLEET.slice(4))).length).toBeGreaterThan(reads)
})

test("without the manage permissions the page only shows", async ({ page }) => {
  await page.route("**/src/mocks/fixtures/dashboard.ts*", async (r) => {
    const response = await r.fetch()
    await r.fulfill({ response, body: `${await response.text()}\nadminMe.permissions = ["admin:service:*", "admin:cloud_resource:read", "admin:integration:read"]\n` })
  })
  await open(page, { [FLEET]: held, [APPS]: [] })
  await expect(page.getByRole("row", { name: /linux-build/ })).toBeVisible()
  await expect(page.getByText("To prepare or check a site you need")).toBeVisible()
  await expect(page.getByText("Not registered.")).toBeVisible()
  await expect(page.getByRole("row", { name: /pc-runner-slot-1/ })).toBeVisible()
  for (const name of ["Release pc-runner-slot-1", "Register the App", "Prepare the network", "Check and draft the record"]) await expect(page.getByRole("button", { name })).toHaveCount(0)
})

test("the integrations page registers a second App and asks for both secrets on a change", async ({ page }) => {
  await open(page, {})
  await recordCalls(page, { "GET /admin/integrations": [{ ...app, name: "GitHub App (runners)" }] })
  await navigate(page, "/system/integrations")
  await page.getByRole("tabpanel").getByRole("button", { name: /GitHubApp/ }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("heading")).toHaveText("Set up GitHubApp")
  await dialog.getByLabel("Purpose").click()
  await page.getByRole("option", { name: /^Coding agents/ }).click()
  await expect(dialog.getByLabel("Purpose")).toContainText("Coding agents")
  await dialog.getByRole("button", { name: "Cancel" }).click()

  await page.getByRole("button", { name: "Actions for GitHub App (runners)" }).click()
  await page.getByRole("menuitem", { name: "Edit" }).click()
  await expect(dialog.getByLabel("Purpose")).toBeDisabled()
  await expect(dialog.getByLabel("App slug")).toHaveValue("example-runners")
  await expect(dialog.getByRole("button", { name: "Save changes" })).toBeDisabled()
  await dialog.getByLabel("Client secret").fill("new")
  await dialog.getByLabel("Private key (PEM)").fill("new")
  await dialog.getByRole("button", { name: "Save changes" }).click()
  await expect.poll(async () => (await calls(page, "PUT", `/admin/integrations/${app.id}`)).map((c) => c.body.config)).toEqual([app.config])
})
