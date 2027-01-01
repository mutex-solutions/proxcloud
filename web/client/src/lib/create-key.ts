import { apiFetch, newIdempotencyKey, type ApiError, type ReqOpts } from "@/lib/api"

// One Idempotency-Key per submission of a create form, kept with the request it was sent with: Create pressed again
// after a lost answer sends the same key, and the API answers with what the first try made instead of making (and
// billing) a second one. A changed form gets a new key.
export type Submission = { key: string; request: string }

export function submissionFor(last: Submission | null, request: unknown): Submission {
  const json = JSON.stringify(request)
  return last?.request === json ? last : { key: newIdempotencyKey(), request: json }
}

// What a refusal says about the first try of the same submission, undefined for every other error. By the texts of
// internal/platform/project/cloud_idempotency.go: other 409s can carry a Retry-After too.
export function firstTry(e: unknown): "running" | "uncertain" | "gone" | undefined {
  const { status, message = "" } = e as Partial<ApiError>
  if (status !== 409) return undefined
  if (message.startsWith("A request with this Idempotency-Key is still in progress")) return "running"
  if (message.startsWith("The request with this Idempotency-Key was completed")) return "gone" // made, and deleted since
  return message.startsWith("The create result is uncertain") ? "uncertain" : undefined
}

export const uncertainCreate = (name: string) =>
  `"${name}" may have been created already. Look for it in the list now and again in 15 minutes. If it is not there, close this form and create it again.`

// The keys of the creates that did not succeed. Kept outside the forms: a form that is closed and filled in again with the
// same values is the same create. By a hash of the request, which can hold a password or a signed URL.
const unsettled = new Map<string, string>()

// 64-bit FNV-1a: crypto.subtle does not exist in a console that is served over plain HTTP.
function fingerprint(text: string): string {
  let h = 0xcbf29ce484222325n
  for (const byte of new TextEncoder().encode(text)) h = BigInt.asUintN(64, (h ^ BigInt(byte)) * 0x100000001b3n)
  return h.toString(16)
}

// The create call of a form that keeps no Submission of its own. The next identical create sends the same key until one
// succeeds or the API says that what the first one made is gone. A refusal does not end it, not even the first: a 409 can
// leave a disk that the running server did not take. The API frees the key of a create that it refused before it made
// anything, so that one runs again. The page's reload is the customer's word that there is none. A form in which the same
// values again mean another one gives a map of its own.
export async function createOnce<T = unknown>(path: string, opts: ReqOpts, keys = unsettled): Promise<T> {
  const request = fingerprint(JSON.stringify([path, opts.cloud, opts.body]))
  const key = keys.get(request) ?? newIdempotencyKey()
  keys.set(request, key)
  try {
    const made = await apiFetch<T>(path, { ...opts, headers: { ...opts.headers, "Idempotency-Key": key } })
    keys.delete(request)
    return made
  } catch (e) {
    const first = firstTry(e)
    if (first === "running") throw new Error("The first try of this create still runs. Wait a moment, then look for it in the list.")
    if (first === "uncertain") throw new Error("It may have been created already. Look for it in the list now and again in 15 minutes. If it is not there, reload this page and create it again.")
    if (first === "gone") keys.delete(request)
    throw e
  }
}
