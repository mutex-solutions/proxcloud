// The platform's control plane on three Proxmox nodes: the conversion between the settings and the form, and the choice from
// a draft to a first apply that failed half way, against the mock API (src/mocks/handlers/platform.ts).
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const MODEL = "/src/pages/platform/model.ts", STATE = "/src/mocks/handlers/platform.ts"
test.describe.configure({ timeout: 120_000 })

async function open(page: Page, preset: string) {
  await page.emulateMedia({ reducedMotion: "reduce" })
  await expect(async () => { // a cold dev server can lose a module: load again
    await page.goto(`/dashboard?mock-platform=${preset}`)
    await page.getByRole("link", { name: "Managed services", exact: true }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 60_000 })
  await recordCalls(page)
  await navigate(page, "/platform")
  await expect(page.getByRole("button", { name: "Save settings", exact: true })).toBeVisible()
}

test("the settings: read and sent back unchanged, checked, counted, and offered by the release", async ({ page }) => {
  await open(page, "ready")
  const got = await page.evaluate(async ([model, state]) => {
    const m = await import(/* @vite-ignore */ model)
    const { mockSpec } = await import(/* @vite-ignore */ state)
    const spec = (controlPlane: object) => {
      const s = structuredClone(mockSpec)
      s.clusters[0].controlPlane = { cores: 2, memoryMiB: 6144, diskGiB: 30, ...controlPlane }
      return s
    }
    const back = (controlPlane: object) => {
      const s = spec(controlPlane)
      return m.formToSpec(m.specToForm("lab", s), s).clusters[0].controlPlane
    }
    const three = m.specToForm("lab", spec({ node: "pve1", nodes: ["pve1", "pve2", "pve3"], replicas: 3 }))
    const problems = (more: object) => m.validate({ ...three, ...more }).map((p: { field: string }) => p.field)
    const sha = (c: string) => `sha256:${c.repeat(64)}`
    const bom = (version: string, digest: string, capmox?: string, cluster = "seed") =>
      m.bomSpreadsControlPlane({ images: { capmox }, components: [{ cluster, name: "pc-platform", chart: { version, digest } }] })
    const provider = (build: string, digest = sha("b")) => `ghcr.io/mutex-solutions/proxcloud-capmox:v0.9.2-pc.${build}@${digest}`
    return {
      spread: back({ node: "pve1", nodes: ["pve1", "pve2", "pve3"], replicas: 3 }),
      one: back({ node: "pve1" }), threeOnOne: back({ node: "pve1", replicas: 3 }),
      problems: [{}, { cpNodes: ["pve2", "pve2"] }, { cpNodes: ["pve1", "pve3"] }, { cpNodes: ["PVE2", ""] }, { cpNode: "PVE1" }].map(problems),
      routed: problems({ networkMode: "routed", bridge: "pcplat0" }),
      memory: Object.fromEntries(Object.entries(m.plannedMemory(three)).map(([n, l]) => [n, (l as { need: number }).need])),
      preset: m.applyPreset("standard", three, { nodes: [{ node: "pve1", maxMiB: 0, freeMiB: 0 }], three: true }).form.cpNodes,
      offered: [bom("0.3.5", sha("a"), provider("6")), bom("0.4.0", sha("a"), provider("10"))],
      refused: [bom("0.3.4", sha("a"), provider("6")), bom("0.3.5", "pending", provider("6")), bom("0.3.5-rc.1", sha("a"), provider("6")), bom("0.3.5", sha("a"), provider("5")),
        bom("0.3.5", sha("a"), provider("6", "pending")), bom("0.3.5", sha("a")), bom("0.3.5", sha("a"), provider("6"), "workload"), m.bomSpreadsControlPlane(undefined)],
    }
  }, [MODEL, STATE])
  const size = { cores: 2, memoryMiB: 6144, diskGiB: 30 }
  expect(got.spread).toEqual({ node: "pve1", nodes: ["pve1", "pve2", "pve3"], replicas: 3, ...size })
  expect(got.one, "the body of an earlier console").toEqual({ node: "pve1", ...size })
  expect(got.threeOnOne).toEqual({ node: "pve1", replicas: 3, ...size })
  expect(got.problems).toEqual([[], ["cpNode3"], ["cpNode2"], ["cpNode2", "cpNode3"], ["cpNode"]])
  expect(got.routed).toEqual(["networkMode"])
  // pve1: the seed, two control plane machines and one machine of each group. The others: one, and the one more of an update.
  expect(got.memory).toEqual({ pve1: 4096 + 2 * 6144 + 3 * 4096, pve2: 2 * 6144, pve3: 2 * 6144 })
  expect(got.preset).toEqual([])
  expect(got.offered).toEqual([true, true])
  expect(got.refused).toEqual(Array(8).fill(false))
})

test("three nodes are chosen on a draft, and stay as they are once an apply reached the cluster", async ({ page }) => {
  await open(page, "spread")
  const count = page.getByLabel("Control plane machines", { exact: true })
  const save = page.getByRole("button", { name: "Save settings", exact: true })
  const saved = async () => (await calls(page, "PUT", /\/installations\/[^/]+$/)).map((c) => c.body.spec.clusters[0].controlPlane.nodes)
  await expect(count.getByRole("option", { name: "3, one on each of three nodes" })).toBeEnabled()
  await count.selectOption("spread")
  await expect(page.getByText("the recovery time is not measured")).toBeVisible()
  await page.getByLabel("Second control plane node").fill("pve2")
  await page.getByLabel("Third control plane node").fill("pve2")
  await save.click()
  await expect(page.getByText("Third control plane node: three different nodes, and pve2 is named twice.").first()).toBeVisible()
  await page.getByLabel("Third control plane node").fill("pve3")
  await save.click()
  await expect.poll(saved).toEqual([["pve1", "pve2", "pve3"]])
  await expect(page.getByText("3 control plane machines on pve1, pve2, pve3 and 3 worker machines in the pool")).toBeVisible()

  // The first apply failed after it had recorded the cluster: no release is installed, and the machines may exist.
  await page.evaluate(async (path) => {
    const { mockPlatform } = await import(/* @vite-ignore */ path)
    Object.assign(mockPlatform.installations[0].status, { phase: "failed", clusters: [{ name: "pc-platform", controlPlaneReplicas: 3 }] })
  }, STATE)
  await page.getByLabel("Group dbaas: machines").fill("2")
  await save.click()
  await expect.poll(saved).toEqual([["pve1", "pve2", "pve3"], ["pve1", "pve2", "pve3"]])
  await expect(page.getByText("so the three nodes are fixed.")).toBeVisible()
  await expect(count).toBeDisabled()
  for (const name of ["Control plane node", "Second control plane node", "Third control plane node"]) await expect(page.getByLabel(name, { exact: true })).toBeDisabled()
  await expect(page.getByRole("radio", { name: /^Homelab/ })).toBeDisabled()
  // Other settings can still be corrected, and the nodes go with them.
  await page.getByLabel("Group dbaas: machines").fill("3")
  await save.click()
  await expect.poll(async () => (await saved()).at(-1)).toEqual(["pve1", "pve2", "pve3"])
  await expect.poll(async () => (await saved()).length).toBe(3)
})

test("three nodes are not offered by a release that cannot build them, nor on an installed platform", async ({ page }) => {
  await open(page, "draft")
  const option = page.getByLabel("Control plane machines", { exact: true }).getByRole("option", { name: "3, one on each of three nodes" })
  await expect(page.getByText("One on each of three nodes needs a release whose cluster chart is 0.3.5 or newer")).toBeVisible()
  await expect(option).toBeDisabled()
  await open(page, "ready")
  await expect(page.getByText("Three nodes can be chosen only before the first apply builds the platform cluster.")).toBeVisible()
  await expect(option).toBeDisabled()
})
