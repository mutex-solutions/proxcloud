import assert from "node:assert/strict"
import test from "node:test"
import { createElement } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { runnerImport } from "vite"

globalThis.window = {}
const options = { resolve: { alias: { "@": new URL("../src", import.meta.url).pathname } } }
const { module: media } = await runnerImport("./src/lib/server-media.ts", options)
const { module: { GuestInstallNetwork } } = await runnerImport("./src/pages/servers/GuestInstallNetwork.tsx", options)

test("installation requires explicit service-matched capability and permits only ready ISO rows", () => {
  const caps = { serviceId: "lon", canManage: true, installEnabled: true, importEnabled: false }
  assert.equal(media.canInstallFromMedia(undefined, "lon"), false)
  assert.equal(media.canInstallFromMedia({ ...caps, installEnabled: undefined }, "lon"), false)
  assert.equal(media.canInstallFromMedia({ ...caps, canManage: false }, "lon"), false)
  assert.equal(media.canInstallFromMedia(caps, "nyc"), false)
  assert.equal(media.canInstallFromMedia(caps, "lon"), true)

  const rows = [{ id: "installer", state: "ready", catalog: false }, { id: "drivers", state: "ready", catalog: true },
    { id: "removed", state: "deleting", catalog: false }, { id: "pending", state: "checking", catalog: false }]
  assert.deepEqual(media.readyInstallMedia(rows).map((r) => r.id), ["installer", "drivers"])
  assert.equal(media.readyMediaSelection(rows, "installer", "drivers"), true)
  assert.equal(media.readyMediaSelection(rows, "installer", "installer"), false)
  assert.equal(media.readyMediaSelection(rows, "installer", "removed"), false)
  assert.equal(media.readyMediaSelection(rows, "pending", ""), false)
})

test("ISO install builds a blank-disk request without image or cloud-init credentials", () => {
  const input = { name: " test ", flavorId: "small", sizeGiB: 12, type: "nvme", networkId: "net-1", subnet: "192.0.2.0/24",
    mediaId: "installer", driversMediaId: "drivers", compatible: true, imageId: "stale", adminPass: "stale", dataVolumes: ["stale"] }
  assert.deepEqual(media.mediaServerRequest(input), { type: "SERVER", data: {
    name: "test", flavorId: "small", source: { type: "media", mediaId: "installer", driversMediaId: "drivers" },
    hardware: { profile: "bios", compatible: true }, rootVolume: { sizeGiB: 12, type: "nvme" },
    networkInterfaces: [{ uuid: "net-1", subnet: "192.0.2.0/24" }],
  } })
  const basic = media.mediaServerRequest({ ...input, compatible: false, driversMediaId: "" }).data
  assert.deepEqual(basic.source, { type: "media", mediaId: "installer" })
  assert.deepEqual(basic.hardware, { profile: "bios" })
  assert.equal(media.mediaRootMinimum(12), 12)
  assert.equal(media.mediaRootMinimum(undefined), 1)
})

test("eject remains independent of the offer but requires an attached ISO, explicit capability and shutoff", () => {
  const server = { source: { type: "media", attached: true }, capabilities: { ejectMedia: { available: true } } }
  assert.equal(media.mediaEjectReason(server, "SHUTOFF", true), undefined)
  assert.match(media.mediaEjectReason(server, "ACTIVE", true), /Stop/)
  assert.match(media.mediaEjectReason(server, "SHUTOFF", false), /provider/)
  assert.match(media.mediaEjectReason({ ...server, source: { ...server.source, attached: false } }, "SHUTOFF", true), /No installation ISO/)
  assert.match(media.mediaEjectReason({ ...server, capabilities: undefined }, "SHUTOFF", true), /unavailable/)
  assert.equal(media.mediaActionReason({ source: { type: "image" } }, "rebuild"), undefined)
})

test("the guest panel displays reservations without inferring missing network settings", () => {
  const server = { data: { server: { addressMode: "reserved", addresses: { private: [{ addr: "192.0.2.10" }] } } } }
  const html = renderToStaticMarkup(createElement(GuestInstallNetwork, { server }))
  assert.match(html, /not configured automatically/)
  assert.match(html, /192\.0\.2\.10/)
  assert.doesNotMatch(html, /Gateway|MTU|DHCP|DNS/)
  assert.equal(renderToStaticMarkup(createElement(GuestInstallNetwork, { server: { data: { server: { addresses: server.data.server.addresses } } } })), "")
})
