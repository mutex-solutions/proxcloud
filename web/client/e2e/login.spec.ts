import { expect, test, type Page } from "@playwright/test"

// The portal's own sign-in page, on the mock app. In mock mode a sign-in leaves nothing: the page's requests are
// kept in __signinCalls. The mock API lists two providers, Google and GitHub (GitHub proves no address).
type SigninCall = { extraQueryParams?: Record<string, string>; state?: { returnTo?: string } }
const calls = (page: Page) =>
  page.evaluate(() => (globalThis as { __signinCalls?: unknown[] }).__signinCalls ?? []) as Promise<SigninCall[]>

test("the buttons follow the API", async ({ page }) => {
  await page.goto("/?logged-out")
  await expect(page.getByRole("button", { name: "Continue with Google" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Continue with GitHub" })).toBeVisible()

  // No provider: today's page, with the email step and the password page only.
  await page.goto("/?logged-out&no-providers")
  await expect(page.getByRole("button", { name: "Sign in with a password" })).toBeVisible()
  await expect(page.getByRole("button", { name: /^Continue with/ })).toHaveCount(0)
})

test("a click signs in with kc_idp_hint, and an alias in the query is ignored", async ({ page }) => {
  await page.goto("/?logged-out&kc_idp_hint=evil-idp")
  await expect(page.getByRole("button", { name: "Continue with Google" })).toBeVisible()
  expect(await calls(page)).toEqual([])
  await page.getByRole("button", { name: "Continue with Google" }).click()
  const [call] = await calls(page)
  expect(call.extraQueryParams).toEqual({ kc_idp_hint: "google" })
  expect(JSON.stringify((await calls(page)).map((c) => c.extraQueryParams))).not.toContain("evil-idp")
})

test("the email step stays on the page and carries login_hint", async ({ page }) => {
  await page.goto("/?logged-out")
  await page.getByLabel("Email").fill("pat@example.com")
  await page.getByRole("button", { name: "Continue", exact: true }).click()
  const step = page.getByTestId("email-step")
  await expect(step).toContainText("Continue as pat@example.com with")
  expect(await calls(page)).toEqual([])

  await step.getByRole("button", { name: "Continue with Google" }).click()
  await step.getByRole("button", { name: "Use a password" }).click()
  const [google, password] = await calls(page)
  expect(google.extraQueryParams).toEqual({ kc_idp_hint: "google", login_hint: "pat@example.com" })
  expect(password.extraQueryParams).toEqual({ login_hint: "pat@example.com" })
})

test("an address with organization SSO goes to its provider", async ({ page }) => {
  await page.goto("/?logged-out")
  await page.getByLabel("Email").fill("kim@orgco.test")
  await page.getByRole("button", { name: "Continue", exact: true }).click()
  await expect.poll(async () => (await calls(page))[0]?.extraQueryParams).toEqual({
    kc_idp_hint: "org-orgco",
    login_hint: "kim@orgco.test",
  })
})

test("an invitation sign-in offers only the methods that prove the address, and comes back to the link", async ({ page }) => {
  await page.goto("/join-organization?invite-token=tok-org&logged-out")
  await expect(page.getByText("Sign in with the address the invitation was sent to.")).toBeVisible()
  await expect(page.getByRole("button", { name: "Continue with Google" })).toBeVisible()
  await expect(page.getByRole("button", { name: "Continue with GitHub" })).toHaveCount(0)
  await expect(page.getByText("New here?")).toHaveCount(0)
  await page.getByRole("button", { name: "Continue with Google" }).click()
  const [call] = await calls(page)
  expect(call.state?.returnTo).toBe("/join-organization?invite-token=tok-org&logged-out")
})

test("another account: the masked address, and Switch account brings the next sign-in back to the invitation", async ({ page }) => {
  await page.goto("/join-organization?invite-token=other")
  const card = page.getByTestId("wrong-account")
  await expect(card).toContainText("This invitation was sent to k***@example.com")
  await expect(card).toContainText("You are signed in as dev@example.com")
  await card.getByRole("button", { name: "Switch account" }).click()
  await page.waitForURL("/")

  // Keycloak sends the browser back to "/": the sign-in page there is the invitation's.
  await page.goto("/?logged-out")
  await expect(page.getByRole("button", { name: "Continue with GitHub" })).toHaveCount(0)
  await page.getByRole("button", { name: "Continue with Google" }).click()
  const [call] = await calls(page)
  expect(call.state?.returnTo).toBe("/join-organization?invite-token=other")
})

test("an account with an unproven address reads why it sees no invitation", async ({ page }) => {
  await page.goto("/?no-projects&no-org&unproven")
  await expect(page.getByTestId("unproven-note")).toHaveText(
    "Your address is not confirmed, so invitations are not shown. Ask the operator.",
  )
  await page.goto("/?no-projects&no-org")
  await expect(page.getByRole("button", { name: "Create organization" })).toBeVisible()
  await expect(page.getByTestId("unproven-note")).toHaveCount(0)
})

test("an unproven address is confirmed by mail from the invitation and from the start page", async ({ page }) => {
  for (const path of ["/join-project?invite-token=unproven&unproven=mail", "/join-organization?invite-token=unproven&unproven=mail", "/?no-projects&no-org&unproven=mail"]) {
    await page.goto(path)
    await expect(page.getByText("Ask the operator.")).toHaveCount(0)
    await page.getByRole("button", { name: "Confirm email address" }).click()
    const [call] = await calls(page)
    expect(call.extraQueryParams).toEqual({ kc_action: "VERIFY_EMAIL" })
    expect(call.state?.returnTo).toBe(path)
  }
  // A site without mail, and an invitation for another address: no button that cannot work.
  for (const token of ["unproven&unproven", "other"]) {
    await page.goto(`/join-project?invite-token=${token}`)
    await expect(page.getByTestId("wrong-account").getByRole("button", { name: "Switch account" })).toBeVisible()
    await expect(page.getByRole("button", { name: "Confirm email address" })).toHaveCount(0)
  }
})

test("a new person creates their organization in one click", async ({ page }) => {
  await page.goto("/?no-projects&no-org")
  await expect(page.getByLabel("Organization name")).toHaveValue("Dev User's organization")
  await expect(page.getByRole("button", { name: "Create organization" })).toBeEnabled()
})

test("a return path that is not a path of the console goes to /", async ({ page }) => {
  await page.goto("/docs")
  const out = await page.evaluate(async (mod) => {
    const s = await import(/* @vite-ignore */ mod)
    const paths = ["//host", "/\\host", "https://host/x", "javascript:alert(1)", "/\t/host", "/.//host", "", "join", "/p/prj-aurora/servers?x=1#y", "/?error=access_denied&state=s", "/join?invite-token=t&code=c&state=s&session_state=x&iss=i"]
    const viaState = paths.map((p) => {
      s.setReturnPath({ returnTo: p })
      return s.takeReturnPath()
    })
    return { direct: paths.map((p) => s.safeReturnPath(p)), viaState, nothing: (s.setReturnPath(undefined), s.takeReturnPath()) }
  }, "/src/lib/signin.ts")
  const want = ["/", "/", "/", "/", "/", "/", "/", "/", "/p/prj-aurora/servers?x=1#y", "/", "/join?invite-token=t"]
  expect(out.direct).toEqual(want)
  expect(out.viaState).toEqual(want)
  expect(out.nothing).toBe("/")
})
