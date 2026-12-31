import { newIdempotencyKey, type ApiError } from "@/lib/api"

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
export function firstTry(e: unknown): "running" | "uncertain" | undefined {
  const { status, message = "" } = e as Partial<ApiError>
  if (status !== 409) return undefined
  if (message.startsWith("A request with this Idempotency-Key is still in progress")) return "running"
  return message.startsWith("The create result is uncertain") ? "uncertain" : undefined
}

export const uncertainCreate = (name: string) =>
  `"${name}" may have been created already. Look for it in the list now and again in 15 minutes. If it is not there, close this form and create it again.`
