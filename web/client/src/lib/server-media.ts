import type { CustomerMedia, MediaCapabilities } from "./customer-media"

export function canInstallFromMedia(caps: MediaCapabilities | undefined, serviceId: string) {
  return !!serviceId && caps?.serviceId === serviceId && caps.installEnabled === true && caps.canManage === true
}

export function readyInstallMedia(rows: CustomerMedia[] | undefined) {
  return Array.isArray(rows) ? rows.filter((r) => !!r.id && r.state === "ready" && typeof r.catalog === "boolean") : []
}

export function readyMediaSelection(rows: CustomerMedia[] | undefined, mediaId: string, driversMediaId: string) {
  const ready = readyInstallMedia(rows)
  return ready.some((r) => r.id === mediaId) && (!driversMediaId || (driversMediaId !== mediaId && ready.some((r) => r.id === driversMediaId)))
}

export function mediaRootMinimum(flavorDisk: number | undefined) {
  return Math.max(1, Number.isFinite(flavorDisk) ? Math.ceil(flavorDisk ?? 0) : 0)
}

export function mediaServerRequest(input: {
  name: string; flavorId?: string; sizeGiB: number; type: string; networkId?: string; subnet?: string;
  mediaId: string; driversMediaId?: string; compatible: boolean;
}) {
  return { type: "SERVER", data: {
    name: input.name.trim(),
    flavorId: input.flavorId,
    source: { type: "media", mediaId: input.mediaId, ...(input.driversMediaId && { driversMediaId: input.driversMediaId }) },
    hardware: { profile: "bios", ...(input.compatible && { compatible: true }) },
    rootVolume: { sizeGiB: input.sizeGiB, type: input.type },
    networkInterfaces: input.networkId ? [{ uuid: input.networkId, ...(input.subnet && { subnet: input.subnet }) }] : [],
  } }
}

type MediaCapability = { available?: boolean; reason?: string }
type MediaAction = "ejectMedia" | "resetPassword" | "rebuild" | "protect" | "migrate" | "createImage"
export type ServerMediaView = {
  source?: { type?: string; attached?: boolean }
  addressMode?: string
  capabilities?: Partial<Record<MediaAction, MediaCapability>>
}

export function mediaActionReason(server: ServerMediaView, action: MediaAction) {
  if (server.source?.type !== "media") return undefined
  const cap = server.capabilities?.[action]
  return cap?.available === true ? undefined : cap?.reason || "This action is unavailable for a server created from an ISO."
}

export function mediaEjectReason(server: ServerMediaView, status: string | undefined, scoped: boolean) {
  if (server.source?.type !== "media" || server.source.attached !== true) return "No installation ISO is attached."
  if (!scoped) return "The server’s provider could not be verified."
  if (status !== "SHUTOFF") return "Stop the server before ejecting the ISO."
  return mediaActionReason(server, "ejectMedia")
}
