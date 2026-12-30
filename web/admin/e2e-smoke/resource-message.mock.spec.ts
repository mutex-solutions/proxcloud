// What a resource's row says about its state reaches the operator, in the list and on its page, as it reaches its owner.
import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

test("the storage shortfalls filter covers every database, including one stopped with a full disk", async ({ page }) => {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  const normal = { id: "db-1", type: "DATABASE_CLUSTER", data: { database: { name: "orders", storage_gib: 40 } } }
  const short = { id: "db-2", type: "DATABASE_CLUSTER", data: { database: {
    name: "stock", storage_gib: 40, disk_full: true, status_message: "The disk is full.",
    storage_shortfall: { actual_gib: 20, missing_gib: 20, since: "2026-12-20T09:00:00Z", message: "Storage expansion is incomplete." },
  } } }
  await recordCalls(page, { "GET /admin/cloud-resource": [normal], "GET /admin/cloud-resource?type=DATABASE_CLUSTER": [normal, short] })
  await navigate(page, "/clients/cloud-resources")
  const filter = page.getByRole("combobox", { name: "Filter by type" })
  await filter.click()
  await page.getByRole("option", { name: "Storage shortfalls" }).click()
  const table = page.locator("table")
  await expect(table).toContainText("stock")
  await expect(table).not.toContainText("orders")
  await expect(table).toContainText("Stored: 40 GiB")
  await expect(table).toContainText("Smallest volume: 20 GiB")
  await expect(table).toContainText("Total missing: 20 GiB")
  await expect(table).toContainText(/First seen: .*Dec 2026/)
  await expect(table).toContainText("The disk is full.")
  await recordCalls(page, { "GET /admin/cloud-resource": [normal] })
  await page.getByRole("button", { name: "Refresh", exact: true }).click()
  await expect(page.getByText("No database storage shortfalls reported.")).toBeVisible()
  await filter.click()
  await page.getByRole("option", { name: "All types" }).click()
  await expect(table).toContainText("orders")
})

test("a database whose disk is full says so to the operator", async ({ page }) => {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  const full = "The disk is full. Grow the storage, and the database goes on by itself, usually within a few minutes."
  const database = { id: "db-1", type: "DATABASE_CLUSTER", externalId: "pc-d-1a2b3c4d", projectId: "p-1", project: { id: "p-1", name: "shop" }, data: { database: { name: "orders", status: "PROGRESSING", disk_full: true, status_message: full } } }
  await recordCalls(page, { "GET /admin/cloud-resource": [database], "GET /admin/cloud-resource/db-1": database })
  await navigate(page, "/clients/cloud-resources")
  await page.getByRole("combobox", { name: "Filter by type" }).click()
  await page.getByRole("option", { name: "database cluster" }).click()
  await expect(page.locator("table").getByText(full)).toBeVisible()
  await navigate(page, "/clients/cloud-resources/db-1")
  await expect(page.getByRole("status").filter({ hasText: full })).toBeVisible()
})

test("a database whose disk is almost full says so to the operator, beside what else its row says", async ({ page }) => {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  const warning = "The disk is 91 % full. Grow the storage before writes fail."
  const row = (id: string, database: Record<string, unknown>) => ({ id, type: "DATABASE_CLUSTER", externalId: id, projectId: "p-1", project: { id: "p-1", name: "shop" }, data: { database: { status: "READY", ...database } } })
  const almost = row("db-1", { name: "orders", replicas: 1, disk: { state: "almost_full", used_percent: 91, message: warning, instances: [{ name: "db-1-1", used_percent: 91 }] } })
  const both = row("db-2", { name: "stock", status: "PROGRESSING", status_message: "Waiting for room.", disk: { state: "almost_full", used_percent: 91, message: warning } })
  const stopped = row("db-3", { name: "mail", status: "PROGRESSING", disk_full: true, status_message: "The disk is full.", disk: { state: "full", message: "The disk is full: writes fail." } })
  const unknown = row("db-4", { name: "chat", disk: { state: "unknown" } })
  const fine = row("db-5", { name: "blog", replicas: 1, disk: { state: "ok", used_percent: 40, instances: [{ name: "db-5-1", used_percent: 40 }] } })
  const partly = row("db-6", { name: "wiki", replicas: 3, disk: { state: "unknown", instances: [{ name: "db-6-1", used_percent: 30 }] } })
  const uncovered = row("db-7", { name: "cache", engine: "valkey" })
  await recordCalls(page, { "GET /admin/cloud-resource": [almost, both, stopped, unknown, fine, partly, uncovered], "GET /admin/cloud-resource/db-1": almost })
  await navigate(page, "/clients/cloud-resources")
  const line = (name: string) => page.locator("table").getByRole("row").filter({ hasText: name })
  await expect(line("orders")).toContainText(warning)
  await expect(line("stock")).toContainText(`Waiting for room. ${warning}`)
  await expect(line("mail").locator("p[title]")).toHaveText("The disk is full.")
  await expect(line("chat").locator("p[title]")).toHaveCount(0)
  await expect(line("chat")).toContainText("Disk in use: Not known")
  await expect(line("blog")).toContainText("Disk in use: 40 %")
  await expect(line("wiki")).toContainText("Disk in use: db-6-1 30 %, the others are not known")
  for (const name of ["mail", "cache"]) await expect(line(name)).not.toContainText("Disk in use")
  await navigate(page, "/clients/cloud-resources/db-1")
  await expect(page.getByRole("status").filter({ hasText: warning })).toBeVisible()
  await expect(page.locator("dd", { hasText: /^91 %$/ })).toBeVisible()
})

// The row of what a project has in the container registry is flat, and its external id is the project's.
test("what a project stores in the container registry has its name and size, and the filter finds it", async ({ page }) => {
  await page.goto("/clients/projects")
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible()
  const registry = { id: "reg-1", type: "REGISTRY", externalId: "p-1", projectId: "p-1", project: { id: "p-1", name: "shop" }, data: { name: "Container registry", usedBytes: 1288490189, measuredAt: "2026-12-20T09:00:00Z", sizes: [{ at: "2026-12-20T09:00:00Z", gb: 1.2 }] } }
  const fn = { id: "fn-1", type: "FUNCTION", externalId: "pc-fn-1", projectId: "p-1", project: { id: "p-1", name: "shop" }, data: { name: "resize", status: "READY" } }
  await recordCalls(page, { "GET /admin/cloud-resource": [registry, fn], "GET /admin/cloud-resource/reg-1": registry })
  await navigate(page, "/clients/cloud-resources")
  const row = page.locator("table").getByRole("row").filter({ has: page.getByRole("link", { name: "Container registry", exact: true }) })
  await expect(row).toContainText("1.2 GiB stored")
  await expect(row).not.toContainText("unknown")
  await expect(page.locator("table").getByRole("row").filter({ has: page.getByRole("link", { name: "resize", exact: true }) })).toContainText(/ready/i) // flat too
  await page.getByRole("combobox", { name: "Filter by type" }).click()
  for (const name of ["sandbox", "kubernetes cluster", "database cluster", "function"]) await expect(page.getByRole("option", { name, exact: true })).toBeVisible()
  await page.getByRole("option", { name: "registry", exact: true }).click()
  await expect.poll(async () => (await calls(page, "GET", /^\/admin\/cloud-resource\?.*type=REGISTRY/)).length).toBe(1)
  await navigate(page, "/clients/cloud-resources/reg-1")
  await expect(page.getByRole("heading", { level: 1, name: "Container registry" })).toBeVisible()
  await expect(page.locator("dl")).toContainText("Stored1.2 GiB")
})
