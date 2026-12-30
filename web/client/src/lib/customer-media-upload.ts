import { ApiError, apiFetch } from "./api"
import { isMediaChecksum, isStagingBrowserISO, mediaPath, mediaProviderHeader, type CustomerMedia, type MediaCapabilities } from "./customer-media"
import type { QuotaMetric } from "./types"

const maximumChunk = 32 * 2 ** 20
type UploadDraft = { name: string; sizeBytes: number; sha256: string; acceptedLicence: boolean }

export function browserISOAvailable(caps?: MediaCapabilities) {
  return caps?.canManage === true && caps.uploadEnabled === true && caps.uploadChunkBytes === maximumChunk
}

export function browserISOCreateReason(caps: MediaCapabilities | undefined, disk: QuotaMetric | undefined, rows: CustomerMedia[] | undefined) {
  if (!browserISOAvailable(caps)) return "Browser uploads are not available on this provider."
  if (!rows) return "Load the ISO library before uploading."
  if (rows.some(isStagingBrowserISO)) return "Resume or delete the existing browser upload before starting another."
  if (rows.some((r) => r.state === "checking")) return "Resolve the ISO copy that is still being checked before uploading again."
  if (caps && caps.projectCount >= caps.maxPerProject) return "This project has reached its ISO count limit."
  if (disk && disk.limit >= 0 && disk.used + disk.reserved >= disk.limit) return "The project has no disk quota remaining on this provider."
  return undefined
}

export function browserISODraft(input: UploadDraft, maxGiB: number) {
  const name = input.name.trim()
  const sha256 = input.sha256.trim()
  if (!name || [...name].length > 120 || /\p{Cc}/u.test(name)) throw new Error("Enter an ISO name of 1–120 characters.")
  if (!Number.isSafeInteger(input.sizeBytes) || input.sizeBytes < 1 || input.sizeBytes > maxGiB * 2 ** 30) throw new Error("Choose an ISO within the provider’s size limit.")
  if (sha256 && !isMediaChecksum(sha256)) throw new Error("Enter a 64-character hexadecimal SHA-256 checksum.")
  if (!input.acceptedLicence) throw new Error("Confirm that you have the right to run this software here.")
  return { name, sizeBytes: input.sizeBytes, ...(sha256 && { sha256 }), acceptedLicence: true }
}

export async function createBrowserISO(pid: string, serviceId: string, draft: ReturnType<typeof browserISODraft>) {
  const row = await apiFetch<CustomerMedia>(mediaPath(pid), { method: "POST", headers: mediaProviderHeader(serviceId), body: draft })
  if (!row?.id || !isStagingBrowserISO(row) || row.offset !== 0 || row.sizeBytes !== draft.sizeBytes) throw new Error("Unconfirmed ISO upload session")
  return row
}

const browserISOPath = (pid: string, row: CustomerMedia) => `${mediaPath(pid)}/${encodeURIComponent(row.id)}`

function uploadOffset(response: Response, size: number) {
  const raw = response.headers.get("Upload-Offset")
  if (response.status !== 204 || raw === null || !/^(0|[1-9]\d*)$/.test(raw)) throw new Error("Unconfirmed ISO upload offset")
  const offset = Number(raw)
  if (!Number.isSafeInteger(offset) || offset > size) throw new Error("Invalid ISO upload offset")
  return offset
}

// Retry explicit rate limits only. An unknown append outcome is resumed by
// reading HEAD on the next user action, never by assuming the chunk failed.
async function waitForWriteLimit<T>(request: () => Promise<T>) {
  for (let retry = 0; ; retry++) {
    try { return await request() } catch (error) {
      if (!(error instanceof ApiError) || error.status !== 429 || retry >= 2) throw error
      const h = error.headers?.get("Retry-After")
      if (!h || !/^\d+$/.test(h) || Number(h) > 60) throw error
      await new Promise((resolve) => setTimeout(resolve, Math.max(1, Number(h)) * 1000))
    }
  }
}

export async function sendBrowserISO(pid: string, serviceId: string, row: CustomerMedia, file: File, progress: (offset: number) => void) {
  if (!isStagingBrowserISO(row) || file.size !== row.sizeBytes) throw new Error("ISO does not match the staged size")
  const path = `${browserISOPath(pid, row)}/content`
  const headers = mediaProviderHeader(serviceId)
  let offset = uploadOffset(await apiFetch<Response>(path, { method: "HEAD", headers, raw: true }), file.size)
  progress(offset)
  while (offset < file.size) {
    const end = Math.min(file.size, offset + maximumChunk)
    const chunk = file.slice(offset, end, "application/octet-stream")
    const response = await waitForWriteLimit(() => apiFetch<Response>(`${path}?offset=${offset}`, { method: "PUT", headers, rawBody: chunk, raw: true }))
    if (uploadOffset(response, file.size) !== end) throw new Error("Unconfirmed appended ISO chunk")
    offset = end
    progress(offset)
  }
}

export async function completeBrowserISO(pid: string, serviceId: string, row: CustomerMedia) {
  const response = await waitForWriteLimit(() => apiFetch<Response>(`${browserISOPath(pid, row)}/complete`, {
    method: "POST", headers: mediaProviderHeader(serviceId), raw: true, rawStatus: 422,
  }))
  const state = response.status === 201 ? "ready" : response.status === 202 ? "checking" : response.status === 422 ? "failed" : undefined
  const envelope = await response.json()
  if (!state || envelope?.data?.id !== row.id || envelope.data.catalog !== false || envelope.data.state !== state) throw new Error("Unconfirmed ISO copy outcome")
  return state
}

export function browserISOError(error: unknown, phase: "create" | "append" | "complete") {
  if (error instanceof ApiError && error.status === 400 && phase === "complete") {
    switch (error.message) {
      case "this file is compressed; unpack it and upload the .iso": return "The file is compressed. Unpack it and upload the uncompressed ISO."
      case "this file has a disk-image header; choose an installation ISO": return "This is a disk image, not an installation ISO."
      case "this file does not contain an ISO 9660 or UDF descriptor": return "The file has no ISO 9660 or UDF descriptor."
      case "the ISO SHA-256 does not match the supplied digest": return "The ISO does not match the supplied SHA-256 checksum."
    }
  }
  if (error instanceof ApiError && [401, 403, 404].includes(error.status)) return "The upload session is unavailable to this account. Sign in as the creator, refresh the library, or ask a project manager to remove it."
  if (phase === "create") return "Could not confirm the upload session. Refresh the library and check provider availability and quota before starting again."
  if (phase === "complete") return "The copy outcome is unconfirmed. Refresh the library. Do not send the file again if its state is Checking or Ready."
  return "The transfer stopped. Resume with the same unmodified file to continue from the last saved byte."
}
