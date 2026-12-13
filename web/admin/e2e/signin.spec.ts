import { expect, test } from "@playwright/test"

// lib/signin.ts in the browser: where a sign-in comes back to (the page that asked for it, in the sign-in's state).
test("a return path that is not a path of the console goes to /", async ({ page }) => {
  await page.goto("/docs")
  const out = await page.evaluate(async (mod) => {
    const s = await import(/* @vite-ignore */ mod)
    const paths = ["//host", "/\\host", "https://host/x", "javascript:alert(1)", "/\t/host", "/.//host", "", "system", "/system/roles?x=1#y", "/?error=login_required&state=s", "/system/roles?q=1&code=c&state=s&session_state=x&iss=i"]
    const viaState = paths.map((p) => {
      s.setReturnPath({ returnTo: p })
      return s.takeReturnPath()
    })
    return { direct: paths.map((p) => s.safeReturnPath(p)), viaState, nothing: (s.setReturnPath(undefined), s.takeReturnPath()) }
  }, "/src/lib/signin.ts")
  const want = ["/", "/", "/", "/", "/", "/", "/", "/", "/system/roles?x=1#y", "/", "/system/roles?q=1"]
  expect(out.direct).toEqual(want)
  expect(out.viaState).toEqual(want)
  expect(out.nothing).toBe("/")
})
