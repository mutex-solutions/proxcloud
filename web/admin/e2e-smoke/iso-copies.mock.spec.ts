// Unconfirmed ISO copies of a Proxmox provider: the operator settles a copy whose reply was lost and a removal whose storage
// is gone, with the fields of the diagnostic. A copy with a known task is left to the API.
import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const path = "/admin/service/svc-proxmox-01/media-attempts"
const copy = (id: string, more: object) => ({
  id, projectId: "p1", state: "checking", attempt: `pc-${id}-1.iso`, clusterKey: "cluster-print", backing: "backing-print", node: "pve1", storage: "pc-media",
  startedAt: "2026-12-31T00:00:00Z", sizeBytes: 1 << 30, sha256: "a".repeat(64), taskNodes: "pve1,pve2", taskNode: "", taskDigest: "", ...more,
})

test("settle a lost copy and a removal without its storage", async ({ page }) => {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  await recordCalls(page, {
    [`GET ${path}`]: [copy("lost", {}), copy("old", { state: "deleting", projectId: "" }), copy("known", { taskDigest: "digest" })],
    [`POST ${path}/lost/resolve`]: { id: "lost", state: "failed" }, [`POST ${path}/old/resolve`]: { id: "old", state: "deleted" },
  })
  await navigate(page, "/system/cloud-providers/svc-proxmox-01?tab=storage")
  const row = (id: string) => page.getByRole("list", { name: "Unconfirmed ISO copies" }).getByRole("listitem").filter({ hasText: `pc-${id}-1.iso` })
  await expect(row("lost")).toContainText("pve1, pve2")
  await expect(row("known").getByRole("button")).toHaveCount(0)
  await expect(row("old")).toContainText("Site catalog")

  const absent = row("lost").getByRole("button", { name: /There is no file/ })
  await expect(absent).toBeDisabled()
  await row("lost").getByRole("checkbox").click()
  await absent.click()
  const sent = async () => (await calls(page, "POST", /media-attempts/)).map(({ path, body }) => ({ path, body }))
  const fields = (id: string, projectId: string, outcome: string) =>
    ({ path: `${path}/${id}/resolve`, body: { projectId, attempt: `pc-${id}-1.iso`, clusterKey: "cluster-print", backing: "backing-print", outcome } })
  await expect.poll(sent).toEqual([fields("lost", "p1", "absent")])
  await row("old").getByRole("checkbox").click()
  await row("old").getByRole("button", { name: /The copy is gone/ }).click()
  await expect.poll(sent).toEqual([fields("lost", "p1", "absent"), fields("old", "", "gone")])
})
