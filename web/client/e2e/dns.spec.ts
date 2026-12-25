import { expect, type Page, test } from "@playwright/test"

// The records of a zone are read with GET .../records, which a member who may only read the project can do. The actions
// need the manage permission.
test("the records of a zone show without an action call", async ({ page }) => {
  await page.goto("/p/prj-aurora/dns")
  await page.getByRole("row", { name: /shop\.example\.org/ }).getByRole("button", { name: "Records" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("row", { name: /www\.shop\.example\.org/ })).toContainText("203.0.113.10")
  // The zone's own NS records have no delete button: the operator sets them.
  await expect(dialog.getByRole("button", { name: /^Delete / })).toHaveCount(1)
  const sent = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
  expect(sent.filter((c) => /^GET .*\/records$/.test(c))).toHaveLength(1)
  expect(sent.filter((c) => c.endsWith("/action"))).toHaveLength(0)
})

// A zone at Cloudflare is only connected here. The page must not say that removing it deletes the domain.
test("a zone at Cloudflare is disconnected, not deleted", async ({ page }) => {
  await page.goto("/p/prj-aurora/dns")
  const row = page.getByRole("row", { name: /example\.net/ }).filter({ hasText: "ada.ns.example.com" })
  await expect(row).toContainText("Cloudflare, once the domain uses its name servers")
  await expect(page.getByRole("row", { name: /shop\.example\.org/ })).toContainText("This cloud")
  await row.getByRole("button", { name: "Disconnect" }).click()
  const dialog = page.getByRole("dialog", { name: "Disconnect example.net.?" })
  await expect(dialog).toContainText("your own records stay at Cloudflare")
  await expect(dialog).not.toContainText("stops resolving")
  await dialog.getByRole("button", { name: "Disconnect zone" }).click()
  await expect(page.getByText("Zone disconnected")).toBeVisible()
  await expect(page.getByRole("row", { name: /shop\.example\.org/ })).toBeVisible() // the table is back from behind the dialog
  await expect(row).toHaveCount(0)
})

// Only Cloudflare says Auto with a TTL of 1. On PowerDNS it is one second.
test("a TTL of 1 is Auto at Cloudflare alone", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as { __mockRecordTtl?: number }).__mockRecordTtl = 1
  })
  await page.goto("/p/prj-aurora/dns")
  for (const [zone, ttl] of [["shop.example.org.", "1"], ["example.net.", "Auto"]]) {
    await page.getByRole("row").filter({ has: page.getByRole("cell", { name: zone, exact: true }) }).getByRole("button", { name: "Records" }).click()
    const cells = page.getByRole("dialog").getByRole("row", { name: `www.${zone}` }).getByRole("cell")
    await expect(cells.nth(2)).toHaveText(ttl)
    await page.keyboard.press("Escape")
    await expect(page.getByRole("dialog")).toHaveCount(0)
  }
})

const served = { serviceId: "svc-dns-1", provider: "powerdns", region: "RegionOne", resourceTypes: ["DNS_ZONE"] }
const compute = { serviceId: "svc-pve-1", provider: "proxmox", region: "RegionOne", resourceTypes: ["SERVER"] }
const connected = { serviceId: "svc-dns-hosted", provider: "dns-hosted", region: "RegionOne", resourceTypes: ["DNS_ZONE"] }

async function emptyPage(page: Page, locations: unknown[]) {
  await page.addInitScript((l) => {
    ;(globalThis as { __mockLocations?: unknown[] }).__mockLocations = l
  }, locations)
  await page.goto("/p/prj-aurora/dns")
  for (const [button, confirm] of [["Disconnect", "Disconnect zone"], ["Delete", "Delete zone"]]) {
    await page.getByRole("table").getByRole("button", { name: button, exact: true }).click()
    await page.getByRole("dialog").getByRole("button", { name: confirm }).click()
    await expect(page.getByRole("dialog")).toHaveCount(0)
  }
  await expect(page.getByText("No DNS zones")).toBeVisible()
}

// A project that cannot connect a domain reads nothing of Cloudflare, also when it has no provider of zones at all.
for (const [what, locations] of [["no provider of zones", [compute]], ["PowerDNS alone", [compute, served]]] as const) {
  test(`without a provider for zones at Cloudflare the page does not name it: ${what}`, async ({ page }) => {
    await emptyPage(page, [...locations])
    await expect(page.getByText("Create a zone for a domain you own.")).toBeVisible()
    await expect(page.getByRole("main").getByText(/Cloudflare/)).toHaveCount(0)
    await expect(page.getByRole("button", { name: "Create zone" })).toBeEnabled({ enabled: locations.length > 1 })
  })
}

// Which zone is served where is a question only while one is at Cloudflare.
test("without a zone at Cloudflare the page has no column for it", async ({ page }) => {
  await page.addInitScript((l) => {
    ;(globalThis as { __mockLocations?: unknown[] }).__mockLocations = l
  }, [compute, served])
  await page.goto("/p/prj-aurora/dns")
  const column = page.getByRole("columnheader", { name: "Served by" })
  await expect(column).toBeVisible()
  await page.getByRole("table").getByRole("button", { name: "Disconnect", exact: true }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Disconnect zone" }).click()
  // Behind an open dialog nothing has a role, so wait until the table is back.
  await expect(page.getByRole("row", { name: /shop\.example\.org/ })).toBeVisible()
  await expect(page.getByRole("button", { name: "Disconnect", exact: true })).toHaveCount(0)
  await expect(column).toHaveCount(0)
})

// A provider for zones at Cloudflare creates none, so the button stays off and the page says what to do instead.
test("with a provider for zones at Cloudflare alone the page says how to connect one", async ({ page }) => {
  await emptyPage(page, [connected])
  await expect(page.getByText("A domain you have at Cloudflare can be connected with the API.")).toBeVisible()
  await expect(page.getByRole("button", { name: "Create zone" })).toBeDisabled()
})

test("with both providers a zone is created at the one that serves zones", async ({ page }) => {
  await page.addInitScript((l) => {
    ;(globalThis as { __mockLocations?: unknown[] }).__mockLocations = l
  }, [connected, served])
  await page.goto("/p/prj-aurora/dns")
  await expect(page.getByText("can stay there and be connected with the API")).toBeVisible()
  await page.getByRole("button", { name: "Create zone" }).click()
  await expect(page.getByRole("dialog", { name: "Create zone" })).toBeVisible()
})
