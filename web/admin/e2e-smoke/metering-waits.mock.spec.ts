// The provider's page names the projects whose metering waits (meteringWaits of GET /admin/service/{id}) and the VMs that a
// dead task left locked (leftLocks), and says nothing when there is none.
import { expect, test } from "@playwright/test"
import { navigate, recordCalls } from "../e2e/mock-calls.ts"

test("the provider's page lists the projects that cannot be verified, with the cause", async ({ page }) => {
  // A dev server can lose a module on its first load and leave the page blank: load again.
  await expect(async () => {
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  const wait = { projectId: "p-1", project: "Shop", lastOkAt: "2026-12-22T10:40:00Z", reason: "VM 101 is locked (migrate)", billingStopped: true }
  await recordCalls(page, { "GET /admin/service/svc-m": {
    id: "svc-m", name: "Site one", type: "CLOUD", status: "PUBLIC",
    config: { provider: "proxmox", apiUrl: "https://pve1.example:8006", region: "az1", regions: { az1: { name: "az1" } } },
    meteringWaits: [wait, { ...wait, projectId: "p-2", project: "Blog", reason: "node n2 of VM 103 is not online", billingStopped: false }],
    leftLocks: [
      { vmid: 104, name: "web", node: "n1", lock: "backup", projectId: "p-1", project: "Shop", since: "2026-12-22T10:40:00Z" },
      { vmid: 119, name: "", node: "n2", lock: "clone", since: "2026-12-22T10:40:00Z" },
    ],
  } })
  await navigate(page, "/system/cloud-providers/svc-m")
  const note = page.getByRole("status").filter({ hasText: "cannot be verified in Proxmox" })
  await expect(note.getByRole("listitem").nth(0)).toContainText(/Shop \(p-1\): billing stopped.*VM 101 is locked/)
  await expect(note.getByRole("listitem").nth(1)).toContainText(/Blog \(p-2\): still billed.*node n2 of VM 103/)

  const locks = page.getByRole("alert").filter({ hasText: "no Proxmox task is at work" })
  await expect(locks.getByRole("listitem").nth(0)).toContainText(/VM 104 \(web\) on node n1, project Shop: lock backup.*qm unlock 104/)
  await expect(locks.getByRole("listitem").nth(1)).toContainText(/VM 119 on node n2, in no project: lock clone.*qm unlock 119/)

  await navigate(page, "/system/cloud-providers/svc-proxmox-01")
  await expect(page.getByLabel("API URL", { exact: true })).toBeVisible()
  await expect(note).toHaveCount(0)
  await expect(locks).toHaveCount(0)
})
