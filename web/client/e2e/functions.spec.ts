import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"

const path = "/p/prj-aurora/functions"

// The mock answers every call the page makes: a call without a handler fails the test that made it.
let unanswered: string[]
test.beforeEach(({ page }) => {
  unanswered = []
  page.on("console", (m) => { if (m.text().includes("[mock] no handler")) unanswered.push(m.text()) })
})
test.afterEach(() => expect(unanswered).toEqual([]))

// Everything the page keeps outside its form fields: the query cache (answers), the mutation cache
// (variables, answers, errors) and the browser's storage. A secret value or a registry password
// must be in none of them once it is saved. The client is found through the React tree, so the
// app exposes nothing for this.
const kept = (page: Page) => page.evaluate(() => {
  const root = document.getElementById("root") as unknown as Record<string, unknown>
  type Fiber = { memoizedProps?: { client?: any }; child?: Fiber; sibling?: Fiber }
  let client: any
  const walk = (f?: Fiber) => {
    for (; f && !client; f = f.sibling) {
      if (f.memoizedProps?.client?.getQueryCache) client = f.memoizedProps.client
      else walk(f.child)
    }
  }
  walk(root[Object.keys(root).find((k) => k.startsWith("__reactContainer$"))!] as Fiber)
  const queries = client.getQueryCache().getAll().map((q: any) => [q.queryKey, q.state.data])
  const mutations = client.getMutationCache().getAll().map((m: any) => [m.state.variables, m.state.data, m.state.error?.message])
  if (!queries.some(([key]: [unknown[]]) => key[0] === "functions")) throw new Error("the query cache was not found")
  return JSON.stringify([queries, mutations, { ...localStorage }, { ...sessionStorage }])
})

test("creates a function, deploys a new version and rolls back", async ({ page }) => {
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  const create = form.getByRole("button", { name: "Create function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("Bad_Name")
  await form.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/echo:1")
  await expect(create).toBeDisabled()
  await form.getByLabel("Name", { exact: true }).fill("echo")
  await form.getByLabel("Environment variables", { exact: true }).fill("PORT=1")
  await expect(create).toBeDisabled()
  await form.getByLabel("Environment variables", { exact: true }).fill("GREETING=hi")
  await create.click()
  await expect(form).not.toBeVisible()

  const row = page.getByRole("row").filter({ hasText: "echo-" })
  await expect(row.getByText(/https:\/\/echo-[0-9a-f]{6}\.sbx\.example\.com/)).toBeVisible()
  // The next new function starts empty, not with this one's name, image and env.
  await page.getByRole("button", { name: "New function", exact: true }).click()
  await expect(form.getByLabel("Name", { exact: true })).toHaveValue("")
  await expect(form.getByLabel("Environment variables", { exact: true })).toHaveValue("")
  await form.getByRole("button", { name: "Cancel", exact: true }).click()
  await expect(form).not.toBeVisible()
  await expect(row.getByText("ready", { exact: true })).toBeVisible({ timeout: 15_000 })

  await page.getByRole("button", { name: "Actions for echo", exact: true }).click()
  await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
  const deploy = page.getByRole("dialog", { name: "Deploy new version of echo", exact: true })
  await expect(deploy.getByLabel("Environment variables", { exact: true })).toHaveValue("GREETING=hi")
  await deploy.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/echo:2")
  await deploy.getByRole("button", { name: "Deploy", exact: true }).click()
  await expect(deploy).not.toBeVisible()
  await expect(row.getByText("#2 ·")).toBeVisible({ timeout: 15_000 })

  await page.getByRole("button", { name: "Actions for echo", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "echo", exact: true })
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await detail.getByRole("button", { name: "Roll back to deployment 1", exact: true }).click()
  await expect(detail.getByText("rollback to #1", { exact: true })).toBeVisible()
  // Deployed by tag, rolled back by the digest it ran: not by what the tag points at today.
  await expect(detail.getByRole("listitem").filter({ hasText: "rollback to #1" }).getByText(/^ghcr\.io\/acme\/echo@sha256:[0-9a-f]{64}$/)).toBeVisible()
  await detail.getByRole("tab", { name: "Logs", exact: true }).click()
  await expect(detail.getByLabel("Function logs")).toContainText("listening on :8080")
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()
  await expect(row.getByText("#3 ·")).toBeVisible({ timeout: 15_000 })
})

test("secrets are entered once and shown by name only", async ({ page }) => {
  test.slow() // four rollouts, each settling on a 5 s poll: right at the default 30 s
  const sentinel = "s3cr3t-sentinel-value"
  // The value is nowhere on the page: not as text and not in any input.
  const hidden = async () => {
    await expect(page.locator("body")).not.toContainText(sentinel)
    expect(await page.locator("input, textarea").evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).not.toContain(sentinel)
  }
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  const create = form.getByRole("button", { name: "Create function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("vault")
  await form.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/vault:1")
  await expect(form.getByLabel("Secret value", { exact: true })).toHaveAttribute("type", "password")
  await form.getByLabel("Secret name", { exact: true }).fill("PORT")
  await form.getByLabel("Secret value", { exact: true }).fill(sentinel)
  await expect(form.getByRole("button", { name: "Add secret", exact: true })).toBeDisabled()
  await form.getByLabel("Secret name", { exact: true }).fill("API_TOKEN")
  // Typed but not added: it would be left out of the function, so the function cannot be created yet.
  await expect(form.getByText("Not added yet")).toBeVisible()
  await expect(create).toBeDisabled()
  await form.getByRole("button", { name: "Add secret", exact: true }).click()
  await expect(create).toBeEnabled()
  await expect(form.getByRole("list", { name: "Secrets" }).getByText("API_TOKEN", { exact: true })).toBeVisible()
  await hidden()
  // A name cannot be both an environment variable and a secret.
  await form.getByLabel("Environment variables", { exact: true }).fill("API_TOKEN=plain")
  await expect(form.getByRole("alert")).toHaveText("API_TOKEN is both an environment variable and a secret")
  await expect(create).toBeDisabled()
  await form.getByLabel("Environment variables", { exact: true }).fill("MODE=prod")
  await create.click()
  await expect(form).not.toBeVisible()
  const row = page.getByRole("row").filter({ hasText: "vault-" })
  await expect(row.getByText("ready", { exact: true })).toBeVisible({ timeout: 15_000 })
  expect(await kept(page)).not.toContain(sentinel)

  // Deploy new version lists the secret by name, with an empty value field.
  await page.getByRole("button", { name: "Actions for vault", exact: true }).click()
  await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
  const deploy = page.getByRole("dialog", { name: "Deploy new version of vault", exact: true })
  await expect(deploy.getByRole("list", { name: "Secrets" }).getByText("API_TOKEN", { exact: true })).toBeVisible()
  await expect(deploy.getByLabel("Secret value", { exact: true })).toHaveValue("")
  await hidden()
  await deploy.getByRole("button", { name: "Cancel", exact: true }).click()

  // Details: replace one and add one in a single deployment.
  await page.getByRole("button", { name: "Actions for vault", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "vault", exact: true })
  await detail.getByRole("tab", { name: "Secrets", exact: true }).click()
  const list = detail.getByRole("list", { name: "Secrets" })
  const save = detail.getByRole("button", { name: "Save and deploy", exact: true })
  await expect(list.getByText("API_TOKEN", { exact: true })).toBeVisible()
  await expect(detail.getByText("cannot be viewed again")).toBeVisible()
  await expect(save).toBeDisabled()
  await hidden()
  await detail.getByRole("button", { name: "Replace API_TOKEN", exact: true }).click()
  await expect(detail.getByLabel("Secret name", { exact: true })).toHaveValue("API_TOKEN")
  await expect(detail.getByLabel("Secret value", { exact: true })).toHaveValue("")
  await detail.getByLabel("Secret value", { exact: true }).fill(`${sentinel}-2`)
  await detail.getByRole("button", { name: "Replace secret", exact: true }).click()
  await expect(list.getByText("will be replaced", { exact: true })).toBeVisible()
  await detail.getByLabel("Secret name", { exact: true }).fill("DB_PASSWORD")
  await detail.getByLabel("Secret value", { exact: true }).fill(`${sentinel}-3`)
  await detail.getByRole("button", { name: "Add secret", exact: true }).click()
  await hidden()
  await save.click()
  await expect(list.getByText("DB_PASSWORD", { exact: true })).toBeVisible({ timeout: 15_000 })
  await hidden()
  expect(await kept(page)).not.toContain(sentinel)

  // The names above include unsaved edits. Wait for the new deployment to serve before removing one.
  await detail.getByRole("tab", { name: "Overview", exact: true }).click()
  await expect(detail.getByText(/^#2, deployed/)).toBeVisible({ timeout: 15_000 })
  await detail.getByRole("tab", { name: "Secrets", exact: true }).click()
  await detail.getByRole("button", { name: "Remove API_TOKEN", exact: true }).click()
  await expect(list.getByText("will be removed", { exact: true })).toBeVisible()
  await save.click()
  await expect(list.getByText("API_TOKEN", { exact: true })).toHaveCount(0, { timeout: 15_000 })

  // A rollback keeps the current secrets, not those of the earlier deployment.
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await expect(detail.getByText("current secrets")).toBeVisible()
  await detail.getByRole("button", { name: "Roll back to deployment 1", exact: true }).click()
  await expect(detail.getByText("rollback to #1", { exact: true })).toBeVisible()
  await detail.getByRole("tab", { name: "Secrets", exact: true }).click()
  await expect(list.getByRole("listitem")).toHaveText([/^DB_PASSWORD/])
  await hidden()
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()
  await expect(row.getByText("#4 ·")).toBeVisible({ timeout: 15_000 })
})

test("secrets typed for a function that goes away are not offered for the next one", async ({ page }) => {
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("other")
  await form.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/other:1")
  await form.getByRole("button", { name: "Create function", exact: true }).click()
  await expect(page.getByRole("row").filter({ hasText: "other-" }).getByText("ready", { exact: true })).toBeVisible({ timeout: 15_000 })

  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "hello-api", exact: true })
  await detail.getByRole("tab", { name: "Secrets", exact: true }).click()
  await detail.getByLabel("Secret name", { exact: true }).fill("STALE_TOKEN")
  await detail.getByLabel("Secret value", { exact: true }).fill("typed-for-hello-api")
  // Typed but not added: saving now would leave it out.
  await detail.getByRole("button", { name: "Remove DB_PASSWORD", exact: true }).click()
  await expect(detail.getByRole("button", { name: "Save and deploy", exact: true })).toBeDisabled()
  await detail.getByRole("button", { name: "Add secret", exact: true }).click()
  await expect(detail.getByRole("button", { name: "Save and deploy", exact: true })).toBeEnabled()

  // Someone else deletes the function (the mock API, called the way the app calls it): the
  // dialog goes with it at the next poll, without having been closed.
  const api = "/src/lib/api.ts"
  await page.evaluate(async (api) => (await import(api)).apiFetch("/project/prj-aurora/functions/fn-00000000000000a1", { method: "DELETE" }), api)
  await expect(detail).not.toBeVisible({ timeout: 15_000 })

  await page.getByRole("button", { name: "Actions for other", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const next = page.getByRole("dialog", { name: "other", exact: true })
  await next.getByRole("tab", { name: "Secrets", exact: true }).click()
  await expect(next.getByLabel("Secret name", { exact: true })).toBeVisible()
  await expect(next.getByText("STALE_TOKEN")).toHaveCount(0)
  await expect(next.getByRole("button", { name: "Save and deploy", exact: true })).toBeDisabled()
})

test("private registry credentials are entered once and shown without the password", async ({ page }) => {
  test.slow() // five rollouts, each settling on a 5 s poll
  const sentinel = "r3g1stry-sentinel-pass"
  // The password is nowhere on the page: not as text and not in any input.
  const hidden = async () => {
    await expect(page.locator("body")).not.toContainText(sentinel)
    expect((await page.locator("input, textarea").evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value))).join("\n")).not.toContain(sentinel)
  }
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  const create = form.getByRole("button", { name: "Create function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("priv")
  // The server defaults to the registry of the image; Docker Hub has its own address.
  await form.getByLabel("Image", { exact: true }).fill("acme/private-api:1")
  await expect(form.getByLabel("Registry server", { exact: true })).toHaveAttribute("placeholder", "https://index.docker.io/v1/")
  await form.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/private-api:1")
  await expect(form.getByLabel("Registry server", { exact: true })).toHaveAttribute("placeholder", "ghcr.io")
  await expect(form.getByLabel("Registry password", { exact: true })).toHaveAttribute("type", "password")
  // Nothing verifies the credentials but a registry that is asked with them: the section says so.
  await expect(form.getByRole("group", { name: "Private registry", exact: true })).toContainText("The platform does not verify them, and a deployment that works does not prove them")
  await expect(create).toBeEnabled() // credentials are optional
  await form.getByLabel("Registry username", { exact: true }).fill("bot")
  await expect(form.getByRole("alert")).toContainText("Enter the username and the password")
  await expect(create).toBeDisabled()
  await form.getByLabel("Registry password", { exact: true }).fill(sentinel)
  await create.click()
  await expect(form).not.toBeVisible()
  const row = page.getByRole("row").filter({ hasText: "priv-" })
  await expect(row.getByText("ready", { exact: true })).toBeVisible({ timeout: 15_000 })
  await hidden()
  expect(await kept(page)).not.toContain(sentinel)

  // Deploy new version shows the server and the user, and no password field until Replace.
  const openDeploy = async () => {
    await page.getByRole("button", { name: "Actions for priv", exact: true }).click()
    await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
  }
  await openDeploy()
  const deploy = page.getByRole("dialog", { name: "Deploy new version of priv", exact: true })
  const go = deploy.getByRole("button", { name: "Deploy", exact: true })
  await expect(deploy.getByText("ghcr.io · bot", { exact: true })).toBeVisible()
  await expect(deploy.getByText("A rollback uses the current credentials")).toBeVisible()
  await expect(deploy.getByLabel("Registry password", { exact: true })).toHaveCount(0)
  await hidden()
  // Replace: the password is needed again, and a wrong one fails the rollout without being echoed.
  await deploy.getByRole("button", { name: "Replace registry credentials", exact: true }).click()
  await expect(deploy.getByLabel("Registry username", { exact: true })).toHaveValue("bot")
  await expect(deploy.getByLabel("Registry password", { exact: true })).toHaveValue("")
  await expect(go).toBeDisabled()
  await deploy.getByRole("button", { name: "Keep registry credentials", exact: true }).click()
  await expect(go).toBeEnabled()
  await deploy.getByRole("button", { name: "Replace registry credentials", exact: true }).click()
  await deploy.getByLabel("Registry username", { exact: true }).fill("bot2")
  await deploy.getByLabel("Registry password", { exact: true }).fill(`wrong-${sentinel}`)
  await go.click()
  await expect(deploy).not.toBeVisible()
  await expect(row.getByText("last deploy failed", { exact: true })).toBeVisible({ timeout: 15_000 })

  // The function keeps the credentials it had; the reason names no registry output.
  await page.getByRole("button", { name: "Actions for priv", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "priv", exact: true })
  await expect(detail.getByRole("status")).toContainText("the registry refused the credentials or does not have the image")
  const shown = detail.locator("dd").filter({ hasText: "ghcr.io" }).last()
  await expect(shown).toContainText("· bot · password set")
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await expect(detail.getByText("current secrets and registry credentials")).toBeVisible()
  await hidden()
  // No API response carries the password either.
  const api = "/src/lib/api.ts"
  const bodies = await page.evaluate(async (api) => {
    const { apiFetch } = await import(api)
    const list = await apiFetch("/project/prj-aurora/functions")
    const id = list.find((f: { name: string }) => f.name === "priv").id
    return JSON.stringify([list, await apiFetch(`/project/prj-aurora/functions/${id}`), await apiFetch(`/project/prj-aurora/functions/${id}/deployments`)])
  }, api)
  expect(bodies).toContain('"username":"bot2"') // the failed deployment records who, not the password
  expect(bodies).not.toContain(sentinel)
  expect(bodies).not.toContain('"password"') // no such key in any shape
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  // An image in another registry is refused while the credentials are for this one...
  await openDeploy()
  await deploy.getByLabel("Image", { exact: true }).fill("quay.io/acme/api:2")
  await go.click()
  await expect(page.getByText("the registry credentials are for ghcr.io but the image is pulled from quay.io")).toBeVisible()
  // ...until they are replaced or removed in the same deploy. Replace does not carry the old
  // registry over: the server is left to the new image.
  await deploy.getByRole("button", { name: "Replace registry credentials", exact: true }).click()
  await expect(deploy.getByLabel("Registry server", { exact: true })).toHaveValue("")
  await expect(deploy.getByLabel("Registry server", { exact: true })).toHaveAttribute("placeholder", "quay.io")
  await expect(deploy.getByLabel("Registry username", { exact: true })).toHaveValue("bot")
  await deploy.getByRole("button", { name: "Keep registry credentials", exact: true }).click()
  await deploy.getByRole("button", { name: "Remove registry credentials", exact: true }).click()
  await expect(deploy.getByText("will be removed", { exact: true })).toBeVisible()
  await go.click()
  await expect(deploy).not.toBeVisible()
  await expect(row.getByText("#3 ·")).toBeVisible({ timeout: 15_000 })
  await openDeploy()
  await expect(deploy.getByLabel("Registry server", { exact: true })).toHaveAttribute("placeholder", "quay.io")
  await expect(deploy.getByLabel("Registry username", { exact: true })).toHaveValue("")
  await hidden()

  // Back to the private image, with credentials. Deployment #3 is in another registry than
  // they are for: it can be rolled back to only without them, and the button says so.
  await deploy.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/private-api:1")
  await deploy.getByLabel("Registry username", { exact: true }).fill("bot")
  await deploy.getByLabel("Registry password", { exact: true }).fill(sentinel)
  await go.click()
  await expect(deploy).not.toBeVisible()
  await expect(row.getByText("#4 ·")).toBeVisible({ timeout: 15_000 })
  await page.getByRole("button", { name: "Actions for priv", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await expect(detail.getByRole("button", { name: "Roll back to deployment 1", exact: true })).toBeVisible()
  await expect(detail.getByText("In another registry than the stored credentials (ghcr.io): rolling back removes them.")).toBeVisible()
  await detail.getByRole("button", { name: "Roll back to deployment 3 without registry credentials", exact: true }).click()
  await expect(detail.getByRole("listitem").filter({ hasText: "rollback to #3" }).getByText("serving", { exact: true })).toBeVisible({ timeout: 15_000 })
  await expect(detail.getByText("In another registry than the stored credentials")).toHaveCount(0)
  await detail.getByRole("tab", { name: "Overview", exact: true }).click()
  await expect(detail.locator("dd").filter({ hasText: "ghcr.io" })).toHaveCount(0)
  await hidden()
})

// Tried again: a poll that lands while the menu is open closes it.
const opener = (page: Page) => (name: string, item: string) => expect(async () => {
  await page.getByRole("button", { name: `Actions for ${name}`, exact: true }).click({ timeout: 2_000 })
  await page.getByRole("menuitem", { name: item, exact: true }).click({ timeout: 2_000 })
}).toPass()
// What somebody else does to the project's functions meanwhile, past this page. "?other" tells the calls apart.
const other = (page: Page, method: string, sub: string, body?: unknown) => page.evaluate(async ([api, method, sub, body]) =>
  (await import(api as string)).apiFetch(`/project/prj-aurora/functions${sub}?other`, { method, body }), ["/src/lib/api.ts", method, sub, body])
const settled = async (page: Page) => { for (let i = 0; i < 2; i++) await other(page, "GET", "") }

test("a function runs an image of the project's own registry, without credentials and by digest", async ({ page }) => {
  test.slow() // three rollouts, each settling on a 5 s poll
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  const image = form.getByLabel("Image", { exact: true })
  const credentials = form.getByRole("group", { name: "Private registry", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("own")
  await image.fill("ghcr.io/acme/private-api:1")
  await form.getByLabel("Registry username", { exact: true }).fill("bot")
  await form.getByLabel("Registry password", { exact: true }).fill("right")
  await form.getByRole("button", { name: "Create function", exact: true }).click()
  const row = page.getByRole("row").filter({ hasText: "own-" })
  await expect(row.getByText("ready", { exact: true })).toBeVisible({ timeout: 15_000 })

  // The list comes in pages, and the platform's own tags are not offered.
  const edit = async () => {
    await page.getByRole("button", { name: "Actions for own", exact: true }).click()
    await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
    return page.getByRole("dialog", { name: "Deploy new version of own", exact: true })
  }
  const next = await edit()
  await expect(next.getByLabel("Tag", { exact: true })).toBeDisabled()
  await next.getByRole("button", { name: "Load more repositories", exact: true }).click()
  await expect(next.getByRole("button", { name: "Load more repositories", exact: true })).toHaveCount(0)
  await next.getByLabel("Repository", { exact: true }).click()
  await page.getByRole("option", { name: "apps/api", exact: true }).click()
  await next.getByLabel("Tag", { exact: true }).click()
  await expect(page.getByRole("option")).toHaveText(["stable", "1.4.0"])
  await page.getByRole("option", { name: "stable", exact: true }).click()
  await expect(next.getByLabel("Image", { exact: true })).toHaveValue("registry.example.com/prj-aurora/apps/api:stable")
  await expect(next.getByRole("group", { name: "Private registry", exact: true })).toHaveCount(0)
  await expect(next).toContainText("The stored registry credentials (ghcr.io) are not used for this image")
  await next.getByRole("button", { name: "Deploy", exact: true }).click()
  await expect(next).not.toBeVisible()
  await expect(row.getByText(/#2/)).toBeVisible({ timeout: 15_000 })

  // By the digest the tag names, and the credentials of before are gone.
  await page.getByRole("button", { name: "Actions for own", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "own", exact: true })
  await expect(detail).toContainText(`registry.example.com/prj-aurora/apps/api:stable@sha256:${"0123456789abcdef".repeat(4)}`)
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await expect(detail).toContainText("The credentials it pulled with (ghcr.io) are not kept")
  await expect(detail.getByRole("button", { name: "Roll back to deployment 1 without registry credentials", exact: true })).toBeEnabled()
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  // The same tag can be chosen again: it may name another image by now.
  const again = await edit()
  await expect(again.getByLabel("Repository", { exact: true })).toHaveText("apps/api")
  await expect(again.getByLabel("Tag", { exact: true })).toHaveText("Choose a tag")
  await again.getByLabel("Tag", { exact: true }).click()
  await page.getByRole("option", { name: "stable", exact: true }).click()
  await expect(again.getByLabel("Image", { exact: true })).toHaveValue("registry.example.com/prj-aurora/apps/api:stable")
  await again.getByRole("button", { name: "Cancel", exact: true }).click()

  // Any other image has the credentials' fields.
  await page.getByRole("button", { name: "New function", exact: true }).click()
  await expect(credentials).toBeVisible()
  await image.fill("registry.example.com/prj-aurora/apps/api:stable")
  await expect(credentials).toHaveCount(0)
  await image.fill("registry.example.com/prj-other/apps/api:stable")
  await expect(credentials).toBeVisible()
})

test("no image is offered from a registry that the functions cannot reach", async ({ page }) => {
  await page.addInitScript(() => { (globalThis as { __mockRegistry?: object }).__mockRegistry = { functions: false } })
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  await expect(form.getByRole("group", { name: "Private registry", exact: true })).toBeVisible()
  await page.waitForLoadState("networkidle")
  await expect(form.getByRole("group", { name: "From my registry", exact: true })).toHaveCount(0)
  await form.getByLabel("Image", { exact: true }).fill("registry.example.com/prj-aurora/apps/api:stable")
  await expect(form).toContainText("Functions cannot run images of this project's container registry here yet. Ask your platform operator.")
  await expect(form).not.toContainText("a login of its own")
})

test("the tags of the image that runs are offered before the page of its repository is loaded", async ({ page }) => {
  const repository = `tools/${"x".repeat(120)}`, tag = "v".repeat(128) // on the second page of the list
  await page.goto(path)
  await expect(page.getByRole("button", { name: "New function", exact: true })).toBeVisible()
  await other(page, "POST", "", { name: "paged", image: `registry.example.com/prj-aurora/${repository}:${tag}` })
  await settled(page)
  await page.getByRole("button", { name: "Actions for paged", exact: true }).click({ timeout: 15_000 })
  await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
  const form = page.getByRole("dialog", { name: "Deploy new version of paged", exact: true })
  await expect(form.getByRole("button", { name: "Load more repositories", exact: true })).toBeVisible()
  await expect(form.getByLabel("Repository", { exact: true })).toHaveText(repository)
  await form.getByLabel("Tag", { exact: true }).click()
  await page.getByRole("option", { name: tag, exact: true }).click()
  await expect(form.getByLabel("Image", { exact: true })).toHaveValue(`registry.example.com/prj-aurora/${repository}:${tag}`)
})

test("a function follows a tag of a public image until it is switched off or rolled back", async ({ page }) => {
  test.slow() // three rollouts
  await page.goto(path)
  const open = opener(page)
  // Not for a registry the platform does not read tags from.
  await open("hello-api", "Details and deployments")
  let detail = page.getByRole("dialog", { name: "hello-api", exact: true })
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await expect(detail.getByRole("switch", { name: "Deploy new images of a tag", exact: true })).toBeDisabled()
  await expect(detail.getByText("Only for a public image that names docker.io, ghcr.io or quay.io", { exact: false })).toBeVisible()
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("echo")
  await form.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/echo:main")
  await form.getByRole("button", { name: "Create function", exact: true }).click()
  await expect(page.getByRole("row").filter({ hasText: "echo-" }).getByText("ready", { exact: true })).toBeVisible({ timeout: 15_000 })

  await open("echo", "Details and deployments")
  detail = page.getByRole("dialog", { name: "echo", exact: true })
  const follow = detail.getByRole("switch", { name: "Deploy new images of a tag", exact: true })
  const tag = detail.getByLabel("Tag to follow", { exact: true })
  const deployments = detail.getByRole("tab", { name: "Deployments", exact: true })
  await deployments.click()
  await expect(tag).toHaveValue("main") // the tag it was deployed by
  await tag.fill("not a tag")
  await expect(follow).toBeDisabled()
  await tag.fill("stable")
  await follow.click()
  await expect(follow).toBeChecked()
  await expect(tag).not.toBeEditable()
  await expect(detail.getByRole("listitem")).toHaveCount(1) // the choice deploys nothing by itself
  await detail.getByRole("tab", { name: "Overview", exact: true }).click()
  await expect(detail.getByText("stable", { exact: true })).toBeVisible()
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  // The tag decides the image: a new version changes the rest only.
  await open("echo", "Deploy new version")
  const deploy = page.getByRole("dialog", { name: "Deploy new version of echo", exact: true })
  await expect(deploy.getByLabel("Image", { exact: true })).toBeDisabled()
  await expect(deploy.getByText("The function follows the tag stable", { exact: false })).toBeVisible()
  await expect(deploy.getByLabel("Registry username", { exact: true })).toHaveCount(0)
  await deploy.getByLabel("Port", { exact: true }).fill("9090")
  await deploy.getByRole("button", { name: "Deploy", exact: true }).click()
  await expect(deploy).not.toBeVisible()

  // A rollback switches it off, and the tag is still there to go back to.
  await expect(page.getByRole("row").filter({ hasText: "echo-" }).getByText("#2 ·")).toBeVisible({ timeout: 15_000 })
  await open("echo", "Details and deployments")
  await deployments.click()
  await detail.getByRole("button", { name: "Roll back to deployment 1", exact: true }).click({ timeout: 15_000 })
  await expect(follow).not.toBeChecked({ timeout: 15_000 })
  await expect(tag).toHaveValue("stable")
  await expect(follow).toBeEnabled({ timeout: 15_000 })
  await follow.click()
  await expect(follow).toBeChecked()
  await follow.click()
  await expect(follow).not.toBeChecked()
})

test("the switch to follow a tag says why it is off", async ({ page }) => {
  test.slow()
  await page.goto(path)
  await expect(page.getByRole("row").filter({ hasText: "hello-api" })).toBeVisible() // the mock answers from here on
  const open = opener(page)
  const shown = async (name: string) => {
    await open(name, "Details and deployments")
    const detail = page.getByRole("dialog", { name, exact: true })
    await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
    return { detail, follow: detail.getByRole("switch", { name: "Deploy new images of a tag", exact: true }), tag: detail.getByLabel("Tag to follow", { exact: true }) }
  }
  await other(page, "POST", "", { name: "login", image: "ghcr.io/acme/private:1", registryAuth: { username: "bot", password: "pw" } })
  await other(page, "POST", "", { name: "pinned", image: `ghcr.io/acme/pinned@sha256:${"c".repeat(64)}` })
  await settled(page)
  const login = await shown("login")
  await expect(login.detail.getByText("Not for an image with registry credentials", { exact: false })).toBeVisible()
  await expect(login.follow).toBeDisabled()
  await login.detail.getByRole("button", { name: "Close", exact: true }).first().click()

  // An image by digest names no tag: it has to be entered.
  const pinned = await shown("pinned")
  await expect(pinned.tag).toHaveValue("")
  await expect(pinned.detail.getByText("Enter the tag to follow", { exact: false })).toBeVisible()
  await expect(pinned.follow).toBeDisabled()
  await pinned.tag.fill("main")
  await expect(pinned.detail.getByText("Enter the tag to follow", { exact: false })).toHaveCount(0)
  await expect(pinned.follow).toBeEnabled()
  await pinned.detail.getByRole("button", { name: "Close", exact: true }).first().click()

  await other(page, "POST", "", { name: "broken", image: "ghcr.io/acme/fail:1" })
  const broken = await shown("broken")
  await expect(broken.detail.getByText("Wait for the deployment in progress.", { exact: true })).toBeVisible()
  await expect(broken.follow).toBeDisabled()
  await expect(broken.detail.getByText("The function needs a working deployment first.", { exact: true })).toBeVisible({ timeout: 20_000 })
  await expect(broken.follow).toBeDisabled()
})

test("a followed tag is of the image that was shown, and a new version leaves the image alone", async ({ page }) => {
  test.slow()
  await page.goto(path)
  await expect(page.getByRole("row").filter({ hasText: "hello-api" })).toBeVisible() // the mock answers from here on
  const open = opener(page)
  const { id } = await other(page, "POST", "", { name: "echo", image: "ghcr.io/acme/echo:main" })
  await settled(page)
  await open("echo", "Details and deployments")
  const detail = page.getByRole("dialog", { name: "echo", exact: true })
  const follow = detail.getByRole("switch", { name: "Deploy new images of a tag", exact: true })
  const tag = detail.getByLabel("Tag to follow", { exact: true })
  await detail.getByRole("tab", { name: "Deployments", exact: true }).click()
  await tag.fill("stable")
  await expect(follow).toBeEnabled()

  // Somebody deploys another repository, and this page reads nothing new until it is asked to follow the tag.
  await page.evaluate(async () => {
    let hold = true
    Object.assign(globalThis, { __mockLatency: (call: string) => {
      if (call.includes("?other")) return 0
      if (call.startsWith("PATCH ")) hold = false
      return hold ? 600_000 : undefined
    } })
    await new Promise((r) => setTimeout(r, 5_500)) // what is under way is answered, and the next polls hang: only a new read shows more
  })
  await other(page, "PATCH", `/${id}`, { image: "quay.io/acme/other:v2" })
  await settled(page)
  await follow.click()
  await expect(page.getByText("this is not the image the function has now", { exact: false })).toBeVisible()
  await expect(tag).toHaveValue("v2") // the new image's, not the one typed for the old
  await expect(follow).not.toBeChecked()
  await expect(follow).toBeEnabled()
  await follow.click()
  await expect(follow).toBeChecked()
  await expect(detail.getByRole("listitem")).toHaveCount(2) // the image it has is no new deployment
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  // The followed tag moves while the form of a new version is open: the form does not send the image it opened with.
  await open("echo", "Deploy new version")
  const deploy = page.getByRole("dialog", { name: "Deploy new version of echo", exact: true })
  const image = `quay.io/acme/other@sha256:${"d".repeat(64)}`
  await expect(deploy.getByLabel("Image", { exact: true })).toBeDisabled()
  await other(page, "PATCH", `/${id}`, { image, imageFollow: { tag: "v2", paused: true } })
  await settled(page)
  await other(page, "PATCH", `/${id}`, { imageFollow: { tag: "v2" } })
  // The page behind the form shows the third deployment once it has read it.
  await expect(page.getByRole("row", { includeHidden: true }).filter({ hasText: "echo-" }).getByText("#3 ·")).toBeVisible({ timeout: 15_000 })
  await expect(deploy.getByLabel("Image", { exact: true })).toBeDisabled()
  await deploy.getByLabel("Port", { exact: true }).fill("9090")
  await deploy.getByRole("button", { name: "Deploy", exact: true }).click()
  await expect(deploy).not.toBeVisible()
  await settled(page)
  expect(await other(page, "GET", `/${id}`)).toMatchObject({ image, port: 9090, imageFollow: { tag: "v2", paused: false } })
})

test("suspends, resumes and deletes a function", async ({ page }) => {
  await page.goto(path)
  const row = page.getByRole("row").filter({ hasText: "hello-api" })
  await expect(row.getByText("idle", { exact: true })).toBeVisible()
  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Suspend", exact: true }).click()
  await expect(row.getByText("suspended", { exact: true })).toBeVisible()
  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Resume", exact: true }).click()
  await expect(row.getByText("idle", { exact: true })).toBeVisible()
  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Delete", exact: true }).click()
  await page.getByRole("dialog", { name: "Delete function?", exact: true }).getByRole("button", { name: "Delete", exact: true }).click()
  await expect(page.getByText("No functions", { exact: true })).toBeVisible()
})

test("a failed deployment keeps the function on its current one", async ({ page }) => {
  await page.goto(path)
  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
  const deploy = page.getByRole("dialog")
  await deploy.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/will-fail:9")
  await deploy.getByRole("button", { name: "Deploy", exact: true }).click()
  const row = page.getByRole("row").filter({ hasText: "hello-api" })
  await expect(row.getByText("last deploy failed", { exact: true })).toBeVisible({ timeout: 15_000 })
  await expect(row.getByText("#2 ·")).toBeVisible()
})

test("is hidden where functions are not enabled", async ({ page }) => {
  // The service of prj-staging carries no `functions` block: no menu entry, and the URL opens no page.
  await page.goto("/p/prj-staging/functions")
  await expect(page.getByText("Functions is not available in this project", { exact: true })).toBeVisible()
  await expect(page.getByRole("link", { name: "Sandboxes", exact: true })).toBeVisible()
  await expect(page.getByRole("link", { name: "Functions", exact: true })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "New function", exact: true })).toHaveCount(0)
  // The page never mounted: it asked the API for nothing.
  expect((await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])).filter((c) => c.includes("/functions"))).toEqual([])
  await page.goto(path)
  await expect(page.getByRole("link", { name: "Functions", exact: true })).toBeVisible()
})


test("a new function runs one instance unless asked otherwise, and the maximum and the requests per instance are set and changed", async ({ page }) => {
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  const create = form.getByRole("button", { name: "Create function", exact: true })
  await form.getByLabel("Name", { exact: true }).fill("busy-api")
  await form.getByLabel("Image", { exact: true }).fill("ghcr.io/acme/busy:1")
  // One instance at most and 50 requests each unless asked otherwise; the location allows 5.
  await expect(form.getByLabel("Maximum instances", { exact: true })).toHaveValue("1")
  await expect(form.getByLabel("Requests per instance", { exact: true })).toHaveValue("50")
  await expect(form.getByText("anyone who can reach the URL can drive the function to its maximum", { exact: false })).toBeVisible()
  await form.getByLabel("Maximum instances", { exact: true }).fill("6")
  await expect(create).toBeDisabled()
  await form.getByLabel("Maximum instances", { exact: true }).fill("3")
  await form.getByLabel("Requests per instance", { exact: true }).fill("0")
  await expect(create).toBeDisabled()
  await form.getByLabel("Requests per instance", { exact: true }).fill("10")
  await expect(form.getByText("one instance for every 10 requests in flight", { exact: false })).toBeVisible()
  await create.click()
  await expect(form).not.toBeVisible()

  // The mock gives a function named busy load for every instance it may run.
  const row = page.getByRole("row").filter({ hasText: "busy-api-" })
  await expect(row.getByText("3 instances", { exact: true })).toBeVisible({ timeout: 15_000 })
  await page.getByRole("button", { name: "Actions for busy-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "busy-api", exact: true })
  await expect(detail.getByText("3 running · up to 3, one for every 10 requests in flight", { exact: true })).toBeVisible()
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  // Changing the maximum deploys nothing: the deployment stays #1.
  await page.getByRole("button", { name: "Actions for busy-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Deploy new version", exact: true }).click()
  const deploy = page.getByRole("dialog", { name: "Deploy new version of busy-api", exact: true })
  await expect(deploy.getByLabel("Maximum instances", { exact: true })).toHaveValue("3")
  await expect(deploy.getByLabel("Requests per instance", { exact: true })).toHaveValue("10")
  await deploy.getByLabel("Maximum instances", { exact: true }).fill("2")
  await deploy.getByRole("button", { name: "Deploy", exact: true }).click()
  await expect(deploy).not.toBeVisible()
  await expect(row.getByText("2 instances", { exact: true })).toBeVisible()
  await page.getByRole("button", { name: "Actions for busy-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  await expect(detail.getByText("2 running · up to 2, one for every 10 requests in flight", { exact: true })).toBeVisible()
  await expect(detail.getByText(/^#1, deployed/)).toBeVisible()

  // A function created without a maximum has one: the API's default too, not only the form's.
  const api = "/src/lib/api.ts"
  const made = await page.evaluate(async (api) => (await import(api)).apiFetch("/project/prj-aurora/functions", { method: "POST", body: { name: "busy-default", image: "ghcr.io/acme/busy:1" } }), api)
  expect(made.maxInstances).toBe(1)
})

test("a name that could be a sandbox host, and an image on an address or on localhost, are refused in the form", async ({ page }) => {
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  const create = form.getByRole("button", { name: "Create function", exact: true })
  const name = form.getByLabel("Name", { exact: true })
  const image = form.getByLabel("Image", { exact: true })
  await image.fill("ghcr.io/acme/echo:1")
  // A host that starts with a digit is a sandbox's (<port>-<id>): a function name never does.
  for (const bad of ["8080-api", "-api", "api-", "Api"]) {
    await name.fill(bad)
    await expect(create).toBeDisabled()
  }
  // <name>-<6 hex> must fit the 40 + 7 characters the host label has room for: the field takes no more.
  await expect(name).toHaveAttribute("maxlength", "40")
  await name.fill("api-2")
  await expect(create).toBeEnabled()
  // The platform's machines pull from the host the image names: only a DNS name is taken.
  for (const bad of ["10.0.0.5/acme/echo:1", "10.0.0.5:5000/acme/echo:1", "localhost/echo:1", "localhost:5000/echo:1", "[fd00::1]:5000/echo:1"]) {
    await image.fill(bad)
    await expect(form.getByText("The registry must be named by a DNS name", { exact: false })).toBeVisible()
    await expect(create).toBeDisabled()
  }
  for (const good of ["acme/echo:1", "registry.example.com:5000/acme/echo@sha256:" + "a".repeat(64)]) {
    await image.fill(good)
    await expect(create).toBeEnabled()
  }
})

test("the notes say who can call a function, who pays, what is billed, and what a tag, the certificate, a cookie and a secret mean", async ({ page }) => {
  await page.goto(path)
  const notes = page.getByRole("region", { name: "Before you rely on a function", exact: true })
  for (const [term, text] of [
    ["Who can call it", "There is no login in front of it"],
    ["Who can call it", "the six characters after the name are not a secret"],
    ["Callers cost you", "Whoever sends the requests, this project pays for the instances that run"],
    ["Callers cost you", "A new function runs one instance at most"],
    ["What is billed", "every running period is rounded up to whole minutes"],
    ["What is billed", "includes the idle wait before the function stops"],
    ["What is billed", "the larger of the two sizes while a deployment replaces one with the other"],
    ["What is billed", "is stopped within about two minutes and bills nothing"],
    ["Image tags", "a later instance can run another image than the first one"],
    ["Image tags", "A rollback always deploys the image that deployment ran, by its digest"],
    ["The certificate", "a client must trust the platform's certificate authority"],
    ["Cookies", "Every function of every project is served under sbx.example.com"],
    ["Cookies", "Never set a cookie with that parent as its Domain"],
    ["Secrets and logs", "A function can read its secrets, so it can print them"],
    ["Secrets and logs", "read-only members too"],
    ["Secrets and logs", "could read the secrets of the functions running there"],
  ]) {
    await expect(notes.locator("div").filter({ has: page.getByText(term, { exact: true }) }).last()).toContainText(text)
  }
  // The same, where a value is typed and where it is read.
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  await expect(form.getByText("A tag can move", { exact: false })).toBeVisible()
  await expect(form.getByText("can print them: keep them out of its output", { exact: false })).toBeVisible()
  await expect(form.getByText("Members who manage this project's resources can read these values", { exact: false })).toBeVisible()
  await form.getByRole("button", { name: "Cancel", exact: true }).click()
  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Logs", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "hello-api", exact: true })
  await expect(detail.getByText("Every member who can view this project's resources can read them: a function should never print its secrets.", { exact: false })).toBeVisible()
  await detail.getByRole("tab", { name: "Overview", exact: true }).click()
  await expect(detail.getByText("Internal, with no login in front of it: whoever reaches the address can call it.", { exact: true })).toBeVisible()
  await expect(detail.getByText("https://hello-api-3fa9c1.sbx.example.com", { exact: true }).first()).toBeVisible()
  await expect(detail.getByRole("button", { name: "Copy the URL", exact: true })).toBeVisible()
})

test("what this release does not offer is not on the page, and the API refuses it by name", async ({ page }) => {
  await page.goto(path)
  await page.getByRole("button", { name: "New function", exact: true }).click()
  const form = page.getByRole("dialog", { name: "New function", exact: true })
  await expect(form.getByLabel("Image", { exact: true })).toBeVisible()
  await expect(form.getByRole("tab")).toHaveCount(0) // no "From GitHub"
  for (const label of ["GPU", "Access", "Custom domain (optional)", "GitHub account"]) await expect(form.getByLabel(label, { exact: true })).toHaveCount(0)
  await form.getByRole("button", { name: "Cancel", exact: true }).click()
  await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
  await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
  const detail = page.getByRole("dialog", { name: "hello-api", exact: true })
  await expect(detail.getByRole("tab")).toHaveText(["Overview", "Secrets", "Deployments", "Logs"])
  await expect(page.getByText("GitHub connections")).toHaveCount(0)

  const api = "/src/lib/api.ts"
  const refused = await page.evaluate(async (api) => {
    const { apiFetch } = await import(api)
    const base = { name: "later", image: "ghcr.io/acme/later:1" }
    const answers: string[] = []
    for (const extra of [{ exposure: "public" }, { gpu: { model: "any", count: 1 } }, { domains: ["shop.example.com"] }, { source: { type: "github", repo: "acme/later" } }]) {
      answers.push(await apiFetch("/project/prj-aurora/functions", { method: "POST", body: { ...base, ...extra } }).then(() => "created", (e: { status: number; message: string }) => `${e.status} ${e.message}`))
    }
    answers.push(await apiFetch("/project/prj-aurora/functions/fn-00000000000000a1", { method: "PATCH", body: { exposure: "public" } }).then(() => "updated", (e: { status: number; message: string }) => `${e.status} ${e.message}`))
    // Where functions are off, nothing is created or changed; reads and DELETE stay open for what is left.
    answers.push(await apiFetch("/project/prj-staging/functions", { method: "POST", body: base }).then(() => "created", (e: { status: number; message: string }) => `${e.status} ${e.message}`))
    answers.push(await apiFetch("/project/prj-staging/functions/fn-00000000000000a1", { method: "PATCH", body: { port: 9090 } }).then(() => "updated", (e: { status: number; message: string }) => `${e.status} ${e.message}`))
    answers.push(await apiFetch("/project/prj-staging/functions").then((l: unknown[]) => `listed ${l.length}`, (e: { status: number; message: string }) => `${e.status} ${e.message}`))
    answers.push(await apiFetch("/project/prj-staging/functions/fn-00000000000000a1", { method: "DELETE" }).then(() => "deleted", (e: { status: number; message: string }) => `${e.status} ${e.message}`))
    return answers
  }, api)
  expect(refused).toEqual([
    "400 public endpoints are not offered", "400 GPU functions are not offered", "400 custom hostnames are not offered", "400 builds from source are not offered",
    "400 public endpoints are not offered",
    "403 functions are not offered here", "403 functions are not offered here", "listed 0", "404 function not found",
  ])
})

test("the guide and the API reference resolve through the docs manifest", async ({ page }) => {
  for (const [slug, title] of [["guides/functions", "Functions"], ["api/functions", "Functions API"]]) {
    await page.goto(`/docs/${slug}`)
    await expect(page.getByRole("heading", { level: 1, name: title, exact: true })).toBeVisible()
    await expect(page.getByText("Page not found", { exact: true })).toHaveCount(0)
    await expect(page.getByRole("link", { name: title, exact: true })).toBeVisible()
  }
})

const functionId = "fn-00000000000000a1"
const domainPath = `/project/prj-aurora/functions/${functionId}/domain`
const offer = { publicDomain: "edge.example.com", customDomains: true }
const mockCalls = (page: Page) => page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
const openDetails = async (page: Page, fn = "hello-api") => {
  await opener(page)(fn, "Details and deployments")
  return page.getByRole("dialog", { name: fn, exact: true })
}

for (const status of [404, 403, 405]) {
  test(`custom domain read ${status} leaves function details usable`, async ({ page }) => {
    await page.addInitScript(({ status, domainPath, offer }) => Object.assign(globalThis, {
      __mockFail: (call: string) => call === `GET ${domainPath}` ? status : undefined,
      __mockFailMessage: "private diagnostic sentinel",
      ...(status === 404 ? {} : { __mockFunctionOffers: { "prj-aurora": { "svc-sandbox-1": offer } } }),
    }), { status, domainPath, offer })
    await page.goto(path)
    const detail = await openDetails(page)
    await expect.poll(() => mockCalls(page)).toContain(`GET ${domainPath}`)
    await expect(detail.getByRole("region", { name: "Custom domain" })).toHaveCount(0)
    if (status === 404) await expect(detail.getByRole("region", { name: "Public access" })).toHaveCount(0)
    await expect(detail.getByText("private diagnostic sentinel")).toHaveCount(0)
    await expect(detail.getByRole("button", { name: "Copy the URL" })).toBeVisible()
  })
}

test("manages a custom domain without changing the internal URL or minting a token", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"])
  await page.setViewportSize({ width: 420, height: 840 })
  await page.addInitScript((offer) => Object.assign(globalThis, {
    __mockHiddenServices: ["network"],
    __mockFunctionOffers: { "prj-aurora": { "svc-sandbox-1": offer } },
  }), offer)
  await page.goto(path)
  const detail = await openDetails(page)
  const panel = detail.getByRole("region", { name: "Custom domain" })
  const pub = detail.getByRole("region", { name: "Public access" })
  const original = "https://hello-api-3fa9c1.sbx.example.com"
  await expect(panel).toContainText("Make this function public")
  await expect(panel.getByRole("button", { name: "Add domain" })).toHaveCount(0)
  await pub.getByRole("button", { name: "Make public with caller token" }).click()
  await expect(pub).toContainText("Public · caller token required")
  await expect(pub).toContainText("https://hello-api-3fa9c1.edge.example.com")
  await expect(detail.getByText(original, { exact: true }).first()).toBeVisible()
  await pub.getByRole("button", { name: "Allow anonymous calls…" }).click()
  const warning = page.getByRole("dialog", { name: "Allow anonymous calls?" })
  await expect(warning).toContainText("Anyone on the internet can call this function without a caller token")
  await warning.getByRole("button", { name: "Cancel", exact: true }).click()
  await expect(pub).toContainText("Public · caller token required")
  await pub.getByRole("button", { name: "Allow anonymous calls…" }).click()
  await warning.getByRole("button", { name: "Allow without a token" }).click()
  await expect(pub).toContainText("Public · no caller token required")
  await pub.getByRole("button", { name: "Require caller token" }).click()
  await expect(pub).toContainText("Public · caller token required")

  await page.evaluate((domainPath) => Object.assign(globalThis, {
    __mockFail: (call: string) => call === `POST ${domainPath}` ? 503 : undefined,
    __mockFailMessage: "private diagnostic sentinel",
  }), domainPath)
  await panel.getByLabel("Custom hostname").fill("API.CUSTOM.EXAMPLE.COM.")
  const add = panel.getByRole("button", { name: "Add domain", exact: true })
  await add.click()
  await expect(panel.getByRole("alert")).toContainText("Custom domain setup is not ready")
  expect(await kept(page)).not.toContain("private diagnostic sentinel")
  await page.evaluate(() => Object.assign(globalThis, { __mockFail: undefined }))
  await add.click()
  await expect(panel).toContainText("Waiting for traffic DNS")
  await expect(panel).toContainText("DNS-only CNAME, without proxying or flattening")
  await expect(panel).toContainText("separate DNS-01 proof")
  await expect(panel).toContainText(/After .+, this domain is removed as soon as a check finds the traffic CNAME wrong or missing/)
  const target = panel.getByText(/^xfd-[0-9a-f]{32}\.edge\.example\.com$/)
  await panel.getByRole("button", { name: "Copy CNAME target" }).click()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(await target.textContent())
  const url = "https://api.custom.example.com"
  await expect(panel.getByRole("link", { name: url })).toHaveCount(0)
  await page.evaluate(() => Object.assign(globalThis, { __mockFunctionDomainStatus: { status: "ISSUING", reasonCode: "CERT_DNS" } }))
  await expect(panel).toContainText("Issuing certificate", { timeout: 9_000 })
  // The record is here: this site hides Network, so there is no Certificates page to send the customer to.
  await expect(page.locator('a[href="/p/prj-aurora/certificates"]')).toHaveCount(0)
  const setup = panel.getByRole("group", { name: "Certificate DNS setup" })
  await expect(setup.getByRole("region", { name: "Name", exact: true })).toHaveText("_acme-challenge.api.custom.example.com")
  await expect(setup.getByRole("region", { name: "Type", exact: true })).toHaveText("CNAME")
  await expect(setup.getByRole("region", { name: "Target", exact: true })).toHaveText("k3v9q1.acme.apps.example.com")
  await expect(panel).not.toContainText("this domain is removed")
  const waiting = await new AxeBuilder({ page }).include('[role="dialog"]').withTags(["wcag2a", "wcag2aa"]).analyze()
  expect(waiting.violations.map((v) => v.id)).toEqual([])
  await expect(panel.getByRole("link", { name: url })).toHaveCount(0)
  const expiry = "2027-03-05T00:00:00Z"
  await page.evaluate((certificateNotAfter) => Object.assign(globalThis, {
    __mockFunctionDomainStatus: { status: "ACTIVE", reasonCode: undefined, certificateNotAfter },
  }), expiry)
  await expect(panel.getByRole("link", { name: url })).toHaveAttribute("href", url, { timeout: 9_000 })
  await expect(panel.locator("time")).toHaveAttribute("datetime", expiry)
  const axe = await new AxeBuilder({ page }).include('[role="dialog"]').withTags(["wcag2a", "wcag2aa"]).analyze()
  expect(axe.violations.map((v) => v.id)).toEqual([])

  const remove = page.getByRole("dialog", { name: "Remove custom domain?" })
  await panel.getByRole("button", { name: "Remove domain…" }).click()
  await expect(remove).toContainText("delete its traffic CNAME")
  await remove.getByRole("button", { name: "Cancel", exact: true }).click()
  expect(await mockCalls(page)).not.toContain(`DELETE ${domainPath}`)
  await panel.getByRole("button", { name: "Remove domain…" }).click()
  await remove.getByRole("button", { name: "Confirm removal" }).click()
  await expect(panel).toContainText("Removing")
  await expect(panel.getByRole("link", { name: url })).toHaveCount(0)
  await expect(panel.getByRole("button", { name: "Add domain", exact: true })).toBeVisible({ timeout: 9_000 })
  expect((await mockCalls(page)).filter((call) => call.endsWith("/token"))).toEqual([])
  expect(await other(page, "GET", `/${functionId}`)).toMatchObject({ url: original, exposure: "public", auth: "token" })
})

test("readers cannot edit and managers without API access can still remove a retained domain", async ({ page }) => {
  await page.addInitScript((offer) => Object.assign(globalThis, {
    __mockFunctionOffers: { "prj-aurora": { "svc-sandbox-1": offer } },
  }), offer)
  await page.clock.install()
  await page.goto(`${path}?as=editor`) // given access: the rights are in /init, not in a role
  await expect(page.getByRole("row").filter({ hasText: "hello-api" })).toBeVisible()
  await other(page, "PATCH", `/${functionId}`, { exposure: "public", auth: "token" })
  const permissions = async (manage: boolean) => {
    await page.evaluate(async (manage) => {
      const { menuAccess } = await import(/* @vite-ignore */ "/src/mocks/handlers/access.ts" as string)
      menuAccess.currentUserPermissions.splice(0, 9, "project:cloud_resource:read", ...(manage ? ["project:cloud_resource:manage"] : []))
    }, manage)
    // An answer stays fresh for 15 seconds (src/main.tsx): past that, the details read the rights again.
    await page.clock.fastForward(16_000)
  }
  let detail = await openDetails(page)
  await expect(detail.getByRole("button", { name: "Make private" })).toBeVisible()
  await expect.poll(() => mockCalls(page)).toContain(`GET ${domainPath}`)
  await expect(detail.getByRole("button", { name: "Add domain" })).toHaveCount(0)
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()

  await other(page, "POST", `/${functionId}/domain`, { hostname: "api.custom.example.com" })
  await other(page, "POST", `/${functionId}/action`, { action: "suspend" })
  await page.evaluate(() => Object.assign(globalThis, { __mockFunctionOffers: {} }))
  await permissions(false)
  detail = await openDetails(page)
  const panel = detail.getByRole("region", { name: "Custom domain" })
  await expect(panel).toContainText("Blocked · api.custom.example.com")
  await expect(panel.getByRole("button", { name: "Remove domain…" })).toHaveCount(0)
  await expect(detail.getByRole("button", { name: "Make private" })).toHaveCount(0)
  await detail.getByRole("button", { name: "Close", exact: true }).first().click()
  await permissions(true)
  detail = await openDetails(page)
  await expect(panel).toContainText("Blocked · api.custom.example.com")
  await panel.getByRole("button", { name: "Remove domain…" }).click()
  await page.getByRole("dialog", { name: "Remove custom domain?" }).getByRole("button", { name: "Confirm removal" }).click()
  await expect.poll(() => mockCalls(page)).toContain(`DELETE ${domainPath}`)
  await expect(panel).toHaveCount(0, { timeout: 9_000 })
})

test("public and custom domain controls follow the selected function's provider and project", async ({ page }) => {
  await page.addInitScript((offer) => Object.assign(globalThis, {
    __mockFunctionOffers: {
      "prj-aurora": { "svc-sandbox-1": {}, "svc-sandbox-2": offer },
      "prj-staging": { "svc-sandbox-1": { ...offer, publicDomain: "staging.example.com" } },
    },
  }), offer)
  await page.goto(path)
  await expect(page.getByRole("row").filter({ hasText: "hello-api" })).toBeVisible()
  const [second, staging] = await page.evaluate(async () => {
    const api = "/src/lib/api.ts"
    const { apiFetch } = await import(/* @vite-ignore */ api)
    const create = (pid: string, name: string, serviceId: string) => apiFetch(`/project/${pid}/functions`, {
      method: "POST", body: { name, image: "ghcr.io/acme/echo:main", exposure: "public" }, headers: { "x-service-id": serviceId },
    })
    return Promise.all([create("prj-aurora", "second", "svc-sandbox-2"), create("prj-staging", "staging", "svc-sandbox-1")])
  })
  const firstDetail = await openDetails(page)
  await expect(firstDetail.getByRole("region", { name: "Public access" })).toHaveCount(0)
  await firstDetail.getByRole("button", { name: "Close", exact: true }).first().click()
  await expect(page.getByRole("row").filter({ hasText: "second" })).toBeVisible({ timeout: 9_000 })
  const detail = await openDetails(page, "second")
  await expect(detail.getByRole("region", { name: "Public access" })).toContainText(/https:\/\/second-[0-9a-f]{6}\.edge\.example\.com/)
  await detail.getByLabel("Custom hostname").fill("second.custom.example.com")
  await detail.getByRole("button", { name: "Add domain", exact: true }).click()
  await expect(detail).toContainText("Waiting for traffic DNS · second.custom.example.com")
  await page.evaluate(() => {
    window.history.pushState({}, "", "/p/prj-staging/functions")
    window.dispatchEvent(new PopStateEvent("popstate"))
  })
  await expect(detail).toHaveCount(0)
  const next = await openDetails(page, "staging")
  await expect(next.getByRole("region", { name: "Public access" })).toContainText(/https:\/\/staging-[0-9a-f]{6}\.staging\.example\.com/)
  await expect(next.getByLabel("Custom hostname")).toHaveValue("")
  await next.getByLabel("Custom hostname").fill("staging.custom.example.com")
  await next.getByRole("button", { name: "Add domain", exact: true }).click()
  await expect(next).toContainText("Waiting for traffic DNS · staging.custom.example.com")
  expect((await mockCalls(page)).filter((call) => call.startsWith("POST ") && call.endsWith("/domain"))).toEqual([
    `POST /project/prj-aurora/functions/${second.id}/domain`, `POST /project/prj-staging/functions/${staging.id}/domain`,
  ])
})

test("switching locations closes domain details and stops their poll", async ({ page }) => {
  await page.clock.install()
  await page.addInitScript((offer) => Object.assign(globalThis, {
    __mockFunctionOffers: { "prj-aurora": { "svc-sandbox-1": offer, "svc-sandbox-2": {} } },
    __mockLocations: [
      { location: "east", displayName: "East", serviceId: "svc-sandbox-1", region: "East", provider: "sandbox", resourceTypes: ["SANDBOX"] },
      { location: "west", displayName: "West", serviceId: "svc-sandbox-2", region: "West", provider: "sandbox", resourceTypes: ["SANDBOX"] },
    ],
  }), offer)
  await page.goto(`${path}?location=east`)
  await expect(page.getByRole("row").filter({ hasText: "hello-api" })).toBeVisible()
  await other(page, "PATCH", `/${functionId}`, { exposure: "public", auth: "token" })
  await other(page, "POST", `/${functionId}/domain`, { hostname: "east.custom.example.com" })
  const detail = await openDetails(page)
  await expect(detail).toContainText("Waiting for traffic DNS · east.custom.example.com")
  await page.evaluate(() => {
    window.history.pushState({}, "", "/p/prj-aurora/functions?location=west")
    window.dispatchEvent(new PopStateEvent("popstate"))
  })
  await expect(detail).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Location: West" })).toBeVisible()
  await expect(page.getByText("No functions in West", { exact: true })).toBeVisible()
  const reads = async () => (await mockCalls(page)).filter((call) => call === `GET ${domainPath}`).length
  const closed = await reads()
  await page.clock.runFor(5000)
  expect(await reads()).toBe(closed)
})

for (const theme of ["light", "dark"]) {
  test(`the page and its dialogs are accessible [${theme}]`, async ({ page }) => {
    await page.emulateMedia({ reducedMotion: "reduce" })
    await page.addInitScript((value) => localStorage.setItem("proxcloud.theme", value), theme)
    await page.goto(path)
    await expect(page.getByRole("row").filter({ hasText: "hello-api" })).toBeVisible()
    const check = async (scope?: string) => {
      const axe = new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
      if (scope) axe.include(scope)
      const results = await axe.analyze()
      expect(results.violations.map((v) => ({ id: v.id, impact: v.impact, nodes: v.nodes.slice(0, 5).map((n) => n.target.join(" ")) }))).toEqual([])
    }
    await check()
    await page.getByRole("button", { name: "New function", exact: true }).click()
    const form = page.getByRole("dialog", { name: "New function", exact: true })
    await form.getByLabel("Name", { exact: true }).fill("a11y")
    await form.getByLabel("Image", { exact: true }).fill("10.0.0.5/echo:1") // the error state of the image
    await form.getByLabel("Secret name", { exact: true }).fill("TOKEN") // the "not added yet" state
    await form.getByLabel("Registry username", { exact: true }).fill("bot") // the alert of the registry
    await expect(form.getByRole("alert")).toBeVisible()
    await check('[role="dialog"]')
    await form.getByRole("button", { name: "Cancel", exact: true }).click()
    await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
    await page.getByRole("menuitem", { name: "Details and deployments", exact: true }).click()
    const detail = page.getByRole("dialog", { name: "hello-api", exact: true })
    for (const tab of ["Overview", "Secrets", "Deployments", "Logs"]) {
      await detail.getByRole("tab", { name: tab, exact: true }).click()
      if (tab === "Deployments") await expect(detail.getByRole("button", { name: "Roll back to deployment 1", exact: true })).toBeVisible()
      if (tab === "Logs") await expect(detail.getByLabel("Function logs")).toContainText("No log lines")
      await check('[role="dialog"]')
    }
    await detail.getByRole("button", { name: "Close", exact: true }).first().click()
    await page.getByRole("button", { name: "Actions for hello-api", exact: true }).click()
    await page.getByRole("menuitem", { name: "Delete", exact: true }).click()
    await expect(page.getByRole("dialog", { name: "Delete function?", exact: true })).toBeVisible()
    await check('[role="dialog"]')
  })
}
