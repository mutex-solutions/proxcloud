// The route manifest (routes.ts) drives the screenshot and axe matrices, so it must name the app's routes:
// every <Route path> in src/App.tsx has an entry, and every entry opens its own page. A path the router
// does not know falls to the catch-all and lands on the dashboard, which the matrices then check again
// under another name.
import { readFileSync } from "node:fs"
import { expect, test } from "@playwright/test"
import { routes } from "./routes.ts"

// Every <Route path> in the source, joined to the paths of the routes it sits in. The end of an opening tag
// is the first ">" outside {...}, so the JSX inside element={...} is skipped.
function routerPaths(src: string): string[] {
  const out: string[] = []
  const parents: string[] = []
  const tags = /<Route\b|<\/Route>/g
  for (let m = tags.exec(src); m; m = tags.exec(src)) {
    if (m[0] === "</Route>") {
      parents.pop()
      continue
    }
    let attrs = ""
    let depth = 0
    let i = m.index
    for (; i < src.length && !(src[i] === ">" && depth === 0); i++) {
      if (src[i] === "{") depth++
      else if (src[i] === "}") depth--
      else if (depth === 0) attrs += src[i]
    }
    const own = /\spath="([^"]*)"/.exec(attrs)?.[1]
    const parent = parents.at(-1) ?? ""
    const full = own === undefined ? parent : own.startsWith("/") ? own : `${parent.replace(/\/$/, "")}/${own}`
    if (own !== undefined && own !== "*") out.push(full)
    if (src[i - 1] !== "/") parents.push(full)
  }
  return out
}

const pathOf = (p: string) => p.split("?")[0]

test("every route in src/App.tsx has a manifest entry", () => {
  const paths = routerPaths(readFileSync(new URL("../src/App.tsx", import.meta.url), "utf8"))
  expect(paths.length).toBeGreaterThan(10)
  const missing = paths.filter((p) => {
    const re = new RegExp(`^${p.replace(/:[^/]+/g, "[^/]+").replace(/\*$/, ".+")}$`)
    return !routes.some((r) => re.test(pathOf(r.path)))
  })
  expect(missing, "routes with no entry in e2e/routes.ts").toEqual([])
})

for (const route of routes) {
  test(`manifest ${route.name} opens ${route.redirectsTo ?? route.path}`, async ({ page }) => {
    await page.goto(route.path)
    await page.waitForLoadState("networkidle")
    // settle: mock latency, suspense chunks and the redirects that follow a fetch
    await page.waitForTimeout(500)
    expect(new URL(page.url()).pathname, "the router kept the path").toBe(pathOf(route.redirectsTo ?? route.path))
    // A query whose mock answers nothing shows TanStack Query's "<key> data is undefined".
    expect(await page.evaluate(() => document.body.innerText)).not.toContain("data is undefined")
  })
}
