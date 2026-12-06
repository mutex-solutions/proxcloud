import { expect, test, type Page } from "@playwright/test"

// The console posts /user at each sign-in: that is when the API reads the account's sign-in methods and
// logs a newly attached one. The init is keyed by the sign-in's session, so a reload does not post again
// and a later sign-in in the same tab does.
const userInits = (page: Page) =>
  page.evaluate(() => ((globalThis as { __mockCalls?: string[] }).__mockCalls ?? []).filter((c) => c === "POST /user").length)

test("the user init runs at each sign-in, not at each reload", async ({ page }) => {
  await page.goto("/p/prj-aurora/account")
  await expect.poll(() => userInits(page)).toBe(1)
  await expect.poll(() => page.evaluate(() => sessionStorage.getItem("proxcloud.userInit"))).toBe("mock-user-0001:mock-session")

  await page.reload()
  await expect(page.getByText("Sign-in methods")).toBeVisible()
  expect(await userInits(page)).toBe(0)

  // This tab was signed in before, in another session.
  await page.evaluate(() => sessionStorage.setItem("proxcloud.userInit", "mock-user-0001:earlier-session"))
  await page.reload()
  await expect.poll(() => userInits(page)).toBe(1)
})
