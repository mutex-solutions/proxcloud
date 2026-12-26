import { readdirSync, readFileSync } from "node:fs"
import { join } from "node:path"
import { expect, test, type Page } from "@playwright/test"
import { cookiePlaces } from "../src/lib/signin.ts"

// Customers' pages can lie below the same domain as this console, and one of them can plant a cookie for the whole
// domain. So the console keeps no session in a cookie, and asks when the account is not the one of last time.
// On the production build. The sign-in service and the API are answered here, at the defaults of src/lib/config.ts.
// Mirrors web/admin/e2e-smoke/signin-account.spec.ts.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const SESSION = `oidc.user:${ISSUER}:proxcloud-ui`
const CORS = {
  "access-control-allow-origin": "*",
  "access-control-allow-headers": "authorization, content-type",
  "access-control-allow-methods": "GET, POST, OPTIONS",
}

// The API calls and the sign-outs the page makes.
async function serve(page: Page) {
  const seen = { api: [] as string[], signOuts: 0 }
  await page.route(`${ISSUER}/**`, (route) => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith("/.well-known/openid-configuration")) {
      return route.fulfill({ headers: CORS, json: { issuer: ISSUER, end_session_endpoint: `${ISSUER}/protocol/openid-connect/logout` } })
    }
    if (path.endsWith("/logout")) seen.signOuts++
    return route.fulfill({ status: 200, contentType: "text/html", body: "the sign-in service" })
  })
  await page.route(`${API}/**`, (route) => {
    if (route.request().method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    const path = route.request().url().slice(API.length)
    seen.api.push(path)
    if (path === "/user") return route.fulfill({ headers: CORS, json: { data: {} } })
    if (path === "/project") return route.fulfill({ headers: CORS, json: { data: [{ id: "p1", name: "prod" }] } })
    if (path === "/init/p1") return route.fulfill({ headers: CORS, json: { data: { id: "p1", menu: { items: {} }, features: {} } } })
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  return seen
}

// A finished sign-in of sub, as the sign-in's callback leaves it in this tab.
async function signedInAs(page: Page, sub: string, path = "/p/p1/dashboard") {
  await page.goto("/theme-init.js") // of the console's origin, without the console
  await page.evaluate(([key, sub]) => sessionStorage.setItem(key, JSON.stringify({
    access_token: "secret-token", id_token: "secret-id-token", token_type: "Bearer", scope: "openid", expires_at: Date.now() / 1000 + 3600,
    profile: { sub, email: `${sub}@example.com` },
  })), [SESSION, sub])
  await page.goto(path)
}
const question = (page: Page) => page.getByRole("alert").filter({ hasText: "You are now signed in as" })
const inConsole = (page: Page) => expect(page.getByRole("link", { name: "Dashboard" }).first()).toBeVisible()

test("another account than last time is asked about before the console runs, the same one is not", async ({ page }) => {
  const seen = await serve(page)
  await signedInAs(page, "pat") // the first sign-in in this browser: there is no last time
  await inConsole(page)
  await signedInAs(page, "pat")
  await inConsole(page)
  await expect(question(page)).toHaveCount(0)

  await page.goto("/theme-init.js") // the console of before is gone, and its last calls with it
  seen.api = []
  await signedInAs(page, "mallory")
  await expect(question(page).getByRole("heading")).toHaveText("You are now signed in as mallory@example.com")
  await expect(question(page)).toContainText("Last time it was pat@example.com. If this is not your account, sign out and delete the cookies of localhost in this browser.")
  await page.waitForTimeout(500)
  expect(seen.api.filter((p) => p !== "/auth/providers")).toEqual([])
  await page.reload() // not an answer
  await question(page).getByRole("button", { name: "Continue" }).click()
  await inConsole(page)
  await expect(page).toHaveURL("/p/p1/dashboard")
  await page.reload()
  await inConsole(page)
  await expect(question(page)).toHaveCount(0)
})

test("Sign out ends the other session and leaves the own account as the one of last time", async ({ page }) => {
  const seen = await serve(page)
  await signedInAs(page, "pat")
  await inConsole(page)
  await signedInAs(page, "mallory")
  await question(page).getByRole("button", { name: "Sign out" }).click()
  await expect(page.getByText("the sign-in service")).toBeVisible()
  expect(seen.signOuts).toBe(1)
  await page.goto("/theme-init.js")
  expect(await page.evaluate((key) => sessionStorage.getItem(key), SESSION)).toBeNull()
  await signedInAs(page, "pat")
  await inConsole(page)
  await expect(question(page)).toHaveCount(0)
})

test("a signed-in console sets its two display cookies for its own host and keeps the session in the tab", async ({ page, context }) => {
  await serve(page)
  await signedInAs(page, "pat")
  await inConsole(page)
  await page.getByRole("button", { name: "Toggle Sidebar" }).first().click()
  await expect.poll(async () => (await context.cookies()).length).toBeGreaterThan(0)
  for (const c of await context.cookies()) {
    expect(["sidebar:state", "sidebar:state-variant"]).toContain(c.name)
    expect(c.domain).toBe("localhost") // ".localhost" would be a cookie for the whole domain
  }
  expect(await page.evaluate(() => JSON.stringify(localStorage))).not.toContain("secret-")
})

// The rule itself, for the pages no test opens. Who changes it opens the sessions to every customer's page.
test("the source sets no other cookie and keeps the session nowhere else", () => {
  const src = join(import.meta.dirname, "../src")
  const files = readdirSync(src, { recursive: true, encoding: "utf8" }).filter((f) => /\.tsx?$/.test(f) && !f.startsWith("mocks"))
  const lines = files.flatMap((f) => readFileSync(join(src, f), "utf8").split("\n").map((line) => ({ f: f.replaceAll("\\", "/"), line })))
  const hits = (re: RegExp) => lines.filter(({ line }) => re.test(line))
  expect(hits(/document\.cookie\s*[+=]|cookieStore|js-cookie/).map(({ f, line }) => `${f}: ${line.trim()}`)).toEqual([
    "components/ui/sidebar.tsx: document.cookie = `${SIDEBAR_COOKIE_NAME}=${openState}; path=/; max-age=${SIDEBAR_COOKIE_MAX_AGE}`",
    "components/ui/sidebar.tsx: document.cookie = `${SIDEBAR_COOKIE_NAME}-variant=${next}; path=/; max-age=${SIDEBAR_COOKIE_MAX_AGE}`",
  ])
  expect(hits(/new WebStorageStateStore/).map(({ line }) => line.trim())).toEqual(["userStore: new WebStorageStateStore({ store: window.sessionStorage }),"])
  expect(hits(/localStorage\.setItem|localStorage\[/).map(({ f, line }) => `${f}: ${line.trim()}`).sort()).toEqual([
    "lib/hooks.ts: localStorage.setItem(locationKey, id)",
    "lib/signin.ts: localStorage.setItem(LAST_ACCOUNT, JSON.stringify(a))",
    "lib/theme.tsx: else localStorage.setItem(STORAGE_KEY, pref)",
  ])
})

test("the question names the sign-in service's host and what lies above it, never a domain it guessed", () => {
  Object.assign(globalThis, { window: { location: { origin: "https://app.example.net" } } })
  for (const [issuer, want] of [
    ["https://id.example.net:8443/realms/x", "id.example.net and of the domains above it"],
    ["/realms/x", "app.example.net and of the domains above it"],
    ["https://example.co.uk/realms/x", "example.co.uk and of the domains above it"], // not co.uk, whatever the console's host
    ["https://id.example.co.uk/realms/x", "id.example.co.uk and of the domains above it"],
    ["http://192.0.2.20:8090/realms/x", "192.0.2.20"],
    ["http://localhost:8090/realms/x", "localhost"],
  ]) expect(cookiePlaces(issuer), issuer).toBe(want)
})
