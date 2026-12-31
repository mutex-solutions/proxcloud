// Run with node --test from web/client. Render the actual tab without a browser.
import assert from "node:assert/strict"
import test from "node:test"
import { createElement } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { runnerImport } from "vite"

globalThis.window = {}
const config = { resolve: { alias: { "@": new URL("../src", import.meta.url).pathname } } }
const { module: { DatabaseExtensions } } = await runnerImport("./src/pages/platform/DatabaseExtensions.tsx", config)
const { module: { runtimeChoices } } = await runnerImport("./src/pages/platform/runtimePolicy.ts", config)
const pg = { engine: "postgresql", version: "18", chart_version: "0.8.0", status: "READY", replicas: 3 }

function render(catalog, error, statistics, db = pg, offer) {
  const client = new QueryClient()
  const queryKey = ["database-extensions", "cluster", ""]
  client.setQueryData(queryKey, catalog)
  if (error) client.getQueryCache().find({ queryKey }).setState({ status: "error", error })
  if (statistics) client.setQueryData(["database-query-statistics", "cluster", catalog.database], statistics)
  const html = renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(DatabaseExtensions, { identity: "cluster", act: assert.fail, readStatistics: assert.fail,
      db, choices: runtimeChoices(db, offer), manage: true, onUpdated: assert.fail })))
  client.clear()
  return html
}

test("the catalog offers the right actions and treats customer strings as text", () => {
  const html = render({ database: "app", databases: ["app"], extensions: [
    { name: "pg_trgm", installedVersion: "1.6", description: "<em>matches</em>" },
    { name: "<vector>", defaultVersion: "1.0" },
    { name: "pgaudit", unavailable: "Not available yet." },
  ] })
  assert.match(html, /aria-label="Disable pg_trgm"/)
  assert.match(html, /aria-label="Enable &lt;vector&gt;"/)
  assert.match(html, /&lt;em&gt;matches&lt;\/em&gt;/)
  assert.match(html, /Not available yet/)
  assert.doesNotMatch(html, /aria-label="(?:Enable|Disable) pgaudit"/)
  assert.doesNotMatch(html, /Read statistics/)
})

test("samples show bigint counters without SQL text", () => {
  const html = render({ database: "app", databases: ["app"], extensions: [], queryStatistics: "available" }, undefined, {
    database: "app", sampledAt: "2026-12-30T00:00:00Z", statements: [
      { queryId: "-9223372036854775808", calls: "9007199254740993", totalExecMs: 100, meanExecMs: 0.1, query: "secret SQL" },
    ],
  })
  assert.match(html, /Refresh statistics/)
  assert.match(html, /-9223372036854775808/)
  assert.match(html, /9007199254740993/)
  assert.doesNotMatch(html, /secret SQL/)
})

test("configured but unavailable query statistics do not offer a read", () => {
  const html = render({ database: "app", databases: ["app"], queryStatistics: "unavailable", extensions: [
    { name: "pg_stat_statements", defaultVersion: "1.12", installedVersion: "1.12", unavailable: "Managed by CloudNativePG" },
  ] })
  assert.match(html, /not ready for sampling with the current login/)
  assert.match(html, /Installed · 1\.12/)
  assert.doesNotMatch(html, /Read statistics|Disable pg_stat_statements/)
})

test("manual prewarm shows its scope without implying that installing it warms anything", () => {
  const prewarm = { name: "pg_prewarm", defaultVersion: "1.2", runtimeNote: "Installing these SQL objects does not turn on automatic startup warming." }
  const renderPrewarm = (item) => render({ database: "app", databases: ["app"], extensions: [item] })
  assert.match(renderPrewarm(prewarm), /Enable pg_prewarm/)
  const held = renderPrewarm({ ...prewarm, unavailable: "Only trusted extensions are available with this login." })
  assert.match(held, /Only trusted extensions/)
  assert.match(held, /does not turn on automatic startup warming/)
  assert.doesNotMatch(held, /Enable pg_prewarm/)
})

test("a failed read shows the server message as text instead of offering stale actions", () => {
  const html = render({ database: "app", databases: ["app"], extensions: [{ name: "vector" }] }, new Error("<table> not found"))
  assert.match(html, /role="alert"/)
  assert.match(html, /&lt;table&gt; not found/)
  assert.doesNotMatch(html, /Enable vector/)
})

const offer = { queryStatisticsVersions: ["18"], runtimeOptions: { 18: { pgaudit: "18.1", postgis: "3.7.1", pg_cron: "1.6", other: "1" } },
  pluginProfiles: { "11.8": ["locales", "metadata_lock_info", "unknown"] } }
const maria = { ...pg, engine: "mariadb", version: "11.8" }

test("only advertised choices for the cluster's own engine, version and chart are actionable", () => {
  assert.deepEqual(runtimeChoices(pg, offer), ["queryStatistics", "pgaudit", "postgis", "pg_cron"])
  assert.deepEqual(runtimeChoices({ ...pg, chart_version: "0.7.5" }, offer), ["queryStatistics"])
  assert.deepEqual(runtimeChoices(maria, offer), ["locales", "metadata_lock_info"])
  for (const db of [{ ...pg, version: "17" }, { ...maria, engine: "mysql" }, { ...maria, chart_version: "0.7.5" }]) {
    assert.deepEqual(runtimeChoices(db, offer), [])
  }
  for (const unavailable of [undefined, {}, { ...offer, closed: true }]) {
    assert.doesNotMatch(render(undefined, undefined, undefined, pg, unavailable), /Edit cluster settings/)
  }
})

test("a stored setting, a pending restart or an unavailable writer is not an applied package", () => {
  const catalog = { database: "app", databases: ["app"], extensions: [{ name: "postgis", defaultVersion: "3.7.1" }] }
  const state = (status, live) => render({ ...catalog, options: { postgis: live } }, undefined, undefined,
    { ...pg, postgresql_options: { postgis: { status } } }, offer)
  for (const [status, live, label] of [["APPLYING", "available", "Pending"], ["APPLIED", "applying", "Pending"],
    ["APPLIED", "unavailable", "Unavailable"], ["APPLIED", undefined, "Not verified"], ["FAILED", "applying", "Failed"]]) {
    const html = state(status, live)
    assert.match(html, new RegExp(`<dd>${label}</dd>`))
    assert.doesNotMatch(html, /<dd>Applied|Enable postgis/)
  }
  assert.match(state("APPLIED", "available"), /Enable postgis/)
  const saved = render(catalog, undefined, undefined, { ...pg, query_statistics: true }, offer)
  assert.match(saved, /Not verified/)
  assert.doesNotMatch(saved, /Read statistics|<dd>Applied/)
})

test("a restored scheduler is paused, and only its own database can install it when available", () => {
  const cron = (status, database) => render({ database, databases: ["app", "jobs"], extensions: [{ name: "pg_cron", defaultVersion: "1.6" }],
    options: { pg_cron: status === "PAUSED" ? "paused" : "available" } }, undefined, undefined,
  { ...pg, postgresql_options: { pg_cron: { status, database: "jobs", paused: status === "PAUSED" } } }, offer)
  const paused = cron("PAUSED", "jobs")
  assert.match(paused, /<dd>Paused/)
  assert.doesNotMatch(paused, /Enable pg_cron|<dd>Applied/)
  assert.doesNotMatch(cron("APPLIED", "app"), /Enable pg_cron/)
  assert.match(cron("APPLIED", "jobs"), /Enable pg_cron/)
})

test("MariaDB reports the requested profile separately from all-instance verification", () => {
  const profile = { requested: ["locales"], verified: ["locales"], instances: 3, verified_instances: 3, status: "VERIFIED" }
  const plugins = (fields) => render(undefined, undefined, undefined, { ...maria, mariadb_plugins: { ...profile, ...fields } }, offer)
  for (const fields of [{ verified_instances: 1, verified: null, status: "PENDING" }, { verified_instances: 2 }, { verified: [] }]) {
    const html = plugins(fields)
    assert.match(html, /All instances \(3\)/)
    assert.match(html, /Requested plugins: locales/)
    assert.match(html, /Pending/)
    assert.doesNotMatch(html, /Verified ·|Enabled|Logical database/)
  }
  assert.match(plugins({}), /Verified · 3 of 3 instances verified/)
  assert.doesNotMatch(plugins({ requested: ["unknown"] }), /Edit cluster settings/)
})
