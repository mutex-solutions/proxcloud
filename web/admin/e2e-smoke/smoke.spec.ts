import { expect, test } from "@playwright/test"

// Opens the production build: a broken bundle (react and react-dom on different versions, a chunk
// that throws at load) passes tsc and vite build and still renders a white page.
test("the built console renders its login page", async ({ page }) => {
  const errors: string[] = []
  page.on("pageerror", (e) => errors.push(e.message))
  await page.goto("/")
  await expect(page.getByRole("button", { name: "Sign in" })).toBeVisible()
  expect(errors).toEqual([])
})

test("provider reference links to peering setup and rollback", async ({ page }) => {
  await page.goto("/docs/reference/service-providers#network-connections")
  const guide = page.getByRole("main")
  const heading = guide.getByRole("heading", { name: "Network connections", exact: true })
  await expect(heading).toHaveAttribute("id", "network-connections")
  await expect(heading).toBeInViewport()
  await expect(guide.getByRole("link", { name: "operator guide" })).toHaveAttribute("href", /cloud-integration\.md#connections-between-networks$/)
  await expect(guide.getByRole("link", { name: "drain every location" })).toHaveAttribute("href", /cloud-integration\.md#going-back-to-an-older-version$/)
})
