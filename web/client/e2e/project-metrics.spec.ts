import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

// In the mock API prj-aurora has project metrics and prj-staging has not (src/mocks/handlers/platform.ts).
const members = (pid: string) => `/p/${pid}/org/members`
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const radio = (page: Page, name: string) => page.getByRole("dialog").getByRole("radio", { name: new RegExp(`^${name}`) })
const job = (page: Page) => page.getByRole("region", { name: "Prometheus job" })

async function newAccount(page: Page) {
  await page.getByRole("tab", { name: "Service accounts" }).click()
  await button(page, "New service account").click()
}

async function newToken(page: Page) {
  await page.getByRole("tab", { name: "Access tokens" }).click()
  await button(page, "New access token").click()
}

async function createMetricsToken(page: Page) {
  await radio(page, "Metrics").check()
  await page.getByLabel("Name", { exact: true }).fill("prometheus")
  await button(page, "Create token").click()
  return page.getByLabel("Access token", { exact: true }).inputValue()
}

test("a site without project metrics does not show the level, also while the answer is awaited", async ({ page }) => {
  await page.goto(members("prj-staging"))
  await newToken(page)
  await expect(radio(page, "Read")).toBeChecked()
  await page.waitForLoadState("networkidle")
  await expect(radio(page, "Metrics")).toHaveCount(0)
  await button(page, "Cancel").click()
  await newAccount(page)
  await page.getByLabel("Name", { exact: true }).fill("monitoring")
  await button(page, "Create account").click()
  await page.getByRole("link", { name: "Tokens for monitoring" }).click()
  await button(page, "New access token").click()
  await expect(radio(page, "Read")).toBeVisible()
  await expect(radio(page, "Metrics")).toHaveCount(0)

  await page.addInitScript(() => {
    (globalThis as { __mockLatency?: (call: string) => number | undefined }).__mockLatency = (call) => call.startsWith("GET /init/") ? 60_000 : undefined
  })
  await page.goto(members("prj-aurora"))
  await newToken(page)
  await expect(radio(page, "Read")).toBeChecked()
  await expect(radio(page, "Metrics")).toHaveCount(0)
})

test("a service account of level read gets a metrics token, and the account itself cannot have the level", async ({ page }) => {
  await page.goto(members("prj-aurora"))
  await newAccount(page)
  await expect(radio(page, "Full")).toBeVisible()
  await expect(radio(page, "Metrics")).toHaveCount(0)
  await page.getByLabel("Name", { exact: true }).fill("monitoring")
  await button(page, "Create account").click()
  await page.getByRole("link", { name: "Tokens for monitoring" }).click()
  await button(page, "New access token").click()
  await expect(radio(page, "Manage")).toHaveCount(0)
  const dialog = page.getByRole("dialog")
  await expect(radio(page, "Read")).toBeChecked()
  await expect(dialog).toContainText("S3 keys and cluster logins can still work")
  await radio(page, "Metrics").check()
  await expect(dialog).not.toContainText("S3 keys and cluster logins can still work")
  await expect(dialog).not.toContainText("when you leave the project")
  await createMetricsToken(page)
  await expect(job(page)).toBeVisible()
  await button(page, "Done").click()
  await expect(page.getByRole("cell", { name: "metrics", exact: true })).toBeVisible()
})

test("the Prometheus job is shown once with the token, which closing and changing project forget", async ({ page }) => {
  await page.goto(members("prj-aurora"))
  const dialog = page.getByRole("dialog")
  for (const leave of ["close", "project"]) {
    await newToken(page)
    await radio(page, "Metrics").check()
    await expect(dialog.getByRole("status")).toContainText("use a token of a service account")
    const secret = await createMetricsToken(page)
    expect(secret).toMatch(/^pct_[0-9a-f]{40}$/)
    await expect(job(page)).toContainText("credentials_file: /etc/prometheus/proxcloud-token")
    await expect(job(page)).not.toContainText(secret)
    await expect(dialog.getByRole("region", { name: /curl|MCP/ })).toHaveCount(0)
    await expect(dialog.getByRole("link", { name: "Project metrics guide" })).toHaveAttribute("href", "/docs/guides/project-metrics")
    if (leave === "close") await button(page, "Done").click()
    else {
      await page.evaluate((next) => {
        history.pushState({}, "", next)
        window.dispatchEvent(new PopStateEvent("popstate"))
      }, members("prj-staging"))
      await expect(page.getByRole("button", { name: "aurora-staging" })).toBeVisible()
    }
    await expect(dialog).toHaveCount(0)
    expect(await page.content()).not.toContain(secret)
    expect(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))).not.toContain(secret)
  }
})

test("a refusal shows the server's message and the token can be tried again", async ({ page }) => {
  await page.goto(members("prj-aurora"))
  await newToken(page)
  await radio(page, "Metrics").check()
  await page.getByLabel("Name", { exact: true }).fill("prometheus")
  await page.evaluate(() => {
    const mock = globalThis as { __mockFail?: (call: string) => number | undefined; __mockFailMessage?: string }
    mock.__mockFail = (call) => call.startsWith("POST ") && call.endsWith("/access-tokens") ? 403 : undefined
    mock.__mockFailMessage = "The operator has not enabled project metrics."
  })
  await button(page, "Create token").click()
  await expect(page.getByRole("dialog").getByRole("alert")).toHaveText("The operator has not enabled project metrics.")
  await expect(button(page, "Create token")).toBeEnabled()
})

for (const [apiUrl, scheme, target, path] of [
  ["/api/v1", "http", "localhost:5273", "/api/v1"],
  ["https://api.example.com/api/v1/", "https", "api.example.com", "/api/v1"],
  ["https://cloud.example.com:8443/portal/api/v1", "https", "cloud.example.com:8443", "/portal/api/v1"],
]) {
  test(`the job for the API address ${apiUrl}`, async ({ page }) => {
    await page.route("**/config.js", (route) => route.fulfill({
      contentType: "text/javascript", body: `window.__PROXCLOUD__ = ${JSON.stringify({ apiUrl })}`,
    }))
    await page.goto(members("prj-aurora"))
    await newToken(page)
    await createMetricsToken(page)
    await expect(job(page)).toHaveText(`scrape_configs:
  - job_name: proxcloud-project
    scrape_interval: 60s
    scheme: ${scheme}
    metrics_path: ${path}/project/prj-aurora/metrics
    authorization:
      credentials_file: /etc/prometheus/proxcloud-token
    static_configs:
      - targets: ["${target}"]`, { useInnerText: true })
  })
}

for (const width of [1280, 390]) {
  for (const theme of ["light", "dark"]) {
    test(`both steps of the dialog fit and are accessible at ${width}px, ${theme}`, async ({ page }, info) => {
      await page.setViewportSize({ width, height: 800 })
      await page.emulateMedia({ reducedMotion: "reduce" })
      await page.addInitScript((t) => localStorage.setItem("proxcloud.theme", t), theme)
      await page.goto(members("prj-aurora"))
      await newToken(page)
      const dialog = page.getByRole("dialog")
      const check = async (step: string) => {
        expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
        await page.screenshot({ path: info.outputPath(`${step}.png`) })
        expect((await new AxeBuilder({ page }).include('[role="dialog"]').analyze()).violations.map((v) => v.id)).toEqual([])
      }
      await expect(dialog.getByRole("group", { name: "Level" })).toBeVisible()
      await radio(page, "Read").focus()
      await page.keyboard.press("ArrowUp")
      await expect(radio(page, "Metrics")).toBeChecked()
      await check("choose")
      await createMetricsToken(page)
      await check("created")
    })
  }
}

test("the guide opens from the sidebar and the access token guide links to it", async ({ page }) => {
  await page.goto("/docs/guides/project-access-tokens")
  await page.getByRole("main").getByRole("link", { name: "metrics for Prometheus" }).click()
  await expect(page.getByRole("heading", { level: 1, name: "Project metrics for Prometheus" })).toBeVisible()
  await expect(page.getByRole("link", { name: "Project metrics for Prometheus", exact: true })).toHaveAttribute("href", "/docs/guides/project-metrics")
  await expect(page.getByRole("cell", { name: "proxcloud_resource_state" })).toBeVisible()
  await page.setViewportSize({ width: 390, height: 800 })
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
})

for (const [url, heading] of [
  ["/docs/guides/project-access-tokens#run-a-job-as-a-service-account", "Run a job as a service account"],
  ["/docs/guides/project-metrics#limits", "Limits"],
]) {
  test(`${url} is at its heading, with the focus, also when the site setting arrives late`, async ({ page }) => {
    await page.addInitScript(() => {
      (globalThis as { __mockLatency?: (call: string) => number | undefined }).__mockLatency = (call) => call === "GET /platform-configuration/default" ? 2_000 : undefined
    })
    await page.goto(url)
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    await expect(page.getByRole("link", { name: "Project metrics for Prometheus", exact: true })).toBeVisible()
    const target = page.getByRole("heading", { name: heading, exact: true })
    await expect(target).toBeFocused()
    await expect(target).toBeInViewport()
  })
}
