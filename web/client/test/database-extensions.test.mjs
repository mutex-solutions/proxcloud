// Run with node --test from web/client. Render the actual tab without a browser.
import assert from "node:assert/strict"
import test from "node:test"
import { createElement } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { runnerImport } from "vite"

globalThis.window = {}
const { module: { DatabaseExtensions } } = await runnerImport("./src/pages/platform/DatabaseExtensions.tsx", {
  resolve: { alias: { "@": new URL("../src", import.meta.url).pathname } },
})

function render(catalog, error, statistics) {
  const client = new QueryClient()
  const queryKey = ["database-extensions", "cluster", ""]
  client.setQueryData(queryKey, catalog)
  if (error) client.getQueryCache().find({ queryKey }).setState({ status: "error", error })
  if (statistics) client.setQueryData(["database-query-statistics", "cluster", catalog.database], statistics)
  const html = renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(DatabaseExtensions, { identity: "cluster", act: assert.fail, ...(statistics && { readStatistics: assert.fail }) })))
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
  const html = render({ database: "app", databases: ["app"], extensions: [] }, undefined, {
    database: "app", sampledAt: "2026-12-30T00:00:00Z", statements: [
      { queryId: "-9223372036854775808", calls: "9007199254740993", totalExecMs: 100, meanExecMs: 0.1, query: "secret SQL" },
    ],
  })
  assert.match(html, /Refresh statistics/)
  assert.match(html, /-9223372036854775808/)
  assert.match(html, /9007199254740993/)
  assert.doesNotMatch(html, /secret SQL/)
})

test("a failed read shows the server message as text instead of offering stale actions", () => {
  const html = render({ database: "app", databases: ["app"], extensions: [{ name: "vector" }] }, new Error("<table> not found"))
  assert.match(html, /role="alert"/)
  assert.match(html, /&lt;table&gt; not found/)
  assert.doesNotMatch(html, /Enable vector/)
})
