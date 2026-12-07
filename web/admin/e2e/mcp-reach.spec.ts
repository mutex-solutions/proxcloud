import { expect, test } from "@playwright/test"
import { calls, recordCalls } from "./mock-calls.ts"

// The MCP endpoint check runs on a click only (it waits on outside URLs) and shows each row the API returns.
test("the MCP endpoint check shows the rows of the API's answer", async ({ page }) => {
  await page.goto("/system/hmac-keys")
  await expect(page.getByRole("table")).toBeVisible()
  await recordCalls(page, {
    "GET /admin/mcp/reach": {
      ok: false,
      checks: [
        { id: "resource-metadata", status: "ok", message: "200 in 12 ms; identity provider: https://id.example.com/realms/clients" },
        { id: "mcp-401", status: "ok", message: "401 in 9 ms" },
        { id: "mcp-stream", status: "fail", message: "no first byte of the listen stream: no answer in 5s" },
      ],
    },
  })
  expect(await calls(page, "GET", "/admin/mcp/reach")).toHaveLength(0)
  await page.getByRole("button", { name: "Check", exact: true }).click()
  await expect.poll(() => calls(page, "GET", "/admin/mcp/reach")).toHaveLength(1)
  await expect(page.getByRole("status")).toHaveText("A check failed: read the rows below.")
  const rows = page.getByRole("list", { name: "Connection checks" }).getByRole("listitem")
  await expect(rows).toHaveCount(3)
  await expect(rows.nth(2)).toContainText("mcp-stream")
  await expect(rows.nth(2)).toContainText("Failed")
  await expect(page.getByRole("button", { name: "Check again" })).toBeVisible()
})

// The mock app answers the check itself: without its handler the card would show an empty answer as a failure.
test("the mock app's MCP endpoint check passes with its seven rows", async ({ page }) => {
  await page.goto("/system/hmac-keys")
  await page.getByRole("button", { name: "Check", exact: true }).click()
  await expect(page.getByRole("status")).toHaveText("No check failed.")
  await expect(page.getByRole("list", { name: "Connection checks" }).getByRole("listitem")).toHaveCount(7)
})
