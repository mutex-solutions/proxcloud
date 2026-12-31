// The site ISO catalog of a Proxmox provider: the operator imports a listed release by its ID, sees it while the site works and
// while it is hidden, and acknowledges the licence of that file in a step of its own. Only the portal's own import can be removed.
import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const path = "/admin/service/svc-proxmox-01/media-catalog"
const release = { releaseId: "opnsense-26.7-dvd-amd64", name: "OPNsense-26.7-dvd-amd64.iso", licenceRevision: "opnsense-core-26.7", licenceUrl: "https://example.org/licence" }
const row = (more: object) => ({
  id: "iso-1", name: release.name, state: "ready", sizeBytes: 2101714944, sha256: "a".repeat(64), releaseId: release.releaseId, licenceRevision: release.licenceRevision,
  provenanceApproved: true, inUse: false, removalEligible: true, customerVisible: false, ...more,
})
const legacy = row({ id: "old", name: "old-installer.iso", releaseId: undefined, sha256: undefined, licenceRevision: undefined, provenanceApproved: false, removalEligible: false })

test("import a reviewed ISO, acknowledge its licence, then remove it", async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  // answer has the API hold these rows from now on; the calls before it are forgotten.
  const answer = (...rows: object[]) => recordCalls(page, { [`GET ${path}`]: rows, [`GET ${path}/releases`]: [release], [`POST ${path}`]: {}, [`PUT ${path}/iso-1/licence`]: {}, [`DELETE ${path}/iso-1`]: null })
  const sent = async (method: string) => (await calls(page, method, /media-catalog/)).map(({ path, body }) => ({ path, body }))

  await answer(legacy)
  await navigate(page, "/system/cloud-providers/svc-proxmox-01?tab=storage")
  const imports = page.getByRole("list", { name: "Catalog imports" })
  const old = imports.getByRole("listitem").filter({ hasText: "old-installer.iso" })
  const iso = imports.getByRole("listitem").filter({ hasText: release.name })
  const add = page.getByRole("button", { name: "Add the official ISO" })
  await expect(old).toContainText("Ready · Hidden from customers")
  await expect(old.getByRole("button")).toHaveCount(0) // nothing to remove and nothing to acknowledge
  await expect(page.getByRole("link", { name: "Licence (opnsense-core-26.7)" })).toHaveAttribute("href", release.licenceUrl)
  await expect(add).toBeDisabled()
  await page.getByRole("combobox", { name: "Reviewed release" }).click()
  await expect(page.getByRole("option")).toHaveText([release.name])
  await page.getByRole("option").click()
  await add.click()
  await expect.poll(() => sent("POST")).toEqual([{ path, body: { releaseId: release.releaseId } }])

  // Away and back: the page reads the state again, and offers no second import of the release.
  const reopen = async (...rows: object[]) => {
    await navigate(page, "/system/taxes")
    await expect(page.getByRole("heading", { name: "Taxes", level: 1 })).toBeVisible()
    await answer(...rows)
    await navigate(page, "/system/cloud-providers/svc-proxmox-01?tab=storage")
  }
  await reopen(legacy, row({ state: "checking", removalEligible: false }))
  await expect(iso.getByRole("status")).toHaveText("Checking")
  await expect(iso.getByRole("button")).toHaveCount(0)
  await expect(add).toHaveCount(0)

  await answer(legacy, row({})) // the page asks again by itself while the site works
  await expect(iso.getByRole("status")).toHaveText("Ready · Hidden from customers")
  const acknowledge = iso.getByRole("button", { name: "Acknowledge licence" })
  await expect(iso).toContainText("a".repeat(64))
  await expect(acknowledge).toBeDisabled()
  await iso.getByRole("checkbox", { name: "I have read the licence of this file" }).click()
  expect(await sent("PUT")).toEqual([])
  await acknowledge.click()
  await expect.poll(() => sent("PUT")).toEqual([{ path: `${path}/iso-1/licence`, body: { acceptedLicence: true } }])

  await reopen(row({ customerVisible: true, acknowledgedAt: "2026-12-31T00:00:00Z", inUse: true, removalEligible: false }))
  await expect(iso.getByRole("status")).toHaveText("Ready · Visible to customers")
  await expect(iso).toContainText("In use")
  await expect(iso.getByRole("button")).toHaveCount(0)

  await reopen(row({ customerVisible: true, acknowledgedAt: "2026-12-31T00:00:00Z" }))
  page.once("dialog", (dialog) => dialog.accept())
  await iso.getByRole("button", { name: `Remove ${release.name}` }).click()
  await expect.poll(() => sent("DELETE")).toEqual([{ path: `${path}/iso-1`, body: undefined }])
})
