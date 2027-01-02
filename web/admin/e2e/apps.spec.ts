import { expect, test } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

const offer = "Offer Web server with HTTPS"
const path = "/admin/apps/web-server"

test("an operator can offer an app despite missing images and stop offering it again", async ({ page }) => {
  await page.goto("/dashboard")
  const link = page.getByRole("link", { name: "Apps", exact: true })
  await expect(link).toBeVisible()
  await recordCalls(page)
  await link.click()
  const toggle = page.getByRole("switch", { name: offer })
  await expect(toggle).not.toBeChecked()
  await page.getByRole("button", { name: "Show details" }).click()
  await expect(page.getByText("Secondary Proxmox: Missing images: debian-13")).toBeVisible()
  await toggle.click()
  await expect(toggle).toBeChecked()
  await toggle.click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Installed apps go on and can be changed and deleted. Nobody can install a new one.")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(toggle).toBeChecked()
  expect(await calls(page, "PUT", path)).toHaveLength(1)
  await toggle.click()
  await dialog.getByRole("button", { name: "Stop offering" }).click()
  await expect(toggle).not.toBeChecked()
  expect((await calls(page, "PUT", path)).map((call) => call.body)).toEqual([{ enabled: true }, { enabled: false }])
})

test("a read-only operator can inspect app offers but cannot change them", async ({ page }) => {
  await page.goto("/docs")
  await expect(page.getByRole("main")).toBeVisible()
  await recordCalls(page, { "GET /admin/me": { role: "VIEWER", permissions: ["admin:service:read"] } })
  await navigate(page, "/system/apps")
  await expect(page.getByRole("link", { name: "Apps", exact: true })).toBeVisible()
  await expect(page.getByRole("switch", { name: offer })).toBeDisabled()
  await page.getByRole("button", { name: "Show details" }).click()
  await expect(page.getByText("Secondary Proxmox: Missing images: debian-13")).toBeVisible()
  expect(await calls(page, "PUT", path)).toHaveLength(0)
})

test("an operator can list the apps of all projects", async ({ page }) => {
  await page.goto("/clients/cloud-resources")
  await page.getByRole("combobox", { name: "Filter by type" }).click()
  await page.getByRole("option", { name: "app", exact: true }).click()
  await expect(page.getByRole("combobox", { name: "Filter by type" })).toHaveText("app")
})
