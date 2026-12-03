import { expect, test, type Page } from "@playwright/test"

// A server create runs inside its request, so a proxy or the browser can give up while the server is still being
// built. Pressing Create again must send the same Idempotency-Key, so the API answers with the server the first
// try builds instead of building (and billing) a second one. The mock lists what each create carried in
// __mockCreates and answers the next creates with the statuses in __mockCreateAnswers instead of running them.
type Hooks = { __mockCreates?: { key?: string; name?: string }[]; __mockCreateAnswers?: number[] }

const creates = (page: Page) => page.evaluate(() => (globalThis as Hooks).__mockCreates ?? [])

async function fillForm(page: Page, name: string, answers: number[]) {
  await page.goto("/p/prj-aurora/servers/new")
  await page.getByRole("button", { name: /Ubuntu 24\.04/ }).click()
  await page.getByRole("button", { name: /m1\.small/ }).click()
  await page.getByLabel("Boot volume storage type").click()
  await page.getByRole("option", { name: "SSD", exact: true }).click()
  await page.getByText("net-private", { exact: true }).locator("..").getByRole("checkbox").click()
  await page.getByLabel("Server name").fill(name)
  await page.evaluate((a) => {
    ;(globalThis as Hooks).__mockCreateAnswers = a
  }, answers)
}

test("a create sent again after a timeout carries the same Idempotency-Key, a changed form a new one", async ({ page }) => {
  await fillForm(page, "web-1", [504, 504])
  const create = page.getByRole("button", { name: "Create server" })

  await create.click()
  await expect.poll(async () => (await creates(page)).length).toBe(1)
  await expect(create).toBeEnabled()
  await create.click()
  await expect.poll(async () => (await creates(page)).length).toBe(2)
  const [first, second] = await creates(page)
  expect(first.key).toBeTruthy()
  expect(second.key).toBe(first.key)

  await expect(create).toBeEnabled()
  await page.getByLabel("Server name").fill("web-2")
  await create.click()
  await expect(page).toHaveURL(/\/p\/prj-aurora\/servers$/)
  const third = (await creates(page))[2]
  expect(third.name).toBe("web-2")
  expect(third.key).toBeTruthy()
  expect(third.key).not.toBe(first.key)
})

test("over plain HTTP (no crypto.randomUUID) a key is still sent, and a create still running goes to Servers", async ({ page }) => {
  await page.addInitScript(() => {
    Object.defineProperty(Crypto.prototype, "randomUUID", { value: undefined, configurable: true })
  })
  await fillForm(page, "web-3", [409])

  await page.getByRole("button", { name: "Create server" }).click()
  await expect(page).toHaveURL(/\/p\/prj-aurora\/servers$/)
  await expect(page.getByText('Server "web-3" is still being created')).toBeVisible()
  const [only] = await creates(page)
  expect(only.key).toMatch(/^[0-9a-f]{32}$/)
})
