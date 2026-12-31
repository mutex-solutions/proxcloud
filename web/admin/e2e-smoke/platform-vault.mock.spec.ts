// The section Managed Vault of managed services, against the mock API (src/mocks/handlers/platform.ts, which refuses what
// the API refuses). The preset "vault" is a platform whose release pins the Vault chart.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

test.describe.configure({ timeout: 120_000 })
const ID = "pi-00000001"
const KEY = { name: "recipient.asc", mimeType: "text/plain", buffer: Buffer.from("-----BEGIN PGP PUBLIC KEY BLOCK-----\nmock\n") }
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const form = (page: Page, name: string) => page.getByRole("form", { name, exact: true })
const status = (page: Page) => page.getByLabel("Vault status", { exact: true })
const sent = async (page: Page, step: string) => (await calls(page, "POST", new RegExp(`/vault/${step}$`))).map((c) => c.body)

// phase: skip the onboarding. rows: what the API keeps outside the installation.
const NATIVE = { publicAddress: "10.90.0.146", portalAddress: "192.0.2.11", portalHost: "vault-portal.example.org", publicCertificateSecret: `bao-${ID}-public-tls`, edgeClientTrustSecret: "vault-edge-client-ca", tlsSecret: "vault-edge-tls-1" }
async function open(page: Page, state: { preset?: string; phase?: string; rows?: object; native?: object; tls?: object; replicas?: number; hosts?: number; published?: boolean } = {}, overrides: Record<string, unknown> = {}) {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await expect(async () => { // a cold dev server can lose a module and leave the page blank
    await page.goto(`/dashboard?mock-platform=${state.preset ?? "vault"}`)
    await page.getByRole("link", { name: "Managed services", exact: true }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 60_000 })
  await page.evaluate(async (st) => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const row = mockPlatform.installations[0]
    if (st.hosts) Object.assign(row.spec.clusters[0].nodeGroups.find((g: { name: string }) => g.name === "system"), { nodes: ["pve1", "pve2", "pve3"].slice(0, st.hosts), count: 3 })
    if (!st.phase) return
    row.spec.vault = { enabled: true, host: "vault.example.org", address: "10.90.0.145", replicas: st.replicas ?? 1, sizeGiB: 16, snapshotBudgetGiB: 128, ...(st.native ? { native: st.native } : {}), ...(st.tls ? { tls: st.tls } : {}) }
    row.status.vault = { sealId: "5e".repeat(16), onboarding: { operation: "11111111-1111-4111-8111-111111111111", namespaceUid: "22222222-2222-4222-8222-222222222222", phase: st.phase, ...(st.replicas ? { replicas: st.replicas } : {}) } }
    if (st.published) row.status.providers.vault = "svc-vault-01"
    mockPlatform.vaults[row.id] = st.rows ?? {}
  }, state)
  await recordCalls(page, overrides)
  await navigate(page, "/platform")
  await expect(button(page, "Remove managed services")).toBeVisible()
  await expect.poll(async () => { // the page reads the installation once more when it has read the last run
    const got = await calls(page, "GET", /./), list = got.findLastIndex((c) => c.path === "/admin/platform/installations")
    return !!got[list]?.response && list > got.findIndex((c) => c.path.includes("/runs/"))
  }).toBe(true)
}
// Keyboard only: the phrase is typed and Enter sends it.
async function confirm(page: Page, step: string, phrase: string) {
  const input = form(page, step).getByLabel(`Type ${phrase} to confirm`)
  await input.fill(phrase)
  await input.press("Enter")
}
const expectAccessible = async (page: Page) => {
  await expect(page.locator("[data-sonner-toast]")).toHaveCount(0, { timeout: 10_000 })
  const found = await new AxeBuilder({ page }).include("section[aria-label='Managed Vault']").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
  expect(found.violations.map((v) => ({ id: v.id, nodes: v.nodes.map((n) => n.target) }))).toEqual([])
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0)
}
const CONFIRMED = { custody: { recipient: "AA".repeat(20), kitSha256: "ab".repeat(32), confirmedAt: "2026-12-30T10:00:00Z" } }

test("a release without a Vault chart: the section says why it cannot start and asks nothing", async ({ page }) => {
  await open(page, { preset: "ready" })
  const needs = page.getByRole("list", { name: "What Managed Vault needs" })
  await expect(needs).toContainText("Release 0.7.0, which this platform runs, does not include Managed Vault.")
  await expect(needs).toContainText("The managed object store holds the backups of Vault.")
  await expect(button(page, "Prepare the namespace")).toHaveCount(0)
  expect(await calls(page, "GET", /\/vault$/)).toHaveLength(0)
})

test("from the preparation to the export", async ({ page }) => {
  await open(page)
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(status(page)).toContainText("Not prepared")
  await confirm(page, "Prepare the namespace", `PREPARE FRESH VAULT ${ID}`)
  await expect(page.getByText("A DNS name of its own, such as vault.example.org.")).toBeVisible()
  expect(await sent(page, "prepare")).toHaveLength(0)

  const setup = form(page, "Prepare the namespace")
  await setup.getByLabel("Vault name").fill("vault.example.org")
  await setup.getByLabel("Private address", { exact: true }).fill("10.90.0.141") // the S3 gateway's
  await setup.getByLabel("Portal addresses").fill("192.0.2.10")
  await setup.getByLabel("Snapshot budget (GiB)").fill("90")
  await expect(setup.getByText("At least 96 GiB (six copies) and at most the internal store's 256 GiB.")).toBeVisible()
  await expect(button(page, "Prepare the namespace")).toBeDisabled()
  await setup.getByLabel("Snapshot budget (GiB)").fill("128")
  await setup.getByLabel("Private address", { exact: true }).fill("10.90.0.145")
  await setup.getByRole("checkbox", { name: /workload edge/ }).check()
  await setup.getByLabel("Public address").fill("10.90.0.146")
  await setup.getByLabel("Address of the portal listener").fill("192.0.2.11")
  await setup.getByLabel("Name of the portal listener").fill("vault-portal.example.org")
  await setup.getByLabel("Edge client CA Secret").fill("vault-edge-client-ca")
  await expectAccessible(page)
  await confirm(page, "Prepare the namespace", `PREPARE FRESH VAULT ${ID}`)
  await expect(status(page)).toContainText("Namespace prepared")
  const [{ rev, ...prepared }] = await sent(page, "prepare")
  expect(prepared).toEqual({ confirm: `PREPARE FRESH VAULT ${ID}`, vault: {
    enabled: true, host: "vault.example.org", address: "10.90.0.145", portalSources: ["192.0.2.10/32"], replicas: 1, sizeGiB: 16, snapshotBudgetGiB: 128, tls: { mode: "upload" },
    native: { publicAddress: "10.90.0.146", portalAddress: "192.0.2.11", portalHost: "vault-portal.example.org", publicCertificateSecret: `bao-${ID}-public-tls`, edgeClientTrustSecret: "vault-edge-client-ca", tlsSecret: "vault-edge-tls-1" },
  } })

  // Without its certificate the claim is refused, and nothing goes on before a new read.
  await confirm(page, "Prepare the disk claim", `PREPARE RAFT CLAIM ${ID}`)
  await expect(page.getByText("Prepare the disk claim: not confirmed")).toBeVisible()
  await expect(button(page, "Prepare the disk claim")).toBeDisabled()
  await button(page, "Read the status again").click()
  await expect(button(page, "Read the status again")).toHaveCount(0)
  await page.getByText("Upload the public certificate").click()
  await page.getByLabel("Certificate chain (PEM)").last().fill("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----")
  await page.getByLabel("Private key (PEM, no passphrase)").last().fill("-----BEGIN PRIVATE KEY-----\nMIIB\n-----END PRIVATE KEY-----")
  await button(page, "Upload certificate").last().click()
  await expect(page.getByText(/^Stored: vault\.example\.org, valid until/)).toBeVisible()
  await confirm(page, "Prepare the disk claim", `PREPARE RAFT CLAIM ${ID}`)
  await expect(status(page)).toContainText("Disk claim prepared")
  expect((await sent(page, "prepare-claim")).at(-1)).toEqual({ rev: rev + 1, operation: "11111111-1111-4111-8111-111111111111", namespaceUid: "22222222-2222-4222-8222-222222222222",
    confirm: `PREPARE RAFT CLAIM ${ID} 11111111-1111-4111-8111-111111111111` })

  // The page looks again by itself while the cluster works, and stops where only the operator can go on.
  await button(page, "Start the voter").click()
  await expect(page.getByText("The voter's pod is not ready yet.")).toBeVisible()
  await expect(page.getByText(/Waiting for the independent continuity storage/)).toBeVisible({ timeout: 20_000 })
  await button(page, "Continue").click()
  await expect(status(page)).toContainText("Recovery kit needed")
  expect(await sent(page, "continue")).toHaveLength(3)

  const kit = form(page, "Download the recovery kit")
  await kit.getByLabel("Your OpenPGP public key (armored file)").setInputFiles(KEY)
  await kit.getByLabel("Its full fingerprint").fill("AAAA BBBB")
  const file = page.waitForEvent("download")
  await button(page, "Download the recovery kit").click()
  expect((await file).suggestedFilename()).toBe(`vault-recovery-kit-${ID}.pgp`)
  await expect(status(page)).toContainText("Recovery kit not confirmed")
  expect(await sent(page, "custody")).toEqual([{ recipient: KEY.buffer.toString(), fingerprint: "AAAA BBBB" }])

  // The file is lost: a second kit needs its own phrase.
  await page.getByText("The file is lost").click()
  const again = form(page, "Replace the recovery kit")
  await again.getByLabel("Your OpenPGP public key (armored file)").setInputFiles(KEY)
  await again.getByLabel("Its full fingerprint").fill("AAAABBBB")
  await button(page, "Replace the recovery kit").click()
  expect(await sent(page, "custody")).toHaveLength(1)
  await again.getByLabel(`Type REPLACE RECOVERY KIT ${ID} to confirm`).fill(`REPLACE RECOVERY KIT ${ID}`)
  await button(page, "Replace the recovery kit").click()
  await expect.poll(async () => (await sent(page, "custody")).at(-1).confirm).toBe(`REPLACE RECOVERY KIT ${ID}`)
  await expect(page.getByText(/^Recovery kit downloaded/)).toBeVisible()

  // The answer is in no cache of the page and gone from its input at once.
  await page.getByLabel("Challenge from the kit").fill("mock-challenge")
  await page.getByLabel("Challenge from the kit").press("Enter")
  await expect(status(page)).toContainText("First snapshot needed")
  expect(await page.content()).not.toContain("mock-challenge")

  await button(page, "Take a snapshot now").click()
  await expect(page.getByLabel("Vault backup")).toContainText("a snapshot is running")
  await expect(status(page)).toContainText("Ready to publish", { timeout: 20_000 })
  await expect(page.getByLabel("Vault backup")).toContainText("A restore now would lose what changed in Vault since")

  const edge = form(page, "Enroll the workload edge")
  await expect(edge.getByLabel("Name for the edge bundle")).toHaveValue("vault-edge-tls-1")
  await confirm(page, "Enroll the workload edge", `ENROLL VAULT EDGE ${ID}`)
  await expect(page.getByText(/Enroll again with the same name vault-edge-tls-1/)).toBeVisible()
  await confirm(page, "Enroll the workload edge", `ENROLL VAULT EDGE ${ID}`)
  await expect(status(page)).toContainText("Enrolled with vault-edge-tls-1")

  // The browser console comes with a new bundle, and stays when a retry does not name it.
  const renew = form(page, "Renew the workload edge")
  await renew.getByRole("checkbox", { name: /browser console of OpenBao/ }).check()
  await renew.getByLabel("Name for the edge bundle").fill("vault-edge-tls-2")
  await confirm(page, "Renew the workload edge", `ENROLL VAULT EDGE ${ID}`)
  await expect(page.getByText(/Enroll again with the same name vault-edge-tls-2/)).toBeVisible()
  await expect(form(page, "Enroll the workload edge").getByRole("checkbox", { name: /browser console of OpenBao/ })).toBeChecked()
  await confirm(page, "Enroll the workload edge", `ENROLL VAULT EDGE ${ID}`)
  await expect(page.getByText(/Customers can open the browser console after the next restart of the voters/)).toBeVisible()
  await expect(status(page)).toContainText("Enrolled with vault-edge-tls-2, with the browser console")
  expect((await sent(page, "enroll-native")).map((b) => (b as { ui?: boolean }).ui)).toEqual([undefined, undefined, true, undefined])

  await confirm(page, "Publish", `PUBLISH ${ID}`)
  await expect(page.getByText("Published as a private provider. No project has it yet.")).toBeVisible()
  await expect(page.getByText("Abandon this Vault")).toHaveCount(0)
  await expect(page.getByRole("heading", { name: "Managed Vault pricing" })).toBeVisible()
  await expect(page.getByText("PROXCLOUD_VAULT_METERING_ENABLED=true")).toBeVisible()

  await expect(page.getByText("0 of 2 projects of this location have it.")).toBeVisible()
  await page.getByLabel("Project", { exact: true }).selectOption({ label: "acme-staging (prj-0002)" })
  await confirm(page, "Attach to the project", `ATTACH ${ID}`)
  await expect(page.getByText("acme-staging can now enable Managed Vault.")).toBeVisible()
  await expect(page.getByText("1 of 2 projects of this location have it.")).toBeVisible()
  const [{ rev: _rev, ...attached }] = await sent(page, "attach")
  expect(attached).toEqual({ confirm: `ATTACH ${ID} TO prj-0002`, projectId: "prj-0002", organizationId: "org-0001" })

  const bundle = page.waitForEvent("download")
  await button(page, "Export the last backup").click()
  expect((await bundle).suggestedFilename()).toMatch(new RegExp(`^vault-export-${ID}-\\d{8}T\\d{6}Z\\.tar$`))
  await expect(page.getByLabel("Vault backup")).toContainText("cd".repeat(32))
  await expectAccessible(page)
})

test("a revision that moved on: nothing more starts before the status is read again", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", rows: { ...CONFIRMED, lastGood: "2026-12-30T12:00:00Z" } })
  await expect(status(page)).toContainText("Ready to publish")
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    mockPlatform.installations[0].rev++ // somebody else saved
  })
  await confirm(page, "Publish", `PUBLISH ${ID}`)
  await expect(page.getByText("The installation has changed: read it again and use its current rev.")).toBeVisible()
  for (const name of ["Publish", "Take a snapshot now", "Export the last backup"]) await expect(button(page, name)).toBeDisabled()
  await button(page, "Read the status again").click()
  await confirm(page, "Publish", `PUBLISH ${ID}`)
  await expect(status(page)).toContainText("Published")
})

test("an export that breaks off: no file, no receipt, and a new read before the next try", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", published: true, rows: { ...CONFIRMED, lastGood: "2026-12-30T12:00:00Z" } },
    { [`GET /admin/platform/installations/${ID}/vault/export`]: { apiError: { status: 409, message: "Nothing was exported. Read the Vault status, then try again." } } })
  await button(page, "Export the last backup").click()
  await expect(page.getByText("Export: not confirmed")).toBeVisible()
  await expect(page.getByLabel("Vault backup")).toContainText("Last exportNone")
  await expect(button(page, "Export the last backup")).toBeDisabled()
  await button(page, "Read the status again").click()
  await expect(button(page, "Export the last backup")).toBeEnabled()
})

test("the typed challenge is gone after leaving the page", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", rows: { custody: { recipient: "AA", kitSha256: "ab", issuedAt: "2026-12-30T10:00:00Z", expiresAt: "2026-12-31T10:00:00Z" } } })
  await page.getByLabel("Challenge from the kit").fill("mock-challenge")
  await navigate(page, "/dashboard")
  await expect(page.getByLabel("Challenge from the kit")).toHaveCount(0)
  await navigate(page, "/platform")
  await expect(page.getByLabel("Challenge from the kit")).toHaveValue("")
})

test("an operator who may only read sees the state and starts nothing", async ({ page }) => {
  await page.route("**/src/mocks/fixtures/dashboard.ts*", async (route) => {
    const resp = await route.fetch()
    await route.fulfill({ response: resp, body: (await resp.text()).replace('permissions: ["admin:*"]', 'permissions: ["admin:service:read"]') })
  })
  await open(page, { phase: "awaiting_custody", published: true, rows: { ...CONFIRMED, lastGood: "2026-12-30T12:00:00Z" } })
  await expect(status(page)).toContainText("Published")
  for (const name of ["Take a snapshot now", "Export the last backup"]) await expect(button(page, name)).toBeDisabled()
  await expect(page.getByText("Attaching needs the permissions admin:project:read and admin:project:update.")).toBeVisible()
  await expect(page.getByText("Restore a snapshot")).toHaveCount(0)
  await page.getByText("Take this Vault out of service", { exact: true }).click()
  await expect(form(page, "Take out of service").getByRole("textbox")).toBeDisabled()
})

const LAST_GOOD = "2026-12-30T12:00:00.123456Z"

test("three voters from the preparation to the publication, and a restart that waits", async ({ page }) => {
  await open(page, { hosts: 2 })
  const setup = form(page, "Prepare the namespace")
  await setup.getByLabel("Voters").selectOption("3")
  await setup.getByLabel("Vault name").fill("vault.example.org")
  await setup.getByLabel("Private address", { exact: true }).fill("10.90.0.145")
  await setup.getByLabel("Portal addresses").fill("192.0.2.10")
  await setup.getByLabel("Snapshot budget (GiB)").fill("128")
  await confirm(page, "Prepare the namespace", `PREPARE FRESH VAULT ${ID}`)
  await expect(setup.getByText(/^Three voters need three machines in the group system/)).toBeVisible()
  expect(await sent(page, "prepare")).toHaveLength(0)

  await open(page, { hosts: 3 })
  await setup.getByLabel("Voters").selectOption("3")
  await setup.getByLabel("Vault name").fill("vault.example.org")
  await setup.getByLabel("Private address", { exact: true }).fill("10.90.0.145")
  await setup.getByLabel("Portal addresses").fill("192.0.2.10")
  await setup.getByLabel("Snapshot budget (GiB)").fill("128")
  await expectAccessible(page)
  await confirm(page, "Prepare the namespace", `PREPARE FRESH VAULT ${ID}`)
  await expect(status(page)).toContainText("Namespace prepared")
  expect((await sent(page, "prepare"))[0].vault.replicas).toBe(3)
  await confirm(page, "Prepare the disk claim", `PREPARE RAFT CLAIM ${ID}`)
  await expect(status(page)).toContainText("Disk claim prepared")
  await button(page, "Start the voter").click()
  await expect(page.getByText(/^Start the voter: Starting the other voters\. The voter bao-.*-peer-1-0 joined, but its pod is not ready\.$/)).toBeVisible({ timeout: 20_000 })
  await button(page, "Stop looking").click()
  await expect(status(page)).toContainText("Starting the other voters")
  await button(page, "Continue").click()
  await expect(page.getByText(/^Waiting for the independent continuity storage/)).toBeVisible()
  await button(page, "Continue").click()
  await expect(status(page)).toContainText("Recovery kit needed")

  await open(page, { phase: "awaiting_custody", replicas: 3, hosts: 3, rows: { ...CONFIRMED, lastGood: LAST_GOOD } })
  await confirm(page, "Publish", `PUBLISH ${ID}`)
  await expect(status(page)).toContainText("Published")

  const voters = page.getByLabel("Voters", { exact: true })
  await expect(voters).toContainText("Active, caught up. Machine pc-platform-system-1, disk on the Proxmox host pve1.")
  await expect(voters).toContainText("Standby, caught up. Machine pc-platform-system-3, disk on the Proxmox host pve3.")
  await button(page, "Restart the voters").click()
  await expect(page.getByText(/^Restart the voters: Restarting the voters\. The voter bao-.*-peer-1-0 restarts on the new chart or certificate\.$/)).toBeVisible()
  await expect(button(page, "Restart the voters")).toBeDisabled()
  await expect(page.getByText("Every voter runs the applied chart.")).toBeVisible({ timeout: 20_000 })
  expect(await sent(page, "voters/restart")).toHaveLength(2)
  await expectAccessible(page)

  // This version refuses a recovery with three voters: the reason is on the page.
  await openCase(page)
  await expect(page.getByText(/^This version restores a snapshot only for a Vault with one voter/)).toBeVisible()
  await expect(status(page)).toContainText("Published")
})

test("a voter that is not back, and a restart that is refused: the reason, and a new read before the next try", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", published: true, replicas: 3, hosts: 3, rows: { ...CONFIRMED, lastGood: LAST_GOOD, restarting: true } },
    { [`POST /admin/platform/installations/${ID}/vault/voters/restart`]: { apiError: { status: 409, message: "The last run of this platform did not finish. Apply again first." } } })
  await expect(page.getByLabel("Voters", { exact: true })).toContainText("Standby, its pod is not ready. Machine pc-platform-system-2")
  await button(page, "Restart the voters").click()
  await expect(page.getByText("The last run of this platform did not finish. Apply again first.")).toBeVisible()
  await expect(button(page, "Restart the voters")).toBeDisabled()
  await button(page, "Read the status again").click()
  await expect(button(page, "Restart the voters")).toBeEnabled()
})

test("private certificates that have ended are renewed, and a renewal that stopped goes on", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", published: true, rows: { ...CONFIRMED, lastGood: LAST_GOOD, certificatesEnd: "2026-12-01T10:00:00Z" } })
  await expect(page.getByText(/ended on .*The portal cannot reach Vault until they are renewed\./)).toBeVisible()
  await expect(page.getByText(/Vault does not answer for about a minute/)).toBeVisible()
  await expectAccessible(page)
  await button(page, "Renew the certificates").click()
  await expect(page.getByText("Renew the certificates: Renewing the certificates. Waiting for the private edge to restart with its new certificate.")).toBeVisible()
  await button(page, "Stop looking").click()
  await button(page, "Continue the renewal").click()
  await expect(page.getByText("The portal, the private edge and every voter have new certificates.")).toBeVisible({ timeout: 20_000 })
  await expect(page.getByText(/Renew them in the 60 days before\./)).toBeVisible()
  expect(await sent(page, "certificates/renew")).toHaveLength(2)
})

// Fills the form that closes Vault and sends it by keyboard.
async function openCase(page: Page) {
  await page.getByText("Restore a snapshot", { exact: true }).click()
  const begin = form(page, "Close Vault and open the case")
  await expect(button(page, "Close Vault and open the case")).toBeDisabled()
  await begin.getByLabel("Snapshot", { exact: true }).selectOption(LAST_GOOD)
  await begin.getByLabel("Challenge from the recovery kit, opened outside this site").fill("mock-challenge")
  await begin.getByRole("checkbox", { name: /portal database/ }).check()
  await expectAccessible(page)
  await confirm(page, "Close Vault and open the case", `RESTORE VAULT ${ID} FROM ${LAST_GOOD}`)
}

test("a recovery case from its opening to the end", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", published: true, rows: { ...CONFIRMED, lastGood: LAST_GOOD } })
  await page.setViewportSize({ width: 390, height: 844 })
  await openCase(page)
  await expect(page.getByText("A recovery case keeps this Vault closed", { exact: true })).toBeVisible()
  await expect(page.getByText(/^Customers have no access while the case is open/)).toBeVisible()
  const [{ rev: _rev, ...opened }] = await sent(page, "recovery")
  expect(opened).toEqual({ snapshot: LAST_GOOD, kitChallenge: "mock-challenge", portalUntouched: true, journalUntouched: false, confirm: `RESTORE VAULT ${ID} FROM ${LAST_GOOD}` })
  expect(await page.content()).not.toContain("mock-challenge")
  const recovery = page.getByLabel("Recovery case", { exact: true })
  await expect(recovery).toContainText("Vault is closed, the old voter still runs")
  await expect(recovery).toContainText("Lost by the restoreWhat was written from")
  for (const name of ["Take a snapshot now", "Export the last backup", "Attach to the project", "Take out of service"]) await expect(button(page, name)).toHaveCount(0)
  await expectAccessible(page)

  // It goes on by itself up to the restore, which the operator does not start twice without knowing.
  await button(page, "Continue the recovery").click()
  await expect(page.getByText(/Waiting for the old voter to stop\./)).toBeVisible()
  await expect(page.getByText(/^The empty voter on the new disk passed its checks\. The restore starts now/)).toBeVisible({ timeout: 20_000 })
  await expect(recovery).toContainText("Restoring the snapshot")
  await expect(page.getByText("Abandon the recovery")).toHaveCount(0)
  await button(page, "Continue the recovery").click()
  await expect(recovery).toContainText("Backing up the restored Vault")
  await button(page, "Continue the recovery").click()
  await expect(page.getByText("The recovery is finished. Vault is open again.")).toBeVisible()
  await expect(status(page)).toContainText("Published")
  const last = page.getByLabel("Last recovery", { exact: true })
  await expect(last).toContainText("Restored the snapshot of")
  await expect(last.getByRole("link", { name: "prj-0002" })).toHaveAttribute("href", /\/clients\/projects\/prj-0002$/)
  expect(await sent(page, "recovery/continue")).toEqual(Array(4).fill({ caseId: "55555555-5555-4555-8555-555555555555" }))
  await expectAccessible(page)
})

test("a recovery case is abandoned only with both facts, and before the old voter is stopped", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", published: true, rows: { ...CONFIRMED, lastGood: LAST_GOOD, recovery: "recovery_fenced", selected: LAST_GOOD, closedAt: "2026-12-30T13:00:00Z" } })
  await page.getByText("Abandon the recovery", { exact: true }).first().click()
  const leave = form(page, "Abandon the recovery"), phrase = `ABANDON RECOVERY OF VAULT ${ID}`
  await leave.getByRole("checkbox", { name: /portal database/ }).check()
  await expect(leave.getByLabel(`Type ${phrase} to confirm`)).toBeDisabled()
  await leave.getByRole("checkbox", { name: /backup bucket/ }).check()
  await confirm(page, "Abandon the recovery", phrase)
  await expect(page.getByText("The case is abandoned. Vault is open again with all its data.")).toBeVisible()
  await expect(status(page)).toContainText("Published")
  await expect(page.getByLabel("Last recovery", { exact: true })).toContainText("Abandoned. Nothing was lost.")
  expect(await sent(page, "recovery/abandon")).toEqual([{ caseId: "55555555-5555-4555-8555-555555555555", portalUntouched: true, journalUntouched: true, confirm: phrase }])
})

test("out of service, exported and published again", async ({ page }) => {
  await open(page, { phase: "awaiting_custody", published: true, rows: { ...CONFIRMED, lastGood: LAST_GOOD } })
  await page.getByText("Take this Vault out of service", { exact: true }).click()
  await confirm(page, "Take out of service", `WITHDRAW VAULT ${ID}`)
  await expect(status(page)).toContainText("Out of service")
  await expect(status(page)).toContainText("no verified snapshot from after the Vault was taken out of service")
  await expect(button(page, "Attach to the project")).toHaveCount(0)
  await expect(button(page, "Take out of service")).toHaveCount(0)
  await expect(status(page)).toContainText("were not exported", { timeout: 20_000 })
  await expectAccessible(page)
  const bundle = page.waitForEvent("download")
  await button(page, "Export the last backup").click()
  await bundle
  await expect(status(page)).toContainText("Start the Remove")
  await confirm(page, "Publish again", `PUBLISH ${ID}`)
  await expect(page.getByText("Vault is back in service for the projects that had it.")).toBeVisible()
  await expect(status(page)).toContainText("Published")
  const [{ rev: _rev, ...withdrawn }] = await sent(page, "withdraw")
  expect(withdrawn).toEqual({ confirm: `WITHDRAW VAULT ${ID}` })
})

test("an uncertain namespace can be abandoned", async ({ page }) => {
  await open(page, { phase: "creating_namespace" })
  await expect(status(page)).toContainText("Namespace uncertain")
  await page.getByText("Abandon this Vault").first().click()
  await confirm(page, "Abandon this Vault", `ABANDON VAULT ${ID}`)
  await expect(page.getByText("The Vault is abandoned. A new one can be prepared.")).toBeVisible()
  await expect(status(page)).toContainText("Not prepared")
})

test("another Vault in the place of the one on the page: the typed phrase does not reach it", async ({ page }) => {
  await page.clock.install()
  await open(page, { phase: "namespace_prepared" })
  await expect(status(page)).toContainText("vault.example.org")
  await page.getByText("Abandon this Vault").first().click()
  const phrase = form(page, "Abandon this Vault").getByLabel(`Type ABANDON VAULT ${ID} to confirm`)
  await phrase.fill(`ABANDON VAULT ${ID}`)
  await expect(button(page, "Abandon this Vault")).toBeEnabled()
  const rev = await page.evaluate(async () => { // somebody else abandoned it and prepared another one
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const row = mockPlatform.installations[0]
    row.spec = { ...row.spec, vault: { ...row.spec.vault, host: "second.example.org" } } // new objects: the page holds the old ones
    row.status = { ...row.status, vault: { ...row.status.vault, onboarding: { ...row.status.vault.onboarding, operation: "44444444-4444-4444-8444-444444444444" } } }
    return (row.rev += 2)
  })
  await page.clock.fastForward(61_000) // only the status is polled
  await expect(page.getByText("The installation was changed elsewhere. Read the status before the next step.")).toBeVisible()
  await expect(status(page)).toContainText("vault.example.org")
  await expect(button(page, "Prepare the disk claim")).toBeDisabled()
  await page.getByText("Abandon this Vault").first().click()
  await expect(phrase).toHaveValue("")
  await expect(phrase).toBeDisabled()

  await button(page, "Read the status again").click()
  await expect(status(page)).toContainText("second.example.org")
  await expect(phrase).toHaveValue("")
  await expect(button(page, "Abandon this Vault")).toBeDisabled()
  expect(await sent(page, "abandon")).toHaveLength(0)
  await confirm(page, "Abandon this Vault", `ABANDON VAULT ${ID}`)
  await expect(status(page)).toContainText("Not prepared")
  expect(await sent(page, "abandon")).toEqual([{ rev, confirm: `ABANDON VAULT ${ID}` }])
})

test("a certificate or token whose answer is lost: no other step before a new read", async ({ page }) => {
  const lost = { apiError: { status: 502, message: "The answer was lost." } }
  const overrides = { [`PUT /admin/platform/installations/${ID}/certificates/vault`]: lost, [`PUT /admin/platform/installations/${ID}/store-acme-token`]: lost }
  await open(page, { phase: "namespace_prepared", native: NATIVE, tls: { mode: "upload" } }, overrides)
  await form(page, "Prepare the disk claim").getByRole("textbox").fill(`PREPARE RAFT CLAIM ${ID}`)
  await expect(button(page, "Prepare the disk claim")).toBeEnabled()
  await page.getByText("Upload the public certificate").click()
  await page.getByLabel("Certificate chain (PEM)").last().fill("mock chain")
  await page.getByLabel("Private key (PEM, no passphrase)").last().fill("mock key")
  await button(page, "Upload certificate").last().click()
  await expect(page.getByText("Upload the public certificate: not confirmed")).toBeVisible()
  await expect(button(page, "Prepare the disk claim")).toBeDisabled()
  await expect(page.getByLabel("Certificate chain (PEM)").last()).toHaveValue("mock chain") // kept for the next try
  await button(page, "Read the status again").click()
  await expect(button(page, "Prepare the disk claim")).toBeEnabled()
  await expect(button(page, "Upload certificate").last()).toBeEnabled()

  await open(page, { phase: "awaiting_custody", native: NATIVE, tls: { mode: "acme-dns-cloudflare", acmeEmail: "ops@example.org" }, rows: { ...CONFIRMED, lastGood: "2026-12-30T12:00:00Z" } }, overrides)
  await form(page, "Enroll the workload edge").getByLabel(/^Type /).fill(`ENROLL VAULT EDGE ${ID}`)
  await expect(button(page, "Enroll the workload edge")).toBeEnabled()
  await page.locator("#vault-acme-token").fill("mock-token")
  await button(page, "Save token").last().click()
  await expect(page.getByText("Save the DNS token: not confirmed")).toBeVisible()
  await expect(button(page, "Enroll the workload edge")).toBeDisabled()
  await expect(page.locator("#vault-acme-token")).toHaveValue("mock-token")
  await button(page, "Read the status again").click()
  await expect(button(page, "Enroll the workload edge")).toBeEnabled()
})
