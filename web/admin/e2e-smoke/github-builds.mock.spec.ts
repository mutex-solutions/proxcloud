import { expect, test } from "@playwright/test"
import { calls } from "../e2e/mock-calls.ts"

test("GitHub return registers once; build consent round-trips and a failed Apply is retryable", async ({ page }) => {
  await page.goto("/dashboard?mock-platform=functionsready")
  await expect(page.getByRole("link", { name: "Managed services", exact: true })).toBeVisible()
  const { installation, bom } = await page.evaluate(async () => {
    const routerPath = "/src/mocks/router.ts"
    const { dispatch } = await import(/* @vite-ignore */ routerPath)
    const [list, release] = await Promise.all([dispatch("/admin/platform/installations", {}), dispatch("/admin/platform/bom", {})])
    return { installation: list.data[0], bom: release.data }
  })
  bom.images = { functionFetch: "example.test/function-fetch@sha256:" + "0".repeat(64), sandboxImport: "example.test/import",
    buildpacksBuilder: "example.test/builder@sha256:" + "1".repeat(64), buildpacksRun: "example.test/run@sha256:" + "2".repeat(64) }
  bom.components.find((c: { feature?: string }) => c.feature === "sandbox").chart.version = "0.3.1"
  installation.spec.sandbox.functions.builds = { enabled: false, acknowledgeSharedNode: false, registryMirrors: ["mirror.example.test"] }
  installation.spec.sandbox.templates = { builds: { enabled: true } }
  installation.spec.registry = { enabled: true, host: "registry.example.test", address: "10.90.0.145", sizeGiB: 200, defaultQuotaGiB: 10, tls: { mode: "acme-dns-cloudflare", acmeEmail: "ops@example.test" } }
  const site = `/admin/platform/installations/${installation.id}`
  const finish = `${site}/github-builds/manifest/return`
  const runs = `${site}/runs`
  const settings = { installation, bom, site, finish, runs }
  // Install request capture before the callback effect. Delegate unrelated reads to the ordinary mock API.
  await page.route(/\/src\/mocks\/index\.ts$/, (route) => route.fulfill({ contentType: "text/javascript", body: `
    import "/src/mocks/index.ts?original";
    import { dispatch } from "/src/mocks/router.ts";
    import { ApiError, setMockHandler } from "/src/lib/api.ts";
    const { installation, bom, site, finish, runs } = ${JSON.stringify(settings)};
    const app = { id: "github-app-builds", config: { purpose: "builds", slug: "example-builds" } };
    let registered = false, attempts = 0;
    window.__calls = [];
    export function enableMocks() {
      setMockHandler(async (path, opts) => {
        const method = opts.method ?? "GET";
        window.__calls.push({ method, path, body: opts.body });
        if (path === finish && method === "POST") {
          if (registered) throw new ApiError(400, 400, "Callback reused");
          registered = true;
          return { data: app };
        }
        if (path === "/admin/integrations/type/GitHubApp") return { data: registered ? [app] : [] };
        if (path.startsWith("/admin/platform/bom")) return { data: bom };
        if (path === "/admin/platform/installations") return { data: [structuredClone(installation)] };
        if (path === site && method === "PUT") {
          Object.assign(installation, { spec: opts.body.spec, rev: installation.rev + 1 });
          return { data: structuredClone(installation) };
        }
        if (path.startsWith(site + "?live=")) return { data: installation };
        if (path === site + "/plan") return { data: { target: installation.status.bom, installed: installation.status.bom, changes: [] } };
        if (path === runs && method === "POST") {
          if (++attempts === 1) throw new ApiError(502, 502, "Fixture Apply failed");
          return { data: { runId: "fixture-retry" } };
        }
        return dispatch(path, opts);
      });
    }
  ` }))
  await page.goto(`/github/builds/callback?${new URLSearchParams({ installation: installation.id, location: installation.serviceId, code: "fixture-code", state: "fixture-state" })}`)
  await expect(page).toHaveURL(new RegExp(`/platform\\?location=${installation.serviceId}$`))
  await expect(page.getByText("Builds App registered: example-builds.")).toBeVisible()
  const check = page.getByRole("checkbox", { name: /I accept this risk and allow GitHub builds/ })
  const mirrors = page.getByLabel("Registry mirrors (optional)")
  const save = page.getByRole("button", { name: "Save settings", exact: true })
  const apply = page.getByRole("button", { name: "Apply this release", exact: true })
  await expect(check).not.toBeChecked()
  await expect(mirrors).toHaveValue("mirror.example.test")
  expect(await calls(page, "POST", runs)).toHaveLength(0)
  const buildpacks = page.getByRole("checkbox", { name: /Allow Buildpacks/ })
  await expect(buildpacks).toHaveCount(0)
  await check.check()
  await expect(buildpacks).not.toBeChecked()
  await buildpacks.check()
  await mirrors.clear()
  await save.click()
  await expect.poll(async () => (await calls(page, "PUT", site)).map(({ body }) => body.spec.sandbox.functions.builds))
    .toEqual([{ enabled: true, acknowledgeSharedNode: true, registryMirrors: [], buildpacks: true }])
  await expect(buildpacks).toBeChecked()
  await apply.click()
  await expect(page.getByText("Fixture Apply failed")).toBeVisible()
  await expect(page.getByText("Builds App registered: example-builds.")).toBeVisible()
  await apply.click()
  await expect.poll(async () => (await calls(page, "POST", runs)).length).toBe(2)
  await check.uncheck()
  await save.click()
  await expect.poll(async () => (await calls(page, "PUT", site)).length).toBe(2)
  const writes = await calls(page, "PUT", site)
  expect(writes[1].body.spec.sandbox.functions).toMatchObject({ enabled: true, builds: { enabled: false, acknowledgeSharedNode: false, registryMirrors: [] } })
  expect(writes[1].body.spec.sandbox.functions.builds.buildpacks).toBeUndefined()
  expect(writes.map(({ body }) => body.spec.sandbox.templates.builds.enabled)).toEqual([true, true])
  expect((await calls(page, "POST", finish)).map(({ body }) => body)).toEqual([{ code: "fixture-code", state: "fixture-state" }])
  expect(await calls(page, "POST", "/admin/integrations")).toHaveLength(0)
  await expect(page.getByText(/fixture-code|fixture-state|clientSecret|privateKey/)).toHaveCount(0)
})
