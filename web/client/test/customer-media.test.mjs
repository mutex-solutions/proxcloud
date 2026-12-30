import assert from "node:assert/strict"
import test from "node:test"
import { createElement } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { runnerImport } from "vite"

globalThis.window = {}
const options = { resolve: { alias: { "@": new URL("../src", import.meta.url).pathname } } }
const { module: media } = await runnerImport("./src/lib/customer-media.ts", options)
const { module: upload } = await runnerImport("./src/lib/customer-media-upload.ts", options)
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

test("compressed URL drafts keep the packed and uncompressed checksum separate", () => {
  const packedSha256 = "a".repeat(64)
  for (const compression of ["gzip", "bzip2"]) {
    assert.deepEqual(media.mediaImportBody({ ...draft, compression, packedSha256: ` ${packedSha256} ` }).body,
      { ...draft, name: "Installer", compression, packedSha256 })
  }
  assert.match(media.mediaImportBody({ ...draft, packedSha256 }).error, /requires a gzip or bzip2 URL/)
  assert.match(media.mediaImportBody({ ...draft, compression: "gzip", packedSha256: "short" }).error, /64 hexadecimal/)
  assert.match(media.mediaImportBody({ ...draft, compression: "zip", packedSha256 }).error, /Choose an uncompressed/)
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
    { ...row, id: "staged", name: "Browser ISO", state: "uploading", source: "upload", offset: 101 },
  ], onResume: () => {} }))
  assert.match(mine, /Delete &lt;Pending&gt;/)
  assert.match(mine, /Do not import it again/)
  assert.match(mine, /Delete Failed row/)
  assert.doesNotMatch(mine, /Delete Attached ISO|Delete Fetching ISO|never-show-this/)
  assert.match(mine, /Delete Browser ISO/)
  assert.match(mine, />Resume</)
  const catalog = renderToStaticMarkup(createElement(MediaTable, { catalog: true, canManage: true, rows: [{ ...row, catalog: true, sha256: digest }] }))
  assert.match(catalog, /Installer/)
  assert.match(catalog, new RegExp(digest))
  assert.doesNotMatch(catalog, /Delete/)
})

test("browser ISO resumes from HEAD after an append reply is lost", async () => {
  const originalFetch = globalThis.fetch
  const file = new Blob(["0123456789"])
  const staged = { ...row, source: "upload", state: "uploading", sizeBytes: file.size, offset: 9 }
  const offsets = []
  let sent = 9
  let puts = 0
  try {
    globalThis.fetch = async (url, opts) => {
      assert.equal(opts.headers["x-service-id"], "pve")
      if (opts.method === "HEAD") return new Response(null, { status: 204, headers: { "Upload-Offset": String(sent) } })
      if (opts.method === "POST") {
        assert.match(url, /\/complete$/)
        return Response.json({ data: { ...staged, state: "checking" } }, { status: 202 })
      }
      puts++
      assert.equal(opts.method, "PUT")
      assert.match(url, /\/content\?offset=9$/)
      assert.equal(await opts.body.text(), "9")
      sent = 10
      throw new Error("reply lost after server commit")
    }
    await assert.rejects(() => upload.sendBrowserISO("p", "pve", staged, file, (offset) => offsets.push(offset)))
    await upload.sendBrowserISO("p", "pve", staged, file, (offset) => offsets.push(offset))
    assert.equal(await upload.completeBrowserISO("p", "pve", staged), "checking")
    assert.deepEqual(offsets, [9, 10])
    assert.equal(puts, 1)
  } finally { globalThis.fetch = originalFetch }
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
