import { expect, test, type Page } from "@playwright/test"

// The branch picker of a function built from GitHub, on the production build. The session and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "sbx", region: "r1" }

// branches: what GitHub lists for the repository, or undefined while it does not answer.
async function serve(page: Page, branches: () => string[] | undefined, others: Record<string, unknown> = {}) {
  const sent: unknown[] = [], asked: string[] = []
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [at] }
  const answers: Record<string, unknown> = {
    "GET /user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "GET /project": [project],
    "GET /project/p1": project,
    "GET /project/p1/service": [{ id: "sbx", type: "CLOUD", status: "PUBLIC", provider: "sandbox", functions: {
      domain: "sbx.example.com", minInstances: 0, maxMinInstances: 1, idleSeconds: 300, minIdleSeconds: 60, maxIdleSeconds: 3600,
      maxCpuMillis: 2000, maxMemoryMi: 4096, maxFunctions: 20, maxInstances: 5, defaultConcurrency: 50, maxConcurrency: 1000 } }],
    "GET /project/p1/resource-types": [{ ...at, location: "sbx", provider: "sandbox", displayName: "City", resourceTypes: ["SANDBOX"] }],
    "GET /init/p1": { features: {} },
    "GET /project/p1/functions": [],
    "GET /project/p1/github": { purpose: "builds", buildsEnabled: true, installations: [{ id: 12, account: "acme", repositories: [{ id: 45, full_name: "acme/api", default_branch: "main" }] }] },
    ...others,
  }
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), url = request.url().slice(API.length)
    const call = `${request.method()} ${url.split("?")[0]}`
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const refuse = (code: number, message: string) => route.fulfill({ status: code, headers: CORS, json: { errors: { code, message } } })
    if (call === "GET /project/p1/github/branches") {
      asked.push(url)
      const names = branches()
      return names ? route.fulfill({ headers: CORS, json: { data: { branches: names } } }) : refuse(502, "Could not list the branches on GitHub")
    }
    if (call === "PATCH /project/p1/functions/fn-1") {
      sent.push(request.postDataJSON())
      return route.fulfill({ status: 202, headers: CORS, json: { data: { id: "fn-1", name: "api" } } })
    }
    if (call === "POST /project/p1/functions") {
      sent.push(request.postDataJSON().source)
      return route.fulfill({ status: 202, headers: CORS, json: { data: { id: "fn-1", name: "api" } } })
    }
    return answers[call] ? route.fulfill({ headers: CORS, json: { data: answers[call] } }) : refuse(404, "not found")
  })
  await page.goto("/p/p1/functions")
  return { sent, asked }
}

async function open(page: Page, branches: () => string[] | undefined, others?: Record<string, unknown>) {
  const { sent, asked } = await serve(page, branches, others)
  await page.getByRole("button", { name: "New function", exact: true }).first().click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("api")
  await form.getByLabel("Build from a GitHub repository", { exact: true }).click()
  await expect(form.getByLabel("Branch", { exact: true })).toBeDisabled()
  expect(asked).toEqual([])
  await form.getByLabel("Connected repository", { exact: true }).click()
  await page.getByRole("option", { name: /^acme\/api/ }).click()
  return { form, sent, asked, branch: form.getByLabel("Branch", { exact: true }), create: form.getByRole("button", { name: "Create function", exact: true }) }
}

test("offers the repository's branches, starts on the default and sends the chosen one", async ({ page }) => {
  const { sent, asked, branch, create } = await open(page, () => ["main", "release/2"])
  await expect(branch).toHaveText("main (default)")
  await branch.click()
  await expect(page.getByRole("option")).toHaveText(["main (default)", "release/2"])
  await page.getByRole("option", { name: "release/2", exact: true }).click()
  await expect(branch).toHaveText("release/2")
  await create.click()
  await expect.poll(() => sent).toEqual([{ linkId: "12", repositoryId: 45, branch: "release/2", rootDir: "", dockerfile: "Dockerfile", autoDeploy: false }])
  expect(asked).toEqual(["/project/p1/github/branches?linkId=12&repositoryId=45"])
})

test("a withdrawn Buildpacks offer refreshes the location without changing the draft", async ({ page }) => {
  const functions = { domain: "sbx.example.com", buildpacks: true }
  const { form, sent, create } = await open(page, () => ["main"], {
    "GET /project/p1/service": [{ id: "sbx", provider: "sandbox", functions }],
  })
  const method = form.getByLabel("Build method", { exact: true })
  await expect(method).toHaveValue("dockerfile")
  await method.selectOption("buildpacks")
  await expect(form.getByLabel("Dockerfile path")).toHaveCount(0)
  await page.route(`${API}/project/p1/functions`, route => {
    if (route.request().method() !== "POST") return route.fallback()
    sent.push(route.request().postDataJSON().source)
    functions.buildpacks = false
    return route.fulfill({ status: 409, headers: CORS, json: { errors: { code: 409, message: "Buildpacks are not available at this location." } } })
  })
  await create.click()
  await expect.poll(() => sent).toEqual([{ linkId: "12", repositoryId: 45, branch: "main", rootDir: "", buildMethod: "buildpacks", autoDeploy: false }])
  await expect(create).toBeDisabled()
  await expect(method).toHaveValue("buildpacks")
  await method.selectOption("dockerfile")
  await expect(create).toBeEnabled()
})

test("a failed list says why, keeps the default, and can be loaded again", async ({ page }) => {
  let names: string[] | undefined
  const { form, branch } = await open(page, () => names)
  await expect(form.getByRole("alert")).toHaveText("Could not list the branches on GitHub. You can also enter the branch name.")
  await expect(branch).toHaveValue("main")
  await branch.fill("release/2")
  names = ["main"]
  await form.getByRole("button", { name: "Load branches again", exact: true }).click()
  await expect(branch).toHaveText("release/2")
  await expect(form.getByText("GitHub does not list this branch now.", { exact: true })).toBeVisible()
})

test("a list that cannot be refreshed lets the name be typed again", async ({ page }) => {
  await page.clock.install()
  let names: string[] | undefined = ["main", "release/2"]
  const { form, asked, branch } = await open(page, () => names)
  await expect(branch).toHaveText("main (default)")
  await branch.click()
  await page.getByRole("option", { name: "release/2", exact: true }).click()
  names = undefined
  await page.clock.fastForward(60_000) // the list is stale
  const fromRepo = form.getByLabel("Build from a GitHub repository", { exact: true })
  await fromRepo.click()
  await fromRepo.click()
  await expect(form.getByRole("alert")).toHaveText("Could not list the branches on GitHub. You can also enter the branch name.")
  expect(asked).toHaveLength(2)
  await expect(branch).toHaveValue("release/2")
  await branch.fill("release/3")
  names = ["main", "release/3"]
  await form.getByRole("button", { name: "Load branches again", exact: true }).click()
  await expect(branch).toHaveText("release/3")
})

test("a function keeps its builds and the way back to an image when the project's grant is gone", async ({ page }) => {
  const source = { linkId: "12", repositoryId: 45, repository: "acme/api", branch: "main", rootDir: "", dockerfile: "Dockerfile", autoDeploy: true, paused: false, sourceError: "The repository is not connected to this project any more" }
  const fn = {
    id: "fn-1", name: "api", serviceId: "sbx", status: "READY", url: "https://api-1.sbx.example.com", image: "registry.example.com/p1/functions/fn-1@sha256:" + "a".repeat(64), source,
    port: 8080, cpuMillis: 250, memoryMi: 256, idleSeconds: 300, minInstances: 0, maxInstances: 1, concurrency: 50, instances: 0, env: {}, createdAt: "2026-12-30T12:00:00Z",
  }
  const { sent } = await serve(page, () => undefined, {
    "GET /project/p1/github": { purpose: "builds", buildsEnabled: false, installations: [] },
    "GET /project/p1/functions": [fn],
    "GET /project/p1/functions/fn-1": fn,
    "GET /project/p1/functions/fn-1/builds": [{ ...source, id: "b-1", state: "DEPLOYED", trigger: "push", commit: "abc123", createdAt: "2026-12-30T12:00:00Z" }],
  })
  await page.getByRole("button", { name: "Actions for api", exact: true }).click()
  await page.getByRole("menuitem", { name: /Details and deployments/ }).click()
  await page.getByRole("tab", { name: "Builds", exact: true }).click()
  await expect(page.getByText(source.sourceError)).toBeVisible()
  await expect(page.getByRole("list", { name: "Recent builds" }).getByRole("listitem")).toHaveCount(1)
  await expect(page.getByRole("button", { name: "Build latest commit" })).toBeDisabled()
  await page.getByRole("button", { name: "Disconnect source" }).click()
  await expect.poll(() => sent).toEqual([{ source: null }])
})

test("a refused change of a function is told after its dialog was closed", async ({ page }) => {
  const source = { linkId: "12", repositoryId: 45, repository: "acme/api", branch: "main", rootDir: "", dockerfile: "Dockerfile", autoDeploy: false, paused: false }
  const fn = {
    id: "fn-1", name: "api", serviceId: "sbx", status: "READY", host: "api-1.sbx.example.com", url: "https://api-1.sbx.example.com", image: "registry.example.com/acme/api:1", source,
    exposure: "public", auth: "token", port: 8080, cpuMillis: 250, memoryMi: 256, idleSeconds: 300, minInstances: 0, maxInstances: 1, concurrency: 50, instances: 0, env: {}, createdAt: "2026-12-30T12:00:00Z",
  }
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [at], memberships: [{ sub: "u-1", role: "OWNER" }] }
  await serve(page, () => ["main"], {
    "GET /project": [project],
    "GET /project/p1": project,
    "GET /project/p1/service": [{ id: "sbx", type: "CLOUD", status: "PUBLIC", provider: "sandbox", functions: { domain: "sbx.example.com", publicDomain: "edge.example.com", customDomains: true } }],
    "GET /project/p1/functions": [fn],
    "GET /project/p1/functions/fn-1": fn,
    "GET /project/p1/functions/fn-1/builds": [],
  })
  let answer = () => {}
  await page.route(`${API}/project/p1/functions/fn-1**`, async (route) => {
    if (!["PATCH", "POST"].includes(route.request().method())) return route.fallback()
    await new Promise<void>((resolve) => { answer = resolve })
    return route.fulfill({ status: 409, headers: CORS, json: { errors: { code: 409, message: "The source was refused" } } })
  })
  await page.route(`${API}/project/p1/functions/fn-1/domain`, async (route) => {
    if (route.request().method() !== "POST") return route.fallback()
    await new Promise<void>((resolve) => { answer = resolve })
    return route.fulfill({ status: 409, headers: CORS, json: { errors: { code: 409, message: "no" } } })
  })
  const details = page.getByRole("dialog", { name: "api", exact: true })
  const cases: [() => Promise<void>, string][] = [
    [() => details.getByRole("button", { name: "Make private" }).click(), "Could not update public access."],
    [async () => {
      await details.getByLabel("Custom hostname").fill("api.example.com")
      await details.getByRole("button", { name: "Add domain" }).click()
    }, "A binding already exists"],
    [async () => {
      await details.getByRole("tab", { name: "Builds", exact: true }).click()
      await details.getByRole("button", { name: "Edit source" }).click()
      await details.getByRole("button", { name: "Save source and build" }).click()
    }, "The source was refused"],
  ]
  for (const [change, refusal] of cases) {
    await page.getByRole("button", { name: "Actions for api", exact: true }).click()
    await page.getByRole("menuitem", { name: /Details and deployments/ }).click()
    answer = () => {}
    const sent = page.waitForRequest((r) => ["PATCH", "POST"].includes(r.method()))
    await change()
    await sent
    await page.keyboard.press("Escape")
    await expect(details).toBeHidden()
    answer()
    await expect(page.locator("[data-sonner-toast]").filter({ hasText: refusal })).toBeVisible()
  }
})
