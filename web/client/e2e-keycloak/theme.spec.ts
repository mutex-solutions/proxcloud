import { expect, test, type Page } from "@playwright/test"

// The ProxCloud login theme on a real Keycloak at the product's pin (compose.yaml here): the five
// pages a person can still meet on Keycloak, in both colour schemes. Each test checks that the
// theme's stylesheet paints the page and attaches a screenshot to the report.

const colours = {
  light: { ground: "rgb(241, 240, 234)", primary: "rgb(255, 92, 0)" },
  dark: { ground: "rgb(13, 13, 12)", primary: "rgb(255, 106, 26)" },
} as const

const authURL = (clientId: string, extra: Record<string, string> = {}) =>
  "/realms/clients/protocol/openid-connect/auth?" +
  new URLSearchParams({
    client_id: clientId,
    response_type: "code",
    scope: "openid",
    redirect_uri: "http://localhost:8091/callback",
    ...extra,
  })

async function signIn(page: Page, username: string, password: string) {
  await page.fill("#username", username)
  await page.fill("#password", password)
  await page.click("#kc-login")
}

async function expectThemed(page: Page, pageId: string, scheme: keyof typeof colours, primaryButton: boolean) {
  await expect(page.locator("body")).toHaveAttribute("data-page-id", pageId)
  await expect(page.locator('link[href$="/css/proxcloud.css"]')).toHaveCount(1)
  await expect(page.locator("#kc-header-wrapper")).toHaveText("ProxCloud")
  await expect(page).toHaveTitle("Sign in to ProxCloud")
  await expect(page.locator("body")).toHaveCSS("background-color", colours[scheme].ground)
  if (primaryButton) {
    await expect(page.locator(".pf-v5-c-button.pf-m-primary").first()).toHaveCSS("background-color", colours[scheme].primary)
  }
  await test.info().attach(`${pageId}-${scheme}`, { body: await page.screenshot({ fullPage: true }), contentType: "image/png" })
}

for (const scheme of ["light", "dark"] as const) {
  test.describe(`${scheme} scheme`, () => {
    test.use({ colorScheme: scheme })

    test("password", async ({ page }) => {
      await page.goto(authURL("console", { login_hint: "pat@example.com" }))
      await expectThemed(page, "login-login", scheme, true)
    })

    test("one-time code", async ({ page }) => {
      await page.goto(authURL("console"))
      await signIn(page, "otp@example.com", "otp-password")
      await expectThemed(page, "login-login-otp", scheme, true)
    })

    test("link-confirm", async ({ page }) => {
      // Realm "upstream" signs Pat in; "clients" already has an account with that address.
      await page.goto(authURL("console", { kc_idp_hint: "upstream" }))
      await signIn(page, "pat@example.com", "upstream-password")
      await expectThemed(page, "login-login-idp-link-confirm", scheme, true)
    })

    test("error", async ({ page }) => {
      await page.goto(authURL("no-such-client"))
      await expectThemed(page, "login-error", scheme, false)
    })

    test("expired", async ({ page }) => {
      // The password step's address, opened again once the flow has moved on to the code.
      await page.goto(authURL("console"))
      const passwordStep = await page.locator("#kc-form-login").getAttribute("action")
      await signIn(page, "otp@example.com", "otp-password")
      await expect(page.locator("body")).toHaveAttribute("data-page-id", "login-login-otp")
      await page.goto(passwordStep ?? "")
      await expectThemed(page, "login-login-page-expired", scheme, false)
    })
  })
}
