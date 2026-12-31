// The customer ISO settings of a Proxmox provider: a save keeps what the form does not show and sends the credential once, the
// check lists what is missing, and the offer opens only after the licence confirmation and closes without any check.
import { expect, test, type Page } from "@playwright/test"
import { calls, navigate, recordCalls } from "../e2e/mock-calls.ts"

const id = "svc-proxmox-01", path = `/admin/service/${id}`, auth = "/admin/service/proxmox/auth"
const saved = { storage: "pc-media", stagingGiB: 30, maxPerProject: 4, later: "kept" }

// open shows a tab of a provider with these settings. offer is the answer to a switch of an offer.
async function open(page: Page, tab: string, media: object, offer?: unknown) {
  await expect(async () => { // a cold dev server can lose a module of the first load
    await page.goto("/system/cloud-providers")
    await page.getByRole("button", { name: "Add provider" }).waitFor({ timeout: 10_000 })
  }).toPass({ timeout: 25_000 })
  const provider = { id, name: "Site", type: "CLOUD", status: "PUBLIC", config: { provider: "proxmox", media } }
  await recordCalls(page, {
    [`GET ${path}`]: provider, [`PUT ${path}`]: provider, [`PUT ${path}/offer`]: offer ?? provider,
    [`POST ${auth}`]: { version: "9.2.1", checks: [{ id: "connect", status: "ok", message: "Reached" },
      { id: "media-install", status: "fail", message: "No node can install a server from an ISO.\npve1: Proxmox build 9.2.1 has no S6 qualification" }] },
  })
  await navigate(page, `/system/cloud-providers/${id}?tab=${tab}`)
}
const sent = async (page: Page, path: string) => (await calls(page, "PUT", path)).map((c) => c.body)

test("customer ISO settings are saved whole, with the credential sent once", async ({ page }) => {
  await open(page, "storage", { maxPerProject: 4, later: "kept" })
  const save = page.getByRole("button", { name: "Save ISO settings" }), secret = page.getByLabel("Kubernetes token secret")
  const staging = page.getByLabel("Staging budget (GiB)")
  await expect(page.getByLabel("ISO files per project")).toHaveValue("4")
  await expect(save).toBeDisabled()
  await expect(page.getByRole("button", { name: "Check ISO setup" })).toBeDisabled() // no storage is saved yet
  await page.getByLabel("ISO storage ID").fill("pc-media")
  await staging.fill("0")
  await expect(save).toBeDisabled()
  await staging.fill("30")
  await secret.fill("fence-secret")
  await page.getByRole("switch", { name: "Upload in the browser" }).click()
  await page.getByRole("switch", { name: /Windows 11/ }).click()
  await save.click()
  const first = {
    config: { media: { storage: "pc-media", stagingGiB: 30, maxPerProject: 4, later: "kept", upload: false, profiles: ["bios", "windows11"], windows11: true } },
    secret: { mediaCAPITokenSecret: "fence-secret" },
  }
  await expect.poll(() => sent(page, path)).toEqual([first])
  await expect(secret).toHaveValue("")
  await staging.fill("40")
  await save.click()
  await expect.poll(() => sent(page, path)).toEqual([first, { config: { media: { maxPerProject: 4, later: "kept", stagingGiB: 40 } } }])
})

test("the check of the saved customer ISO settings lists what is missing", async ({ page }) => {
  await open(page, "storage", saved)
  await page.getByRole("button", { name: "Check ISO setup" }).click()
  await expect(page.getByRole("list", { name: "Connection checks" }).getByRole("listitem")).toHaveCount(1)
  await expect(page.getByText("has no S6 qualification")).toBeVisible()
  expect((await calls(page, "POST", auth)).map((c) => ({ path: c.path, body: c.body }))).toEqual([{ path: `${auth}?checks=all&externalServiceId=${id}`, body: {} }])
  expect(await sent(page, path)).toEqual([])
})

test("the customer ISO offer opens only after the licence confirmation", async ({ page }) => {
  await open(page, "offers", saved, { apiError: { status: 409, message: "No node qualifies for customer ISOs." } })
  const offer = page.getByRole("switch", { name: "Servers from customer ISOs" })
  await expect(offer).not.toBeChecked()
  page.once("dialog", (dialog) => dialog.dismiss())
  await offer.click()
  expect(await sent(page, `${path}/offer`)).toEqual([])
  let question = ""
  page.once("dialog", (dialog) => { question = dialog.message(); void dialog.accept() })
  await offer.click()
  await expect.poll(() => sent(page, `${path}/offer`)).toEqual([{ service: "server-media", offered: true, acceptedLicence: true }])
  expect(question).toContain("terms for hosted use")
  await expect(page.getByRole("alert").filter({ hasText: "No node qualifies" })).toBeVisible()
  await expect(offer).not.toBeChecked()
})

test("closing the customer ISO offer asks Proxmox nothing", async ({ page }) => {
  await open(page, "offers", { ...saved, offered: true })
  const offer = page.getByRole("switch", { name: "Servers from customer ISOs" })
  await expect(offer).toBeChecked()
  page.once("dialog", (dialog) => dialog.accept())
  await offer.click()
  await expect.poll(() => sent(page, `${path}/offer`)).toEqual([{ service: "server-media", offered: false }])
  expect(await calls(page, "POST", auth)).toEqual([])
})
