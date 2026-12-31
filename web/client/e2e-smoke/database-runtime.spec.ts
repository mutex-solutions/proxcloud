import { expect, test, type Page } from "@playwright/test"

// Exercise the detail page and its real project action envelope without a database server.
const issuer = "http://localhost:8090/realms/proxcloud"
const api = "http://localhost:8080/api/v1"
const headers = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }
const at = { serviceId: "svc", region: "r1" }
const engines = {
  postgresql: { versions: ["18"], queryStatisticsVersions: ["18"], runtimeOptions: { 18: { pg_cron: "1.6", postgis: "3.7.1", unsupported: "1" } } },
  mariadb: { versions: ["11.8"], pluginProfiles: { "11.8": ["locales", "metadata_lock_info", "unsupported"] } },
}

async function open(page: Page, engine: keyof typeof engines, fields = {}, options = {}, provider = "dbaas") {
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [at] }
  const database = { id: "pc-d-1", name: "orders", engine, version: engines[engine].versions[0], chart_version: "0.8.0", replicas: 3, status: "READY", ...fields }
  const actions: unknown[] = []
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
    if (path === "/project/p1/service") return ok([{ id: at.serviceId, provider, type: "CLOUD", status: "PUBLIC", databaseEngines: engines }])
    if (path === "/project/p1/resource-types") return ok([{ ...at, provider: "dbaas", resourceTypes: ["DATABASE_CLUSTER"] }])
    if (path === "/project/p1/resource?type=DATABASE_CLUSTER") return ok([{ ...at, type: "DATABASE_CLUSTER", id: "db", externalId: database.id, projectId: project.id, data: { database } }])
    if (path === "/project/p1/cloud/db/action") {
      const body = request.postDataJSON()
      if (body.action === "LIST_EXTENSIONS" && engine === "postgresql") return ok({ result: {
        database: body.data?.database ?? "app", databases: ["app", "jobs", "not-valid"], options, extensions: [
          { name: "earthdistance", installedVersion: "", defaultVersion: "1.2", missing: ["cube"] },
          { name: "vector", installedVersion: "1.0", defaultVersion: "1.0", missing: [] },
        ],
      } })
      actions.push(body)
      database.status = "PROGRESSING"
      return ok({ result: "UPDATING" })
    }
    return route.fulfill({ status: 404, headers })
  })
  await page.goto("/p/p1/databases/db")
  await page.getByRole("tab", { name: engine === "postgresql" ? "Extensions" : "Plugins" }).click()
  return { database, actions, edit: page.getByRole("button", { name: "Edit cluster settings" }), dialog: page.getByRole("dialog") }
}

test("PostgreSQL settings are confirmed together; ordinary extension dialogs stay separate", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "postgresql")
  await page.getByRole("button", { name: "Enable earthdistance" }).click()
  await expect(dialog.getByRole("button", { name: "Enable" })).toBeDisabled()
  await dialog.getByRole("checkbox", { name: /cube/ }).click()
  await expect(dialog.getByRole("button", { name: "Enable" })).toBeEnabled()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "Disable vector" }).click()
  await expect(dialog).toContainText("PostgreSQL will refuse if other database objects depend on them")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await edit.click()
  await dialog.getByRole("checkbox", { name: "Query statistics" }).click()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  expect(actions).toEqual([])
  await edit.click()
  await expect(dialog.getByRole("checkbox", { name: "Query statistics" })).not.toBeChecked()
  await expect(dialog).not.toContainText("unsupported")
  for (const name of ["Query statistics", "PostGIS", "pg_cron"]) await dialog.getByRole("checkbox", { name }).click()
  await dialog.getByRole("combobox", { name: "Scheduler database" }).click()
  await expect(page.getByRole("option", { name: "not-valid" })).toHaveCount(0)
  await page.getByRole("option", { name: "jobs" }).click()
  await expect(dialog).toContainText("all 3 instances")
  await expect(dialog).toContainText("One rolling restart affects all logical databases")
  expect(actions).toEqual([])
  await dialog.getByRole("button", { name: "Apply and restart" }).click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_POSTGRESQL_OPTIONS", data: { options: { queryStatistics: true, postgis: true, pg_cron: true }, cronDatabase: "jobs", confirm: true } }])
})

test("resuming restored jobs requires review and does not request a restart", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "postgresql", {
    postgresql_options: { pg_cron: { status: "PAUSED", database: "jobs", paused: true } },
  }, { pg_cron: "paused" })
  await expect(page.getByText("Paused", { exact: true })).toBeVisible()
  await edit.click()
  await dialog.getByRole("checkbox", { name: "Pause scheduled jobs" }).click()
  const apply = dialog.getByRole("button", { name: "Apply changes" })
  await expect(apply).toBeDisabled()
  await dialog.getByRole("checkbox", { name: /reviewed cron.job in jobs/ }).click()
  await expect(dialog).toContainText("without a restart")
  await apply.click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_POSTGRESQL_OPTIONS", data: { cronPaused: false, jobsReviewed: true } }])
})

test("MariaDB sends the complete requested set once, without PostgreSQL catalog calls", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "mariadb", {
    mariadb_plugins: { requested: ["locales"], verified: ["locales"], instances: 3, verified_instances: 3, status: "VERIFIED" },
  })
  await edit.click()
  await expect(dialog.getByRole("checkbox", { name: "locales" })).toBeChecked()
  await expect(dialog).not.toContainText("unsupported")
  await dialog.getByRole("checkbox", { name: "metadata_lock_info" }).click()
  await dialog.getByRole("button", { name: "Apply and restart" }).click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_MARIADB_PLUGINS", data: { plugins: ["locales", "metadata_lock_info"], confirm: true } }])
})

test("a different provider cannot offer writes for a retained MariaDB profile", async ({ page }) => {
  const { actions, edit } = await open(page, "mariadb", {
    mariadb_plugins: { requested: ["locales"], verified: null, instances: 3, verified_instances: 1, status: "PENDING" },
  }, {}, "other")
  await expect(page.getByText(/1 of 3 instances verified/)).toBeVisible()
  await expect(edit).toHaveCount(0)
  expect(actions).toEqual([])
})

test("a status poll keeps the chosen logical database and an open dialog", async ({ page }) => {
  await page.clock.install()
  const row = (status: string) => ({ queryStatistics: { status } })
  const { database, dialog } = await open(page, "postgresql", { postgresql_options: row("APPLYING") })
  await page.getByRole("combobox", { name: "Logical database" }).click()
  await page.getByRole("option", { name: "jobs" }).click()
  await page.getByRole("button", { name: "Disable vector" }).click()
  await expect(dialog).toBeVisible()
  Object.assign(database, { postgresql_options: row("APPLIED") })
  const read = page.waitForRequest((request) => !!request.postData()?.includes("LIST_EXTENSIONS"))
  await page.clock.fastForward(16_000)
  await read
  await expect(dialog).toBeVisible()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(page.getByRole("combobox", { name: "Logical database" })).toContainText("jobs")
})

test("an option that is no longer offered can be switched off", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "postgresql", {
    postgresql_options: { pgaudit: { status: "APPLIED" } },
  }, { pgaudit: "available" })
  await edit.click()
  await expect(dialog).toContainText("pgAudit (not offered here any more")
  await dialog.getByRole("checkbox", { name: /pgAudit/ }).click()
  await dialog.getByRole("button", { name: "Apply and restart" }).click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_POSTGRESQL_OPTIONS", data: { options: { pgaudit: false }, confirm: true } }])
})

test("a MariaDB plugin that is no longer offered can be switched off", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "mariadb", {
    mariadb_plugins: { requested: ["query_response_time"], verified: ["query_response_time"], instances: 3, verified_instances: 3, status: "VERIFIED" },
  })
  await edit.click()
  await dialog.getByRole("checkbox", { name: /query_response_time/ }).click()
  await dialog.getByRole("button", { name: "Apply and restart" }).click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_MARIADB_PLUGINS", data: { plugins: [], confirm: true } }])
})

test("scheduled jobs can be paused while the database is not ready", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "postgresql", {
    status: "DEGRADED", postgresql_options: { pg_cron: { status: "APPLYING", database: "jobs", paused: false } },
  })
  await edit.click()
  await expect(dialog.getByRole("checkbox", { name: "pg_cron" })).toBeDisabled()
  await dialog.getByRole("checkbox", { name: "Pause scheduled jobs" }).click()
  await dialog.getByRole("button", { name: "Apply changes" }).click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_POSTGRESQL_OPTIONS", data: { cronPaused: true } }])
})

for (const status of ["PENDING", "FAILED"]) {
  test(`a MariaDB plugin can be taken out while the profile is ${status}, none can be added`, async ({ page }) => {
    const { actions, edit, dialog } = await open(page, "mariadb", {
      status: "DEGRADED", mariadb_plugins: { requested: ["locales"], verified: null, instances: 3, verified_instances: 0, status },
    })
    await expect(page.getByText(`${status === "FAILED" ? "Failed" : "Pending"} · 0 of 3 instances verified`)).toBeVisible()
    await edit.click()
    await expect(dialog.getByRole("checkbox", { name: "metadata_lock_info" })).toBeDisabled()
    await dialog.getByRole("checkbox", { name: "locales" }).click()
    await dialog.getByRole("button", { name: "Apply and restart" }).click()
    await expect(dialog).toHaveCount(0)
    expect(actions).toEqual([{ action: "SET_MARIADB_PLUGINS", data: { plugins: [], confirm: true } }])
  })
}

test("a PostgreSQL option that failed can be switched off while the database is not ready, nothing else", async ({ page }) => {
  const { actions, edit, dialog } = await open(page, "postgresql", {
    status: "DEGRADED", postgresql_options: { postgis: { status: "FAILED" }, queryStatistics: { status: "APPLIED" } },
  })
  await edit.click()
  for (const name of ["Query statistics", "pg_cron"]) await expect(dialog.getByRole("checkbox", { name })).toBeDisabled()
  await dialog.getByRole("checkbox", { name: "PostGIS" }).click()
  await dialog.getByRole("button", { name: "Apply and restart" }).click()
  await expect(dialog).toHaveCount(0)
  expect(actions).toEqual([{ action: "SET_POSTGRESQL_OPTIONS", data: { options: { postgis: false }, confirm: true } }])
})

test("nothing can be switched off while an option is still being applied", async ({ page }) => {
  const { edit } = await open(page, "postgresql", { status: "PROGRESSING", postgresql_options: { postgis: { status: "APPLYING" } } })
  await expect(edit).toBeDisabled()
})
