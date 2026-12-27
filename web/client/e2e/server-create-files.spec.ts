import { expect, test, type Page } from "@playwright/test"

test("disk files are absent unless the location offers them", async ({ page }) => {
  await page.goto("/p/prj-aurora/servers/new")
  await expect(page.getByRole("button", { name: /Ubuntu 24\.04/ })).toBeVisible()
  await expect(page.getByRole("button", { name: "From a disk file" })).toHaveCount(0)
})

async function fillFileForm(page: Page) {
  await page.addInitScript(() => Object.assign(globalThis, { __mockServerImport: true, __mockDiskUploads: [] }))
  await page.goto("/p/prj-aurora/servers/new")
  await page.getByRole("button", { name: "From a disk file" }).click()
  await expect(page.getByRole("button", { name: /Ubuntu 24\.04/ })).toHaveCount(0)
  const start = page.getByRole("checkbox", { name: "Start when ready" })
  await expect(start).toBeChecked()
  await start.click()
  await page.getByLabel("Disk 1 link").fill("https://example.invalid/disk?private=1")
  await page.getByRole("button", { name: "Add disk" }).click()
  await page.getByLabel("Disk 2 source").selectOption("file")
  await page.getByLabel("Disk 2 file").setInputFiles({ name: "other.vmdk", mimeType: "application/octet-stream", buffer: Buffer.from("disk") })
  await page.getByLabel("Firmware").selectOption("uefi")
  await page.getByRole("button", { name: /m1\.small/ }).click()
  await page.getByLabel("Boot volume storage type").click()
  await page.getByRole("option", { name: "SSD", exact: true }).click()
  await page.getByText("net-private", { exact: true }).locator("..").getByRole("checkbox").click()
  await page.getByLabel("Server name").fill("my-server")
}

const attempts = (page: Page) => page.evaluate(() => {
  const hooks = globalThis as typeof globalThis & { __mockDiskUploads: string[]; __mockCreates: unknown[] }
  return { uploads: hooks.__mockDiskUploads, creates: hooks.__mockCreates.length }
})

test("a linked boot disk and an uploaded second disk, handed over stopped", async ({ page }) => {
  await fillFileForm(page)
  const preview = page.locator("pre", { hasText: '"type": "SERVER"' })
  await expect(preview).not.toContainText("private=1")
  await expect(preview).not.toContainText("imageId")
  await expect(preview).toContainText('"format": "vmdk"')
  await expect(preview).toContainText('"uploadBytes": 4')
  await expect(preview).toContainText('"start": false')
  await expect(preview).toContainText('"firmware": "uefi"')
  await expect(page.getByTestId("create-price")).toContainText("virtual sizes")
  await page.getByRole("button", { name: "Create server" }).click()
  await expect(page).toHaveURL(/\/p\/prj-aurora\/servers$/)
  // The provider was busy once. Retry that slot, not the server create.
  const { uploads, creates } = await attempts(page)
  expect(creates).toBe(1)
  expect(uploads).toEqual([expect.stringMatching(/\/1$/), uploads[0]])
})

test("leaving the form while waiting for an upload slot stops retries", async ({ page }) => {
  await page.clock.install()
  await fillFileForm(page)
  await page.getByRole("button", { name: "Create server" }).click()
  await expect(page.getByRole("button", { name: "Waiting to upload…" })).toBeVisible()
  await page.getByRole("link", { name: "Cancel" }).click()
  await expect(page).toHaveURL(/\/p\/prj-aurora\/servers$/)
  await expect(page.getByRole("heading", { name: "Servers", exact: true })).toBeVisible()
  await page.clock.runFor(2_000)
  expect((await attempts(page)).uploads).toHaveLength(1)
})
