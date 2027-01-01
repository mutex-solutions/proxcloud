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
  const caps = { serviceId: "lon", canManage: true, installEnabled: true, importEnabled: false, installHardware: [{ profile: "bios", compatible: false }] }
  assert.equal(media.canInstallFromMedia(undefined, "lon"), false)
  assert.equal(media.canInstallFromMedia({ ...caps, installEnabled: undefined }, "lon"), false)
  assert.equal(media.canInstallFromMedia({ ...caps, canManage: false }, "lon"), false)
  assert.equal(media.canInstallFromMedia(caps, "nyc"), false)
  assert.equal(media.canInstallFromMedia(caps, "lon"), true)
  assert.equal(media.canInstallFromMedia({ ...caps, installHardware: undefined }, "lon"), false)

  const rows = [{ id: "installer", state: "ready", catalog: false }, { id: "drivers", state: "ready", catalog: true },
    { id: "removed", state: "deleting", catalog: false }, { id: "pending", state: "checking", catalog: false }]
  assert.deepEqual(media.readyInstallMedia(rows).map((r) => r.id), ["installer", "drivers"])
  assert.equal(media.readyMediaSelection(rows, "installer", "drivers"), true)
  assert.equal(media.readyMediaSelection(rows, "installer", "installer"), false)
  assert.equal(media.readyMediaSelection(rows, "installer", "removed"), false)
  assert.equal(media.readyMediaSelection(rows, "pending", ""), false)
})

test("hardware choices require an exact live pair, not a union of device types across profiles", () => {
  const bios = { profile: "bios", compatible: true }
  const uefi = { profile: "uefi", compatible: false }
  const caps = { serviceId: "s", canManage: true, installEnabled: true,
    installHardware: [bios, uefi, null, { profile: "windows11", compatible: "false" }, { profile: "custom", compatible: true }, bios] }
  const choices = media.mediaHardwareOptions(caps, "s")
  assert.deepEqual(choices, [bios, uefi])
  assert.deepEqual(media.mediaHardwareOptions(caps, "other"), [])
  assert.equal(media.chosenMediaHardware(choices, uefi), true)
  assert.equal(media.chosenMediaHardware(choices, { ...uefi, compatible: true }), false)
  assert.equal(media.chosenMediaHardware(choices, { profile: "windows11", compatible: true }), false)
  assert.equal(media.chosenMediaHardware(media.mediaHardwareOptions({ ...caps, installHardware: [bios] }, "s"), uefi), false)
})

test("Windows SCSI explicitly overrides the SATA default and keeps drivers separate from the root quota", () => {
  const input = { name: "installer", profile: "windows11", compatible: false, sizeGiB: 64, mediaId: "installer", driversMediaId: "drivers", type: "fast" }
  const { data } = media.mediaServerRequest(input)
  assert.deepEqual(data.hardware, { profile: "windows11", compatible: false })
  assert.equal(data.source.driversMediaId, "drivers")
  assert.equal(data.rootVolume.sizeGiB, 64)
  assert.equal(media.mediaDriversRequired(input), true)
  assert.equal(media.mediaDriversRequired({ ...input, compatible: true }), false)
  assert.equal(media.mediaRootMinimum(32, "windows11"), 64)
  assert.equal(media.mediaRootMinimum(96, "windows11"), 96)
  assert.equal(media.mediaStateGiB("windows11"), 2)
  assert.equal(media.mediaStateGiB("uefi"), 1)
  assert.equal(media.mediaStateGiB("bios"), 0)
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

test("eject remains independent of the offer and of an attached ISO, but requires explicit capability and shutoff", () => {
  const server = { source: { type: "media", attached: true }, capabilities: { ejectMedia: { available: true } } }
  assert.equal(media.mediaEjectReason(server, "SHUTOFF", true), undefined)
  assert.match(media.mediaEjectReason(server, "ACTIVE", true), /Stop/)
  assert.match(media.mediaEjectReason(server, "SHUTOFF", false), /provider/)
  const reserved = { capabilities: server.capabilities }
  assert.equal(media.mediaNeedsEject(reserved), true)
  assert.equal(media.mediaEjectReason(reserved, "SHUTOFF", true), undefined)
  assert.equal(media.mediaNeedsEject({}), false)
  assert.equal(media.mediaNeedsEject({ source: { type: "media", attached: false } }), false)
  assert.match(media.mediaEjectReason({}, "SHUTOFF", true), /unavailable/)
  assert.match(media.mediaEjectReason({ ...server, capabilities: undefined }, "SHUTOFF", true), /unavailable/)
  assert.equal(media.mediaActionReason({ source: { type: "image" } }, "rebuild"), undefined)
})

test("a rescue disc is judged by mediaAttached and its capabilities, without an ISO source", () => {
  const rescue = { mediaAttached: true, capabilities: { ejectMedia: { available: true }, rebuild: { available: false, reason: "Eject the installation media first" }, resetPassword: { available: true } } }
  assert.equal(media.mediaIsAttached(rescue), true)
  assert.equal(media.mediaEjectReason(rescue, "SHUTOFF", true), undefined)
  assert.match(media.mediaEjectReason(rescue, "ACTIVE", true), /Stop/)
  assert.equal(media.mediaActionReason(rescue, "rebuild"), "Eject the installation media first")
  assert.equal(media.mediaActionReason(rescue, "resetPassword"), undefined)
  assert.match(media.mediaActionReason(rescue, "migrate"), /unavailable/)
  assert.equal(media.mediaIsAttached({}), false)
  assert.equal(media.mediaActionReason({}, "rebuild"), undefined)
  assert.equal(media.mediaChangeReason("SHUTOFF", true), undefined)
  assert.match(media.mediaChangeReason("ACTIVE", true), /Stop/)
  assert.match(media.mediaChangeReason("SHUTOFF", false), /provider/)
})

test("the guest panel displays reservations without inferring missing network settings", () => {
  const render = (server) => renderToStaticMarkup(createElement(GuestInstallNetwork, { server: { data: { server } } }))
  const source = { type: "media" }
  const html = render({ source, guestInstallNetwork: [{ slot: "net0", role: "private", mode: "static", address: "192.0.2.10", prefix: 24 }] })
  assert.match(html, /192\.0\.2\.10\/24/)
  assert.match(html, /Gateway<\/dt><dd>None configured/)
  assert.doesNotMatch(html, />MTU<|>DHCP<|>DNS</)
  assert.match(render({ source }), /Network settings are not available yet/)
  assert.equal(render({ source: { type: "image" } }), "")
})
