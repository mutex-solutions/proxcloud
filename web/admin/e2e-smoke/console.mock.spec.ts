import { expect, test } from "@playwright/test"
import { calls, recordCalls } from "../e2e/mock-calls.ts"

test("Back cannot discard an API key in flight or before it has been saved", async ({ page }) => {
  await page.goto("/dashboard")
  await page.getByRole("link", { name: "API keys", exact: true }).click()
  await page.getByRole("button", { name: "Generate key" }).first().click()
  await page.evaluate(async () => {
    const { setMockHandler } = await import("/src/lib/api.ts" as string)
    const { dispatch } = await import("/src/mocks/router.ts" as string)
    const pending = new Promise<void>((answer) => Object.assign(window, { answer }))
    setMockHandler(async (path: string, opts: { method?: string }) => {
      if (path === "/admin/hmac-keys" && opts.method === "POST") await pending
      return dispatch(path, opts)
    })
  })
  const dialog = page.getByRole("dialog")
  await dialog.getByLabel("Description (optional)").fill("Monthly export")
  await dialog.getByRole("button", { name: "Generate key" }).click()
  await expect(dialog.getByText("Generating…")).toBeVisible()
  const canUnload = () => page.evaluate(() => dispatchEvent(new Event("beforeunload", { cancelable: true })))
  await page.goBack()
  await expect(page).toHaveURL(/\/system\/hmac-keys$/)
  expect(await canUnload()).toBe(false)
  await page.evaluate(() => (window as unknown as { answer: () => void }).answer())
  await page.evaluate(() => { Object.defineProperty(navigator, "clipboard", { value: undefined }) })
  await dialog.getByRole("button", { name: "Copy Secret key" }).click()
  await expect(page.getByText(/Select and copy it manually/)).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(/\/system\/hmac-keys$/)
  await page.keyboard.press("Escape")
  expect(await canUnload()).toBe(false)
  await dialog.getByRole("button", { name: "I've saved it" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByText("Monthly export", { exact: true })).toBeVisible()
  expect(await canUnload()).toBe(true)
  await page.goBack()
  await expect(page).toHaveURL(/\/dashboard$/)
})

for (const rule of [false, true]) {
  test(`one ${rule ? "rule" : "plan"} on two clicks, then check the list after a lost reply`, async ({ page }) => {
    const list = rule ? "/admin/price-plan/pp-0002/rule" : "/admin/price-plan"
    const post = rule ? "/admin/price-plan/rule" : list
    const name = rule ? "Add rule" : "Create price plan"
    await page.goto(`/system/price-plans${rule ? "/pp-0002" : ""}`)
    await expect(page.getByText(rule ? "Reserved compute" : "Public standard", { exact: true })).toBeVisible()
    await page.evaluate(async ({ post, list }) => {
      const { setMockHandler } = await import("/src/lib/api.ts" as string)
      const { dispatch } = await import("/src/mocks/router.ts" as string)
      const calls: string[] = []
      Object.assign(window, { calls })
      setMockHandler(async (path: string, opts: { method?: string }) => {
        if (path === list || path === post) calls.push(opts.method ?? "GET")
        const result = await dispatch(path, opts)
        if (path === post && opts.method === "POST") throw new TypeError("Failed to fetch")
        return result
      })
    }, { post, list })
    await page.getByRole("button", { name, exact: true }).click()
    const dialog = page.getByRole("dialog")
    await dialog.getByLabel("Name", { exact: true }).fill("New rate")
    if (rule) {
      await dialog.getByLabel("Resource type").click()
      await page.getByRole("option", { name: "SERVER" }).click()
      await dialog.getByLabel("Priced attribute").click()
      await page.getByRole("option", { name: /vcpus/ }).click()
      await dialog.getByLabel("Price per unit").fill("0.01")
    }
    await dialog.getByRole("button", { name }).evaluate((button: HTMLButtonElement) => { button.click(); button.click() })
    await expect(page.getByText(/check .*list before trying again/i)).toBeVisible()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByText("New rate", { exact: true })).toBeVisible()
    expect(await page.evaluate(() => (window as unknown as { calls: string[] }).calls)).toEqual(["POST", "GET"])
  })
}

test("a rejected plan stays editable and can be submitted again", async ({ page }) => {
  await page.goto("/system/price-plans")
  await expect(page.getByText("Public standard", { exact: true })).toBeVisible()
  await recordCalls(page, { "POST /admin/price-plan": { apiError: { status: 400, message: "Invalid plan name" } } })
  await page.getByRole("button", { name: "Create price plan" }).click()
  const dialog = page.getByRole("dialog")
  const name = dialog.getByLabel("Name", { exact: true })
  const submit = dialog.getByRole("button", { name: "Create price plan" })
  await name.fill("Draft")
  await submit.click()
  await expect(page.getByText("Invalid plan name")).toBeVisible()
  await expect(name).toHaveValue("Draft")
  expect(await calls(page, "GET", "/admin/price-plan")).toHaveLength(0)
  await recordCalls(page)
  await name.fill("Corrected")
  await submit.click()
  await expect(page.getByText("Corrected", { exact: true })).toBeVisible()
})

test.describe("phone", () => {
  test.use({ viewport: { width: 390, height: 844 } })

  test("Docs and Console links keep their names without visible text", async ({ page }) => {
    await page.goto("/dashboard")
    await page.getByRole("link", { name: "Docs", exact: true }).click()
    await expect(page.getByRole("link", { name: "Console", exact: true })).toBeVisible()
  })

  for (const path of ["templates", "template-updates"]) {
    test(`${path} tabs scroll without widening the page`, async ({ page }) => {
      await page.goto(`/system/${path}`)
      const tabs = page.getByRole("tablist")
      await expect(tabs).toBeVisible()
      await page.evaluate(() => document.fonts.ready)
      expect(await tabs.evaluate((el) => el.scrollWidth > el.clientWidth && el.scrollLeft === 0)).toBe(true)
      await tabs.getByRole("tab").last().focus()
      await expect(tabs.getByRole("tab").last()).toBeInViewport()
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
    })
  }

  test("physical server settings stay within the viewport", async ({ page }) => {
    await page.goto("/system/physical-servers?tab=settings")
    await expect(page.getByRole("table", { name: "Tested nodes" })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
  })

  test("only overflowing runner tables need a keyboard scroll region", async ({ page }) => {
    await page.goto("/system/runners")
    const pools = page.getByRole("region", { name: "Runner pools" })
    await expect(pools).toHaveAttribute("tabindex", "0")
    await pools.press("ArrowRight")
    await expect.poll(() => pools.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0)
    await page.setViewportSize({ width: 1600, height: 900 })
    await expect(pools).toHaveCount(0)
    await expect(page.getByRole("table", { name: "Runner pools" })).toBeVisible()
  })
})
