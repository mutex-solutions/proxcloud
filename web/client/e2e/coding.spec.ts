// Coding tasks on the mock (src/mocks/handlers/coding.ts): prj-aurora has repositories, keys and tasks, prj-staging nothing.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Locator, type Page } from "@playwright/test"

type Hooks = {
  __mockCodingOff?: boolean
  __mockCodingStarts?: Record<string, unknown>[]
  __mockCodingAnswers?: { status: number; message: string; lost?: boolean }[]
  __mockCodingPlaces?: { serviceId: string; name: string; agents: string[]; off?: boolean }[]
  __mockLatency?: (call: string) => number | undefined
  __mockFail?: (call: string) => number | undefined
  __mockCalls?: string[]
  __mockCodingServices?: unknown[]
}
const AURORA = "/p/prj-aurora/coding", STAGING = "/p/prj-staging/coding"
const SECRET = "sk-mock-value-that-must-not-stay"

const starts = (page: Page) => page.evaluate(() => (globalThis as Hooks).__mockCodingStarts ?? [])
const button = (at: Page | Locator, name: string) => at.getByRole("button", { name, exact: true })
const field = (at: Page | Locator, name: string) => at.getByLabel(name, { exact: true })
async function choose(page: Page, at: Locator, name: string, option: string | RegExp) {
  await field(at, name).click()
  await page.getByRole("option", { name: option, exact: true }).click()
}
// As a link of the console does it: no reload, which would clear everything by itself.
async function go(page: Page, path: string) {
  await page.evaluate((to) => {
    window.history.pushState({}, "", to)
    window.dispatchEvent(new PopStateEvent("popstate"))
  }, path)
}
async function openForm(page: Page, path = AURORA) {
  await page.goto(path)
  await button(page, "New coding task").first().click()
  const form = page.getByRole("dialog", { name: "New coding task" })
  await expect(form).toBeVisible()
  return form
}
async function fill(page: Page, form: Locator, text = "Add a health endpoint") {
  await choose(page, form, "Repository", "acme/api")
  await choose(page, form, "Agent", "Claude Code")
  await field(form, "Task").fill(text)
}

test("without the flag there is no entry, and a direct link shows nothing of the feature", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockCodingOff = true })
  await page.goto(AURORA)
  await expect(page.getByText("Coding tasks is not available in this project")).toBeVisible()
  await expect(page.getByRole("link", { name: "Sandboxes", exact: true })).toBeVisible()
  await expect(page.getByRole("link", { name: "Coding tasks", exact: true })).toHaveCount(0)
  await expect(page.getByText("GitHub repositories")).toHaveCount(0)
  expect(await page.evaluate(() => (globalThis as Hooks).__mockCalls!.filter((c) => c.includes("/coding") || c.includes("/github")))).toEqual([])
})

test("from nothing to a started task: connect GitHub, add a key, start", async ({ page }) => {
  // GitHub sends the browser back with a code and the state it was given.
  await page.route("https://github.com/**", (route) => {
    const state = new URL(route.request().url()).searchParams.get("state")!
    return route.fulfill({ status: 302, headers: { location: `http://localhost:5273/github/callback?code=fixture&state=${encodeURIComponent(state)}` } })
  })
  await page.goto(STAGING)
  await expect(page.getByText("First, connect GitHub")).toBeVisible()
  await expect(button(page, "New coding task")).toBeDisabled()
  await button(page, "Connect an existing installation").click()

  await expect(page).toHaveURL(/\/github\/callback$/)
  await expect(page.getByText(/Choose the repositories that coding tasks of project prj-staging may read, and in which the portal may open draft pull requests after you approved a change/)).toBeVisible()
  await expect(page.getByText("Draft pull requests work only while your GitHub account may push to the repository.")).toBeVisible()
  await expect(page.getByText(/does not track later changes/)).toHaveCount(0)
  await page.getByLabel("acme/api").check()
  await button(page, "Save 1 selected").click()
  await expect(page.getByRole("status")).toHaveText("Saved the repositories for coding tasks of this project.")
  await page.getByRole("link", { name: "Return to console" }).click()

  await expect(page).toHaveURL(new RegExp(`${STAGING}$`))
  await expect(page.getByText("Next, add a key")).toBeVisible()
  await button(page, "Add a key").click()
  const add = page.getByRole("dialog", { name: "Add a model key" })
  await expect(add.getByText("This key is put into the sandbox of each run. The agent, the code in the repository, and everyone who can manage this project can read it while the sandbox runs. Use a key with a spending limit. Your vendor bills you for the model.")).toBeVisible()
  await choose(page, add, "Kind of key", "Anthropic API key")
  await field(add, "Key name").fill("mine")
  await expect(field(add, "API key")).toHaveAttribute("type", "password")
  await expect(field(add, "API key")).toHaveAttribute("autocomplete", "off")
  await field(add, "API key").fill(SECRET)
  await button(add, "Save key").click()
  await expect(add).toHaveCount(0)

  await expect(page.getByText("Start the first task")).toBeVisible()
  await button(page, "New coding task").first().click()
  const form = page.getByRole("dialog", { name: "New coding task" })
  // The one repository is chosen with its default branch; the one key that fits is chosen with the agent.
  await expect(field(form, "Repository")).toHaveText("acme/api")
  await expect(field(form, "Branch")).toHaveText("main (default)")
  await expect(field(form, "Location")).toHaveCount(0)
  await choose(page, form, "Agent", "Claude Code")
  await expect(field(form, "Model key")).toHaveText("mine")
  await field(form, "Task").fill("Add a health endpoint\nIt answers 200.")
  const cost = form.getByRole("group", { name: "Cost and limits" })
  await expect(cost).toContainText("Sandbox: 2 vCPU, 4 GiB memory, about $0.04 per hour while it runs.")
  await expect(cost).toContainText("The agent is stopped after 30 minutes.")
  await expect(cost).toContainText("Your model vendor bills you for the model.")
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  const row = page.getByRole("row", { name: /Add a health endpoint/ })
  await expect(row).toContainText("acme/api")
  await expect(row).toContainText("Claude Code")
  await expect(row).toContainText("Waiting to start")
  // The list follows the task by itself.
  await expect(row).toContainText("Starting the sandbox", { timeout: 8000 })
  expect(await starts(page)).toEqual([expect.objectContaining({ repositoryId: 45, branch: "main", agent: "claude", minutes: 30 })])
})

test("only keys that fit the agent are offered, and one can be added in the form", async ({ page }) => {
  const form = await openForm(page)
  await choose(page, form, "Repository", "acme/api")
  await choose(page, form, "Agent", "opencode")
  await field(form, "Model key").click()
  await expect(page.getByRole("option")).toHaveText(["team-anthropic", "team-deepseek"])
  await page.keyboard.press("Escape")
  await choose(page, form, "Agent", "Claude Code")
  await expect(field(form, "Model key")).toHaveText("team-anthropic")
  await choose(page, form, "Agent", "Codex")
  await expect(field(form, "Model key")).toHaveText("No key fits this agent")
  await field(form, "Task").fill("Do it")
  await expect(button(form, "Start")).toBeDisabled()
  await button(form, "Add key").click()
  const add = form.getByRole("form", { name: "Add a model key" })
  await expect(field(add, "Kind of key")).toHaveText("OpenAI API key")
  await field(add, "Key name").fill("for-codex")
  await field(add, "API key").fill(SECRET)
  await button(add, "Save key").click()
  await expect(field(form, "Model key")).toHaveText("for-codex")
  await expect(button(form, "Start")).toBeEnabled()
})

test("opencode cannot start without a model in the form provider/model", async ({ page }) => {
  const form = await openForm(page)
  await choose(page, form, "Repository", "acme/api")
  await choose(page, form, "Agent", "opencode")
  await choose(page, form, "Model key", "team-deepseek")
  await field(form, "Task").fill("Do it")
  await expect(button(form, "Start")).toBeDisabled()
  await field(form, "Model").fill("deepseek-chat")
  await expect(button(form, "Start")).toBeDisabled()
  await field(form, "Model").fill("deepseek/deepseek-chat")
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  expect((await starts(page))[0]).toMatchObject({ agent: "opencode", model: "deepseek/deepseek-chat", keyId: "ck-2" })
})

test("an agent that takes no model has no field for one", async ({ page }) => {
  const form = await openForm(page)
  await fill(page, form)
  await field(form, "Model (optional)").fill("opus")
  await choose(page, form, "Agent", "DeepSeek Harness")
  await expect(form.getByLabel(/^Model( \(optional\))?$/)).toHaveCount(0)
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  const [start] = await starts(page)
  expect(start).toMatchObject({ agent: "dsh", keyId: "ck-2" })
  expect(start).not.toHaveProperty("model")
})

test("a location without any agent offers no start", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockCodingPlaces = [{ serviceId: "svc-a", name: "Hanoi", agents: [] }] })
  await page.goto(STAGING)
  await expect(page.getByText("No location runs coding agents yet")).toBeVisible()
  await expect(button(page, "New coding task").first()).toBeDisabled()
})

test("dsh uses the default model even after switching locations", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCodingPlaces = [{ serviceId: "svc-a", name: "First", agents: ["opencode"] }, { serviceId: "svc-b", name: "Second", agents: ["dsh"] }]
  })
  const form = await openForm(page)
  await choose(page, form, "Repository", "acme/api")
  await field(form, "Model").fill("deepseek/deepseek-chat")
  await choose(page, form, "Location", "Second")
  await expect(field(form, "Model (optional)")).toHaveCount(0)
  await field(form, "Task").fill("Do it")
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  const [request] = await starts(page)
  expect(request.agent).toBe("dsh")
  expect(request).not.toHaveProperty("model")
})

test("the branch can be changed, and another repository starts at its own default", async ({ page }) => {
  const form = await openForm(page)
  await fill(page, form)
  await expect(field(form, "Branch")).toHaveText("main (default)")
  await choose(page, form, "Branch", "release/2")
  await expect(field(form, "Branch")).toHaveText("release/2")
  await choose(page, form, "Repository", "acme/website")
  await expect(field(form, "Branch")).toHaveText("trunk (default)")
})

test("with several locations the form asks for one and offers the agents of that one", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCodingPlaces = [{ serviceId: "svc-a", name: "Hanoi", agents: ["claude"] }, { serviceId: "svc-b", name: "Da Nang", agents: ["claude", "codex"] }]
  })
  const form = await openForm(page)
  await expect(field(form, "Location")).toHaveText("Hanoi")
  await field(form, "Agent").click()
  await expect(page.getByRole("option")).toHaveText(["Claude Code"])
  await page.keyboard.press("Escape")
  await choose(page, form, "Location", "Da Nang")
  await field(form, "Agent").click()
  await expect(page.getByRole("option")).toHaveText(["Claude Code", "Codex"])
  await page.keyboard.press("Escape")
  await fill(page, form)
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  expect((await starts(page))[0]).toMatchObject({ serviceId: "svc-b" })
})

test("the only location offered is named in the start: one that is switched off has the agent too", async ({ page }) => {
  await page.addInitScript(() => {
    (globalThis as Hooks).__mockCodingPlaces = [{ serviceId: "svc-off", name: "Hanoi", agents: ["claude"], off: true }, { serviceId: "svc-live", name: "Da Nang", agents: ["claude"] }]
  })
  const form = await openForm(page)
  await expect(field(form, "Location")).toHaveCount(0)
  await fill(page, form)
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  expect((await starts(page))[0]).toMatchObject({ serviceId: "svc-live" })
})

test("the text is sent as typed: a blank first line keeps it out of the title", async ({ page }) => {
  const form = await openForm(page)
  await fill(page, form, " \n\n  ")
  await expect(button(form, "Start")).toBeDisabled()
  const text = "\n    Indented words\nlast line\n"
  await field(form, "Task").fill(text)
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  await expect(page.getByRole("row", { name: /^Coding task/ })).toBeVisible()
  await expect(page.getByText("Indented words")).toHaveCount(0)
  expect((await starts(page))[0]).toMatchObject({ text })
})

test("after a lost answer the open form repeats its task, and a form opened anew starts another", async ({ page }) => {
  await page.addInitScript(() => {
    const lost = { status: 504, message: "No answer in time", lost: true };
    (globalThis as Hooks).__mockCodingAnswers = [lost]
  })
  const form = await openForm(page)
  const rows = page.getByRole("row", { name: /Same words/, includeHidden: true })
  await fill(page, form, "Same words")
  await button(form, "Start").click()
  await expect(form.getByRole("alert")).toHaveText("No answer in time")
  await expect(rows).toHaveCount(1) // the list shows what was made although the answer was lost
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  await expect(rows).toHaveCount(1)

  await page.evaluate(() => { (globalThis as Hooks).__mockCodingAnswers = [{ status: 504, message: "No answer in time", lost: true }] })
  await button(page, "New coding task").first().click()
  await fill(page, form, "Other words")
  await button(form, "Start").click()
  await expect(form.getByRole("alert")).toHaveText("No answer in time")
  await button(form, "Cancel").click()
  await page.evaluate(() => { (globalThis as Hooks).__mockCodingAnswers = [{ status: 409, message: "Two coding tasks of this project are running" }] })
  await button(page, "New coding task").first().click()
  await fill(page, form, "Other words")
  await button(form, "Start").click()
  await expect(form.getByRole("alert")).toHaveText("Two coding tasks of this project are running")
  const keys = (await starts(page)).map((s) => s.idempotencyKey)
  expect(keys[1]).toBe(keys[0])
  expect(new Set(keys).size).toBe(3)
})

test("a double click starts one task", async ({ page }) => {
  const form = await openForm(page)
  await fill(page, form, "Only once")
  await button(form, "Start").dblclick()
  await expect(form).toHaveCount(0)
  await expect(page.getByRole("row", { name: /Only once/ })).toHaveCount(1)
  expect(await starts(page)).toHaveLength(1)
})

test("a refusal is shown, the text stays, and the same content is sent with the same key", async ({ page }) => {
  await page.addInitScript(() => {
    const limit = { status: 409, message: "Two coding tasks of this project are running" };
    (globalThis as Hooks).__mockCodingAnswers = [limit, limit, limit]
  })
  const form = await openForm(page)
  await fill(page, form, "Keep this text")
  const start = button(form, "Start")
  for (const [i, text] of ["Keep this text", "Keep this text", "Another text"].entries()) {
    await field(form, "Task").fill(text)
    await start.click()
    await expect.poll(async () => (await starts(page)).length).toBe(i + 1)
    await expect(start).toBeEnabled()
    await expect(form.getByRole("alert")).toHaveText("Two coding tasks of this project are running")
    await expect(field(form, "Task")).toHaveValue(text)
  }
  const sent = (await starts(page)).map((s) => s.idempotencyKey)
  expect(sent[0]).toBeTruthy()
  expect(sent[1]).toBe(sent[0])
  expect(sent[2]).not.toBe(sent[0])
})

test("time limit and length of the text are checked, and the counter shows near the end", async ({ page }) => {
  const form = await openForm(page)
  await fill(page, form)
  const start = button(form, "Start")
  for (const wrong of ["9", "61", "", "12.5"]) {
    await field(form, "Time limit (minutes)").fill(wrong)
    await expect(start).toBeDisabled()
  }
  await field(form, "Time limit (minutes)").fill("60")
  await expect(start).toBeEnabled()
  await expect(form.getByText(/bytes used/)).toHaveCount(0)
  // Bytes count, not characters: each of these has two.
  await field(form, "Task").fill("é".repeat(16 * 1024))
  await expect(form.getByText("32,768 of 32,768 bytes used.")).toBeVisible()
  await expect(start).toBeEnabled()
  await field(form, "Task").fill("é".repeat(16 * 1024) + "x")
  await expect(start).toBeDisabled()
})

// The page's query client, found through the React tree as in functions.spec.ts.
const client = (page: Page) => page.evaluateHandle(() => {
  const root = document.getElementById("root") as unknown as Record<string, unknown>
  type Fiber = { memoizedProps?: { client?: any }; child?: Fiber; sibling?: Fiber }
  const find = (f?: Fiber): any => f && (f.memoizedProps?.client?.getMutationCache ? f.memoizedProps.client : find(f.child) ?? find(f.sibling))
  return find(root[Object.keys(root).find((k) => k.startsWith("__reactContainer$"))!] as Fiber)
})
// What the mutations of the page keep in memory.
const mutations = async (page: Page) => (await client(page)).evaluate((c: any) =>
  JSON.stringify(c.getMutationCache().getAll().map((m: any) => [m.state.status, m.state.variables, m.state.data, m.state.error?.message])))

for (const what of ["key", "start"] as const) {
  test(`without a connection a ${what} is refused at once, and nothing of it is sent after the form is closed`, async ({ page }) => {
    const call = `POST /project/prj-aurora/coding/${what === "key" ? "keys" : "tasks"}`
    await page.goto(AURORA)
    await button(page, what === "key" ? "Add key" : "New coding task").first().click()
    const form = page.getByRole("dialog")
    if (what === "key") {
      await choose(page, form, "Kind of key", "Anthropic API key")
      await field(form, "Key name").fill("offline")
      await field(form, "API key").fill(SECRET)
    } else await fill(page, form, "Not while offline")
    await page.evaluate((post) => {
      (globalThis as Hooks).__mockFail = (c) => (c === post ? 503 : undefined)
      window.dispatchEvent(new Event("offline"))
    }, call)
    await button(form, what === "key" ? "Save key" : "Start").click()
    await expect(form.getByRole("alert")).toContainText("Mock failure")
    await button(form, "Cancel").click()
    await expect(form).toHaveCount(0)
    await go(page, STAGING)
    await page.evaluate(() => {
      (globalThis as Hooks).__mockFail = undefined
      window.dispatchEvent(new Event("online"))
    })
    await expect(page.getByText("First, connect GitHub")).toBeVisible()
    await page.waitForTimeout(500)
    expect(await page.evaluate((post) => (globalThis as Hooks).__mockCalls!.filter((c) => c === post).length, call)).toBe(1)
    expect(await mutations(page)).toBe("[]")
  })
}

test("a location that is not offered any more is not replaced by another one", async ({ page }) => {
  await page.addInitScript(() => {
    const hooks = globalThis as Hooks
    hooks.__mockCodingPlaces = [{ serviceId: "svc-a", name: "Hanoi", agents: ["claude"] }, { serviceId: "svc-b", name: "Da Nang", agents: ["claude"] }]
    hooks.__mockCodingAnswers = [{ status: 504, message: "No answer in time", lost: true }]
  })
  const form = await openForm(page)
  await fill(page, form, "Here only")
  await button(form, "Start").click()
  await expect(form.getByRole("alert")).toHaveText("No answer in time")
  const offer = async (names: string[]) => {
    await page.evaluate((left) => {
      const all = [{ serviceId: "svc-a", name: "Hanoi", agents: ["claude"] }, { serviceId: "svc-b", name: "Da Nang", agents: ["claude"] }];
      (globalThis as Hooks).__mockCodingPlaces = all.filter((p) => left.includes(p.name))
    }, names)
    await (await client(page)).evaluate((c: any) => c.invalidateQueries({ queryKey: ["coding-options"] }))
  }
  await offer(["Da Nang"])
  await expect(form.getByText("Hanoi is not offered any more. A start in another location is a new task.")).toBeVisible()
  await expect(field(form, "Location")).toHaveText("Choose a location")
  await expect(button(form, "Start")).toBeDisabled()
  // Offered again, it is the same request as before.
  await offer(["Hanoi", "Da Nang"])
  await expect(field(form, "Location")).toHaveText("Hanoi")
  await offer(["Da Nang"])
  await choose(page, form, "Location", "Da Nang")
  await expect(field(form, "Agent")).toHaveText("Claude Code")
  await button(form, "Start").click()
  await expect(form).toHaveCount(0)
  const sent = await starts(page)
  expect(sent.map((s) => s.serviceId)).toEqual(["svc-a", "svc-b"])
  expect(sent[1].idempotencyKey).not.toBe(sent[0].idempotencyKey)
})

test("after a start the key that the form chose by itself is not replaced by another one", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockCodingAnswers = [{ status: 504, message: "No answer in time", lost: true }] })
  const form = await openForm(page)
  await fill(page, form, "With this key")
  await expect(field(form, "Model key")).toHaveText("team-anthropic")
  await button(form, "Start").click()
  await expect(form.getByRole("alert")).toHaveText("No answer in time")
  await (await client(page)).evaluate((c: any) => c.setQueryData(["coding-keys", "prj-aurora"], [{ id: "ck-9", name: "other", kind: "anthropic", createdAt: "2026-12-20T09:00:00Z" }]))
  await expect(field(form, "Model key")).toHaveText("Choose a key")
  await expect(button(form, "Start")).toBeDisabled()
})

test("the price is that of the sandbox which the location and the agent's template give", async ({ page }) => {
  await page.addInitScript(() => {
    const hooks = globalThis as Hooks
    const agents = ["claude", "codex"]
    const templates = [{ name: "claude", image: "a", cpu: 1, memoryGiB: 2 }, { name: "codex", image: "b", cpu: 1, memoryGiB: 2, gpu: { model: "nvidia-a10", count: 0 } }]
    hooks.__mockCodingPlaces = [{ serviceId: "svc-a", name: "Hanoi", agents }, { serviceId: "svc-b", name: "Da Nang", agents }, { serviceId: "svc-c", name: "Hue", agents }]
    hooks.__mockCodingServices = [
      { id: "svc-a", sandboxTemplates: templates, sandboxLimits: { maxCpu: 1, maxMemoryGiB: 2 } },
      { id: "svc-b", sandboxTemplates: templates, sandboxLimits: { maxCpu: 8, maxMemoryGiB: 32 } },
    ]
  })
  const form = await openForm(page)
  const cost = form.getByRole("group", { name: "Cost and limits" })
  await choose(page, form, "Agent", "Claude Code")
  await expect(cost).toContainText("Sandbox: 1 vCPU, 2 GiB memory, about $0.02 per hour while it runs.")
  await choose(page, form, "Location", "Da Nang")
  await expect(cost).toContainText("Sandbox: 2 vCPU, 4 GiB memory, about $0.04 per hour while it runs.")
  // The size is the coding task's own, the GPU comes with the template: one, when it names no number.
  await choose(page, form, "Agent", "Codex")
  await expect(cost).toContainText("Sandbox: 2 vCPU, 4 GiB memory, 1× nvidia-a10, about $0.54 per hour while it runs.")
  // A location whose catalog is not known: no size and no price is made up.
  await choose(page, form, "Location", "Hue")
  await expect(cost).toContainText("The size and price of the sandbox are not known now.")
  await expect(cost).not.toContainText("vCPU")
})

test("a key's value is gone after it was sent, and is in no storage and no address", async ({ page }) => {
  const printed: string[] = []
  page.on("console", (m) => printed.push(m.text()))
  await page.goto(AURORA)
  await button(page, "Add key").click()
  const add = page.getByRole("dialog", { name: "Add a model key" })
  await choose(page, add, "Kind of key", "Anthropic API key")
  await field(add, "Key name").fill("second")
  await field(add, "API key").fill("sk-ant-oat-fixture")
  await button(add, "Save key").click()
  await expect(add.getByRole("alert")).toHaveText("The key was not accepted: use an API key instead of a sign-in token. Enter the key again.")
  await expect(field(add, "API key")).toHaveValue("")
  const held = await mutations(page)
  expect(held).toContain('"error"') // the refused request is still there, without the value
  expect(held).not.toContain("sk-ant-oat-fixture")
  await field(add, "API key").fill(SECRET)
  await button(add, "Save key").click()
  await expect(add).toHaveCount(0)
  await expect(page.getByRole("row", { name: /second/ })).toBeVisible()
  await button(page, "Add key").click()
  await expect(field(add, "API key")).toHaveValue("")
  const left = await page.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }, location.href, (globalThis as Hooks).__mockCalls, document.documentElement.outerHTML]))
  expect(left).not.toContain(SECRET)
  expect(printed.join("\n")).not.toContain(SECRET)
})

test("a key is deleted after a question, with the word to end it at the vendor", async ({ page }) => {
  await page.goto(AURORA)
  await button(page, "Delete key team-deepseek").click()
  const ask = page.getByRole("dialog", { name: "Delete key?" })
  await button(ask, "Cancel").click()
  await expect(page.getByRole("row", { name: /team-deepseek/ })).toBeVisible()
  await button(page, "Delete key team-deepseek").click()
  await button(ask, "Delete").click()
  await expect(ask).toHaveCount(0)
  await expect(page.getByText("End the key at your vendor too.")).toBeVisible()
  await expect(page.getByRole("row", { name: /team-deepseek/ })).toHaveCount(0)
})

test("a key that a run uses stays, and the question says why", async ({ page }) => {
  await page.addInitScript(() => Object.assign(globalThis, { __mockCodingSeed: { "ct-1": { state: "queued" } } }))
  await page.goto(AURORA)
  await button(page, "Delete key team-anthropic").click()
  const ask = page.getByRole("dialog", { name: "Delete key?" })
  await expect(ask).toContainText("wait for the run to end, or stop it first")
  await button(ask, "Delete").click()
  await expect(ask.getByRole("alert")).toContainText("A run uses this key")
  await button(ask, "Cancel").click()
  await expect(page.getByRole("row", { name: /team-anthropic/ })).toBeVisible()
})

test("a change of project closes the form, and its late answer does not land in the new project", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as Hooks).__mockLatency = (call) => (call.startsWith("POST") && call.endsWith("/coding/tasks") ? 1500 : undefined) })
  const form = await openForm(page)
  await fill(page, form, "Text of aurora")
  await button(form, "Add key").click()
  await field(form, "API key").fill(SECRET)
  await go(page, STAGING)
  await expect(page.getByText("First, connect GitHub")).toBeVisible()
  await expect(page.getByRole("dialog")).toHaveCount(0)
  await expect(page.getByText("team-anthropic")).toHaveCount(0)
  await expect(page.getByText("Refuse an empty name when a user is created")).toHaveCount(0)

  await go(page, AURORA)
  await button(page, "New coding task").first().click()
  await expect(field(form, "Task")).toHaveValue("")
  await expect(field(form, "API key")).toHaveCount(0)
  await fill(page, form, "Late answer")
  await button(form, "Start").click()
  await expect(button(form, "Starting…")).toBeDisabled()
  await go(page, STAGING)
  await expect(page.getByText("First, connect GitHub")).toBeVisible()
  await button(page, "Add key").click()
  const add = page.getByRole("dialog", { name: "Add a model key" })
  await field(add, "Key name").fill("unsaved")
  await expect.poll(() => starts(page)).toHaveLength(1)
  await page.waitForTimeout(500)
  await expect(field(add, "Key name")).toHaveValue("unsaved")
  await expect(page.getByText("Coding task started")).toHaveCount(0)
  await expect(page.getByText("Late answer")).toHaveCount(0)
})

test("the list links a pull request only on github.com", async ({ page }) => {
  await page.goto(AURORA)
  await expect(page.getByRole("link", { name: "#7", exact: true })).toHaveAttribute("href", "https://github.com/acme/api/pull/7")
  expect(await page.evaluate(async () => {
    const module = "/src/pages/coding/useCoding.ts"
    const { pullUrl } = await import(/* @vite-ignore */ module)
    return ["https://github.com.example.com/a", "javascript:alert(1)", "http://github.com/a"].map((url) => pullUrl({ pull: { number: 1, url, branch: "b" } }) ?? null)
  })).toEqual([null, null, null])
})

// The returns of the two purposes that were there before: words and way back as they were.
test("the return from GitHub for builds and for runners is unchanged", async ({ page }) => {
  await page.goto("/github/callback?code=fixture&state=builds:prj-aurora")
  await expect(page.getByText("Choose the repositories project prj-aurora may read. This replaces its previous selection, including repositories from other installations. Saving none removes them all.")).toBeVisible()
  await expect(page.getByText("This project grant does not track later changes to your personal GitHub permissions.")).toBeVisible()
  const back = page.getByRole("link", { name: "Return to console" })
  await expect(back).toHaveAttribute("href", "/p/prj-aurora/functions")
  await page.getByLabel("acme/website").check()
  await button(page, "Save 1 selected").click()
  await expect(page.getByRole("status")).toHaveText("Saved the project’s repository selection. Check the Builds tab on functions using these repositories for their current status.")
  await page.goto("/github/callback?code=fixture&state=runners:prj-aurora")
  await expect(page.getByRole("status")).toHaveText("Verified administrator access and connected acme for runners. No pool was started.")
  await expect(back).toHaveAttribute("href", "/p/prj-aurora/runners")
})

for (const width of [1280, 390]) {
  test(`the form works by keyboard, has no axe findings and fits ${width} px`, async ({ page }) => {
    await page.emulateMedia({ reducedMotion: "reduce" })
    await page.setViewportSize({ width, height: width === 390 ? 844 : 900 })
    await page.goto(AURORA)
    await expect(page.getByText("Refuse an empty name when a user is created")).toBeVisible()
    const noScroll = () => page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth)
    expect(await noScroll()).toBe(true)
    const open = button(page, "New coding task").first()
    await open.focus()
    await page.keyboard.press("Enter")
    const form = page.getByRole("dialog", { name: "New coding task" })
    await field(form, "Agent").focus()
    await page.keyboard.press("Enter")
    await page.keyboard.press("Enter") // the first agent
    await expect(field(form, "Agent")).toHaveText("Claude Code")
    await button(form, "Add key").focus()
    await page.keyboard.press("Enter")
    await expect(field(form, "API key")).toBeVisible()
    expect(await form.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    const axe = await new AxeBuilder({ page }).include('[role="dialog"]').withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze()
    expect(axe.violations.map((v) => [v.id, v.nodes.map((n) => n.target.join(" "))])).toEqual([])
    await page.keyboard.press("Escape")
    await expect(form).toHaveCount(0)
    await expect(open).toBeFocused()
  })
}

test("a wrong model name is marked and says what is wrong", async ({ page }) => {
  const form = await openForm(page)
  await fill(page, form)
  const model = form.getByLabel(/^Model \(optional\)/)
  await expect(model).toHaveAttribute("aria-invalid", "false")
  await model.fill("two words")
  await expect(model).toHaveAttribute("aria-invalid", "true")
  await expect(model).toHaveAccessibleDescription("The name of a model has no spaces.")
  await expect(button(form, "Start")).toBeDisabled()
})

test("what fails after its dialog was to be closed is still said", async ({ page }) => {
  await page.addInitScript(() => {
    const change = (call: string) => /^(POST|DELETE) .*\/coding\/(tasks|keys)/.test(call)
    Object.assign(globalThis, { __mockFail: (call: string) => (change(call) ? 503 : undefined), __mockLatency: (call: string) => (change(call) ? 800 : undefined) })
  })
  const form = await openForm(page)
  await fill(page, form)
  await button(form, "Start").click()
  await expect(button(form, "Cancel")).toBeDisabled()
  await page.keyboard.press("Escape")
  await expect(form.getByRole("alert")).toHaveText("Mock failure")
  await button(form, "Cancel").click()

  await button(page, "Delete key team-deepseek").click()
  const ask = page.getByRole("dialog", { name: "Delete key?" })
  await button(ask, "Delete").click()
  await expect(button(ask, "Cancel")).toBeDisabled()
  await page.keyboard.press("Escape")
  await expect(ask.getByRole("alert")).toHaveText("Mock failure")
  await button(ask, "Cancel").click()

  await button(page, "Add key").click()
  const add = page.getByRole("dialog", { name: "Add a model key" })
  await choose(page, add, "Kind of key", "Anthropic API key")
  await field(add, "Key name").fill("late")
  await field(add, "API key").fill(SECRET)
  await button(add, "Save key").click()
  await page.keyboard.press("Escape")
  await expect(add).toHaveCount(0)
  await expect(page.locator("[data-sonner-toast]")).toContainText("Mock failure")
})
