import type { CustomerMedia, MediaCapabilities, MediaHardware } from "./customer-media"

export const mediaProfileLabels = { bios: "BIOS", uefi: "UEFI", windows11: "Windows 11 (UEFI and TPM 2.0)" } as const

export const mediaStateGiB = (profile?: MediaHardware["profile"]) => profile === "windows11" ? 2 : profile === "uefi" ? 1 : 0
export const mediaDriversRequired = (hw: MediaHardware) => hw.profile === "windows11" && !hw.compatible
export const mediaHardwareKey = (hw: MediaHardware) => `${hw.profile}:${hw.compatible ? "sata" : "scsi"}`

// The provider advertises pairs, not independent firmware and device lists.
// Never combine cells qualified on different hosts, or assume a default for
// an absent, stale, malformed or cross-provider capability response.
export function mediaHardwareOptions(caps: MediaCapabilities | undefined, serviceId: string): MediaHardware[] {
  if (!serviceId || caps?.serviceId !== serviceId || caps.installEnabled !== true || caps.canManage !== true || !Array.isArray(caps.installHardware)) return []
  const seen = new Set<string>()
  return caps.installHardware.filter((hw) => {
    if (typeof hw?.profile !== "string" || !Object.hasOwn(mediaProfileLabels, hw.profile) || typeof hw.compatible !== "boolean") return false
    const key = mediaHardwareKey(hw)
    if (seen.has(key)) return false
    seen.add(key)
    return true
  })
}

export function chosenMediaHardware(options: MediaHardware[], choice: MediaHardware) {
  return options.some((hw) => hw.profile === choice.profile && hw.compatible === choice.compatible)
}

export function canInstallFromMedia(caps: MediaCapabilities | undefined, serviceId: string) {
  return mediaHardwareOptions(caps, serviceId).length > 0
}

export function readyInstallMedia(rows: CustomerMedia[] | undefined) {
  return Array.isArray(rows) ? rows.filter((r) => !!r.id && r.state === "ready" && typeof r.catalog === "boolean") : []
}

export function readyMediaSelection(rows: CustomerMedia[] | undefined, mediaId: string, driversMediaId: string) {
  const ready = readyInstallMedia(rows)
  return ready.some((r) => r.id === mediaId) && (!driversMediaId || (driversMediaId !== mediaId && ready.some((r) => r.id === driversMediaId)))
}

export function mediaRootMinimum(flavorDisk: number | undefined, profile?: MediaHardware["profile"]) {
  return Math.max(profile === "windows11" ? 64 : 1, Number.isFinite(flavorDisk) ? Math.ceil(flavorDisk ?? 0) : 0)
}

export function mediaServerRequest(input: {
  name: string; flavorId?: string; sizeGiB: number; type: string; networkId?: string; subnet?: string; gateway?: boolean;
  mediaId: string; driversMediaId?: string; compatible: boolean; profile?: MediaHardware["profile"];
}) {
  return { type: "SERVER", data: {
    name: input.name.trim(),
    flavorId: input.flavorId,
    source: { type: "media", mediaId: input.mediaId, ...(input.driversMediaId && { driversMediaId: input.driversMediaId }) },
    hardware: { profile: input.profile ?? "bios", ...((input.compatible || input.profile === "windows11") && { compatible: input.compatible }) },
    rootVolume: { sizeGiB: input.sizeGiB, type: input.type },
    networkInterfaces: input.networkId ? [{ uuid: input.networkId, ...(!input.gateway && input.subnet && { subnet: input.subnet }) }] : [],
    ...(input.gateway && { gateway: true }),
  } }
}

type MediaCapability = { available?: boolean; reason?: string }
type MediaAction = "ejectMedia" | "resetPassword" | "rebuild" | "protect" | "migrate" | "createImage"
export type ServerMediaView = {
  source?: { type?: string; attached?: boolean; profile?: MediaHardware["profile"]; compatible?: boolean }
  guestInstallNetwork?: Array<{
    slot: string; role: "private" | "public"; mode: "dhcp" | "static" | "unknown"
    mac?: string; address?: string; prefix?: number; gateway?: string; dns?: string[]; mtu?: number
  }>
  mediaAttached?: boolean
  capabilities?: Partial<Record<MediaAction, MediaCapability>>
}

export const MEDIA_ACTIONS = { ATTACH_MEDIA: "ISO attached", BOOT_FROM_MEDIA: "The next start boots from the ISO", EJECT_MEDIA: "Installation media ejected", SET_GUEST_AGENT: "Guest agent setting saved" } as const
export type ServerMediaAction = keyof typeof MEDIA_ACTIONS

export const isMediaAction = (action?: string): action is ServerMediaAction => !!action && Object.hasOwn(MEDIA_ACTIONS, action)

// Only an ISO-installed server has a source; a rescue disc on any other server shows as mediaAttached alone.
export const mediaIsAttached = (server: ServerMediaView) => server.mediaAttached === true || (server.source?.type === "media" && server.source.attached === true)

export function mediaActionReason(server: ServerMediaView, action: MediaAction) {
  if (server.source?.type !== "media" && !mediaIsAttached(server)) return undefined
  const cap = server.capabilities?.[action]
  return cap?.available === true ? undefined : cap?.reason || "This action is unavailable for this server."
}

// The detail response advertises eject for a confirmed attachment or a remaining claim.
export const mediaNeedsEject = (server: ServerMediaView) => mediaIsAttached(server) || !!server.capabilities?.ejectMedia

export function mediaEjectReason(server: ServerMediaView, status: string | undefined, scoped: boolean) {
  if (!scoped) return "The server’s provider could not be verified."
  if (status !== "SHUTOFF") return "Stop the server before ejecting the ISO."
  const cap = server.capabilities?.ejectMedia
  return cap?.available === true ? undefined : cap?.reason || "Eject is unavailable for this server."
}

export function mediaChangeReason(status: string | undefined, scoped: boolean) {
  if (!scoped) return "The server’s provider could not be verified."
  return status === "SHUTOFF" ? undefined : "Stop the server before changing its installation media or guest agent."
}
