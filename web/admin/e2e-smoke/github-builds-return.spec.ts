import { expect, test } from "@playwright/test"

// The return from GitHub after the operator's token has ended, on the production build. The operator realm's access
// tokens live 60 seconds, so this is the usual case: the console signs in again, which loads the page twice more.
// The provider and the API are answered here, at the defaults of src/lib/config.ts.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const SESSION = `oidc.user:${ISSUER}:proxcloud-admin`
const CORS = {
  "access-control-allow-origin": "*",
  "access-control-allow-headers": "authorization, content-type",
  "access-control-allow-methods": "GET, POST, OPTIONS",
}
const b64 = (o: object) => Buffer.from(JSON.stringify(o)).toString("base64url")

for (const providerSession of [true, false]) {
  test(`an expired session keeps the GitHub return over the ${providerSession ? "silent sign-in" : "sign-in button"}`, async ({ page }) => {
    const now = Math.floor(Date.now() / 1000)
    const idToken = [b64({ alg: "none", typ: "JWT" }), b64({ iss: ISSUER, aud: "proxcloud-admin", sub: "op-1", email: "pat@example.com", iat: now, exp: now + 3600 }), ""].join(".")
    const returns: { path: string; body: unknown; token?: string }[] = []
    await page.route(`${ISSUER}/**`, (route) => {
      const url = new URL(route.request().url())
      if (url.pathname.endsWith("/.well-known/openid-configuration")) {
        return route.fulfill({ headers: CORS, json: { issuer: ISSUER, authorization_endpoint: `${ISSUER}/auth`, token_endpoint: `${ISSUER}/token` } })
      }
      if (url.pathname.endsWith("/auth")) {
        const back = new URL(url.searchParams.get("redirect_uri")!)
        back.searchParams.set("state", url.searchParams.get("state")!)
        if (!providerSession && url.searchParams.get("prompt") === "none") back.searchParams.set("error", "login_required")
        else back.searchParams.set("code", "oidc-code")
        return route.fulfill({ status: 302, headers: { location: back.toString() } })
      }
      if (route.request().method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
      return route.fulfill({ headers: CORS, json: { access_token: "fresh", id_token: idToken, token_type: "Bearer", expires_in: 3600, scope: "openid" } })
    })
    await page.route(`${API}/**`, (route) => {
      const req = route.request()
      if (req.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
      const path = req.url().slice(API.length)
      if (path === "/admin/me") return route.fulfill({ headers: CORS, json: { data: { sub: "op-1", role: "SUPER_ADMIN", permissions: ["admin:*"] } } })
      if (path.endsWith("/github-builds/manifest/return")) {
        returns.push({ path, body: req.postDataJSON(), token: req.headers().authorization })
        return route.fulfill({ headers: CORS, json: { data: { id: "github-app-builds" } } })
      }
      return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
    })

    await page.goto("/theme-init.js") // of the console's origin, without the console
    await page.evaluate(([key, expired]) => sessionStorage.setItem(key as string, JSON.stringify({
      access_token: "old", token_type: "Bearer", scope: "openid", expires_at: expired, profile: { sub: "op-1", email: "pat@example.com" },
    })), [SESSION, now - 60])
    await page.goto("/github/builds/callback?installation=pi-1&location=svc-1&code=app-code&state=app-state")
    if (!providerSession) {
      const button = page.getByRole("button", { name: "Sign in", exact: true })
      await expect(button).toBeVisible()
      expect(returns).toEqual([])
      await button.click()
    }
    await expect(page.getByText("GitHub App registered. Save consent")).toBeVisible()
    await expect(page).toHaveURL("/platform?location=svc-1")
    const once = [{ path: "/admin/platform/installations/pi-1/github-builds/manifest/return", body: { code: "app-code", state: "app-state" }, token: "Bearer fresh" }]
    expect(returns).toEqual(once)
    expect(await page.evaluate(() => JSON.stringify(sessionStorage))).not.toMatch(/app-code|app-state/)
    // Taken once: a reload registers nothing again.
    await page.reload()
    await expect(page.getByRole("link", { name: "Managed services", exact: true })).toBeVisible()
    expect(returns).toEqual(once)
  })
}
