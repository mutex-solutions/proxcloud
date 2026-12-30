import assert from "node:assert/strict"
import test from "node:test"
import { createElement } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { runnerImport } from "vite"

globalThis.window = {}
const options = { resolve: { alias: { "@": new URL("../src", import.meta.url).pathname } } }
const { module: media } = await runnerImport("./src/lib/customer-media.ts", options)
const { module: { MediaTable } } = await runnerImport("./src/pages/compute/IsoMediaPage.tsx", options)

const secret = "https://downloads.example.test/installer.iso?sig=never-show-this"
const digest = "c".repeat(64)
const draft = { name: " Installer ", url: secret, sha256: digest, acceptedLicence: true }
const row = { id: "iso/id", name: "Installer", state: "ready", sizeBytes: 123, catalog: false }

test("URL imports require fresh licence consent and a valid checksum without echoing secrets", () => {
  assert.match(media.mediaImportBody({ ...draft, acceptedLicence: false }).error, /right to run/)
  assert.match(media.mediaImportBody({ ...draft, sha256: "invalid" }).error, /SHA-256/)
  const refused = media.mediaImportBody({ ...draft, url: "https://user:never-show-this@example.test" })
  assert.match(refused.error, /without a username or password/)
  assert.doesNotMatch(refused.error, /never-show-this/)
  assert.deepEqual(media.mediaImportBody(draft).body, { ...draft, name: "Installer" })
  assert.equal(Object.hasOwn(media.mediaImportBody({ ...draft, sha256: "" }).body, "sha256"), false)
})

test("only an explicit scoped capability enables imports, and disk reservations count", () => {
  const caps = { serviceId: "pve", canManage: true, importEnabled: true, maxGiB: 8, maxPerProject: 10, projectCount: 8, urlMaxHours: 6 }
  assert.equal(media.verifiedMediaCapabilities(caps, "other"), undefined)
  assert.equal(media.verifiedMediaCapabilities({ ...caps, projectCount: undefined }, "pve"), undefined)
  assert.equal(media.verifiedMediaCapabilities(caps, "pve"), caps)
  assert.match(media.mediaImportDisabledReason(undefined), /not available/)
  assert.match(media.mediaImportDisabledReason({ ...caps, importEnabled: false }), /not available/)
  assert.match(media.mediaImportDisabledReason({ ...caps, canManage: false }), /permission/)
  assert.match(media.mediaImportDisabledReason({ ...caps, projectCount: 10 }), /count limit/)
  assert.match(media.mediaImportDisabledReason(caps, { used: 2, reserved: 2, limit: 4 }), /disk quota/)
  assert.equal(media.mediaImportDisabledReason(caps, { used: 2, reserved: 1, limit: 4 }), undefined)
})

test("project rows show checking/failure and allow safe deletion; catalog rows are read-only", () => {
  const mine = renderToStaticMarkup(createElement(MediaTable, { canManage: true, rows: [
    { ...row, name: "<Pending>", state: "checking" },
    { ...row, id: "bad", state: "failed", name: "Failed row", sourceUrl: secret },
    { ...row, id: "attached", name: "Attached ISO", usedBy: ["server"] },
    { ...row, id: "active", name: "Fetching ISO", state: "uploading" },
  ] }))
  assert.match(mine, /Delete &lt;Pending&gt;/)
  assert.match(mine, /Do not import it again/)
  assert.match(mine, /Delete Failed row/)
  assert.doesNotMatch(mine, /Delete Attached ISO|Delete Fetching ISO|never-show-this/)
  const catalog = renderToStaticMarkup(createElement(MediaTable, { catalog: true, canManage: true, rows: [{ ...row, catalog: true, sha256: digest }] }))
  assert.match(catalog, /Installer/)
  assert.match(catalog, new RegExp(digest))
  assert.doesNotMatch(catalog, /Delete/)
})

test("API returns distinct ready, checking, failed-row and unknown outcomes without retrying", async () => {
  const originalFetch = globalThis.fetch
  let calls = 0
  try {
    for (const [status, state] of [[201, "ready"], [202, "checking"], [422, "failed"]]) {
      globalThis.fetch = async (url, opts) => {
        calls++
        assert.match(url, /\/project\/p\/media$/)
        assert.equal(opts.method, "POST")
        assert.equal(opts.headers["x-service-id"], "pve")
        assert.equal(JSON.parse(opts.body).acceptedLicence, true)
        assert.equal(JSON.parse(opts.body).url, secret)
        return Response.json({ data: { ...row, state } }, { status })
      }
      assert.equal(await media.importCustomerMedia("p", "pve", draft), state)
    }
    globalThis.fetch = async () => { calls++; throw new Error(`Lost connection with body ${secret}`) }
    await assert.rejects(() => media.importCustomerMedia("p", "pve", draft), (e) => {
      const notice = media.mediaImportError(e)
      assert.equal(notice.uncertain, true)
      assert.match(notice.text, /Refresh and review/)
      assert.doesNotMatch(notice.text, /never-show-this/)
      return true
    })
    assert.equal(calls, 4)
  } finally { globalThis.fetch = originalFetch }
})

test("a deletion sends the selected provider and treats conflicts as non-deletions", async () => {
  const originalFetch = globalThis.fetch
  let calls = 0
  try {
    globalThis.fetch = async (url, opts) => {
      calls++
      assert.match(url, /\/project\/p\/media\/iso%2Fid$/)
      assert.equal(opts.method, "DELETE")
      assert.equal(opts.headers["x-service-id"], "pve")
      return calls === 1 ? new Response(null, { status: 204 }) : Response.json({ errors: { code: 409, message: secret } }, { status: 409 })
    }
    await media.deleteCustomerMedia("p", "pve", row)
    await assert.rejects(() => media.deleteCustomerMedia("p", "pve", { ...row, state: "checking" }), (e) => {
      const notice = media.mediaDeleteError(e)
      assert.match(notice, /unverified storage operation/)
      assert.doesNotMatch(notice, /never-show-this/)
      return true
    })
    await assert.rejects(() => media.deleteCustomerMedia("p", "pve", { ...row, catalog: true }))
    assert.equal(calls, 2)
  } finally { globalThis.fetch = originalFetch }
})
