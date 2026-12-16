import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

// The signed VM catalog decisions (docs/template-updates.md §2a): approve (with the preview
// acknowledgement), reject, reset a decision, the serial reset, the preview acknowledgement at
// Publish and Publish on all nodes, and the upstream-withdrawal banner on an imported template.
const digest = `sha256:${"c".repeat(64)}`
const catalogDigest = "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
const tuOn = { configured: true, integrationId: "int-gh", login: "proxcloud-ops", scopes: ["read:packages"], vmUpdatesEnabled: true, sandboxMirrorEnabled: false }
const NEW_PKG = "proxcloud-vm-ubuntu-2404-desktop" // stability preview, state new (mock fixture)
const DECIDE = `/admin/template-updates/catalog/entries/${NEW_PKG}`
const SERIAL_RESET = "/admin/template-updates/catalog/serial/reset"
const PUBLISH = "/admin/template-updates/templates/tpl-ubuntu/publish"
const PROVIDERS = [{ id: "svc-proxmox-01", name: "Helium Proxmox", type: "CLOUD", status: "ACTIVE", config: { provider: "proxmox" } }]

// The first catalog read of the page carries ?refresh=1; recordCalls prefers the
// query-qualified key, so every catalog override goes under that path.
const CATALOG = "GET /admin/template-updates/catalog?refresh=1"

const entryRow = (page: Page) => page.locator("[data-slot=card]").filter({ hasText: "VM catalog (follow)" }).getByRole("row").filter({ hasText: NEW_PKG })

async function open(page: Page, overrides: Record<string, unknown> = {}) {
  await page.goto("/system/cloud-providers")
  await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
  await recordCalls(page, { "GET /admin/template-updates/status": tuOn, "GET /admin/service": PROVIDERS, ...overrides })
  await navigate(page, "/system/template-updates")
  await expect(page.locator("[data-slot=card]").filter({ hasText: "VM catalog (follow)" })).toBeVisible()
}

test("approve posts the snapshot with the preview acknowledgement and refreshes the catalog", async ({ page }) => {
  await open(page)
  await entryRow(page).getByRole("button", { name: "Approve…" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText(NEW_PKG)
  await expect(dialog).toContainText("ubuntu")
  // The decision is bound to what the panel displayed: the preview entry needs the
  // acknowledgement checkbox before the button goes live.
  const btn = dialog.getByRole("button", { name: "Approve catalog entry" })
  await expect(btn).toBeDisabled()
  await dialog.getByRole("checkbox").check()
  await expect(btn).toBeEnabled()
  await btn.click()
  const posted = await calls(page, "POST", `${DECIDE}/approve`)
  expect(posted).toHaveLength(1)
  expect(posted[0].body).toEqual({ serial: "20261212093000", digest: catalogDigest, trustHash: "cc", acknowledgePreview: true })
  // The success refreshed the catalog query; the mock now lists the entry approved.
  await expect(entryRow(page)).toContainText("Approved")
})

test("reject posts the trust hash without an acknowledgement", async ({ page }) => {
  await open(page)
  await entryRow(page).getByRole("button", { name: "Reject…" }).click()
  const dialog = page.getByRole("dialog")
  // A reject needs no preview acknowledgement: no checkbox, the button is live.
  await expect(dialog.getByRole("checkbox")).toHaveCount(0)
  const btn = dialog.getByRole("button", { name: "Reject catalog entry" })
  await expect(btn).toBeEnabled()
  await btn.click()
  const posted = await calls(page, "POST", `${DECIDE}/reject`)
  expect(posted).toHaveLength(1)
  expect(posted[0].body).toEqual({ serial: "20261212093000", digest: catalogDigest, trustHash: "cc" })
  await expect(entryRow(page)).toContainText("Rejected")
})

test("a rejected entry is reset (undone) and the decision is offered again", async ({ page }) => {
  await open(page)
  // Reject first (the mock keeps the decision), then reset it: the row carries the
  // revision of the stored decision and posts it back.
  await entryRow(page).getByRole("button", { name: "Reject…" }).click()
  let dialog = page.getByRole("dialog")
  await dialog.getByRole("button", { name: "Reject catalog entry" }).click()
  await expect(entryRow(page)).toContainText("Rejected")
  // The mock stores the decision's revision (24 hex); the reset posts it back.
  const rev = /^[0-9a-f]{24}$/
  await entryRow(page).getByRole("button", { name: "Reset decision…" }).click()
  dialog = page.getByRole("dialog")
  const btn = dialog.getByRole("button", { name: "Reset the decision" })
  await expect(btn).toBeEnabled()
  await btn.click()
  const posted = await calls(page, "POST", `${DECIDE}/reset`)
  expect(posted).toHaveLength(1)
  // A reset posts no trust hash and no acknowledgement, but the row's revision.
  const body = posted[0].body as { serial: string; digest: string; revision: string }
  expect(body.serial).toBe("20261212093000")
  expect(body.digest).toBe(catalogDigest)
  expect(body.revision).toMatch(rev)
  await expect(entryRow(page)).toContainText("New (not importable yet)")
})

test("a refused decision keeps the dialog and shows the server's code", async ({ page }) => {
  await open(page, {
    [`POST ${DECIDE}/approve`]: { apiError: { status: 409, message: "The catalog or decision has changed. Reload the catalog and review the entry again.", details: { code: "catalog_snapshot_changed" } } },
  })
  await entryRow(page).getByRole("button", { name: "Approve…" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("checkbox").check()
  const btn = dialog.getByRole("button", { name: "Approve catalog entry" })
  await expect(btn).toBeEnabled()
  await btn.click()
  await expect(dialog.getByRole("alert")).toContainText("catalog_snapshot_changed")
  await expect(dialog).toBeVisible()
})

test("the serial reset confirms the stored mark, names the target and the reason", async ({ page }) => {
  const target = `sha256:${"1".repeat(64)}`
  await open(page, { [`POST ${SERIAL_RESET}`]: { serial: "20261211080000", digest: target } })
  await page.getByRole("button", { name: "Reset serial…" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("20261212093000")
  const btn = dialog.getByRole("button", { name: "Reset the serial" })
  await expect(btn).toBeDisabled()
  await dialog.getByLabel(/Target catalog digest/).fill(target)
  await dialog.getByLabel(/Reason/).fill("the accepted catalog dropped a supported package")
  await expect(btn).toBeEnabled()
  await btn.click()
  const posted = await calls(page, "POST", SERIAL_RESET)
  expect(posted).toHaveLength(1)
  expect(posted[0].body).toEqual({
    highest: { serial: "20261212093000", digest: "sha256:9999999999999999999999999999999999999999999999999999999999999999" },
    confirmSerial: "20261212093000", digest: target, reason: "the accepted catalog dropped a supported package",
  })
})

test("publish of a preview entry asks for the acknowledgement and resends it", async ({ page }) => {
  // The catalog does not name this template's package as preview (the server's gate reads
  // the catalog at Publish time), so the first publish is refused and the dialog offers
  // the acknowledgement; ticking it resends with acknowledgePreview.
  const message = "This entry is preview: runtime acceptance of the image is owed; smoke-test it, then acknowledge to publish"
  await open(page, {
    "GET /admin/template-updates/templates": {
      items: [{
        id: "tpl-ubuntu", package: "proxcloud-vm-ubuntu-2404", tag: "ubuntu-2404-os-20261110-aabbccddeeff", digest, os: "ubuntu-2404", variant: "os",
        buildVersion: "20261110", slug: "ubuntu-2404", serviceId: "svc-proxmox-01", node: "pve1", vmid: 9210, state: "ready_to_publish",
        importedAt: "2026-11-14T10:00:00Z", requestedBy: "admin@example.com", publishedOnLine: 0,
        smoke: { jobId: "smoke-1", step: "done", result: "PASS" },
        actions: { smoke: false, publish: true, withdraw: false, lastPublished: false },
      }], smokes: [], vmUpdatesEnabled: true,
    },
    [`POST ${PUBLISH}`]: { apiError: { status: 409, message, details: { code: "preview_not_acknowledged" } } },
  })
  await page.getByRole("tab", { name: "Imported templates" }).click()
  await page.getByRole("row").filter({ hasText: "aabbccddeeff" }).getByRole("button", { name: "Publish", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Type or paste the exact digest to confirm").fill(digest)
  await expect(dialog.getByRole("checkbox")).toHaveCount(0)
  await dialog.getByRole("button", { name: "Publish", exact: true }).click()
  // Refused without the acknowledgement: the dialog offers it, the first post carried none.
  await expect(dialog.getByText("This entry is preview in the current catalog")).toBeVisible()
  expect((await calls(page, "POST", PUBLISH))[0].body).toEqual({ confirmDigest: digest })
  await dialog.getByRole("checkbox").check()
  await dialog.getByRole("button", { name: "Publish", exact: true }).click()
  const posts = await calls(page, "POST", PUBLISH)
  expect(posts).toHaveLength(2)
  expect(posts[1].body).toEqual({ confirmDigest: digest, acknowledgePreview: true })
})

test("an upstream withdrawal is flagged on the template row and publish-all refusals read plainly", async ({ page }) => {
  await open(page, {
    "GET /admin/template-updates/templates": {
      items: [{
        id: "tpl-ubuntu", package: "proxcloud-vm-ubuntu-2604", tag: "ubuntu-2604-os-20261201-deadbeefcafe", digest, os: "ubuntu-2604", variant: "os",
        buildVersion: "20261201", slug: "ubuntu-2604", serviceId: "svc-proxmox-01", node: "pve1", vmid: 9211, state: "published_default",
        importedAt: "2026-12-01T10:00:00Z", requestedBy: "admin@example.com", publishedOnLine: 1,
        actions: { smoke: false, publish: false, withdraw: true, lastPublished: false },
      }], smokes: [], vmUpdatesEnabled: true,
    },
    "GET /admin/template-updates?refresh=1": {
      vm: [{
        line: "proxcloud-vm-ubuntu-2604/os", package: "proxcloud-vm-ubuntu-2604", os: "Ubuntu 26.04", variant: "os", installed: [], updateAvailable: true,
        latest: { package: "proxcloud-vm-ubuntu-2604", tag: "ubuntu-2604-os-20261201-deadbeefcafe", digest, createdAt: "2026-12-01T09:00:00Z", diskDigest: digest, diskBytes: 1_200_000_000, manifestSha256: "f".repeat(64), manifest: { build_version: "20261201", source_commit: "3593f6f", disk: { virtual_size_bytes: 5_368_709_120 } } },
      }],
      sandbox: [], checkedAt: "2026-12-12T08:00:00Z", providers: [{ id: "svc-proxmox-01", name: "Helium Proxmox" }],
    },
    [CATALOG]: {
      mode: "follow", source: "last_good", serial: "20261212093000", digest: catalogDigest, verification: "verified", floor: "20261210000000",
      entries: [
        { package: "proxcloud-vm-ubuntu-2604", displayName: "Ubuntu 26.04", family: "ubuntu", slug: "ubuntu-2604", variant: "server", stability: "stable", minPortal: "0.15.2", deprecated: false, state: "builtin", trustHash: "aa", images: 3 },
      ],
      withdrawn: [{ package: "proxcloud-vm-ubuntu-2604", digest, since: "2026-12-01", reason: "orphan files (known issue)", advisory: "https://github.com/mutex-solutions/proxcloud/security/advisories/1" }],
    },
  })
  await page.getByRole("tab", { name: "Imported templates" }).click()
  const row = page.getByRole("row").filter({ hasText: "ubuntu-2604-os-20261201" })
  await expect(row.getByRole("button", { name: /Withdraw…|Finish withdraw…/ })).toBeEnabled()
  const banner = page.getByRole("row").filter({ hasText: "was withdrawn upstream" })
  await expect(banner).toContainText("withdrawn upstream since 2026-12-01: orphan files (known issue)")
  await expect(banner.getByRole("link", { name: "advisory" })).toHaveAttribute("href", "https://github.com/mutex-solutions/proxcloud/security/advisories/1")

  // Publish on all nodes: the digest_withdrawn_upstream refusal stops the dialog with the
  // reason (the line's own digest is the withdrawn one, so the confirm dialog is coherent).
  await page.getByRole("tab", { name: "VM templates" }).click()
  await page.getByRole("row").filter({ hasText: "proxcloud-vm-ubuntu-2604" }).getByRole("button", { name: "Publish on all nodes…" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox", { name: "Proxmox provider" }).click()
  await page.getByRole("option", { name: "Helium Proxmox" }).click()
  await dialog.getByLabel("Type or paste the exact digest to confirm").fill(digest)
  await dialog.getByRole("button", { name: "Start" }).click()
  await expect(dialog.getByRole("alert")).toContainText("withdrawn upstream since 2026-12-01: orphan files (known issue)")
  await expect(dialog.getByRole("alert")).toContainText("(digest_withdrawn_upstream)")
})