import { useQuery } from "@tanstack/react-query"
import { ApiError, apiFetch } from "./api"
import type { QuotaMetric } from "./types"

export type CustomerMedia = {
  id: string
  name: string
  state: string
  sizeBytes: number
  source?: string
  offset?: number
  sha256?: string
  catalog: boolean
  usedBy?: string[]
}

export type MediaHardware = { profile: "bios" | "uefi" | "windows11"; compatible: boolean }

export type MediaCapabilities = {
  serviceId: string
  importEnabled: boolean
  installEnabled?: boolean
  installHardware?: MediaHardware[]
  uploadEnabled?: boolean
  uploadChunkBytes?: number
  canManage: boolean
  maxGiB: number
  maxPerProject: number
  urlMaxHours: number
  projectCount: number
}

export type MediaDraft = { name: string; url: string; sha256: string; acceptedLicence: boolean; compression?: string; packedSha256?: string }

export function mediaImportBody(draft: MediaDraft) {
  const name = draft.name.trim()
  const url = draft.url.trim()
  const sha256 = draft.sha256.trim()
  const compression = draft.compression ?? ""
  const packedSha256 = draft.packedSha256?.trim() ?? ""
  if (!name || [...name].length > 120 || /\p{Cc}/u.test(name)) return { error: "Enter an ISO name of 1–120 characters." } as const
  try {
    const parsed = new URL(url)
    if (!/^https?:\/\//i.test(url) || !parsed.hostname || parsed.username || parsed.password) throw new Error()
  } catch {
    return { error: "Enter a direct HTTP or HTTPS URL without a username or password." } as const
  }
  if (sha256 && !isMediaChecksum(sha256)) return { error: "Enter a 64-character hexadecimal SHA-256 checksum." } as const
  if (compression !== "" && compression !== "gzip" && compression !== "bzip2") return { error: "Choose an uncompressed, gzip or bzip2 URL." } as const
  if (packedSha256 && (!compression || !isMediaChecksum(packedSha256))) return { error: "A packed checksum requires a gzip or bzip2 URL and 64 hexadecimal characters." } as const
  if (!draft.acceptedLicence) return { error: "Confirm that you have the right to run this software here." } as const
  const body = { name, url, ...(sha256 && { sha256 }), ...(compression && { compression }), ...(packedSha256 && { packedSha256 }), acceptedLicence: true }
  if (new TextEncoder().encode(JSON.stringify(body)).length > 16 * 1024) return { error: "The source URL is too long." } as const
  return { body } as const
}

export const isMediaChecksum = (value: unknown): value is string => typeof value === "string" && /^[a-f0-9]{64}$/i.test(value)

export function mediaDeleteAllowed(row: CustomerMedia) {
  return row.catalog === false && !row.usedBy?.length && (isStagingBrowserISO(row) || ["checking", "ready", "failed", "deleting"].includes(row.state))
}

export const isStagingBrowserISO = (row: CustomerMedia) => row.catalog === false && row.source === "upload" && row.state === "uploading"

export function verifiedMediaCapabilities(caps: MediaCapabilities | undefined, serviceId: string) {
  return caps?.serviceId === serviceId && [caps.maxGiB, caps.maxPerProject, caps.urlMaxHours].every((n) => Number.isSafeInteger(n) && n > 0) &&
    Number.isSafeInteger(caps.projectCount) && caps.projectCount >= 0 ? caps : undefined
}

export function mediaImportDisabledReason(caps: MediaCapabilities | undefined, disk?: QuotaMetric) {
  if (caps?.importEnabled !== true) return "URL imports are not available on this provider."
  if (caps.canManage !== true) return "You need permission to manage this project’s cloud resources to import an ISO."
  if (caps.projectCount >= caps.maxPerProject) return "This project has reached the ISO count limit for importing on this provider."
  if (disk && disk.limit >= 0 && disk.used + disk.reserved >= disk.limit) return "The project has no disk quota remaining on this provider."
  return undefined
}

export const mediaPath = (pid: string) => `/project/${encodeURIComponent(pid)}/media`
export const mediaProviderHeader = (serviceId: string) => ({ "x-service-id": serviceId })
const provider = mediaProviderHeader
export const mediaListKey = (pid: string, serviceId: string) => ["customer-media", pid, serviceId] as const
export const mediaCapabilitiesKey = (pid: string, serviceId: string) => ["customer-media-capabilities", pid, serviceId] as const

export function useCustomerMedia(pid: string, serviceId: string, enabled = true) {
  return useQuery({
    queryKey: mediaListKey(pid, serviceId),
    queryFn: () => apiFetch<CustomerMedia[]>(mediaPath(pid), { headers: provider(serviceId) }),
    enabled: !!pid && !!serviceId && enabled,
    refetchInterval: (query) => !query.state.error && query.state.data?.some((r) => !r.catalog && r.state === "uploading") ? 5000 : false,
  })
}

export function useMediaCapabilities(pid: string, serviceId: string, enabled = true) {
  return useQuery({
    queryKey: mediaCapabilitiesKey(pid, serviceId),
    queryFn: () => apiFetch<MediaCapabilities>(`${mediaPath(pid)}/capabilities`, { headers: provider(serviceId) }),
    enabled: !!pid && !!serviceId && enabled,
    retry: false,
  })
}

const importStates = { 201: "ready", 202: "checking", 422: "failed" } as const
type ImportResult = (typeof importStates)[keyof typeof importStates]

export async function importCustomerMedia(pid: string, serviceId: string, draft: MediaDraft): Promise<ImportResult> {
  const payload = mediaImportBody(draft)
  if (!payload.body) throw new Error(payload.error)
  const response = await apiFetch<Response>(mediaPath(pid), {
    method: "POST", headers: provider(serviceId), body: payload.body, raw: true, rawStatus: 422,
  })
  const result = importStates[response.status as keyof typeof importStates]
  if (!result) throw new Error("Unexpected ISO import status")
  const envelope = await response.json()
  if (!envelope?.data?.id || envelope.data.catalog !== false || envelope.data.state !== result) {
    if (response.status === 422) throw new ApiError(422, 422, "Invalid ISO import")
    throw new Error("Unconfirmed ISO import outcome")
  }
  return result
}

export async function deleteCustomerMedia(pid: string, serviceId: string, row: CustomerMedia) {
  if (!mediaDeleteAllowed(row)) throw new Error("ISO cannot be deleted")
  const resp = await apiFetch<Response>(`${mediaPath(pid)}/${encodeURIComponent(row.id)}`, {
    method: "DELETE", headers: provider(serviceId), raw: true,
  })
  if (resp.status !== 204) throw new Error("Unconfirmed ISO deletion")
}

// Never interpolate raw responses, exceptions or any part of a source URL into UI messages.
const sourceRefusals = new Map([
  ["this file is compressed; unpack it and upload the .iso", "Select the matching gzip or bzip2 URL format, or use an uncompressed ISO. Nested compression is not supported."],
  ["this file has a disk-image header; choose an installation ISO", "The source is a disk image. Use an installation ISO instead."],
  ["this file does not contain an ISO 9660 or UDF descriptor", "The source does not contain an ISO 9660 or UDF descriptor."],
  ["the ISO is empty, does not match its stated size, or exceeds the configured limit", "The ISO was empty, its size did not match, or it exceeded the provider’s limit."],
  ["the ISO SHA-256 does not match the supplied digest", "The ISO did not match the supplied SHA-256 checksum."],
  ["the compressed download SHA-256 does not match the supplied packed digest", "The compressed download did not match the supplied packed SHA-256 checksum."],
  ["the compressed ISO download is incomplete or invalid for the selected format", "The compressed download was incomplete or did not match the selected format."],
  ["the ISO source stopped sending data", "The source stopped sending data."],
  ["This project has reached its limit of customer ISO files", "This project has reached its ISO count limit."],
  ["There is not enough staging space for this ISO", "The provider does not have enough staging space for this ISO."],
  ["No Proxmox node is qualified for this customer ISO store", "No Proxmox node is qualified for this ISO store."],
])

export function mediaImportError(error: unknown): { text: string; uncertain?: boolean } {
  if (error instanceof ApiError) {
    const safe = sourceRefusals.get(error.message)
    if (safe) return { text: `${safe} Review the library before submitting again.` }
    switch (error.status) {
      case 400: case 422: return { text: "The API refused the ISO source or import details. Review the library before submitting again." }
      case 401: case 403: return { text: "You do not have permission to import ISOs in this project." }
      case 409: return { text: "The provider refused the import. Check project quota and any pending ISO operations before submitting again." }
    }
  }
  return { uncertain: true, text: "The import outcome is unconfirmed. Refresh and review the ISO library before trying again. If it is still unclear, contact the operator instead of submitting the same URL again." }
}

export function mediaDeleteError(error: unknown) {
  if (error instanceof ApiError) {
    if (error.status === 409) return "This ISO is still in use or has an active or unverified storage operation. Refresh the library; contact the operator if it remains blocked."
    if (error.status === 401 || error.status === 403) return "You do not have permission to delete ISOs in this project."
    if (error.status === 404) return "This ISO was not found on this provider. Refresh the library to confirm its state."
  }
  return "Deletion could not be confirmed. Refresh the library before trying again."
}
