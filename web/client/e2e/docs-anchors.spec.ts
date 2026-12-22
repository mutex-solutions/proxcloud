import { expect, test, type Page } from "@playwright/test"
import { sections } from "../src/docs/manifest.ts"
import { headingIds, type Node } from "../src/lib/heading-ids.ts"

// The heading is at the top of the page, below the sticky header and not under it.
async function expectLandedOn(page: Page, name: string) {
  await page.evaluate(async () => { await document.fonts.ready })
  const heading = page.getByRole("heading", { name, exact: true })
  const header = (await page.locator("header").boundingBox())!
  await expect.poll(async () => (await heading.boundingBox())!.y).toBeGreaterThanOrEqual(header.height)
  await expect.poll(async () => (await heading.boundingBox())!.y).toBeLessThan(header.height + 100)
}

test("a guide URL with a fragment opens at its heading", async ({ page }) => {
  await page.goto("/docs/guides/kubernetes#replace-a-node")
  await expectLandedOn(page, "Replace a node")
  await page.goto("/docs/guides/kubernetes#kubernetes-clusters")
  await expectLandedOn(page, "Kubernetes clusters")

  // Another guide from the sidebar still opens at its top.
  await page.getByRole("link", { name: "Networking", exact: true }).click()
  await expect(page.getByRole("heading", { level: 1, name: "Networking" })).toBeVisible()
  await expect.poll(() => page.evaluate(() => window.scrollY)).toBe(0)
})

// Holds the web fonts back until the returned function is called: their arrival rewraps the text above a heading.
async function holdFonts(page: Page) {
  let release = () => {}
  const held = new Promise<void>((resolve) => { release = resolve })
  await page.route(/\.woff2/, async (route) => {
    await held
    await route.continue()
  })
  return release
}

test("fonts that arrive late do not move the heading under the header", async ({ page }) => {
  const release = await holdFonts(page)
  await page.goto("/docs/guides/kubernetes#tls-from-a-secret")
  await expect(page.getByRole("heading", { name: "TLS from a Secret" })).toBeInViewport()
  release()
  await expectLandedOn(page, "TLS from a Secret")
})

test("fonts that arrive late do not pull back a reader who scrolled on", async ({ page }) => {
  const release = await holdFonts(page)
  await page.goto("/docs/guides/kubernetes#tls-from-a-secret")
  await expect(page.getByRole("heading", { name: "TLS from a Secret" })).toBeInViewport()
  await page.evaluate(() => window.scrollTo(0, 300))
  release()
  await page.evaluate(async () => { await document.fonts.ready })
  expect(await page.evaluate(() => window.scrollY)).toBeLessThan(1000)
})

test("a link inside a guide goes to its heading on the same page and on another", async ({ page }) => {
  await page.goto("/docs/guides/kubernetes")
  await page.getByRole("link", { name: "Replace a node" }).click()
  await expect(page).toHaveURL(/\/docs\/guides\/kubernetes#replace-a-node$/)
  await expectLandedOn(page, "Replace a node")

  await page.goto("/docs/guides/load-balancers")
  await page.getByRole("link", { name: "TLS from a Secret" }).click()
  await expect(page).toHaveURL(/\/docs\/guides\/kubernetes#tls-from-a-secret$/)
  await expectLandedOn(page, "TLS from a Secret")
})

test("every fragment link in the guides has a heading to land on", async ({ page }) => {
  const ids = new Map<string, string[]>()
  const links: Array<{ from: string; path: string; id: string }> = []
  for (const { slug } of sections.flatMap((s) => s.pages)) {
    const from = `/docs/${slug}`
    await page.goto(from)
    await expect(page.locator("main h1")).toBeVisible()
    ids.set(from, await page.locator("main :is(h1, h2, h3, h4, h5, h6)[id]").evaluateAll((els) => els.map((el) => el.id)))
    const hrefs = await page.locator('main a[href*="#"]').evaluateAll((els) => els.map((el) => (el as HTMLAnchorElement).href))
    for (const href of hrefs) {
      const url = new URL(href)
      if (url.origin === new URL(page.url()).origin) links.push({ from, path: url.pathname, id: url.hash.slice(1) })
    }
  }
  expect(links.length).toBeGreaterThan(0)
  const broken = links.filter((l) => !ids.get(l.path)?.includes(l.id)).map((l) => `${l.from} -> ${l.path}#${l.id}`)
  expect(broken, `${broken.length} of ${links.length} fragment links are broken`).toEqual([])
})

test("heading ids follow GitHub's rule, repeated headings included", () => {
  const heading = (...children: Node[]): Node => ({ type: "element", tagName: "h2", children })
  const words = (value: string): Node => ({ type: "text", value })
  const headings: Node[] = [
    heading(words("Step 1 — What you'll need")),
    heading(words("The "), { type: "element", tagName: "code", children: [words("node_setup")] }, words(" row")),
    heading(words("Limits")),
    { type: "element", tagName: "p", children: [words("Limits")] },
    heading(words("Limits")),
    heading(words("Limits 1")),
    heading(words("Limits")),
  ]
  headingIds()({ type: "root", children: headings })
  expect(headings.map((n) => n.properties?.id)).toEqual([
    "step-1--what-youll-need", "the-node_setup-row", "limits", undefined, "limits-1", "limits-1-1", "limits-2",
  ])
})
