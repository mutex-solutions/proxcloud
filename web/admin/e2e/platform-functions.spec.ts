// Functions in the operator console, against the mock API (src/mocks/handlers/platform.ts): the Functions tick under
// Sandboxes in the install settings, the Functions group and the function gates of the sandbox provider, and a
// project's function quota, and the public function address (preset functionsedge). Presets: functions (nothing saved, the BOM pins sandbox chart 0.2.0), functionsready (a
// shared group with the function side built, functions off on the provider), functionson (on, and a project attached).
// Under every other preset the BOM pins chart 0.1.0, as the BOM of 0.12.0 does: nothing of functions is on
// any page and nothing of them is sent. The first tests are the forms' own rules, called in the page.
import { AxeBuilder } from "@axe-core/playwright"
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "./mock-calls.ts"

async function expectAccessible(page: Page) {
  await expect(page.locator("[data-sonner-toast]")).toHaveCount(0, { timeout: 10_000 })
  const results = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"])
    .analyze()
  expect(results.violations.map((v) => ({ id: v.id, nodes: v.nodes.slice(0, 5).map((n) => n.target.join(" ")) }))).toEqual([])
}

async function open(page: Page, preset = "") {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await page.goto(`/platform${preset ? `?mock-platform=${preset}` : ""}`)
  await expect(page.getByRole("heading", { name: "Managed services", exact: true })).toBeVisible()
}

const fill = (page: Page, label: string, value: string) => page.getByLabel(label, { exact: true }).fill(value)

// The settings of a new installation with a sandbox group of the placement asked for, everything valid.
async function fillSettings(page: Page, placement: "shared" | "separate") {
  await fill(page, "Name", "lab")
  for (const g of ["system", "kamaji", "dbaas"]) await page.getByRole("checkbox", { name: `Group ${g}: node pve1` }).check()
  for (const [label, value] of [
    ["Bridge", "vmbr1"], ["Network", "10.90.0.0/24"], ["Gateway", "10.90.0.1"], ["DNS servers", "10.90.0.1"], ["API address", "10.90.0.10"],
    ["Node range", "10.90.0.20-10.90.0.60"], ["Load balancer range", "10.90.0.100-10.90.0.150"], ["Proxmox API URL", "https://10.90.0.2:8006"],
    ["Seed node", "pve1"], ["Seed address", "10.90.0.5"], ["Seed API sources", "192.0.2.10/32"], ["Control plane node", "pve1"], ["Boot store", "local-zfs"],
  ]) await fill(page, label, value)
  await page.getByRole("radio", { name: placement === "shared" ? /^Shared node group\./ : /^Separate sandbox cluster\./ }).check()
  await page.getByRole("checkbox", { name: "Group sandbox: node pve1" }).check()
  if (placement === "separate") await page.getByRole("checkbox", { name: "Group sandbox-system: node pve1" }).check()
  await fill(page, "Sandbox range", "10.90.0.64/28")
  await fill(page, "Proxy address", placement === "shared" ? "10.90.0.140" : "10.90.0.90")
  await fill(page, "Sandbox domain", "sbx.example.org")
}

const save = (page: Page) => page.getByRole("button", { name: /^Save (draft|settings)$/ }).click()
const adds = (page: Page) => page.getByRole("note", { name: "What functions add" })
const tick = (page: Page) => page.getByRole("checkbox", { name: /^Functions: I have read this/ })
const MODEL = "/src/pages/platform/model.ts", PROVIDER = "/src/pages/system/sandboxForm.ts"

// ── The forms' rules ──────────────────────────────────────────────────────────

test("provider form: the functions block is refused for each reason the API would make functions unavailable", async ({ page }) => {
  await open(page)
  const cases: Array<[Record<string, unknown>, string]> = [
    [{}, ""], // every number empty: the API's defaults
    [{ fnIdleSeconds: "0", fnMaxInstances: "0" }, ""], // 0 is the default too
    [{ fnMinIdleSeconds: "59" }, "Shortest idle time a function may set (s): at least 60."],
    [{ fnIdleSeconds: "30" }, "The default idle time must be between the shortest and the longest idle time."],
    [{ fnIdleSeconds: "4000" }, "The default idle time must be between the shortest and the longest idle time."],
    [{ fnIdleSeconds: "4000", fnMaxIdleSeconds: "7200" }, ""],
    [{ fnMaxCpuMillis: "249" }, "Max CPU per instance (millicores): at least 250."],
    [{ fnMaxMemoryMi: "255" }, "Max memory per instance (Mi): at least 256."],
    [{ fnMaxInstances: "100" }, ""],
    [{ fnMaxInstances: "101" }, "Most instances a function may scale to: at most 100."],
    [{ fnMaxFunctions: "1.5" }, "Functions per project, whatever its quota: a whole number, or empty for the default."],
    [{ fnQuotaVcpus: "-1" }, "vCPU: a whole number, or empty for the default."],
    [{ domain: "" }, "Functions need the sandbox domain: every function is served at <name>-<6 hex>.<sandbox domain>."],
    [{ domain: "Sbx.example.org" }, "Functions need the sandbox domain: every function is served at <name>-<6 hex>.<sandbox domain>."],
    // A block that is off is not checked by the API, so the form saves it: only a number must be a number.
    [{ fnEnabled: false, fnMinIdleSeconds: "5", domain: "" }, ""],
    [{ fnEnabled: false, fnMinIdleSeconds: "x" }, "Shortest idle time a function may set (s): a whole number, or empty for the default."],
  ]
  const got = await page.evaluate(async ([path, cs]) => {
    const m = await import(/* @vite-ignore */ path as string)
    const valid = { ...m.emptySandboxForm, name: "sbx", region: "az1", proxmoxServiceId: "svc-proxmox-01", kubeconfig: "k", templates: "base=img 1 1", domain: "sbx.example.org", fnEnabled: true }
    return (cs as Array<[Record<string, unknown>, string]>).map(([over]) => {
      const f = { ...valid, ...over }
      return [m.functionsFormError(f), m.sandboxFormValid(f)]
    })
  }, [PROVIDER, cases] as const)
  cases.forEach(([over, want], i) => {
    expect(got[i][0], JSON.stringify(over)).toBe(want)
    expect(got[i][1], `Save is offered only without an error: ${JSON.stringify(over)}`).toBe(want === "")
  })
})

test("provider form: no functions key unless one is stored or the form names one, and stored keys the form does not show stay", async ({ page }) => {
  await open(page)
  const got = await page.evaluate(async (path) => {
    const m = await import(/* @vite-ignore */ path)
    const svc = (functions?: unknown) => ({ name: "sbx", status: "DISABLED", config: { region: "az1", platformInstallationId: "pi-1", sandbox: { domain: "sbx.example.org", ...(functions ? { functions } : {}) } } })
    const block = (f: unknown) => m.sandboxConfigBlocks(f).sandbox.functions
    const untouched = m.sandboxFormFromService(svc())
    const stored = m.sandboxFormFromService(svc({ enabled: true, minInstances: 1, maxMinInstances: 1, idleSeconds: 120, maxInstances: 3, projectQuota: { functions: 10, vcpus: 4 }, somethingLater: "kept" }))
    return {
      untouchedHasKey: "functions" in m.sandboxConfigBlocks(untouched).sandbox,
      emptyHasKey: "functions" in m.sandboxConfigBlocks(m.emptySandboxForm).sandbox,
      installationId: untouched.installationId,
      switchedOn: block({ ...untouched, fnEnabled: true, fnMaxMinInstances: "1", fnMaxInstances: "8", fnQuotaRamMb: "4096" }),
      storedForm: [stored.fnEnabled, stored.fnMinInstances, stored.fnMaxMinInstances, stored.fnIdleSeconds, stored.fnMaxInstances, stored.fnMaxCpuMillis, stored.fnQuotaFunctions, stored.fnQuotaVcpus, stored.fnQuotaRamMb],
      storedBack: block(stored),
      storedCleared: block({ ...stored, fnEnabled: false, fnMinInstances: "0", fnIdleSeconds: "", fnQuotaFunctions: "", fnQuotaVcpus: "" }),
    }
  }, PROVIDER)
  expect(got.untouchedHasKey, "a provider without functions is saved as before").toBe(false)
  expect(got.emptyHasKey, "a new provider is created as before").toBe(false)
  expect(got.installationId).toBe("pi-1")
  expect(got.switchedOn).toEqual({ enabled: true, minInstances: 0, maxMinInstances: 1, maxInstances: 8, projectQuota: { ramMb: 4096 } })
  expect(got.storedForm).toEqual([true, "1", "1", "120", "3", "", "10", "4", ""])
  expect(got.storedBack).toEqual({ enabled: true, minInstances: 1, maxMinInstances: 1, idleSeconds: 120, maxInstances: 3, projectQuota: { functions: 10, vcpus: 4 }, somethingLater: "kept" })
  // Off is sent as off, an emptied number leaves the block (the API's default), an emptied quota leaves it whole.
  expect(got.storedCleared).toEqual({ enabled: false, minInstances: 0, maxMinInstances: 1, maxInstances: 3, somethingLater: "kept" })
})

test("install settings: which BOM offers functions, what is sent, and what the form refuses", async ({ page }) => {
  await open(page)
  const got = await page.evaluate(async (path) => {
    const m = await import(/* @vite-ignore */ path)
    const bom = (version?: string) => ({ components: [{ name: "pc-platform", cluster: "seed", chart: { version: "0.1.14" } }, ...(version ? [{ name: "sandbox", cluster: "workload", feature: "sandbox", chart: { version } }] : [])] })
    const sandbox = { ...m.emptyForm.sandbox, placement: "shared", accept: true, machines: { ...m.emptyForm.sandbox.machines, nodes: ["pve1"] }, nodeRange: "10.90.0.64/28", proxyAddress: "10.90.0.140", domain: "sbx.example.org" }
    const form = (functions: Record<string, unknown>) => ({ ...m.emptyForm, prefix: "10.90.0.0/24", metallbRange: "10.90.0.100-10.90.0.150", sandbox: { ...sandbox, functions: { ...sandbox.functions, ...functions } } })
    const sent = (functions: Record<string, unknown>) => m.formToSpec(form(functions)).sandbox
    const refused = (functions: Record<string, unknown>) => m.validate(form({ enabled: true, ...functions })).filter((p: { field: string }) => p.field.startsWith("sbxFn")).map((p: { field: string }) => p.field)
    const pem = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"
    return {
      offers: ["", "0.1.0", "0.1.9", "0.2.0", "v0.2.0", "0.2.0-rc.1", "0.10.0", "1.0.0", "main"].map((v) => [v, m.bomOffersFunctions(bom(v || undefined))]),
      three: m.bomBuildsThree(bom()),
      untouched: "functions" in sent({}),
      on: sent({ enabled: true, portalURL: " https://cloud.example.org ", portalCA: `\n${pem}\n` }).functions,
      onNoCA: sent({ enabled: true, portalURL: "https://cloud.example.org" }).functions,
      storedOff: sent({ enabled: false, stored: true, portalURL: "https://cloud.example.org" }).functions,
      readBack: [undefined, { enabled: false }, { enabled: true, portalURL: "https://p.example", portalCA: pem }].map((functions) =>
        m.specToForm("lab", { sandbox: { placement: "shared", ...(functions ? { functions } : {}) } }).sandbox.functions),
      offIsNotChecked: m.validate(form({ enabled: false, portalURL: "nonsense" })).some((p: { field: string }) => p.field.startsWith("sbxFn")),
      urls: ["https://cloud.example.org", "https://cloud.example.org/", "https://10.90.0.2:8443", "", "https://cloud.example.org/api", "cloud.example.org", "http://cloud.example.org", "https://cloud.example.org?x=1", "https://cloud.example.org/?", "https://cloud.example.org#x", "https://user:pw@cloud.example.org"]
        .map((portalURL) => [portalURL, refused({ portalURL })]),
      cas: ["", pem, `${pem}\n${pem}`, "MIIB", "-----BEGIN PRIVATE KEY-----\nMIIB\n-----END PRIVATE KEY-----"].map((portalCA) => refused({ portalURL: "https://cloud.example.org", portalCA })),
      separate: m.validate({ ...form({ enabled: true }), sandbox: { ...form({ enabled: true }).sandbox, placement: "separate" } }).filter((p: { field: string }) => p.field === "sbxFunctions").map((p: { message: string }) => p.message),
      separateOff: m.validate({ ...form({}), sandbox: { ...form({}).sandbox, placement: "separate" } }).some((p: { field: string }) => p.field === "sbxFunctions"),
      shared: m.FUNCTIONS_GIVE_UP, pem,
    }
  }, MODEL)
  // The first chart with the function objects is 0.2.0; the BOM pins 0.2.2 from 0.13.0.
  expect(got.offers).toEqual([["", false], ["0.1.0", false], ["0.1.9", false], ["0.2.0", true], ["v0.2.0", true], ["0.2.0-rc.1", true], ["0.10.0", true], ["1.0.0", true], ["main", false]])
  expect(got.three, "the cluster chart's own rule is unchanged").toBe(true)
  expect(got.untouched, "no tick and nothing stored: the block is the one of a release without functions").toBe(false)
  expect(got.on).toEqual({ enabled: true, portalURL: "https://cloud.example.org", portalCA: got.pem })
  expect(got.onNoCA).toEqual({ enabled: true, portalURL: "https://cloud.example.org" })
  expect(got.storedOff, "a stored block is switched off in words: a spec without it would keep it on").toEqual({ enabled: false })
  expect(got.readBack).toEqual([
    { enabled: false, portalURL: "", portalCA: "", stored: false },
    { enabled: false, portalURL: "", portalCA: "", stored: true },
    { enabled: true, portalURL: "https://p.example", portalCA: got.pem, stored: true },
  ])
  expect(got.offIsNotChecked).toBe(false)
  // platformlife.parsePortal: empty is filled in by the save (PROXCLOUD_SELF_API_BASE_URL), a path is taken, and a
  // login, a query or a fragment is not.
  expect(got.urls).toEqual([
    ["https://cloud.example.org", []], ["https://cloud.example.org/", []], ["https://10.90.0.2:8443", []], ["", []], ["https://cloud.example.org/api", []],
    ["cloud.example.org", ["sbxFnUrl"]], ["http://cloud.example.org", ["sbxFnUrl"]], ["https://cloud.example.org?x=1", ["sbxFnUrl"]],
    ["https://cloud.example.org/?", ["sbxFnUrl"]], ["https://cloud.example.org#x", ["sbxFnUrl"]], ["https://user:pw@cloud.example.org", ["sbxFnUrl"]],
  ])
  expect(got.cas).toEqual([[], [], [], ["sbxFnCa"], ["sbxFnCa"]])
  // Functions in shared placement only (owner item A): a tick with separate is refused in the API's terms.
  expect(got.separate).toHaveLength(1)
  expect(got.separate[0]).toContain("this release offers functions with placement shared only")
  expect(got.separateOff, "no tick, no refusal").toBe(false)
  // The three losses the text must name.
  expect(got.shared.join(" ")).toContain("is not encrypted")
  expect(got.shared.join(" ")).toContain("Callers cost the tenant money")
  expect(got.shared.join(" ")).toContain("the registry passwords of every function that runs there")
  expect(got.shared[0]).toContain("On a shared node group")
  expect(got.shared[1]).toContain("the platform cluster's etcd")
})

// ── The install settings ──────────────────────────────────────────────────────

test("a BOM that pins sandbox chart 0.1.0 offers nothing of functions, on any page", async ({ page }) => {
  for (const preset of ["sandboxes", "sandboxready"]) {
    await open(page, preset)
    if (preset === "sandboxes") await page.getByRole("radio", { name: /^Shared node group\./ }).check()
    await expect(page.getByRole("note", { name: "What a shared node group gives up" })).toBeVisible()
    await expect(adds(page)).toHaveCount(0)
    await expect(tick(page)).toHaveCount(0)
    await expect(page.getByLabel("Portal URL (optional)", { exact: true })).toHaveCount(0)
  }
  // The sandbox provider such a platform built: no Functions group, no function gate, and a save without the key.
  await page.goto("/system/cloud-providers/svc-sandbox-01?mock-platform=sandboxready")
  await expect(page.getByLabel("Sandbox domain", { exact: true })).toHaveValue("sbx.example.org")
  await recordCalls(page)
  await expect(page.getByRole("group", { name: "Functions" })).toHaveCount(0)
  await page.getByRole("button", { name: "Check release gates" }).click()
  await expect(page.getByRole("list", { name: "Release gates" }).getByRole("listitem")).toHaveCount(4)
  await expect(page.getByRole("list", { name: "Function gates" })).toHaveCount(0)
  await page.getByRole("button", { name: "Save", exact: true }).click()
  await expect.poll(() => calls(page, "PUT", "/admin/service/svc-sandbox-01")).toHaveLength(1)
  expect("functions" in (await calls(page, "PUT", "/admin/service/svc-sandbox-01"))[0].body.config.sandbox).toBe(false)
  // And a project: no function quota.
  await page.goto("/clients/projects/prj-0001?tab=quota&mock-platform=sandboxready")
  await expect(page.getByRole("heading", { name: "Resource quota" })).toBeVisible()
  await expect(page.getByRole("heading", { name: "Function quota" })).toHaveCount(0)
})

test("shared: what functions add is on the page in full before the tick, and the tick sends the portal URL and CA", async ({ page }) => {
  await open(page, "functions")
  await recordCalls(page)
  await expect(adds(page), "nothing of functions while sandboxes are off").toHaveCount(0)
  await fillSettings(page, "shared")

  // Every loss is text on the page while the tick is still off, and it comes before the tick in the reading order.
  const note = adds(page)
  await expect(tick(page)).not.toBeChecked()
  await expect(note.getByRole("listitem")).toHaveCount(5)
  await expect(note).toContainText("On a shared node group, code that escapes a sandbox or a function (a gVisor escape) also reads the secrets of other tenants' functions")
  await expect(note).toContainText("a plain Kubernetes Secret in the platform cluster's etcd, and this release sets up no encryption for it")
  await expect(note).toContainText("anyone who reaches the proxy address keeps a function awake")
  await expect(note).toContainText("the tenant is billed for every minute")
  await expect(note).toContainText("What it adds to what a shared node group gives up")
  expect(await page.evaluate(() => {
    const items = [...document.querySelectorAll('[aria-label="What functions add"] li')]
    const box = document.getElementById("sbxFunctions")!
    return items.length > 0 && items.every((li) => !!(li.compareDocumentPosition(box) & Node.DOCUMENT_POSITION_FOLLOWING))
  }), "every line of the text precedes the tick").toBe(true)
  // The text on what a shared group gives up for sandboxes stays, with its own tick.
  await expect(page.getByRole("note", { name: "What a shared node group gives up" }).getByRole("listitem")).toHaveCount(7)
  await expect(page.getByLabel("Portal URL (optional)", { exact: true }), "no field of functions before the tick").toHaveCount(0)
  await expectAccessible(page)

  await tick(page).check()
  await fill(page, "Portal URL (optional)", "http://cloud.example.org/api?x=1")
  await fill(page, "Portal CA (PEM, optional)", "not a certificate")
  await page.getByRole("checkbox", { name: /^I have read this, and sandboxes/ }).check()
  await save(page)
  await expect(page.getByText("Portal URL: the https:// address sandbox-proxy reaches this ProxCloud at").first()).toBeVisible()
  await expect(page.getByText("empty takes this API's own address").first()).toBeVisible()
  await expect(page.getByText("Portal CA: one or more PEM certificates").first()).toBeVisible()
  await expect(page.getByLabel("Portal URL (optional)", { exact: true })).toHaveAttribute("aria-invalid", "true")
  await expect(page.getByLabel("Portal CA (PEM, optional)", { exact: true })).toHaveAttribute("aria-invalid", "true")
  expect(await calls(page, "POST", "/admin/platform/installations")).toHaveLength(0)
  await expectAccessible(page)

  const pem = "-----BEGIN CERTIFICATE-----\nMIIBmockPortalCA\n-----END CERTIFICATE-----"
  await fill(page, "Portal URL (optional)", "https://cloud.example.org")
  await fill(page, "Portal CA (PEM, optional)", pem)
  await save(page)
  await expect(page.getByText("Settings saved")).toBeVisible()
  const [created] = await calls(page, "POST", "/admin/platform/installations")
  expect(created.body.spec.sandbox).toEqual({
    placement: "shared", nodes: ["pve1"], count: 1, cores: 4, memoryMiB: 8192, diskGiB: 40,
    nodeRange: "10.90.0.64/28", proxyAddress: "10.90.0.140", domain: "sbx.example.org", tls: { mode: "selfsigned" },
    functions: { enabled: true, portalURL: "https://cloud.example.org", portalCA: pem },
  })
  // What is stored reads back ticked, with its fields.
  await expect(tick(page)).toBeChecked()
  await expect(page.getByLabel("Portal URL (optional)", { exact: true })).toHaveValue("https://cloud.example.org")
})

test("separate: no tick, the refusal in its place, and a tick made under shared does not carry to separate", async ({ page }) => {
  await open(page, "functions")
  await recordCalls(page)
  await fillSettings(page, "shared")
  await tick(page).check()
  await expect(page.getByLabel("Portal URL (optional)", { exact: true })).toBeVisible()

  // Separate: the page says why functions are not offered there, and has no tick and no field of functions.
  await page.getByRole("radio", { name: /^Separate sandbox cluster\./ }).check()
  await page.getByRole("checkbox", { name: "Group sandbox-system: node pve1" }).check()
  await fill(page, "Proxy address", "10.90.0.90")
  const note = adds(page)
  await expect(note).toContainText("this release offers functions with placement shared only")
  await expect(note.getByRole("listitem")).toHaveCount(0)
  await expect(tick(page)).toHaveCount(0)
  await expect(page.getByLabel("Portal URL (optional)", { exact: true })).toHaveCount(0)
  await expectAccessible(page)

  // Back to shared: the tick made there was cleared by the move, and nothing of functions is sent.
  await page.getByRole("radio", { name: /^Shared node group\./ }).check()
  await expect(tick(page)).not.toBeChecked()
  await page.getByRole("radio", { name: /^Separate sandbox cluster\./ }).check()
  await save(page)
  await expect(page.getByText("Settings saved")).toBeVisible()
  const [created] = await calls(page, "POST", "/admin/platform/installations")
  expect("functions" in created.body.spec.sandbox, "an unticked box on a new installation sends no functions key").toBe(false)
})

test("the save fills in this API's address for an empty portal URL, and the mock API refuses separate with the tick", async ({ page }) => {
  await open(page, "functions")
  await recordCalls(page)
  await fillSettings(page, "shared")
  await tick(page).check()
  await page.getByRole("checkbox", { name: /^I have read this, and sandboxes/ }).check()
  await save(page)
  await expect(page.getByText("Settings saved")).toBeVisible()
  // The form sent the field empty (the form rules above), and what the API stored reads back.
  await expect(page.getByLabel("Portal URL (optional)", { exact: true }), "what the API stored reads back").toHaveValue("https://cloud.example.org")
  // The API's own refusal, for a body the form would not send.
  const refused = await page.evaluate(async () => {
    const { apiFetch } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const list = await apiFetch("/admin/platform/installations") as Array<{ id: string; name: string; rev: number; spec: Record<string, any> }>
    const in_ = list[0]
    const spec = { ...in_.spec, sandbox: { ...in_.spec.sandbox, placement: "separate", functions: { enabled: true } } }
    try { await apiFetch(`/admin/platform/installations/${in_.id}`, { method: "PUT", body: { name: in_.name, rev: in_.rev, spec } }); return "" } catch (e) { return String((e as Error).message ?? e) + JSON.stringify((e as { details?: unknown }).details ?? "") }
  })
  expect(refused).toContain("this release offers functions with placement shared only")
})

test("a preset that sets the placement clears the Functions tick", async ({ page }) => {
  await open(page, "functions")
  await fill(page, "Seed node", "pve1")
  await page.getByRole("radio", { name: /^Shared node group\./ }).check()
  await tick(page).check()
  await page.getByRole("radio", { name: /^Homelab/ }).check()
  await expect(page.getByRole("radio", { name: /^Shared node group\./ })).toBeChecked()
  await expect(adds(page)).toContainText("On a shared node group")
  await expect(tick(page)).not.toBeChecked()
})

test("built: the tick stays through Off and back, taking it away is refused while a function exists, and sandboxes off is accepted", async ({ page }) => {
  await open(page, "functionsready")
  await recordCalls(page)
  await expect(tick(page)).toBeChecked()
  await expect(page.getByLabel("Portal URL (optional)", { exact: true })).toHaveValue("https://cloud.example.org")
  await expect(page.locator("#sbxFunctions-hint")).toContainText("Sandboxes can be switched off with the tick set")
  const refused = page.getByRole("alert").filter({ hasText: "The settings were not saved" })

  // Off, then back: the text is the same one, and a cleared tick would be saved as "functions off".
  await page.getByRole("radio", { name: /^Off\./ }).check()
  await expect(adds(page)).toHaveCount(0)
  await page.getByRole("radio", { name: /^Shared node group\./ }).check()
  await page.getByRole("checkbox", { name: /^I have read this, and sandboxes/ }).check()
  await expect(tick(page)).toBeChecked()

  await tick(page).uncheck()
  await save(page)
  await expect(refused).toContainText("The sandbox provider still holds functions")
  const puts = await calls(page, "PUT", /\/admin\/platform\/installations\/pi-/)
  expect(puts.at(-1)!.body.spec.sandbox.functions, "off is sent in words, not by leaving the block out").toEqual({ enabled: false })
  expect(puts.at(-1)!.body.spec.sandbox.placement).toBe("shared")

  // Sandboxes off with the tick set (P-D4): accepted while the provider is disabled; the run ends the functions.
  await tick(page).check()
  await page.getByRole("radio", { name: /^Off\./ }).check()
  await save(page)
  await expect(page.getByText("Settings saved")).toBeVisible()
  expect((await calls(page, "PUT", /\/admin\/platform\/installations\/pi-/)).at(-1)!.body.spec.sandbox).toEqual({ placement: "off" })
})

test("built with the provider's functions block on: taking the tick away is refused as functions_block_on", async ({ page }) => {
  await open(page, "functionson")
  await tick(page).uncheck()
  await save(page)
  await expect(page.getByRole("alert").filter({ hasText: "The settings were not saved" })).toContainText("The functions block of the sandbox provider is on")
})

test("ready: the function gates are apart from the release gates, and the reduced isolation mark names functions", async ({ page }) => {
  await open(page, "functionsready")
  await recordCalls(page)
  const item = page.getByRole("listitem", { name: "Sandbox provider" })
  await expect(item).toContainText("Reduced isolation: sandboxes and functions run on a shared node group of the platform cluster, and an escape there reads the secrets of other tenants' functions.")

  await item.getByRole("button", { name: "Check the release gates" }).click()
  // The provider's own gates are counted alone: a function gate never keeps the provider from going live.
  await expect(item.getByRole("list", { name: "Release gates" }).getByRole("listitem")).toHaveCount(4)
  await expect(item.getByRole("status").first()).toContainText("1 of 4 gates do not hold")
  const fn = item.getByRole("list", { name: "Function gates" })
  await expect(fn.getByRole("listitem")).toHaveCount(5)
  await expect(fn.getByRole("listitem").filter({ hasText: "A sandbox-proxy replica reported in the last 90 seconds" })).toContainText("no sandbox-proxy replica of this provider has reported")
  await expect(item.getByRole("status", { name: "Functions" })).toContainText("Functions: 1 of 5 do not hold, so functions cannot be switched on yet. This does not keep the provider from going live.")

  await item.getByRole("button", { name: "Check the release gates" }).click()
  await expect(item.getByRole("status").first()).toContainText("Every gate holds. Set the provider live on its page")
  // The price row warns and refuses nothing.
  await expect(fn.getByRole("listitem").filter({ hasText: "Price rule for functions" })).toContainText("functions run and bill nothing")
  await expect(item.getByRole("status", { name: "Functions" })).toContainText("Functions: every gate holds. Switch them on on the provider's page, in the Functions group.")
  expect(await calls(page, "PUT", /\/admin\/service\//), "the page never switches functions on").toHaveLength(0)
  await expectAccessible(page)
})

test("saved and not applied: the mark and the provider's group follow what a run built, not the saved tick", async ({ page }) => {
  await open(page, "functionssaved")
  await expect(tick(page)).toBeChecked()
  const item = page.getByRole("listitem", { name: "Sandbox provider" })
  await expect(item).toContainText("Reduced isolation: sandboxes run on a shared node group of the platform cluster.")
  await expect(item).not.toContainText("sandboxes and functions")
  await page.goto("/system/cloud-providers/svc-sandbox-01?mock-platform=functionssaved")
  await expect(page.getByLabel("Sandbox domain", { exact: true })).toHaveValue("sbx.example.org")
  // The group would follow the installation's read, which the mock answers at once: give it that moment.
  await page.waitForTimeout(1000)
  await expect(page.getByRole("group", { name: "Functions" })).toHaveCount(0)
})

// ── The public function address ────────────────────────────────────────────────

const edgeBox = (page: Page) => page.getByRole("region", { name: "Public function address" })

test("public address: which BOM offers it, what is sent and read back, and what the form refuses", async ({ page }) => {
  await open(page)
  const got = await page.evaluate(async (path) => {
    const m = await import(/* @vite-ignore */ path)
    const digest = `sha256:${"a".repeat(64)}`
    const offers = (version: string, d?: string) => m.bomOffersPublicEdge({ components: [{ name: "sandbox", cluster: "workload", feature: "sandbox", chart: { version, digest: d } }] })
    const functions = { enabled: true, portalURL: "https://cloud.example.org", builds: { enabled: true, acknowledgeSharedNode: true, registryMirrors: ["mirror.example.org"] } }
    const trip = (fn: unknown) => m.formToSpec(m.specToForm("lab", { sandbox: { placement: "shared", functions: fn } })).sandbox.functions
    const refused = (publicEdge: unknown, more: Record<string, unknown> = {}, system: Record<string, unknown> = { count: "2" }) => m.validate({
      ...m.emptyForm, prefix: "10.90.0.0/24", metallbRange: "10.90.0.100-10.90.0.150", ...more,
      groups: { ...m.emptyForm.groups, system: { ...m.emptyForm.groups.system, ...system } },
      sandbox: { ...m.emptyForm.sandbox, placement: "shared", accept: true, proxyAddress: "10.90.0.140", domain: "sbx.example.org", functions: { ...m.emptyForm.sandbox.functions, enabled: true, publicEdge } },
    }).filter((p: { field: string; message: string }) => p.field.startsWith("sbxFnEdge") || p.message.startsWith("Group system: the public")).map((p: { field: string }) => p.field)
    const ok = { domain: "fn.example.org", address: "10.90.0.141" }
    return {
      offers: [offers("0.3.3", digest), offers("0.3.4", digest), offers("0.4.0", digest), offers("0.3.4"), m.bomOffersPublicEdge(undefined)],
      kept: trip({ ...functions, publicEdge: ok }), without: trip(functions), off: trip({ ...functions, enabled: false, publicEdge: ok }),
      sent: m.formToSpec({ ...m.emptyForm, sandbox: { ...m.emptyForm.sandbox, placement: "shared", functions: { ...m.emptyForm.sandbox.functions, enabled: true, publicEdge: { domain: " FN.example.org ", address: " 10.90.0.141 " } } } }).sandbox.functions,
      functions,
      none: refused(undefined, {}, { count: "1" }), ok: refused(ok),
      partial: [refused({ ...ok, address: "" }), refused({ ...ok, domain: " " })],
      domains: ["*.fn.example.org", "fn", "sbx.example.org", "a.sbx.example.org", "example.org"].map((domain) => refused({ ...ok, domain })),
      addresses: ["203.0.113.10", "10.90.0.20", "nonsense", "10.90.0.140"].map((address) => refused({ ...ok, address })),
      argo: refused(ok, { argoAddress: ok.address }),
      system: [refused(ok, {}, { count: "1" }), refused(ok, {}, { autoscale: true, min: "1", max: "3" }), refused(ok, {}, { autoscale: true, min: "2", max: "3" })],
    }
  }, MODEL)
  expect(got.offers).toEqual([false, true, true, false, false])
  expect(got.kept, "a save that changes nothing keeps the address: a block without it would take it away").toEqual({ ...got.functions, publicEdge: { domain: "fn.example.org", address: "10.90.0.141" } })
  expect(got.without, "no address stored: none is sent").toEqual(got.functions)
  expect("publicEdge" in got.off, "the API refuses the address with functions off").toBe(false)
  expect(got.sent.publicEdge).toEqual({ domain: "fn.example.org", address: "10.90.0.141" })
  expect([got.none, got.ok]).toEqual([[], []])
  expect(got.partial).toEqual([["sbxFnEdgeAddress"], ["sbxFnEdgeDomain"]])
  expect(got.domains).toEqual(Array(5).fill(["sbxFnEdgeDomain"]))
  expect(got.addresses).toEqual(Array(4).fill(["sbxFnEdgeAddress"]))
  expect(got.argo).toEqual(["sbxFnEdgeAddress"])
  expect(got.system).toEqual([["system-count"], ["system-min"], []])
})

test("public address: nothing of it under a sandbox chart without the proxy, and blank fields send nothing", async ({ page }) => {
  await open(page, "functionsready")
  await expect(tick(page)).toBeChecked()
  await expect(edgeBox(page)).toHaveCount(0)

  await open(page, "functionsedge")
  await recordCalls(page)
  await expect(edgeBox(page).getByLabel("Public function domain")).toHaveValue("")
  await expect(edgeBox(page).getByLabel("Internal address (VIP)")).toHaveValue("")
  await expect(edgeBox(page).getByRole("list"), "no steps before there is something to do").toHaveCount(0)
  // Typed and cleared again is as never typed.
  await edgeBox(page).getByLabel("Public function domain").fill("fn.example.org")
  await edgeBox(page).getByLabel("Public function domain").fill("")
  await save(page)
  await expect(page.getByText("Settings saved")).toBeVisible()
  const [put] = await calls(page, "PUT", /\/admin\/platform\/installations\/pi-[0-9a-f]+$/)
  expect(put.body.spec.sandbox.functions).toEqual({ enabled: true, portalURL: "https://cloud.example.org" })
  await tick(page).uncheck()
  await expect(edgeBox(page)).toHaveCount(0)
})

test("public address: save, upload, Check and Apply, then the provider's page has the switch", async ({ page }) => {
  test.setTimeout(90_000)
  await open(page, "functionsedge")
  await recordCalls(page)
  const box = edgeBox(page), domain = box.getByLabel("Public function domain"), address = box.getByLabel("Internal address (VIP)")
  await domain.fill("fn.example.org")
  await save(page)
  await expect(address).toHaveAttribute("aria-invalid", "true")
  await expect(box).toContainText("fill in both the domain and the internal address, or leave both empty")
  expect(await calls(page, "PUT", /./)).toHaveLength(0)
  await address.fill("10.90.0.141")
  const steps = box.getByRole("list", { name: "Before you apply" })
  await expect(steps).toContainText("a wildcard A record *.fn.example.org with the site's Internet (WAN) address. Keep it DNS only")
  await expect(steps).toContainText("forward TCP 443 of the WAN address to 10.90.0.141 and keep the callers' source addresses. Never forward the sandbox proxy address")
  await expect(steps).toContainText("Keep two machines of the group system ready")
  await expect(box).toContainText("Behind NAT this is not the Internet address in your DNS")
  const cert = box.getByRole("group", { name: "Public wildcard certificate" })
  await expect(cert, "no upload before the domain is saved").toHaveCount(0)
  await save(page)
  await expect(page.getByText("Settings saved")).toBeVisible()
  const [put] = await calls(page, "PUT", /\/admin\/platform\/installations\/pi-[0-9a-f]+$/)
  expect(put.body.spec.sandbox.functions.publicEdge).toEqual({ domain: "fn.example.org", address: "10.90.0.141" })

  // Check says what is missing and where it is.
  const todo = page.getByRole("list", { name: "What to do" }).getByRole("listitem").filter({ hasText: "functions-public" })
  await page.getByRole("button", { name: "Check", exact: true }).click()
  await expect(todo).toContainText("store the wildcard certificate under Public function address in step 1")

  // A refused upload says why, without the key. Refused or stored, both fields are emptied; the page shows only what the certificate says.
  const key = "-----BEGIN PRIVATE KEY-----\nc2VjcmV0LWVkZ2Uta2V5\n-----END PRIVATE KEY-----\n"
  await cert.getByLabel("Certificate chain (PEM)").fill("nonsense")
  await cert.getByLabel("Private key (PEM, no passphrase)").fill(key)
  await cert.getByRole("button", { name: "Store the certificate" }).click()
  await expect(cert.getByRole("alert")).toContainText("The certificate is not PEM text")
  await expect(cert.getByRole("alert")).not.toContainText("c2VjcmV0")
  await expect(cert.getByLabel("Certificate chain (PEM)")).toHaveValue("")
  await expect(cert.getByLabel("Private key (PEM, no passphrase)")).toHaveValue("")
  await expect(cert.getByRole("button", { name: "Store the certificate" })).toBeDisabled()
  await cert.getByLabel("Private key (PEM, no passphrase)").fill(key)
  await cert.getByLabel("Certificate chain (PEM)").fill("-----BEGIN CERTIFICATE-----\nMIIBZWRnZQ==\n-----END CERTIFICATE-----\n")
  await cert.getByRole("button", { name: "Store the certificate" }).click()
  await expect(cert.getByLabel("Stored certificate")).toContainText("*.fn.example.org")
  await expect(cert.getByLabel("Stored certificate")).toContainText("Fingerprint 9f2c41d07be35a8e")
  await expect(cert.getByLabel("Certificate chain (PEM)")).toHaveValue("")
  await expect(cert.getByLabel("Private key (PEM, no passphrase)")).toHaveValue("")
  expect((await calls(page, "PUT", /\/certificates\/functions-public$/)).at(-1)!.body.privateKey).toBe(key)
  expect(await calls(page, "PUT", /\/certificates\/sandbox$/), "the private proxy keeps its own certificate").toHaveLength(0)
  const kept = await page.evaluate(async () => {
    const values = (s: Storage) => Object.keys(s).map((k) => s.getItem(k)).join()
    const shown = [...document.querySelectorAll("input, textarea")].map((e) => (e as HTMLInputElement).value).join()
    return document.documentElement.outerHTML + shown + values(localStorage) + values(sessionStorage) + location.href
  })
  expect(kept).not.toContain("c2VjcmV0")
  await expect(box).toContainText("ProxCloud does not renew this wildcard. Before it expires, store the new one here, then Check and Apply.")
  await expectAccessible(page)

  await page.getByRole("button", { name: "Check again" }).click()
  await expect(todo).toHaveCount(0)
  await expect(box.getByRole("note")).toHaveCount(0)
  await page.getByRole("button", { name: "Apply this release" }).click()
  const built = box.getByRole("note", { name: "Built public function address" })
  await expect(built).toContainText("A run built *.fn.example.org at 10.90.0.141", { timeout: 40_000 })
  expect(await calls(page, "PUT", /\/admin\/service\//), "the page makes no function public").toHaveLength(0)
  await built.getByRole("link", { name: "the sandbox provider's page" }).click()
  await expect(page.getByRole("switch", { name: "Public function access" })).not.toBeChecked()
  await expect(page.getByRole("group", { name: "Functions" })).toContainText("https://<name>-<6 hex>.fn.example.org")
})

test("public address: an uploaded key leaves the page before the settings are read again, and no mutation keeps it", async ({ page }) => {
  await open(page, "functionsedge")
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    mockPlatform.installations[0].spec.sandbox.functions.publicEdge = { domain: "fn.example.org", address: "10.90.0.141" }
  })
  await navigate(page, "/system/cloud-providers")
  await expect(page.getByRole("heading", { level: 1, name: "Managed services" })).toHaveCount(0)
  await navigate(page, "/platform")
  const cert = edgeBox(page).getByRole("group", { name: "Public wildcard certificate" })
  await expect(cert).toBeVisible()
  // From the first stored upload on, every read waits until the test lets it go.
  await page.evaluate(async () => {
    const { setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    const w = window as unknown as { __held: number; __release: () => void }
    const gate = new Promise<void>((resolve) => { w.__release = resolve })
    let stored = false
    w.__held = 0
    setMockHandler(async (path: string, opts: { method?: string }) => {
      if (stored && (opts.method ?? "GET") === "GET") {
        w.__held++
        await gate
      }
      const answer = await dispatch(path, opts)
      if (opts.method === "PUT" && path.endsWith("/certificates/functions-public")) stored = true
      return answer
    })
  })
  // The app's query client, found from React's root: how many mutations its cache holds.
  const mutations = () => page.evaluate(() => {
    const root = document.getElementById("root") as unknown as Record<string, any>
    const todo = [root[Object.keys(root).find((k) => k.startsWith("__reactContainer$"))!]]
    for (let f = todo.pop(); f; f = todo.pop()) {
      const client = f.memoizedProps?.client
      if (client?.getMutationCache) return client.getMutationCache().getAll().length as number
      todo.push(...[f.sibling, f.child].filter(Boolean))
    }
    throw new Error("no query client found")
  })
  const before = await mutations()
  const chain = cert.getByLabel("Certificate chain (PEM)"), key = cert.getByLabel("Private key (PEM, no passphrase)")
  const pem = "-----BEGIN CERTIFICATE-----\nMIIBZWRnZQ==\n-----END CERTIFICATE-----\n"
  for (const text of ["nonsense", pem]) {
    await chain.fill(text)
    await key.fill("-----BEGIN PRIVATE KEY-----\nc2VjcmV0LWVkZ2Uta2V5\n-----END PRIVATE KEY-----\n")
    await cert.getByRole("button", { name: "Store the certificate" }).click()
    if (text === pem) await expect.poll(() => page.evaluate(() => (window as unknown as { __held: number }).__held)).toBeGreaterThan(0)
    else await expect(cert.getByRole("alert")).toContainText("The certificate is not PEM text")
    await expect(key).toHaveValue("")
    await expect(chain).toHaveValue("")
    expect(await mutations(), "the upload is not in the mutation cache").toBe(before)
  }
  await expect(cert.getByRole("alert")).toHaveCount(0)
  await expect(cert.getByLabel("Stored certificate"), "the settings are still being read").toHaveText("No certificate of yours is stored.")
  await page.evaluate(() => (window as unknown as { __release: () => void }).__release())
  await expect(cert.getByLabel("Stored certificate")).toContainText("*.fn.example.org")
})

test("public address: a change the API refuses while it is in use says what to end first and keeps the draft", async ({ page }) => {
  await open(page, "functionsedge")
  await page.evaluate(async () => {
    const { mockPlatform } = await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)
    const in_ = mockPlatform.installations[0], edge = { domain: "fn.example.org", address: "10.90.0.141" }
    in_.spec.sandbox.functions.publicEdge = edge
    in_.status.sandbox.functions.publicEdge = edge
  })
  const id = await page.evaluate(async () => (await import(/* @vite-ignore */ "/src/mocks/handlers/platform.ts" as string)).mockPlatform.installations[0].id as string)
  await recordCalls(page, { [`PUT /admin/platform/installations/${id}`]: { apiError: { status: 409, message: "Functions of this provider still have custom domains. Remove them and wait until their removal ends",
    details: { code: "public_edge_in_use", problems: ["spec.sandbox.functions.publicEdge"] } } } })
  await navigate(page, "/system/cloud-providers")
  await expect(page.getByRole("heading", { level: 1, name: "Managed services" })).toHaveCount(0)
  await navigate(page, "/platform")
  const box = edgeBox(page)
  await expect(box.getByRole("note")).toContainText("A run built *.fn.example.org at 10.90.0.141")
  await box.getByLabel("Public function domain").fill("")
  await box.getByLabel("Internal address (VIP)").fill("")
  await save(page)
  const refused = page.getByRole("alert").filter({ hasText: "The settings were not saved" })
  await expect(refused).toContainText("Functions of this provider still have custom domains")
  await expect(refused).toContainText("switch Public function access off")
  await expect(refused).not.toContainText("spec.sandbox")
  const puts = await calls(page, "PUT", /\/admin\/platform\/installations\/pi-[0-9a-f]+$/)
  expect(puts.at(-1)!.body.spec.sandbox.functions, "cleared fields take the address away and nothing else").toEqual({ enabled: true, portalURL: "https://cloud.example.org" })
  await expect(box.getByLabel("Public function domain")).toHaveValue("")
  await expect(box.getByRole("note"), "what is built stays on the page").toBeVisible()
})

// ── The sandbox provider ──────────────────────────────────────────────────────

test("provider: the Functions group, its gates, a block the API would not take, and what a save sends", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await page.goto("/system/cloud-providers/svc-sandbox-01?mock-platform=functionsready")
  const group = page.getByRole("group", { name: "Functions" })
  await expect(group).toBeVisible()
  await recordCalls(page)
  const on = group.getByRole("switch", { name: "Offer serverless functions on this cluster" })
  await expect(on).not.toBeChecked()
  await expect(group).toContainText("Reduced isolation: this provider runs on a shared node group, where an escape reads the secrets of other tenants' functions.")
  await expect(group).toContainText("https://<name>-<6 hex>.sbx.example.org")
  await expect(group.getByLabel("Most instances a function may scale to")).toHaveAttribute("placeholder", "5")

  // The gates: the function rows are a list of their own, under the sentence that says what they decide.
  await page.getByRole("button", { name: "Check release gates" }).click()
  await expect(page.getByRole("list", { name: "Release gates" }).getByRole("listitem")).toHaveCount(4)
  const fn = page.getByRole("list", { name: "Function gates" })
  await expect(fn.getByRole("listitem")).toHaveCount(5)
  await expect(page.getByText("is accepted only while these hold. They do not decide whether the provider goes live.")).toBeVisible()
  await expect(fn.getByRole("listitem").filter({ hasText: "A sandbox-proxy replica reported in the last 90 seconds" }).getByLabel("does not hold")).toBeVisible()
  await expect(fn.getByRole("listitem").filter({ hasText: "Price rule for functions" }).getByLabel("warning")).toBeVisible()
  await expect(fn.getByRole("listitem").filter({ hasText: "Job scheduler" }).getByLabel("holds")).toBeVisible()

  // A block the API would store and then refuse to serve is not saved.
  const saveButton = page.getByRole("button", { name: "Save", exact: true })
  await on.check()
  await group.getByLabel("Shortest idle time a function may set (s)").fill("30")
  await expect(group.getByRole("alert")).toHaveText("Shortest idle time a function may set (s): at least 60.")
  await expect(saveButton).toBeDisabled()
  await group.getByLabel("Shortest idle time a function may set (s)").fill("")
  await expect(group.getByRole("alert")).toHaveCount(0)

  // While a gate does not hold the API refuses the switch, in its own words.
  await page.evaluate(async () => {
    const { ApiError, setMockHandler } = await import(/* @vite-ignore */ "/src/lib/api.ts" as string)
    const { dispatch } = await import(/* @vite-ignore */ "/src/mocks/router.ts" as string)
    const w = window as unknown as { __calls: unknown[]; __refuse: boolean }
    w.__refuse = true
    setMockHandler((path: string, opts: { method?: string; body?: unknown }) => {
      w.__calls.push({ method: (opts.method ?? "GET").toUpperCase(), path, body: opts.body })
      if (w.__refuse && opts.method === "PUT") return Promise.reject(new ApiError(409, 409, "Functions cannot be switched on: no sandbox-proxy replica of this provider has reported in the last 90 seconds"))
      return dispatch(path, opts)
    })
  })
  await saveButton.click()
  await expect(page.getByText("Functions cannot be switched on: no sandbox-proxy replica of this provider has reported in the last 90 seconds")).toBeVisible()
  await page.evaluate(() => { (window as unknown as { __refuse: boolean }).__refuse = false })

  await group.getByLabel("Most instances a function may scale to").fill("3")
  await group.getByLabel("Highest minimum a tenant may set").click()
  await page.getByRole("option", { name: "1: a tenant may keep a function always on" }).click()
  await group.getByLabel("Functions", { exact: true }).fill("10")
  await expectAccessible(page)
  await saveButton.click()
  await expect(page.getByText("Saved", { exact: true })).toBeVisible()
  const puts = await calls(page, "PUT", "/admin/service/svc-sandbox-01")
  expect(puts.at(-1)!.body.config.sandbox.functions).toEqual({ enabled: true, minInstances: 0, maxMinInstances: 1, maxInstances: 3, projectQuota: { functions: 10 } })
  expect(puts.at(-1)!.body.secret, "the wake token is the installation's: the form never sends one").toBeUndefined()
})

test("provider: public access is on the page where its address is built, and where it is on without one", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await page.goto("/system/cloud-providers/svc-sandbox-01?mock-platform=functionsready")
  const group = page.getByRole("group", { name: "Functions" })
  await expect(group).toBeVisible()
  const access = group.getByRole("switch", { name: "Public function access" })
  await expect(access, "no address, nothing stored").toHaveCount(0)
  const path = "/admin/service/svc-sandbox-01"
  await recordCalls(page)
  const stored = await page.evaluate(async (p) => (await (await import(/* @vite-ignore */ "/src/lib/api.ts" as string)).apiFetch(p)), path)
  const show = async (functions: unknown) => {
    await page.goto("/system/cloud-providers?mock-platform=functionsready") // a new load: the form starts from what was read first
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible()
    await recordCalls(page, { [`GET ${path}`]: { ...stored, config: { ...stored.config, sandbox: { ...stored.config.sandbox, functions } } } })
    await navigate(page, "/system/cloud-providers/svc-sandbox-01")
    await expect(access).toBeVisible()
  }
  const saved = async () => {
    await page.getByRole("button", { name: "Save", exact: true }).click()
    await expect.poll(async () => (await calls(page, "PUT", path)).length).toBeGreaterThan(0)
    return (await calls(page, "PUT", path)).at(-1)!.body.config.sandbox.functions
  }
  const publicEdge = { domain: "fn.example.net", address: "192.0.2.10" }
  const rest = { enabled: true, minInstances: 0, maxMinInstances: 0 }

  await show({ ...rest, publicEdge, public: { enabled: false, allowedProjects: [], rateLimit: { rps: 5, burst: 10 } } })
  await expect(group).toContainText("https://<name>-<6 hex>.fn.example.net")
  await access.check()
  const projects = group.getByLabel("Projects with public access")
  await projects.fill("*")
  await expect(group.getByRole("alert")).toContainText("There is no entry for every project")
  await expect(page.getByRole("button", { name: "Save", exact: true })).toBeDisabled()
  await projects.fill("prj-0001\nprj-0002\n")
  await expectAccessible(page)
  expect(await saved()).toEqual({ ...rest, publicEdge, public: { enabled: true, allowedProjects: ["prj-0001", "prj-0002"], rateLimit: { rps: 5, burst: 10 } } })

  // Nothing of it changed: nothing of it is written.
  await show({ ...rest, publicEdge })
  expect(await saved()).toEqual({ ...rest, publicEdge })

  await show({ ...rest, public: { enabled: true, allowedProjects: ["prj-0001"] } })
  await expect(group).toContainText("No public address is installed for this provider")
  await expect(projects).toHaveCount(0)
  await access.uncheck()
  expect(await saved()).toEqual({ ...rest, public: { enabled: false, allowedProjects: ["prj-0001"] } })
})

// ── A project's function quota ────────────────────────────────────────────────

test("project: the function quota is a field of its own, blank falls back to the provider's default", async ({ page }) => {
  await page.goto("/clients/projects/prj-0001?tab=quota&mock-platform=functionson")
  await expect(page.getByRole("heading", { name: "Function quota" })).toBeVisible()
  await recordCalls(page)
  const functions = page.getByLabel("Functions", { exact: true })
  await expect(functions).toHaveAttribute("placeholder", "Provider default (10)") // the provider names 10
  await expect(page.getByLabel("Function vCPUs", { exact: true })).toHaveAttribute("placeholder", "Provider default (8)") // built in
  await expect(page.getByLabel("Function RAM (MiB)", { exact: true })).toHaveAttribute("placeholder", "Provider default (16384)")

  await functions.fill("1.5")
  await expect(functions).toHaveAttribute("aria-invalid", "true")
  await expect(page.getByRole("button", { name: "Save function quota" })).toBeDisabled()
  await functions.fill("4")
  await page.getByLabel("Function RAM (MiB)", { exact: true }).fill("2048")
  await page.getByRole("button", { name: "Save function quota" }).click()
  await expect(page.getByText("Function quota saved")).toBeVisible()
  const [put] = await calls(page, "PUT", "/admin/project/prj-0001/function-quota")
  expect(put.body).toEqual({ functions: 4, ramMb: 2048 })
  // Never a key of the resource quota: a key there would make the project's Proxmox quota a document of its own.
  expect(await calls(page, "PUT", "/admin/project/prj-0001/quota")).toHaveLength(0)
  await expect(functions).toHaveValue("4")
  await expectAccessible(page)

  // Saving the resource quota leaves the function quota out of its body.
  await page.getByRole("button", { name: "Save resource quota" }).click()
  await expect(page.getByText("Project quota saved")).toBeVisible()
  const [quota] = await calls(page, "PUT", "/admin/project/prj-0001/quota")
  expect(Object.keys(quota.body).some((k) => /function/i.test(k))).toBe(false)
})

// ── The operator docs ─────────────────────────────────────────────────────────

test("the operator docs have the functions page, linked from the settings page and the resource types", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await page.goto("/docs/platform-admin/cloud/sandboxes")
  await expect(page.getByRole("heading", { name: "Functions on the sandbox provider", level: 1 })).toBeVisible()
  await expect(page.getByRole("heading", { name: "What functions add to what sandboxes give up" })).toBeVisible()
  await expect(page.getByRole("heading", { name: "Switching functions off" })).toBeVisible()
  await expect(page.getByRole("heading", { name: "The public function address" })).toBeVisible()
  await expectAccessible(page)
  for (const from of ["/docs/platform-admin/managed-services", "/docs/platform-admin/billing/resource-types"]) {
    await page.goto(from)
    await page.getByRole("main").getByRole("link", { name: "Functions on the sandbox provider" }).first().click()
    await expect(page).toHaveURL(/\/docs\/platform-admin\/cloud\/sandboxes$/)
  }
})
