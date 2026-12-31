import { expect, test, type Page } from "@playwright/test"

const base = "/p/prj-aurora/databases"
const managed = "platform-db-v1"
const first = "platform-postgresql-v1"
const weekly = "0 2 * * 0"
const scope = { serviceId: "second-database-service", region: "RegionTwo" }

type Fixture = {
  servicePolicy?: unknown
  backup?: { enabled: boolean; schedule?: string; retentionDays?: unknown; policy?: unknown }
  engine?: string
  version?: string
  replicas?: number
  chart?: string // the database's own chart, and the one its location offers
  growthRestarts?: boolean // what the server says of a larger disk
  offered?: string
  mariadb?: Record<string, unknown> | null // what its location says of MariaDB beside the version; null = nothing
  maxNew?: number // the most instances of a new database there
  wait?: number
  configured?: boolean
  databases?: { name: string }[]
  row?: Record<string, unknown> // more of the row of database-a
  elsewhere?: boolean // another window changed its databases or users meanwhile
  requestedAt?: string | null // when the API says a backup was asked for; null = it does not say
  refuse?: number
  because?: { message: string; reason: string } // the text and the reason of that refusal
  history?: { name: string; phase: string; error?: string; sizeBytes?: number; createdAt?: string }[][] // what each read of the history answers; the last one stays
  change?: "retention" | "service" | "resource" | "read-error" | "hold-read" | "hold-post" | "server-update" | "bad-ack" | "no-history" | "no-scope"
    | "no-type" | "revoked-type" | "wrong-provider" | "bad-catalog" | "missing-project" | "malformed-history"
    | "legacy-region" | "ambiguous" | "duplicate-service" | "hold-list" | "recreated" | "lost-created" | "refresh-recreated" | "out-of-support"
}

type Trace = {
  writes: unknown[]
  release?: () => void
  completed?: boolean
  lists: number
  reads: number
}

async function navigate(page: Page, path: string) {
  await page.evaluate((url) => {
    history.pushState({}, "", url)
    dispatchEvent(new PopStateEvent("popstate"))
  }, path)
}

async function open(page: Page, fixture: Fixture) {
  // Start on another project so neither service nor resource is already cached.
  await page.goto("/p/prj-staging/databases")
  await expect(page.getByRole("heading", { name: "Databases", exact: true }).first()).toBeVisible()
  await page.evaluate(async ({ fixture, scope }) => {
    const apiPath = "/src/lib/api.ts", routerPath = "/src/mocks/router.ts"
    const { setMockHandler, ApiError } = await import(/* @vite-ignore */ apiPath)
    const { dispatch } = await import(/* @vite-ignore */ routerPath)
    const trace: Trace = { writes: [], lists: 0, reads: 0 }
    ;(window as unknown as { dbTest: Trace }).dbTest = trace
    const project = "/project/prj-aurora"
    const service = {
      id: scope.serviceId, type: "CLOUD", provider: fixture.change === "wrong-provider" ? "other" : "dbaas",
      status: "PRIVATE", databaseBackupConfigured: fixture.configured ?? true,
      databasePlatformVersion: fixture.offered ?? "0.6.1", databaseMaxNewReplicas: fixture.maxNew, databaseBackupPolicy: fixture.servicePolicy, databaseEngines: { postgresql: { retiredVersions: ["14"], versions: fixture.change === "bad-catalog" ? "17" : ["17", "18"] },
        ferretdb: { versions: ["2.7"] }, ...(fixture.mariadb === null ? {} : { mariadb: { versions: ["11.8"], ...fixture.mariadb } }), mysql: { versions: ["8.4"] } },
    }
    const rows = ["a", "b"].map((id) => ({
      id, type: "DATABASE_CLUSTER", ...scope, projectId: "prj-aurora", externalId: `pc-d-${id}`,
      data: { database: {
        id: `pc-d-${id}`, name: `database-${id}`, engine: fixture.engine ?? "postgresql", version: fixture.version ?? "17", replicas: fixture.replicas ?? 1,
        chart_version: fixture.chart ?? "0.6.1", shutdown_wait_seconds: fixture.wait, storage_restarts: fixture.growthRestarts,
        databases: fixture.databases, status: "READY", sync_status: "Synced", backup: structuredClone(fixture.backup),
        created_at: ["recreated", "lost-created", "refresh-recreated"].includes(fixture.change ?? "") ? "2026-12-01T01:00:00Z" : undefined,
      } },
    }))
    if (fixture.change === "out-of-support") Object.assign(rows[0].data.database, { version: "14", notice: "PostgreSQL 14 is out of support" })
    Object.assign(rows[0].data.database, fixture.row)
    let services = 0
    if (fixture.change === "no-scope") rows[0].region = "absent-location"
    if (fixture.change === "missing-project") rows[0].projectId = ""
    if (fixture.change === "legacy-region" || fixture.change === "ambiguous") rows[0].serviceId = ""
    if (fixture.change === "ambiguous") rows[0].region = ""
    setMockHandler(async (path: string, opts: { method?: string; cloud?: unknown; body?: { action?: string; data?: Record<string, unknown> } }) => {
      if (path === `${project}/resource-types`) {
        const res = await dispatch(path, opts)
        const missing = fixture.change === "no-type" || (fixture.change === "revoked-type" && trace.reads > 0)
        return { data: [...res.data, { ...scope, provider: "dbaas", resourceTypes: [missing ? "SERVER" : "DATABASE_CLUSTER"] }] }
      }
      if (path === `${project}/service`) {
        services++
        return { data: [{ id: "svc-dbaas-1", databaseBackupConfigured: true }, ...(fixture.change === "duplicate-service" ? [service] : []), {
          ...service, ...(services > 1 && fixture.change === "service" ? { databaseBackupConfigured: false } : {}),
        }] }
      }
      if (path === `${project}/resource?type=DATABASE_CLUSTER`) {
        trace.reads++
        if (fixture.change === "refresh-recreated" && trace.reads > 1) rows[0].data.database.created_at = "2026-12-02T01:00:00Z"
        return { data: structuredClone(rows) }
      }
      const row = rows.find((r) => path === `${project}/cloud/${r.id}` || path === `${project}/cloud/${r.id}/action`)
      if (!row) return dispatch(path, opts)
      if (!path.endsWith("/action")) {
        if (fixture.change === "read-error") throw new ApiError(503, 503, "Read unavailable")
        if (fixture.change === "hold-read") await new Promise<void>((resolve) => { trace.release = resolve })
        const fresh = structuredClone(row)
        if (fixture.change === "retention" && fresh.data.database.backup) fresh.data.database.backup.retentionDays = 25
        if (fixture.change === "resource") fresh.externalId = "replacement"
        if (fixture.change === "recreated") fresh.data.database.created_at = "2026-12-02T01:00:00Z"
        if (fixture.change === "lost-created") fresh.data.database.created_at = undefined
        if (fixture.change === "hold-read") trace.completed = true
        return { data: fresh }
      }
      if (opts.body?.action === "LIST_BACKUPS") {
        trace.lists++
        if (fixture.change === "refresh-recreated" && trace.reads > 1) {
          await new Promise<void>((resolve) => { trace.release = resolve })
          return { data: { result: [{ name: "new-copy", phase: "completed" }] } }
        }
        if (fixture.change === "hold-list") {
          if (trace.lists === 1) {
            await new Promise<void>((resolve) => { trace.release = resolve })
            return { data: { result: [{ name: "before-request", phase: "completed" }] } }
          }
          return { data: { result: [{ name: "after-request", phase: "running" }] } }
        }
        if (fixture.history) return { data: { result: fixture.history[Math.min(trace.lists, fixture.history.length) - 1] } }
        if (fixture.change === "no-history") throw new ApiError(503, 503, "Unavailable")
        if (fixture.change === "malformed-history") return { data: { result: [null] } }
        return { data: { result: [{ name: `copy-${row.id}`, phase: "completed" }, { name: `pending-${row.id}`, phase: "running" }] } }
      }
      if (opts.body?.action === "LIST_UNMANAGED_USERS") return { data: { result: { users: [] } } }
      trace.writes.push({ path, cloud: opts.cloud, body: opts.body })
      if (fixture.refuse) throw new ApiError(fixture.refuse, fixture.refuse, fixture.because?.message ?? "Conflict", fixture.because)
      if (fixture.change === "bad-ack") return { data: { result: null } }
      if (fixture.change === "hold-post") await new Promise<void>((resolve) => { trace.release = resolve })
      if (opts.body?.action === "SET_BACKUP") {
        if (fixture.change === "server-update" && row.data.database.backup) row.data.database.backup.retentionDays = 21
        row.data.database.backup = { ...row.data.database.backup, ...opts.body.data, enabled: true }
      }
      if (opts.body?.action === "MANAGE_ACCESS") {
        if (fixture.elsewhere) {
          row.data.database.databases = [...fixture.databases!, { name: "new" }]
          throw new ApiError(409, 409, "The databases or users of this database changed in the meantime, so nothing was removed or changed.")
        }
        return { data: { result: "UPDATING" } }
      }
      trace.completed = true
      if (opts.body?.action === "SET_BACKUP") return { data: { result: "UPDATING" } }
      return { data: { result: "BACKING_UP", ...(fixture.requestedAt === null ? {} : { requestedAt: fixture.requestedAt ?? "2026-12-24T12:00:00Z" }) } }
    })
  }, { fixture, scope })
  await navigate(page, `${base}/a`)
  await expect(page.getByRole("heading", { name: "database-a", exact: true }).first()).toBeVisible()
  const tab = page.getByRole("tab", { name: "Backups" })
  if (fixture.configured !== false) {
    await tab.click()
    if (!fixture.history && !["no-history", "no-scope", "no-type", "malformed-history", "ambiguous", "duplicate-service", "hold-list"].includes(fixture.change ?? "")) {
      await expect(page.getByText("copy-a", { exact: true })).toBeVisible()
    }
  }
}

async function schedule(page: Page) {
  await page.getByRole("button", { name: "Schedule", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("switch", { name: "Scheduled backups" })).toBeVisible()
  return dialog
}

const writes = (page: Page) => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.writes)
const sent = (data: Record<string, unknown>) => [{
  path: "/project/prj-aurora/cloud/a/action", cloud: scope, body: { action: "SET_BACKUP", data: { enabled: true, ...data } },
}]
const platform = { servicePolicy: managed, backup: { policy: managed, enabled: true, schedule: weekly, retentionDays: 14 } }

test("clearing an operator schedule preserves unlimited retention", async ({ page }) => {
  await open(page, { backup: { enabled: true, schedule: weekly } })
  const dialog = await schedule(page)
  await expect(dialog.getByLabel("Keep for (days)")).toHaveValue("0")
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "", retentionDays: 0 }))
})

test("a database out of support says so and keeps its backup schedule", async ({ page }) => {
  await open(page, { ...platform, change: "out-of-support" })
  const dialog = await schedule(page)
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "" }))
  await page.getByRole("tab", { name: "Overview" }).click()
  await expect(page.getByRole("note").filter({ hasText: "PostgreSQL 14 is out of support" })).toBeVisible()
})

test("managed schedule-only edits omit retention and use the database's own service", async ({ page }) => {
  await open(page, platform)
  const dialog = await schedule(page)
  await expect(dialog.getByLabel("Keep for (days)")).toHaveValue("14")
  await expect(dialog).not.toContainText("forever")
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "" }))
  await expect(page.getByText("14 days", { exact: true })).toBeVisible()
})

for (const [engine, version] of [["ferretdb", "2.7"], ["mysql", "8.4"]]) {
  test(`the platform policy covers ${engine}`, async ({ page }) => {
    await open(page, { ...platform, engine, version })
    const dialog = await schedule(page)
    await expect(dialog.getByLabel("Keep for (days)")).toHaveValue("14")
    await dialog.getByLabel("Keep for (days)").fill("21")
    await dialog.getByRole("button", { name: "Apply" }).click()
    await expect(dialog).toHaveCount(0)
    expect(await writes(page)).toEqual(sent({ schedule: weekly, retentionDays: 21 }))
  })
}

test("MariaDB on the platform store: once a day at most, and for 7 days at most", async ({ page }) => {
  await open(page, { ...platform, engine: "mariadb", version: "11.8", backup: { ...platform.backup, schedule: "0 * * * *" } })
  await expect(page.getByText("Hourly", { exact: true })).toBeVisible() // what is stored is shown as it is
  const dialog = await schedule(page)
  await expect(dialog.getByRole("combobox", { name: "Schedule" })).toContainText("Custom (0 * * * *)")
  await expect(dialog).toContainText("Each backup is a full copy")
  await dialog.getByRole("combobox", { name: "Schedule" }).click()
  await expect(page.getByRole("option")).toHaveText(["Custom (0 * * * *)", "Weekly (Sunday 02:00)", "Daily at 02:00"])
  await page.getByRole("option", { name: "Daily at 02:00" }).click()
  const days = dialog.getByLabel("Keep for (days)"), apply = dialog.getByRole("button", { name: "Apply" })
  await expect(days).toHaveValue("14")
  await expect(apply).toBeDisabled()
  await expect(dialog.getByRole("alert")).toContainText("(1–7)")
  await dialog.getByRole("switch").click()
  await expect(dialog).toContainText("At most 7 days can be kept")
  await expect(apply).toBeDisabled()
  await dialog.getByRole("switch").click()
  await days.fill("7")
  await apply.click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "0 2 * * *", retentionDays: 7 }))
})

test("a MariaDB database with an hourly schedule from before the limit can keep fewer days without another schedule", async ({ page }) => {
  await open(page, { ...platform, engine: "mariadb", version: "11.8", backup: { ...platform.backup, schedule: "0 * * * *" } })
  const dialog = await schedule(page)
  await dialog.getByLabel("Keep for (days)").fill("3")
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "0 * * * *", retentionDays: 3 }))
})

test("backups that are not turned on because a MariaDB instance is away say so, and a concurrent edit still says refresh", async ({ page }) => {
  const message = "Only 2 of the 3 instances of this MariaDB database are ready, and this change restarts them."
  for (const because of [{ message, reason: "mariadb_not_ready" }, undefined]) {
    await open(page, { servicePolicy: managed, backup: { policy: managed, enabled: false }, engine: "mariadb", version: "11.8", replicas: 3, chart: "0.7.0", refuse: 409, because })
    await page.getByRole("button", { name: "Turn on backups" }).click()
    await page.getByRole("dialog").getByRole("button", { name: /Turn on|Apply/ }).click()
    await expect(page.getByText(message)).toHaveCount(because ? 1 : 0)
    await expect(page.getByText("Backup settings changed. Refresh and review them")).toHaveCount(because ? 0 : 1)
  }
})

test("a refused MariaDB backup says why", async ({ page }) => {
  const message = "This database has 3 backups of the last 24 hours, and each is a full copy."
  await open(page, { ...platform, engine: "mariadb", version: "11.8", refuse: 409, because: { message, reason: "mariadb_backup" } })
  await page.getByRole("button", { name: "Back up now" }).click()
  await expect(page.getByText(message)).toBeVisible()
  await expect(page.getByText("Backup settings changed.")).toHaveCount(0)
})

test("a MariaDB database offers no other instance count and no version, and says how to get more instances", async ({ page }) => {
  for (const engine of ["mariadb", "mysql"]) {
    await open(page, { ...platform, engine, version: engine === "mariadb" ? "11.8" : "8.4" })
    await page.getByRole("tab", { name: "Overview" }).click()
    const there = engine === "mysql" ? 1 : 0
    await expect(page.getByRole("button", { name: "Resize", exact: true })).toBeVisible()
    await expect(page.getByRole("button", { name: "Scale replicas" })).toHaveCount(there)
    await expect(page.getByRole("button", { name: "Upgrade version" })).toHaveCount(there)
    await expect(page.getByTestId("db-single-instance")).toContainText(there ? "does not come back until your operator repairs it" : "create a new MariaDB database with more and copy your data into it with a dump")
  }
})

for (const [why, fixture] of Object.entries<Partial<Fixture>>({
  "MariaDB is off sale": { mariadb: { replicas: [1, 3], closed: true } },
  "MariaDB left the catalog": { mariadb: null },
  "no version is left for a new database": { mariadb: { versions: [], retiredVersions: ["11.8"], replicas: [1, 3] } },
  "a new database can have one instance only": { mariadb: { replicas: [1, 3] }, maxNew: 1 },
})) {
  test(`a MariaDB database with one instance is not sent to a new one where ${why}`, async ({ page }) => {
    await open(page, { ...platform, engine: "mariadb", version: "11.8", ...fixture })
    await page.getByRole("tab", { name: "Overview" }).click()
    const hint = page.getByTestId("db-single-instance")
    await expect(hint).toContainText("this location offers no new MariaDB database with more. Ask your operator.")
    await expect(hint).not.toContainText("create a new")
  })
}

for (const [engine, version] of [["mariadb", "11.8"], ["postgresql", "17"]]) {
  test(`removing a logical ${engine} database and its safety backup`, async ({ page }) => {
    const read = { databases: [{ name: "orders" }], users: [{ name: "alice", databases: ["orders"] }] }
    await open(page, { ...platform, engine, version, row: read })
    await page.getByRole("tab", { name: "Databases & users" }).click()
    await page.getByRole("button", { name: "Manage", exact: true }).click()
    const dialog = page.getByRole("dialog")
    await expect(dialog.getByRole("note")).toHaveCount(0)
    await dialog.getByText("orders", { exact: true }).first().locator("..").getByRole("button").click()
    const together = dialog.getByRole("switch", { name: "Take a backup first" })
    if (engine === "mariadb") {
      await expect(together).toHaveCount(0)
      await expect(dialog.getByRole("note")).toContainText("This deletes the data of orders.")
      await expect(dialog.getByRole("note")).toContainText("To get the data back, restore that backup into a new database")
      await dialog.getByRole("button", { name: "Remove without a backup" }).click()
    } else {
      await expect(together).toBeChecked()
      await expect(dialog.getByRole("button", { name: "Remove without a backup" })).toHaveCount(0)
      await dialog.getByRole("button", { name: "Apply" }).click()
    }
    await expect.poll(() => writes(page)).toHaveLength(1)
    expect(await writes(page)).toMatchObject([{ body: { action: "MANAGE_ACCESS", data: { databases: [], users: [{ name: "alice", databases: [] }], expected: read } } }])
    expect(JSON.stringify(await writes(page)).includes("backupFirst")).toBe(engine !== "mariadb")
  })
}

const mariadb = { ...platform, engine: "mariadb", version: "11.8", backup: { ...platform.backup, schedule: "0 2 * * *", retentionDays: 7 } }
const file = (at: string) => ({ name: `physicalbackup-${at.replace(/\D/g, "")}.xb.gz`, phase: "completed", createdAt: at })
const old = file("2026-12-23T02:00:00Z"), other = file("2026-12-24T02:00:00Z"), mine = file("2026-12-24T12:00:00Z")
const mineAs = (phase: string, error = "") => ({ name: "pc-d-a-b-0a1b2c3d-20261224120000", phase, error, createdAt: mine.createdAt })

async function removeOrders(page: Page, fixture: Partial<Fixture>) {
  await page.clock.install()
  await open(page, { ...mariadb, databases: [{ name: "orders" }, { name: "kept" }], ...fixture })
  await page.getByRole("tab", { name: "Databases & users" }).click()
  await page.getByRole("button", { name: "Manage", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog.getByRole("button", { name: "Back up, then remove" })).toHaveCount(0)
  await dialog.getByText("orders", { exact: true }).first().locator("..").getByRole("button").click() // the grants have the name too
  const actions = async () => ((await writes(page)) as { body: { action: string } }[]).map((w) => w.body.action)
  return { dialog, actions, start: () => dialog.getByRole("button", { name: "Back up, then remove" }).click(), next: () => page.clock.runFor(16_000) }
}

// The API says when it was asked. The run of 02:00 is on its way then, and its file comes while the new run still copies.
test("Back up, then remove: nothing is removed before a backup that began after the request is completed", async ({ page }) => {
  const late = { ...other, name: "on-its-way", phase: "running" }
  const { dialog, actions, start, next } = await removeOrders(page, { history: [[late, old], [late, old], [other, old],
    [mineAs("pending", "no machine has room"), old], [mineAs("failed", "no space left"), old], [mineAs("running"), other, old], [mine, other]] })
  await start()
  const status = dialog.getByRole("status")
  await expect(status).toContainText("It has not started yet. Keep this window open.")
  for (const says of ["It has not started yet.", "It has not started yet.", "waits for a machine with room: no machine has room", "The backup failed: no space left. Waiting for another try.", "The backup is running."]) {
    await next()
    await expect(status).toContainText(says)
    expect(await actions()).toEqual(["CREATE_BACKUP"])
  }
  await expect(dialog.getByPlaceholder("orders")).toBeDisabled()
  await expect(dialog.getByRole("button", { name: "Remove without a backup" })).toBeDisabled()
  await next()
  await expect(dialog).toHaveCount(0)
  expect(await actions()).toEqual(["CREATE_BACKUP", "MANAGE_ACCESS"])
  expect((await writes(page))[1]).toMatchObject({ body: { data: { databases: [{ name: "kept" }], expected: { databases: [{ name: "orders" }, { name: "kept" }], users: [] } } } })
  expect(JSON.stringify(await writes(page))).not.toContain("backupFirst")
})

test("Back up, then remove: a scheduled backup that began after the request will do when the asked one failed", async ({ page }) => {
  const { dialog, actions, start, next } = await removeOrders(page, { history: [[old], [mineAs("failed"), old], [file("2026-12-25T02:00:00Z"), old]] })
  await start()
  await expect(dialog.getByRole("status")).toContainText("It has not started yet.")
  await next()
  await expect(dialog.getByRole("status")).toContainText("The backup failed.")
  await next()
  await expect(dialog).toHaveCount(0)
  expect(await actions()).toEqual(["CREATE_BACKUP", "MANAGE_ACCESS"])
})

test("Back up, then remove: without the time of the request no backup counts", async ({ page }) => {
  const { dialog, actions, start, next } = await removeOrders(page, { requestedAt: null, history: [[old], [mine, old]] })
  await start()
  await expect(dialog.getByRole("alert")).toContainText("It is not known whether the backup was started, so nothing was removed.")
  await next()
  expect(await actions()).toEqual(["CREATE_BACKUP"])
})

for (const [why, fixture] of [
  ["a backup of one instance where every database has three", { mariadb: { replicas: [3] }, history: [[old], [{ ...mine, restoreMaxReplicas: 1 }]] }],
  ["three instances where one machine is there", { mariadb: { replicas: [3] }, maxNew: 1, history: [[old], [mine]] }],
  ["a store that the location has left", { history: [[old], [{ ...mine, restorable: false }]] }],
  ["a location that has no backups any more", { change: "service", history: [[old], [mine]] }],
] as [string, Partial<Fixture>][]) {
  test(`Back up, then remove: nothing is removed when the backup cannot be restored: ${why}`, async ({ page }) => {
    const { dialog, actions, start, next } = await removeOrders(page, fixture)
    await start()
    await expect(dialog.getByRole("status")).toContainText("It has not started yet.")
    await next()
    await expect(dialog.getByRole("alert")).toContainText("it cannot be restored at this location, so nothing was removed. Make a dump of the data first")
    await expect(dialog.getByRole("button", { name: "Remove without a backup" })).toBeEnabled()
    expect(await actions()).toEqual(["CREATE_BACKUP"])
  })
}

// The API refuses a grant on a database that is not in the list, and an owner who is not.
for (const [button, sent] of [["Back up, then remove", 2], ["Remove without a backup", 1]] as const) {
  test(`${button}: the grants on the database go with it, and the others stay`, async ({ page }) => {
    const alice = { name: "alice", databases: ["orders", "kept"] }, bob = { name: "bob", databases: ["kept"] }
    const before = [{ name: "orders", owner: "alice" }, { name: "kept", owner: "bob" }]
    const { dialog, next } = await removeOrders(page, { databases: before, row: { users: [alice, bob] }, history: [[old], [mine]] })
    await dialog.getByText("bob", { exact: true }).locator("../../..").getByRole("button").nth(1).click()
    await dialog.getByRole("button", { name: button }).click()
    await expect.poll(() => writes(page)).toHaveLength(1)
    if (sent === 2) await next()
    await expect(dialog).toHaveCount(0)
    const last = (await writes(page)).at(-1) as { body: { data: unknown } }
    expect(last.body.data).toEqual({ databases: [{ name: "kept" }], users: [{ name: "alice", databases: ["kept"] }], roles: [], expected: { databases: before, users: [alice, bob] } })
  })
}

test("Back up, then remove: closing the window removes nothing", async ({ page }) => {
  const { dialog, actions, start, next } = await removeOrders(page, { history: [[old], [mine, old]] })
  await start()
  await expect(dialog.getByRole("status")).toContainText("It has not started yet.")
  await page.mouse.click(5, 5) // beside the window: not a wish to stop
  await expect(dialog).toBeVisible()
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await expect(dialog).toHaveCount(0)
  for (let i = 0; i < 3; i++) await next()
  expect(await actions()).toEqual(["CREATE_BACKUP"])
})

// The API compares the lists right before it writes (TestDbaasAccessExpected). The window says so and reads them again.
test("Back up, then remove: what another window added meanwhile is not lost", async ({ page }) => {
  const { dialog, actions, start, next } = await removeOrders(page, { history: [[old], [mine, old]], elsewhere: true })
  await start()
  await expect(dialog.getByRole("status")).toContainText("It has not started yet.")
  const reads = () => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.reads)
  await next()
  await expect(dialog.getByRole("alert")).toContainText("changed in the meantime, so nothing was removed or changed.")
  await expect(dialog.getByRole("button", { name: "Back up, then remove" })).toBeEnabled()
  expect(await actions()).toEqual(["CREATE_BACKUP", "MANAGE_ACCESS"])
  await expect.poll(reads).toBe(3) // the page's, the check of the restore, and the one after the refusal
  await expect(dialog.getByRole("note")).toContainText("This deletes the data of orders.")
  await dialog.getByRole("button", { name: "Cancel" }).click()
  await page.getByRole("button", { name: "Manage", exact: true }).click()
  await expect(dialog.getByText("new", { exact: true })).toBeVisible()
})

test("Back up, then remove: a refused backup removes nothing and says why", async ({ page }) => {
  const message = "This database has 3 backups of the last 24 hours, and each is a full copy."
  const { dialog, actions, start } = await removeOrders(page, { refuse: 409, because: { message, reason: "mariadb_backup" } })
  await start()
  await expect(page.getByText(message)).toBeVisible()
  await expect(dialog.getByRole("button", { name: "Back up, then remove" })).toBeEnabled()
  expect(await actions()).toEqual(["CREATE_BACKUP"])
})

test("a MariaDB database without backups offers none before a removal", async ({ page }) => {
  await open(page, { ...mariadb, backup: { policy: managed, enabled: false }, databases: [{ name: "orders" }] })
  await page.getByRole("tab", { name: "Databases & users" }).click()
  await page.getByRole("button", { name: "Manage", exact: true }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByText("orders", { exact: true }).locator("..").getByRole("button").click()
  await expect(dialog.getByRole("note")).toContainText("This database has no backups.")
  await expect(dialog.getByRole("button", { name: "Back up, then remove" })).toHaveCount(0)
  await expect(dialog.getByRole("button", { name: "Apply" })).toBeEnabled()
})

for (const [state, last, text, schedule = "0 2 * * *"] of [
  ["good", { phase: "completed", completed_at: "2026-12-24T02:00:00Z" }, "10h ago"],
  ["good", { phase: "running", completed_at: "2026-12-24T02:00:00Z" }, "10h ago"],
  ["overdue", { phase: "completed", completed_at: "2026-12-22T02:00:00Z" }, "2d ago, overdue"],
  ["overdue", { phase: "pending" }, "None yet, overdue"],
  ["good", { phase: "completed", completed_at: "2026-12-20T02:00:00Z" }, "4d ago", weekly],
  ["failed", { phase: "failed", completed_at: "2026-12-23T02:00:00Z" }, "1d ago, the last run failed"],
  ["unknown", { phase: "unknown" }, "Not known at the moment"],
] as const) {
  test(`the last good backup in the list and on the page after a run that is ${last.phase}: ${text}`, async ({ page }) => {
    await page.clock.install({ time: new Date("2026-12-24T12:00:00Z") })
    await open(page, { ...mariadb, backup: { ...mariadb.backup, schedule }, row: { last_backup: last, created_at: "2026-12-01T00:00:00Z" } })
    await page.getByRole("tab", { name: "Overview" }).click()
    await expect(page.locator(`[data-state=${state}]`, { hasText: text })).toHaveText(text)
    await navigate(page, base)
    await expect(page.getByRole("columnheader", { name: "Last good backup" })).toBeVisible()
    await expect(page.getByRole("row", { name: /database-a/ }).locator(`[data-state=${state}]`, { hasText: text })).toHaveText(text)
    await expect(page.getByRole("row", { name: /database-b/ }).locator("[data-state=good]")).toHaveCount(0)
  })
}

test("the Backups tab counts the last good backup from the list it reads, not from an older row", async ({ page }) => {
  await page.clock.install({ time: new Date("2026-12-24T12:00:30Z") })
  await open(page, { ...mariadb, row: { last_backup: { phase: "completed", completed_at: old.createdAt } }, history: [[mineAs("failed", "no space left"), other, old]] })
  await expect(page.locator("[data-state=failed]")).toHaveText("10h ago, the last run failed")
})

test("without a MariaDB database the console says nothing of all this", async ({ page }) => {
  await open(page, { ...platform, mariadb: { backupDataGiB: 4 } })
  await expect(page.getByText("Last good backup")).toHaveCount(0)
  await expect(page.getByText("GiB of data in one database")).toHaveCount(0)
  await page.getByRole("tab", { name: "Overview" }).click()
  await expect(page.getByText("Last good backup")).toHaveCount(0)
  await expect(page.getByText("Backups already taken are kept until their retention expires.")).toBeVisible()
  await navigate(page, base)
  await expect(page.getByRole("columnheader", { name: "Created" })).toBeVisible()
  await expect(page.getByRole("columnheader", { name: "Last good backup" })).toHaveCount(0)
})

test("how much data the backups work for is said at create, at a larger storage and under Backups", async ({ page }) => {
  await open(page, { ...mariadb, mariadb: { backupDataGiB: 16 } })
  const said = "Backups work up to about 16 GiB of data in one database at this location."
  await expect(page.getByText(said)).toBeVisible()
  await page.getByRole("tab", { name: "Overview" }).click()
  await page.getByRole("button", { name: "Resize storage" }).click()
  await expect(page.getByRole("dialog").getByText(said)).toBeVisible()
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await navigate(page, base)
  await page.getByRole("button", { name: "Create database" }).click()
  const dialog = page.getByRole("dialog")
  await dialog.getByRole("combobox", { name: "Location" }).click()
  await page.getByRole("option", { name: scope.region }).click()
  await expect(dialog.getByRole("button", { name: "PostgreSQL" })).toHaveAttribute("aria-pressed", "true")
  await expect(dialog.getByText("GiB of data in one database")).toHaveCount(0)
  await dialog.getByRole("button", { name: "MariaDB" }).click()
  await expect(dialog.getByText(said)).toBeVisible()
})

test("a restored MariaDB database names the backup it was made from, and deleting one says what becomes of its backups", async ({ page }) => {
  await open(page, { ...mariadb, row: { restored_from: { id: "pc-d-00000009", backup_at: "2026-12-20T12:00:00Z" } } })
  await page.getByRole("tab", { name: "Overview" }).click()
  await expect(page.getByText(/^pc-d-00000009, 20 Dec 2026/)).toBeVisible()
  const gone = "Its backups cannot be restored from this console after that. If you may need the data, restore one into a new database first"
  await page.getByRole("button", { name: "Delete database" }).click()
  await expect(page.getByRole("dialog")).toContainText(gone)
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await navigate(page, base)
  await page.getByRole("row", { name: /database-a/ }).getByRole("button", { name: "Database actions" }).click()
  await page.getByRole("menuitem", { name: "Delete" }).click()
  await expect(page.getByRole("dialog")).toContainText(gone)
})

test("every backup of a week is listed for MariaDB", async ({ page }) => {
  const week = Array.from({ length: 24 }, (_, i) => file(`2026-12-${String(24 - Math.floor(i / 3)).padStart(2, "0")}T0${2 - i % 3}:00:00Z`))
  await open(page, { ...mariadb, history: [week] })
  await expect(page.getByText(/^physicalbackup-/)).toHaveCount(24)
})

test("a store that does not answer is not an empty list, and not the end of the backups", async ({ page }) => {
  await open(page, { ...mariadb, change: "no-history" })
  await expect(page.getByRole("alert")).toContainText("That does not mean that they are gone.")
  await expect(page.locator("[data-state=unknown]")).toHaveText("Not known at the moment")
})

test("a PostgreSQL database cached under the first policy name stays managed", async ({ page }) => {
  await open(page, { servicePolicy: managed, backup: { ...platform.backup, policy: first } })
  const dialog = await schedule(page)
  await expect(dialog).toContainText("1–30 days")
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "" }))
})

test("a stale or inconsistent policy never falls back to unlimited retention", async ({ page }) => {
  await open(page, { servicePolicy: managed, backup: { enabled: true, schedule: weekly } })
  await expect(page.getByRole("button", { name: "Schedule", exact: true })).toBeDisabled()
  await expect(page.getByRole("button", { name: "Back up now" })).toBeDisabled()
  await expect(page.getByRole("button", { name: "Restore", exact: true }).first()).toBeEnabled()
  await expect(page.getByText("kept forever")).toHaveCount(0)
  expect(await writes(page)).toEqual([])
})

test("a unique region resolves an older operator row without a service id", async ({ page }) => {
  await open(page, { backup: { enabled: true, schedule: weekly, retentionDays: 10 }, change: "legacy-region" })
  const dialog = await schedule(page)
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "", retentionDays: 10 }))
})

test("an operator's seven days are not a managed policy and custom cron survives edits", async ({ page }) => {
  const cron = "15 6 * * 1,4"
  await open(page, { backup: { enabled: true, schedule: cron, retentionDays: 7 } })
  const dialog = await schedule(page)
  await expect(dialog.getByRole("combobox", { name: "Schedule" })).toContainText(cron)
  await expect(dialog).toContainText("0 keeps backups forever")
  const days = dialog.getByLabel("Keep for (days)")
  await days.fill("3651")
  await expect(dialog.getByRole("button", { name: "Apply" })).toBeDisabled()
  await days.fill("3650")
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(page.getByText("3650 days", { exact: true })).toBeVisible()
  expect(await writes(page)).toEqual(sent({ schedule: cron, retentionDays: 3650 }))
})

test("on-demand operator database keeps its original window, not an edit hidden by the switch", async ({ page }) => {
  await open(page, { backup: { enabled: true, schedule: weekly, retentionDays: 87 } })
  const dialog = await schedule(page)
  await dialog.getByLabel("Keep for (days)").fill("1")
  await dialog.getByRole("switch").click()
  await expect(dialog).toContainText("87 days")
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: "", retentionDays: 87 }))
})

test("an operator can configure a store for the first time without claiming a backup already exists", async ({ page }) => {
  await open(page, {})
  await expect(page.getByRole("button", { name: "Back up now" })).toBeDisabled()
  await expect(page.getByText("Backups are not configured for this database.")).toBeVisible()
  const dialog = await schedule(page)
  await dialog.getByRole("switch").click()
  await expect(dialog.getByLabel("Keep for (days)")).toHaveValue("30")
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(dialog).toHaveCount(0)
  expect(await writes(page)).toEqual(sent({ schedule: weekly, retentionDays: 30 }))
})

// The database's own chart, then the one the location offers: 0.5.3 there is a portal whose platform is not upgraded yet.
// Several instances on a chart before 0.5.1 keep it, whatever the location offers.
for (const [engine, version, replicas, chart, offered, waits, effect] of [
  ["postgresql", "17", 1, "0.5.3", "0.6.1", true, "The database restarts once. Open connections are closed after 5 seconds"],
  ["postgresql", "17", 1, "0.5.3", "0.5.3", false, "The database restarts once. Open connections are closed after 180 seconds, and no new ones are accepted in the meantime."],
  ["postgresql", "17", 3, "0.5.3", "0.10.0", true, "then the primary restarts in place. The database accepts no writes while the primary restarts. Open connections are closed after 5 seconds"],
  ["ferretdb", "2.7", 1, "0.5.3", "0.6.1", true, "The database restarts once."],
  ["ferretdb", "2.7", 3, "0.5.3", "0.5.3", false, "Open connections are closed after 180 seconds"],
  ["mariadb", "11.8", 3, "0.5.3", "0.6.1", false, "The database can restart while backups are set up."],
  ["mysql", "8.4", 1, "0.5.3", "0.6.1", false, "The database can restart while backups are set up."],
  ["postgresql", "17", 3, "0.5.0", "0.6.4", false, "Open connections are closed after 180 seconds"],
  ["ferretdb", "2.7", 3, "0.5.0", "0.6.4", false, "Open connections are closed after 180 seconds"],
  ["postgresql", "17", 3, "0.5.1", "0.6.4", true, "Open connections are closed after 5 seconds"],
  ["postgresql", "17", 1, "0.5.0", "0.6.4", true, "Open connections are closed after 5 seconds"],
] as const) {
  test(`an older ${engine} database with ${replicas} instance(s) turns backups on only after the customer read what it does (chart ${chart}, offered ${offered})`, async ({ page }) => {
    await open(page, { servicePolicy: managed, backup: { policy: managed, enabled: false }, engine, version, replicas, chart, offered, wait: 180 })
    await expect(page.getByText("Backups are available but not turned on for this database.")).toBeVisible()
    await expect(page.getByRole("alert")).toHaveCount(0)
    await expect(page.getByRole("button", { name: "Back up now" })).toBeDisabled()
    await expect(page.getByRole("button", { name: "Schedule", exact: true })).toHaveCount(0)
    await expect(page.getByRole("button", { name: "Restore", exact: true }).first()).toBeDisabled()
    await page.getByRole("button", { name: "Turn on backups" }).click()
    const dialog = page.getByRole("dialog", { name: "Turn on backups" })
    await expect(dialog.getByRole("note")).toContainText(effect)
    await expect(dialog.getByRole("note")).toContainText("Recovery reaches back to the first completed backup")
    await expect(dialog.getByRole("note")).toContainText(waits ? "The first backup starts by itself once the database is ready again."
      : "use Back up now if there is none")
    await expect(dialog.getByRole("note")).not.toContainText("Without a schedule")
    await dialog.getByRole("switch").click()
    await expect(dialog.getByRole("note")).toContainText("Without a schedule, take that backup yourself")
    await dialog.getByRole("switch").click()
    await expect(dialog.getByLabel("Keep for (days)")).toHaveValue("7")
    expect(await writes(page)).toEqual([])
    await dialog.getByRole("button", { name: "Turn on", exact: true }).click()
    await expect(dialog).toHaveCount(0)
    expect(await writes(page)).toEqual(sent({ schedule: engine === "mariadb" ? "0 2 * * *" : weekly, retentionDays: 7 }))
    await expect(page.getByRole("button", { name: "Back up now" })).toBeEnabled()
    await expect(page.getByRole("button", { name: "Schedule", exact: true })).toBeEnabled()
  })
}

test("the history waits for the first backup and follows it to its end without a click", async ({ page }) => {
  await page.clock.install()
  await open(page, { ...platform, history: [[], [{ name: "copy-1", phase: "running" }], [{ name: "copy-1", phase: "completed" }]] })
  const lists = () => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.lists)
  await expect(page.getByText("No backups yet. The first one starts by itself once the database is ready.")).toBeVisible()
  await page.clock.runFor(16_000)
  await expect(page.getByText("running", { exact: true })).toBeVisible()
  await page.clock.runFor(16_000)
  await expect(page.getByRole("button", { name: "Restore", exact: true })).toBeEnabled()
  const read = await lists()
  await page.clock.runFor(60_000)
  expect(await lists()).toBe(read)
})

test("a MariaDB run is followed to its file, which can be restored", async ({ page }) => {
  await page.clock.install()
  const file = "physicalbackup-20261224020000.xb.gz"
  await open(page, { ...platform, engine: "mariadb", version: "11.8", history: [[], [{ name: "pc-d-a-b-0a1b2c3d-20261224020000", phase: "running" }], [{ name: file, phase: "completed", sizeBytes: 5 * 1024 ** 3 }]] })
  await expect(page.getByText("No backups yet. The first one starts by itself once the database is ready.")).toBeVisible()
  await page.clock.runFor(16_000)
  await expect(page.getByText("running", { exact: true })).toBeVisible()
  await page.clock.runFor(16_000)
  await expect(page.getByText(file, { exact: true }).locator("..")).toContainText("5 GiB")
  await expect(page.getByRole("button", { name: "Restore", exact: true })).toBeEnabled()
  await expect(page.getByText("Restore creates a new database from that backup, without the changes made after it")).toBeVisible()
})

for (const comes of [true, false]) {
  test(`after Back up now the history is read until the new run ${comes ? "is over" : "is overdue"}`, async ({ page }) => {
    await page.clock.install()
    const old = { name: "physicalbackup-20261223020000.xb.gz", phase: "completed", createdAt: "2026-12-23T02:00:00Z" }
    const running = { name: "pc-d-a-b-0a1b2c3d-20261224120000", phase: "running", createdAt: "2026-12-24T12:00:00Z" }
    const done = { ...running, name: "physicalbackup-20261224120000.xb.gz", phase: "completed" }
    // The page, the read right after the request, one more before the cluster took it, then the run.
    await open(page, { ...platform, engine: "mariadb", version: "11.8", history: comes ? [[old], [old], [old], [running, old], [done, old]] : [[old]] })
    const lists = () => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.lists)
    await expect(page.getByText(old.name, { exact: true })).toBeVisible()
    await page.clock.runFor(60_000)
    expect(await lists()).toBe(1)
    await page.getByRole("button", { name: "Back up now" }).click()
    await expect.poll(lists).toBe(2)
    for (const read of [3, 4, 5]) {
      await page.clock.runFor(16_000)
      await expect.poll(lists).toBe(read)
    }
    if (comes) await expect(page.getByText(done.name, { exact: true })).toBeVisible()
    else await page.clock.runFor(700_000)
    const read = await lists()
    await page.clock.runFor(60_000)
    expect(await lists()).toBe(read)
  })
}

test("a refusal that says what to do is shown as it is", async ({ page }) => {
  const refusal = "The backup schedule of this database cannot change before your platform operator moves it to database chart 0.6.4 or later."
  await open(page, { ...platform, engine: "mariadb", version: "11.8", backup: { ...platform.backup, retentionDays: 7 }, refuse: 409, because: { message: refusal, reason: "mariadb_backup" } })
  const dialog = await schedule(page)
  await dialog.getByRole("switch").click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(page.getByText(refusal)).toBeVisible()
})

test("backups that wait for a new version of the database say so", async ({ page }) => {
  const message = "A new version of this database is not applied yet. Wait until it is, then try again"
  await open(page, { servicePolicy: managed, backup: { policy: managed, enabled: false }, replicas: 3, refuse: 409, because: { message, reason: "version_waits" } })
  await page.getByRole("button", { name: "Turn on backups" }).click()
  await page.getByRole("dialog", { name: "Turn on backups" }).getByRole("button", { name: "Turn on", exact: true }).click()
  await expect(page.getByText(message)).toBeVisible()
  await expect(page.getByText("Backup settings changed.")).toHaveCount(0)
})

test("the history says why a backup failed", async ({ page }) => {
  await open(page, { ...platform, history: [[{ name: "copy-2", phase: "failed", error: "no space left on the store" }, { name: "copy-1", phase: "completed", error: "" }]] })
  await expect(page.getByText("no space left on the store", { exact: true })).toBeVisible()
  await expect(page.getByRole("button", { name: "Restore", exact: true }).first()).toBeDisabled()
})

for (const [name, fixture] of [
  ["without a schedule", { backup: { ...platform.backup, schedule: "" } }],
  ["on a chart that does not hold the first backup", { chart: "0.5.3" }],
] as const) {
  test(`nothing is promised ${name}`, async ({ page }) => {
    await open(page, { ...platform, ...fixture, history: [[]] })
    await expect(page.getByText("No backups found.")).toBeVisible()
  })
}

// The live wait counts, not the chart: a platform upgrade shortens it on a database that keeps its chart.
for (const [wait, seconds] of [[5, 5], [180, 180], [undefined, 180]] as const) {
  test(`the restart dialog states the wait of this database (${wait})`, async ({ page }) => {
    await open(page, { ...platform, chart: "0.5.3", wait })
    await page.getByRole("tab", { name: "Overview" }).click()
    await page.getByRole("button", { name: "Restart", exact: true }).click()
    await expect(page.getByRole("dialog", { name: "Restart database" })).toContainText(`Open connections are closed after ${seconds} seconds`)
  })
}

test("the storage dialog says which databases restart for a larger disk", async ({ page }) => {
  const mariadb = { ...platform, engine: "mariadb", version: "11.8", replicas: 3, chart: "0.7.0", growthRestarts: true }
  const restarts = "restart one after another for it, the one that takes the writes last"
  for (const [fixture, says] of [
    [mariadb, restarts], [{ ...mariadb, growthRestarts: undefined }, ""],
    // Its location got another store: the settings cannot be read as the owner's, and the database restarts all the same.
    [{ ...mariadb, backup: { enabled: false, policy: "unavailable" } }, restarts],
    [{ ...platform, engine: "mysql", version: "8.4" }, "can restart one after another for it"], [{ ...platform, replicas: 3 }, ""],
  ] as [Fixture, string][]) {
    await open(page, fixture)
    await page.getByRole("tab", { name: "Overview" }).click()
    await page.getByRole("button", { name: "Resize storage" }).click()
    const dialog = page.getByRole("dialog", { name: "Resize storage" })
    await expect(dialog).toContainText("Grows the database volume online")
    if (says) await expect(dialog).toContainText(says)
    else await expect(dialog).not.toContainText("restart")
  }
})

test("managed schedule changes retain the server's latest window and refresh a settled row", async ({ page }) => {
  await open(page, { ...platform, change: "server-update" })
  const dialog = await schedule(page)
  await dialog.getByLabel("Keep for (days)").fill("27")
  await dialog.getByLabel("Keep for (days)").fill("14")
  await dialog.getByRole("combobox", { name: "Schedule" }).click()
  await page.getByRole("option", { name: "Daily at 02:00" }).click()
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect(page.getByText("21 days", { exact: true })).toBeVisible()
  expect(await writes(page)).toEqual(sent({ schedule: "0 2 * * *" }))
})

for (const n of [1, 30]) {
  test(`the managed form accepts ${n} and blocks invalid numeric text before sending`, async ({ page }) => {
    await open(page, platform)
    const dialog = await schedule(page)
    const input = dialog.getByLabel("Keep for (days)")
    const apply = dialog.getByRole("button", { name: "Apply" })
    await expect(dialog).toContainText("default to 7 days")
    for (const invalid of ["", " ", "0", "-1", "31", "3650", "7.0", "1e1", "0x10", "0.99999999999999999", "30.0000000000000001"]) {
      await input.fill(invalid)
      await expect(input).toHaveAttribute("aria-invalid", "true")
      await expect(apply).toBeDisabled()
    }
    expect(await writes(page)).toEqual([])
    await input.fill(String(n))
    await apply.click()
    await expect(page.getByText(n === 1 ? "1 day" : "30 days", { exact: true })).toBeVisible()
    expect(await writes(page)).toEqual(sent({ retentionDays: n, schedule: weekly }))
  })
}

for (const [name, fixture] of Object.entries<Fixture>({
  "unknown version": { ...platform, servicePolicy: "future" },
  "one-sided resource marker": { backup: platform.backup },
  "missing window": { servicePolicy: managed, backup: { enabled: true, policy: managed } },
  "invalid zero window": { ...platform, backup: { ...platform.backup, retentionDays: 0 } },
  "invalid stored type": { ...platform, backup: { ...platform.backup, retentionDays: "14" } },
  "disabled store": { ...platform, backup: { enabled: false, policy: "unavailable" } },
  "explicit null policy": { servicePolicy: null, backup: { enabled: true } },
  "a version outside the engine's own catalog": { ...platform, engine: "mariadb" },
  "the first policy name on another engine": { servicePolicy: managed, backup: { ...platform.backup, policy: first }, engine: "mariadb", version: "11.8" },
  "unknown location": { ...platform, change: "no-scope" },
  "location without the database type": { ...platform, change: "no-type" },
  "wrong service provider": { ...platform, change: "wrong-provider" },
  "malformed version catalog": { ...platform, change: "bad-catalog" },
  "missing managed project": { ...platform, change: "missing-project" },
  "ambiguous legacy location": { backup: { enabled: true, schedule: weekly }, change: "ambiguous" },
  "duplicate service": { ...platform, change: "duplicate-service" },
})) {
  test(`backup changes are unavailable for ${name}`, async ({ page }) => {
    await open(page, fixture)
    await expect(page.getByRole("alert").filter({ hasText: "Backup settings unavailable" })).toBeVisible()
    await expect(page.getByRole("button", { name: "Schedule", exact: true })).toBeDisabled()
    await expect(page.getByRole("button", { name: "Back up now" })).toBeDisabled()
    await expect(page.getByText(/kept forever/i)).toHaveCount(0)
    expect(await writes(page)).toEqual([])
  })
}

for (const change of ["retention", "service", "resource", "read-error", "revoked-type", "recreated", "lost-created"] as const) {
  test(`preflight stops a stale submission: ${change}`, async ({ page }) => {
    await open(page, { ...platform, change })
    const dialog = await schedule(page)
    await dialog.getByLabel("Keep for (days)").fill("13")
    await dialog.getByRole("button", { name: "Apply" }).click()
    await expect(dialog).toHaveCount(0)
    await expect(page.getByText(/before trying again\./)).toBeVisible()
    expect(await writes(page)).toEqual([])
  })
}

test("a manual backup stops if the database was recreated under the same IDs", async ({ page }) => {
  await open(page, { ...platform, change: "recreated" })
  await page.getByRole("button", { name: "Back up now" }).click()
  await expect(page.getByText(/before trying again\./)).toBeVisible()
  expect(await writes(page)).toEqual([])
})

test("a refresh discards the schedule draft for a recreated database", async ({ page }) => {
  await open(page, { ...platform, change: "refresh-recreated" })
  const dialog = await schedule(page)
  await dialog.getByLabel("Keep for (days)").fill("19")
  await page.evaluate(() => document.querySelector<HTMLButtonElement>('button[aria-label="Refresh"]')?.click())
  await expect.poll(() => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.reads)).toBeGreaterThan(1)
  await expect(dialog).toHaveCount(0)
  // A new database identity remounts DatabaseDetail at Overview. Open the
  // new instance's panel before checking the in-flight history response.
  await expect(page.getByRole("tab", { name: "Overview" })).toHaveAttribute("aria-selected", "true")
  const backups = page.getByRole("tab", { name: "Backups" })
  await expect(backups).toHaveAttribute("aria-selected", "false")
  await backups.click()
  await expect.poll(() => page.evaluate(() => !!(window as unknown as { dbTest: Trace }).dbTest.release)).toBe(true)
  await expect(page.getByText("copy-a", { exact: true })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Restore", exact: true })).toHaveCount(0)
  await page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.release?.())
  await expect(page.getByText("new-copy", { exact: true })).toBeVisible()
  await expect(page.getByText("copy-a", { exact: true })).toHaveCount(0)
  expect(await writes(page)).toEqual([])
})

for (const change of ["bad-ack", "conflict"] as const) {
  test(`${change} never patches, retries or reports success`, async ({ page }) => {
    await open(page, { ...platform, ...(change === "conflict" ? { refuse: 409 } : { change }) })
    const dialog = await schedule(page)
    await dialog.getByLabel("Keep for (days)").fill("15")
    await dialog.getByRole("button", { name: "Apply" }).click()
    await expect(page.getByText(/before trying again\./)).toBeVisible()
    await expect.poll(() => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.reads)).toBeGreaterThan(1)
    await expect(page.getByText("14 days", { exact: true })).toBeVisible()
    await expect(page.getByText("Backup settings update requested")).toHaveCount(0)
    expect(await writes(page)).toEqual(sent({ schedule: weekly, retentionDays: 15 }))
  })
}

for (const change of ["hold-read", "hold-post"] as const) {
  test(`warm navigation isolates the next draft and history during ${change}`, async ({ page }) => {
    await open(page, { ...platform, change })
    const dialog = await schedule(page)
    await dialog.getByLabel("Keep for (days)").fill("16")
    await dialog.getByRole("button", { name: "Apply" }).click()
    await expect.poll(() => page.evaluate(() => !!(window as unknown as { dbTest: Trace }).dbTest.release)).toBe(true)
    await expect(dialog.getByRole("button", { name: "Applying…" })).toBeDisabled()
    await navigate(page, `${base}/b`)
    await expect(dialog).toHaveCount(0)
    await page.getByRole("tab", { name: "Backups" }).click()
    await expect(page.getByText("copy-b", { exact: true })).toBeVisible()
    await expect(page.getByText("copy-a", { exact: true })).toHaveCount(0)
    const next = await schedule(page)
    await next.getByLabel("Keep for (days)").fill("19")
    await page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.release?.())
    await expect.poll(() => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.completed)).toBe(true)
    if (change === "hold-post") await expect.poll(() => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.reads)).toBeGreaterThan(1)
    await expect(next.getByLabel("Keep for (days)")).toHaveValue("19")
    await expect(page.getByText("Backup settings update requested")).toHaveCount(0)
    expect(await writes(page)).toEqual(change === "hold-read" ? [] : sent({ schedule: weekly, retentionDays: 16 }))
  })
}

test("manual requests use their own action and history; unfinished runs cannot be restored", async ({ page }) => {
  await open(page, platform)
  const restore = page.getByRole("button", { name: "Restore", exact: true })
  await expect(restore.first()).toBeEnabled()
  await expect(restore.last()).toBeDisabled()
  await page.getByRole("button", { name: "Back up now" }).click()
  await expect(page.getByText("Backup requested", { exact: true })).toBeVisible()
  await expect.poll(() => page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.lists)).toBeGreaterThan(1)
  expect(await writes(page)).toEqual([{ path: "/project/prj-aurora/cloud/a/action", cloud: scope, body: { action: "CREATE_BACKUP", data: {} } }])
})

test("closing the dialog before the read finishes cancels the pending submission", async ({ page }) => {
  await open(page, { ...platform, change: "hold-read" })
  const dialog = await schedule(page)
  await dialog.getByRole("button", { name: "Apply" }).click()
  await expect.poll(() => page.evaluate(() => !!(window as unknown as { dbTest: Trace }).dbTest.release)).toBe(true)
  await page.keyboard.press("Escape")
  await expect(dialog).toHaveCount(0)
  await page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.release?.())
  await expect(page.getByRole("button", { name: "Schedule", exact: true })).toBeEnabled()
  expect(await writes(page)).toEqual([])
})

test("a manual backup must read history again even when the first list is still pending", async ({ page }) => {
  await open(page, { ...platform, change: "hold-list" })
  await expect.poll(() => page.evaluate(() => !!(window as unknown as { dbTest: Trace }).dbTest.release)).toBe(true)
  await page.getByRole("button", { name: "Back up now" }).click()
  await expect(page.getByText("Backup requested", { exact: true })).toBeVisible()
  await page.evaluate(() => (window as unknown as { dbTest: Trace }).dbTest.release?.())
  await expect(page.getByText("after-request", { exact: true })).toBeVisible()
  await expect(page.getByText("before-request", { exact: true })).toHaveCount(0)
  expect(await writes(page)).toHaveLength(1)
})

test("a failed history read is not reported as an empty list", async ({ page }) => {
  await open(page, { ...platform, change: "no-history" })
  await expect(page.getByRole("alert").filter({ hasText: "Could not load backup history" })).toBeVisible()
  await expect(page.getByText("No backups found.")).toHaveCount(0)
})

test("malformed history does not offer a restore or break the page", async ({ page }) => {
  await open(page, { ...platform, change: "malformed-history" })
  await expect(page.getByRole("alert").filter({ hasText: "Could not load backup history" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Restore" })).toHaveCount(0)
})

test("the entire tab stays hidden without a configured provider store", async ({ page }) => {
  await open(page, { ...platform, configured: false })
  await expect(page.getByRole("tab", { name: "Backups" })).toHaveCount(0)
  expect(await writes(page)).toEqual([])
})
