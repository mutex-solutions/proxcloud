// After a save the page shows what is stored now, also while the read that follows is slow or fails, and what was typed
// while the save ran is kept.
import { expect, test, type Page } from "@playwright/test"
import { navigate } from "../e2e/mock-calls.ts"

type Held = { method: string; body?: any; answer: (fail?: string) => void }

// Every save, and every read of the path after the first good save, waits for answer(). Answers are copies, as from a
// server: the mock hands out its own documents, and a save would change what the page has already read.
async function open(page: Page, read: string, url: string) {
  // A dev server can lose a module on its first load and leave the page blank: load again.
  await expect(async () => {
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  await page.evaluate(async (read) => {
    const apiPath = "/src/lib/api.ts", routerPath = "/src/mocks/router.ts", dbPath = "/src/mocks/db.ts"
    const { ApiError, setMockHandler } = await import(/* @vite-ignore */ apiPath)
    const { dispatch } = await import(/* @vite-ignore */ routerPath)
    const { db } = await import(/* @vite-ignore */ dbPath)
    db.billingConfiguration = structuredClone(db.billingConfiguration) // the shell has read the first one already
    const held: Held[] = ((window as any).__held = [])
    let saved = false
    setMockHandler(async (path: string, opts: { method?: string; body?: unknown }) => {
      const method = opts.method ?? "GET"
      if (method === "PUT" || (saved && path === read)) {
        const fail = await new Promise<string | undefined>((answer) => held.push({ method, body: opts.body, answer }))
        if (fail) throw new ApiError(503, 503, fail)
        saved = true
      }
      return structuredClone(await dispatch(path, opts))
    })
  }, read)
  await navigate(page, url)
}

// answer lets the oldest waiting call of the method go, or fails it, and returns its body.
async function answer(page: Page, method: string, fail?: string) {
  await page.waitForFunction((m) => (window as any).__held.some((c: Held) => c.method === m), method)
  return page.evaluate(([m, f]) => {
    const held: Held[] = (window as any).__held
    const [call] = held.splice(held.findIndex((c) => c.method === m), 1)
    call.answer(f)
    return call.body
  }, [method, fail] as const)
}

test("the billing configuration shows the saved values before the next read answers", async ({ page }) => {
  await open(page, "/admin/billing/configuration/current", "/system/billing-configuration")
  const name = page.getByLabel("Configuration name"), city = page.getByLabel("City"), save = page.getByRole("button", { name: "Save configuration" })

  await name.fill("Acme")
  await save.click()
  await answer(page, "PUT", "the save failed")
  await expect(page.getByText("the save failed", { exact: true })).toBeVisible()
  await expect(name).toHaveValue("Acme")

  await save.click()
  await city.fill("Hamburg") // typed while the save runs
  expect((await answer(page, "PUT")).name).toBe("Acme")
  await expect(page.getByText("Billing configuration saved")).toBeVisible()
  await expect(name).toHaveValue("Acme")
  await expect(city).toHaveValue("Hamburg")

  await answer(page, "GET", "the read failed")
  await answer(page, "GET", "the read failed") // a read is tried twice
  await expect(page.getByRole("alert").filter({ hasText: "the read failed" })).toBeVisible()
  await expect(name).toHaveValue("Acme")
  await expect(city).toHaveValue("Hamburg")

  await save.click()
  expect(await answer(page, "PUT")).toMatchObject({ name: "Acme", address: { city: "Hamburg" } })
  await answer(page, "GET")
  await expect(page.getByRole("alert").filter({ hasText: "the read failed" })).toHaveCount(0)
  await expect(name).toHaveValue("Acme")
  await expect(city).toHaveValue("Hamburg")
})

test("the cluster chosen while a Kubernetes provider saves stays unsaved", async ({ page }) => {
  await open(page, "/admin/service/k8s", "/system/taxes")
  await page.evaluate(async () => {
    const dbPath = "/src/mocks/db.ts"
    const { db } = await import(/* @vite-ignore */ dbPath)
    db.services.push({ id: "k8s", name: "Workers", config: {
      provider: "kamaji", region: "east", argocd: { chartName: "workers", chartVersion: "1.0.0" },
      cluster: { versions: { "1.36.6": "node=9001" } },
    } })
  })
  await navigate(page, "/system/cloud-providers/k8s")
  const cluster = page.getByRole("combobox", { name: "Proxmox cluster" })
  const save = page.getByRole("button", { name: "Save", exact: true })
  await save.click()
  await cluster.click()
  await page.getByRole("option", { name: /Helium Proxmox/ }).click()
  expect((await answer(page, "PUT")).config.cluster).not.toHaveProperty("proxmoxServiceId")
  await expect(save).toBeEnabled()
  await expect(cluster).toContainText("Helium Proxmox")
  await save.click()
  expect((await answer(page, "PUT")).config.cluster.proxmoxServiceId).toBe("svc-proxmox-01")
})

test("the services of a provider show the saved switches before the next read answers", async ({ page }) => {
  await open(page, "/admin/service/svc-proxmox-01", "/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("tab", { name: "Sync and metering" }).click()
  const compute = page.getByRole("switch", { name: "compute in eu-west-1" }), image = page.getByRole("switch", { name: "image in eu-west-1" })
  const save = page.getByRole("button", { name: "Save sync settings" }), unsaved = page.getByText("Unsaved changes")

  await compute.click()
  await save.click()
  await image.click() // turned while the save runs
  await answer(page, "PUT")
  await expect(page.getByText("Saved", { exact: true })).toBeVisible()
  await expect(compute).not.toBeChecked()
  await expect(image).not.toBeChecked()
  await expect(unsaved).toBeVisible()

  await save.click()
  await answer(page, "PUT")
  await expect(unsaved).toHaveCount(0)
  await expect(compute).not.toBeChecked()
  await expect(image).not.toBeChecked()
})

test("stopping new servers leaves volumes and provider sync on", async ({ page }) => {
  await open(page, "/admin/service/svc-proxmox-01", "/system/cloud-providers/svc-proxmox-01")
  await page.getByRole("tab", { name: "New resources" }).click()
  const servers = page.getByRole("switch", { name: "Servers", exact: true })
  await expect(servers).toBeChecked()
  page.once("dialog", (dialog) => dialog.dismiss())
  await servers.click()
  await expect(servers).toBeChecked()
  page.once("dialog", (dialog) => dialog.accept())
  await servers.click()
  expect(await answer(page, "PUT")).toEqual({ service: "compute", offered: false })
  await expect(servers).not.toBeChecked()
  await expect(page.getByRole("switch", { name: "Volumes" })).toBeChecked()
  await answer(page, "GET")
  await page.getByRole("tab", { name: "Sync and metering" }).click()
  await expect(page.getByText(/30 minutes/)).toBeVisible()
  await expect(page.getByRole("switch", { name: "compute in eu-west-1" })).toBeChecked()
  await page.getByRole("button", { name: "New resources" }).click()
  await servers.click()
  expect(await answer(page, "PUT")).toEqual({ service: "compute", offered: true })
  await expect(servers).toBeChecked()
})
