import { expect, test } from "@playwright/test"
import { navigate, recordCalls } from "./mock-calls.ts"

test("project quota tab shows GPU usage and editable per-model limits", async ({ page }) => {
  await page.goto("/clients/projects/prj-0001?tab=quota")
  await page.waitForLoadState("networkidle")

  await expect(page.getByRole("heading", { name: "GPU quota" })).toBeVisible()
  await expect(page.getByText("GPU devices in use")).toBeVisible()
  await expect(page.getByTestId("gpu-used-total")).toHaveText("1")
  await expect(page.getByTestId("gpu-status-nvidia-a100-80gb")).toContainText("3 remaining")
  await expect(page.getByText("nvidia-a100-80gb", { exact: true }).first()).toBeVisible()
  const limitInput = page.getByLabel("Limit for nvidia-a100-80gb", { exact: true })
  await expect(limitInput).toHaveValue("4")
  await limitInput.fill("")
  await expect(limitInput).toHaveAttribute("aria-invalid", "true")
  await expect(page.getByTestId("gpu-status-nvidia-a100-80gb")).toContainText("Invalid draft")
  await limitInput.fill("4")

  const documentOverflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  )
  expect(documentOverflow).toBeLessThanOrEqual(1)
})

test("project quota tab never fabricates remaining GPU capacity when usage is unavailable", async ({ page }) => {
  await page.goto("/clients/projects/prj-0002?tab=quota")
  await page.waitForLoadState("networkidle")

  const status = page.getByTestId("gpu-status-nvidia-l40s")
  await expect(status).toContainText("Unavailable")
  await expect(status).not.toContainText("remaining")
})

test("project quota tab saves a canonical per-model GPU limit", async ({ page }) => {
  await page.goto("/clients/projects/prj-0001?tab=quota")
  await page.waitForLoadState("networkidle")

  await page.getByLabel("GPU model").fill("NVIDIA_L40S")
  await page.getByLabel("Limit", { exact: true }).fill("2")
  await page.getByRole("button", { name: "Add limit" }).click()

  const limitInput = page.getByLabel("Limit for nvidia-l40s", { exact: true })
  await expect(limitInput).toHaveValue("2")
  await page.getByRole("button", { name: "Save quota" }).click()

  await expect(page.getByText("Project quota saved")).toBeVisible()
  await expect(limitInput).toHaveValue("2")
})

test("the dashboard and quota tab warn about incomplete region counts even when project reservations are known", async ({ page }) => {
  const problem = "The clusters could not be read, so the GPUs held for nodes that are not made yet show as free: the services cluster is away"
  const info = (problems: string[]) => ({
    "GET /admin/service/svc-proxmox-01/gpu-info": [{ region: "eu-central-1", gpus: [{ name: "nvidia-l40s", total: 0, inUse: 0 }], cards: [], problems,
      kubernetes: [{ node: "pve3", mapping: "k8s-l40s", model: "nvidia-l40s", addresses: ["0000:01:00.0", "0000:21:00.0"], total: 2, inUse: 0, free: 2, holders: [], problems: [] }] }],
    "GET /admin/project/prj-0001/gpu-usage": { usage: {}, usageAvailable: true, reserved: {}, reservedAvailable: true },
  })
  for (const problems of [[problem], []]) {
    // Reload between replies to clear the query cache.
    await page.goto("/system/cloud-providers")
    await expect(page.getByRole("button", { name: "Add provider" })).toBeVisible()
    await recordCalls(page, info(problems))
    await navigate(page, "/")
    await expect(page.getByRole("meter", { name: "nvidia-l40s GPUs in use in eu-central-1" })).toBeVisible()
    await expect(page.getByText("0/2 used")).toBeVisible()
    await expect(page.getByText(problem)).toBeVisible({ visible: problems.length > 0 })
    await navigate(page, "/clients/projects/prj-0001?tab=quota")
    await expect(page.getByTestId("gpu-status-nvidia-l40s")).toContainText("2 / 2")
    await expect(page.getByText(problem)).toBeVisible({ visible: problems.length > 0 })
  }
})
