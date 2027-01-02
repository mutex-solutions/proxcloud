import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

const list = "/admin/outbound-mail"
const path = `${list}/app-mail-01`
const uuid = "6f0c6c52-5a0e-4a7e-9a39-0d5d1c1b0a01"
const request = {
  id: "app-mail-01", state: "ASKED", wanted: true, applied: true, open: false, projectId: "prj-0001", projectName: "acme-production",
  serviceId: "svc-proxmox-01", serviceName: "Primary Proxmox", appName: "mail", domain: "example.org", serverId: "114", uuid,
  publicIp: "203.0.113.24", mailboxIp: "203.0.113.25", hostName: "mx.example.org", pointer: [], note: "", askedAt: "2026-12-30T08:15:00Z",
}
const card = (page: Page) => page.getByRole("heading", { name: "Outgoing mail" })
const row = (page: Page, domain: string) => page.getByRole("row").filter({ hasText: domain })

async function openApps(page: Page, overrides: Record<string, unknown> = {}) {
  await page.goto("/docs")
  await expect(page.getByRole("main")).toBeVisible()
  await recordCalls(page, overrides)
  await navigate(page, "/system/apps")
  await expect(page.getByRole("switch", { name: "Offer Web server with HTTPS" })).toBeVisible()
}

test("without requests and held addresses there is no card", async ({ page }) => {
  await openApps(page, { [`GET ${list}`]: { requests: [], held: [] } })
  await expect.poll(async () => (await calls(page, "GET", list)).length).toBeGreaterThan(0)
  await expect(card(page)).toHaveCount(0)
  await expect(page.getByRole("heading", { name: "Held addresses" })).toHaveCount(0)
})

test("an operator allows direct mail with a note and takes it back", async ({ page }) => {
  await openApps(page)
  const first = row(page, "example.org")
  for (const text of ["Waiting", "114", "203.0.113.24", "203.0.113.25", "Should be mx.example.org", "Last seen: static-24.example.net."]) await expect(first).toContainText(text)
  await expect(first.getByRole("link", { name: "acme-production" })).toHaveAttribute("href", /\/clients\/projects\/prj-0001$/)
  await first.getByRole("button", { name: "Allow" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("First check that the reverse name of 203.0.113.24 is mx.example.org.")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  expect(await calls(page, "PUT", path)).toHaveLength(0)
  await first.getByRole("button", { name: "Allow" }).click()
  await dialog.getByLabel("The customer sees this note").fill("  <b>Welcome</b> ")
  await dialog.getByRole("button", { name: "Allow" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(first).toContainText("Allowed")
  await expect(first).toContainText("Note: <b>Welcome</b>")
  await expect(first.getByRole("button", { name: "Allow" })).toHaveCount(0)
  await first.getByRole("button", { name: "Take back" }).click()
  await expect(dialog).toContainText("New connections are closed. Mail then waits on the gateway for up to 5 days")
  await dialog.getByRole("button", { name: "Take back" }).click()
  await expect(first).toContainText("Refused")
  expect((await calls(page, "PUT", path)).map((c) => c.body)).toEqual([
    { state: "ALLOWED", uuid, note: "<b>Welcome</b>" }, { state: "REFUSED", uuid, note: "" },
  ])
})

test("an operator refuses a request; apps with a relay are behind Show all", async ({ page }) => {
  await openApps(page)
  await expect(row(page, "example.com")).toHaveCount(0)
  await page.getByRole("button", { name: "Show all" }).click()
  await expect(row(page, "example.com")).toContainText("Uses a relay")
  await row(page, "example.org").getByRole("button", { name: "Refuse" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Refuse" }).click()
  await expect(row(page, "example.org")).toContainText("Refused")
  expect((await calls(page, "PUT", path)).map((c) => c.body)).toEqual([{ state: "REFUSED", uuid, note: "" }])
})

test("a refusal that is not written yet says that the port is open, until the host answers", async ({ page }) => {
  const refused = { ...request, state: "REFUSED", applied: false, open: true }
  await openApps(page, { [`GET ${list}`]: { requests: [refused, { ...refused, id: "app-mail-02", domain: "example.com", hostName: "mx.example.com", state: "ALLOWED", open: false }], held: [] } })
  await expect(row(page, "example.org")).toContainText("Port 25 is still open")
  await expect(row(page, "example.org")).toContainText("Will be set when the server's host answers")
  await expect(row(page, "example.com")).toContainText("Will be set when the server's host answers")
  await expect(row(page, "example.com")).not.toContainText("Port 25 is still open")
  await recordCalls(page, { [`GET ${list}`]: { requests: [{ ...refused, applied: true, open: false }], held: [] } })
  await expect(row(page, "example.org")).not.toContainText("Will be set", { timeout: 10_000 })
  await expect(row(page, "example.org")).not.toContainText("Port 25 is still open")
  await expect(row(page, "example.org")).toContainText("Refused")
})

test("a new request is read again until its closed port is written", async ({ page }) => {
  await openApps(page, { [`GET ${list}`]: { requests: [{ ...request, applied: false }], held: [] } })
  await expect(row(page, "example.org")).toContainText("Waiting")
  await expect(row(page, "example.org")).toContainText("Will be set when the server's host answers")
  await expect(row(page, "example.org")).not.toContainText("Port 25 is still open")
  await recordCalls(page, { [`GET ${list}`]: { requests: [request], held: [] } })
  await expect(row(page, "example.org")).not.toContainText("Will be set", { timeout: 10_000 })
  await expect(row(page, "example.org")).toContainText("Waiting")
})

test("a refusal that is not written shows the open port also when the list cannot be read again", async ({ page }) => {
  await openApps(page, { [`GET ${list}`]: { requests: [{ ...request, state: "ALLOWED", open: true }], held: [] } })
  await expect(row(page, "example.org")).toContainText("Allowed")
  await recordCalls(page, {
    [`PUT ${path}`]: { ...request, state: "REFUSED", applied: false, open: true },
    [`GET ${list}`]: { apiError: { status: 503, message: "Database not available" } },
  })
  await row(page, "example.org").getByRole("button", { name: "Take back" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Take back" }).click()
  await expect(page.getByRole("alert")).toContainText("Database not available", { timeout: 10_000 })
  await expect(row(page, "example.org")).toContainText("Refused")
  await expect(row(page, "example.org")).toContainText("Port 25 is still open")
  await recordCalls(page, { [`GET ${list}`]: { requests: [{ ...request, state: "REFUSED" }], held: [] } })
  await expect(row(page, "example.org")).not.toContainText("Port 25 is still open", { timeout: 15_000 })
  await expect(row(page, "example.org")).not.toContainText("Will be set")
  await expect(row(page, "example.org")).toContainText("Refused")
  await expect(page.getByRole("alert")).toHaveCount(0)
})

test("a gateway that was replaced meanwhile is read again", async ({ page }) => {
  await openApps(page, { [`PUT ${path}`]: { apiError: { status: 409, message: "The mail gateway has changed. Reload the request." } } })
  await row(page, "example.org").getByRole("button", { name: "Allow" }).click()
  const before = (await calls(page, "GET", list)).length
  await page.getByRole("dialog").getByRole("button", { name: "Allow" }).click()
  await expect(page.getByRole("alert")).toContainText("The mail gateway of example.org is another server now. The list was read again.")
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await expect.poll(async () => (await calls(page, "GET", list)).length).toBeGreaterThan(before)
  await expect(row(page, "example.org")).toContainText("Waiting")
})

test("another error stays in the dialog", async ({ page }) => {
  await openApps(page, { [`PUT ${path}`]: { apiError: { status: 503, message: "Apps are not configured" } } })
  await row(page, "example.org").getByRole("button", { name: "Refuse" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("The customer sees this note").fill("Use a relay")
  await dialog.getByRole("button", { name: "Refuse" }).click()
  await expect(dialog.getByRole("alert")).toContainText("Apps are not configured")
  await expect(dialog.getByLabel("The customer sees this note")).toHaveValue("Use a relay")
})

test("an operator gives a held address free after a warning", async ({ page }) => {
  await openApps(page)
  const held = row(page, "203.0.113.19")
  await expect(held).toContainText("mx.example.net leads here")
  await held.getByRole("button", { name: "Give free" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Mail sent to example.net would reach the next owner of this address.")
  expect(await calls(page, "DELETE", /held/)).toHaveLength(0)
  await dialog.getByRole("button", { name: "Give free" }).click()
  await expect(page.getByRole("heading", { name: "Held addresses" })).toHaveCount(0)
  expect((await calls(page, "DELETE", /held/)).map((c) => c.path)).toEqual([`${list}/held/app-mail-00-gateway`])
})

test("a read-only operator sees the list and no button works", async ({ page }) => {
  await openApps(page, { "GET /admin/me": { role: "VIEWER", permissions: ["admin:service:read"] } })
  for (const name of ["Allow example.org", "Refuse example.org", "Give free 203.0.113.19"]) await expect(page.getByRole("button", { name })).toBeDisabled()
})
