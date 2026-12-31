import { expect, test, type Page } from "@playwright/test"

// Users of a PostgreSQL database that were removed: the detail page and its action envelope without a database server.
const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const headers = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }

async function open(page: Page, engine: string, fields = {}, others: string[] | null = []) {
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [at] }
  const database: Record<string, unknown> = {
    id: "pc-d-1", name: "orders", engine, version: "17", replicas: 1, status: "READY",
    databases: [{ name: "shop", owner: "shop_rw" }], users: [{ name: "shop_rw", databases: ["shop"] }, { name: "shop_ex" }], ...fields,
  }
  const actions: { action: string; data: Record<string, unknown> }[] = []
  await page.addInitScript(([key, user]) => sessionStorage.setItem(key, user), [
    `oidc.user:${issuer}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  await page.route(`${issuer}/**`, (route) => route.fulfill({ status: 404, headers }))
  await page.route(`${api}/**`, (route) => {
    const request = route.request(), path = request.url().slice(api.length)
    const ok = (data: unknown) => route.fulfill({ headers, json: { data } })
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers })
    if (path === "/user") return ok({ id: "u-1", sub: "u-1", email: "pat@example.com" })
    if (path === "/project") return ok([project])
    if (path === "/project/p1") return ok(project)
    if (path === "/project/p1/service") return ok([{ id: at.serviceId, provider: "dbaas", type: "CLOUD", status: "PUBLIC", databaseEngines: { [engine]: { versions: ["17"] } } }])
    if (path === "/project/p1/resource-types") return ok([{ ...at, provider: "dbaas", resourceTypes: ["DATABASE_CLUSTER"] }])
    if (path === "/project/p1/resource?type=DATABASE_CLUSTER") return ok([{ ...at, type: "DATABASE_CLUSTER", id: "db", externalId: "pc-d-1", projectId: "p1", data: { database } }])
    if (path === "/project/p1/cloud/db/action") {
      const body = request.postDataJSON()
      actions.push(body)
      if (body.action === "LIST_UNMANAGED_USERS") {
        return others ? ok({ result: { users: others } })
          : route.fulfill({ status: 503, headers, json: { errors: { code: 503, message: "ProxCloud could not reach the database." } } })
      }
      if (body.action === "REMOVE_UNMANAGED_USER") {
        others!.splice(others!.indexOf(body.data.username), 1)
        return ok({ result: "REMOVED" })
      }
      if (body.action === "MANAGE_ACCESS") Object.assign(database, { users: body.data.users, removing_users: [{ name: "shop_ex" }] })
      return ok({ result: "UPDATING" })
    }
    return route.fulfill({ status: 404, headers })
  })
  await page.goto("/p/p1/databases/db")
  await page.getByRole("tab", { name: "Databases & users" }).click()
  return { actions, dialog: page.getByRole("dialog"), others: page.getByRole("region", { name: "Users that are not managed here" }) }
}

test("a removed user is shown until the removal is over", async ({ page }) => {
  const { actions, dialog, others } = await open(page, "postgresql")
  await expect(page.getByText("shop_ex", { exact: true })).toBeVisible()
  await expect(page.getByText("Being removed")).toHaveCount(0)
  await expect(others).toHaveCount(0)
  await page.getByRole("button", { name: "Manage", exact: true }).click()
  await expect(dialog).toContainText("What the user owns stays.")
  await dialog.getByText("shop_ex", { exact: true }).locator("../..").getByRole("button").last().click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(page.getByRole("status").filter({ hasText: "Being removed" })).toContainText("shop_ex")
  expect(actions.find((a) => a.action === "MANAGE_ACCESS")?.data.users).toEqual([{ name: "shop_rw", databases: ["shop"] }])
})

test("what the database refuses stands beside the user", async ({ page }) => {
  await open(page, "postgresql", { removing_users: [{ name: "old", message: "dependent privileges exist" }] })
  await expect(page.getByRole("status").filter({ hasText: "Being removed" })).toContainText("old: the database refuses: dependent privileges exist")
})

test("a user that is not managed here is removed only after a confirmation", async ({ page }) => {
  const { actions, dialog, others } = await open(page, "postgresql", {}, ["old_ex", "reports"])
  const removals = () => actions.filter((a) => a.action === "REMOVE_UNMANAGED_USER")
  await others.getByRole("button", { name: "Remove old_ex" }).click()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  expect(removals()).toEqual([])
  await others.getByRole("button", { name: "Remove old_ex" }).click()
  await expect(dialog).toContainText("its open connections end")
  await dialog.getByRole("button", { name: "Remove" }).click()
  await expect(dialog).toHaveCount(0)
  await expect(others).not.toContainText("old_ex")
  await expect(others).toContainText("reports")
  expect(removals()).toEqual([{ action: "REMOVE_UNMANAGED_USER", data: { username: "old_ex" } }])
})

test("a database that cannot be read says how to look, and another engine is not asked", async ({ page }) => {
  const { others } = await open(page, "postgresql", {}, null)
  await expect(others.getByRole("alert")).toContainText("could not reach the database")
  await expect(others).toContainText("SELECT rolname FROM pg_roles WHERE rolcanlogin;")
  const { actions } = await open(page, "mariadb")
  await expect(page.getByRole("button", { name: "Manage", exact: true })).toBeVisible()
  expect(actions).toEqual([])
})
