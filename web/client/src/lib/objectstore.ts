// Object storage: buckets on Ceph RGW or RustFS. A project may be attached to more than one S3 service/region,
// so the create form lets the user pick which one a bucket lives on.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { apiFetch } from "./api"
import { useLocations } from "./hooks"
import type { Location } from "./types"

export function isS3Location(loc: Location | undefined): boolean {
  return loc?.provider === "ceph-s3" || loc?.provider === "rustfs"
}

/** Locations that can hold a bucket, i.e. the object-store services this project is attached to. */
export function useBucketLocations(pid: string) {
  const { data, ...rest } = useLocations(pid)
  const locations = (data ?? []).filter((l) => l.resourceTypes?.includes("BUCKET"))
  return { locations, ...rest }
}

// --- per-bucket settings ---

export type BucketWebsite = {
  enabled: boolean
  indexDocument?: string
  errorDocument?: string
  url?: string
  /** true ⇒ every object in the bucket is readable by anyone on the internet. */
  publicObjects: boolean
}

type AccessAnswer = "no" | "maybe" | "yes"

/** What a caller without a key can do. "custom" = a policy that cannot be judged for sure: it may be public. */
export type BucketAccess = {
  state: "private" | "public" | "custom"
  read: AccessAnswer
  list: AccessAnswer
  write: AccessAnswer
  /** What gives that access. Making the bucket private removes it. */
  statements: string[]
}

export function bucketAccessLabel(a: BucketAccess): string {
  if (a.state === "private") return "Private"
  if (a.state === "custom") return "Custom policy, may be public"
  return `Public: ${(["read", "list", "write"] as const).filter((k) => a[k] === "yes").join(", ")}`
}

export type BucketGrant = { uid: string; permission: "READ" | "READ_WRITE" | "FULL" }

export type LifecycleRule = {
  id: string
  prefix?: string
  enabled: boolean
  expirationDays?: number
  noncurrentVersionExpirationDays?: number
  abortIncompleteMultipartUploadDays?: number
}

export type CorsRule = {
  allowedMethods: string[]
  allowedOrigins: string[]
  allowedHeaders?: string[]
  exposeHeaders?: string[]
  maxAgeSeconds?: number
}

export type BucketSettings = {
  versioning: "Enabled" | "Suspended" | "Disabled"
  objectLock?: { enabled: boolean; mode?: string; days?: number }
  quota: { enabled: boolean; maxSizeBytes: number; maxObjects: number }
  lifecycle: LifecycleRule[]
  cors: CorsRule[]
  tags: Record<string, string>
  grants: BucketGrant[]
  policyJson?: string
  /** Absent when the store did not say it: unknown, not private. */
  access?: BucketAccess
  website?: BucketWebsite
  /** What this backend offers; the panel hides the rest. */
  caps?: { backend: string; website: boolean; quotaObjects: boolean }
  indexType?: string
  placementRule?: string
  /** The parts (by their key here) whose read failed: what stands there is not what the bucket has. */
  unread?: string[]
}

/** Cloud action against ONE bucket. The server resolves the backend from the resource itself. */
export function bucketAction<T = unknown>(
  pid: string,
  resourceId: string,
  action: string,
  data?: Record<string, unknown>,
) {
  return apiFetch<{ result?: T }>(`/project/${pid}/cloud/${resourceId}/action`, {
    method: "POST",
    body: { action, ...(data ? { data } : {}) },
  }).then((r) => r.result as T)
}

export function useBucketSettings(pid: string, resourceId: string, enabled = true) {
  return useQuery({
    queryKey: ["bucket-settings", pid, resourceId],
    queryFn: () => bucketAction<BucketSettings>(pid, resourceId, "GET_SETTINGS"),
    enabled: !!pid && !!resourceId && enabled,
  })
}

/** A settings-shaped payload always carries `versioning`; ENABLE_WEBSITE/DISABLE_WEBSITE do not. */
function isBucketSettings(v: unknown): v is BucketSettings {
  return !!v && typeof v === "object" && "versioning" in (v as Record<string, unknown>)
}

export function useBucketSettingsMutation(pid: string, resourceId: string) {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: ({ action, data }: { action: string; data?: Record<string, unknown> }) =>
      bucketAction<unknown>(pid, resourceId, action, data),
    onSuccess: (result) => {
      // Most mutating actions return the freshly-read settings, so seed the cache instead of refetching.
      // The website actions return a BucketWebsite (or nothing) — seeding that would leave `quota`,
      // `grants`, `lifecycle` undefined and the dialog would render garbage. Refetch in that case.
      if (isBucketSettings(result)) qc.setQueryData(["bucket-settings", pid, resourceId], result)
      else void qc.invalidateQueries({ queryKey: ["bucket-settings", pid, resourceId] })
      void qc.invalidateQueries({ queryKey: ["bucket-public", pid, resourceId] })
    },
  })
}

// --- project S3 credentials + extra keys ---

export type S3Credentials = {
  accessKey: string
  secretKey: string
  rgwUid: string
  s3Endpoint: string
  websiteEndpoint?: string
  region: string
  warning?: string
}

export type S3Key = {
  id: string
  name: string
  rgwUid: string
  accessKey: string
  secretKey?: string
  createdAt?: string
}

export function useS3Credentials(pid: string, enabled = true) {
  return useQuery({
    queryKey: ["s3-credentials", pid],
    queryFn: () => apiFetch<S3Credentials>(`/project/${pid}/s3-credentials`),
    enabled: !!pid && enabled,
    retry: false,
    gcTime: 0, // a secret: dropped from the cache as soon as nothing shows it
  })
}

/** The extra keys without their secrets, for a page that only names them: a read of the secrets is in the audit log. */
export function useS3KeyNames(pid: string, enabled = true) {
  return useQuery({
    queryKey: ["s3-keys", pid, "names"],
    queryFn: () => apiFetch<S3Key[]>(`/project/${pid}/s3-keys?secrets=false`),
    enabled: !!pid && enabled,
    retry: false,
  })
}

export function useS3Keys(pid: string, enabled = true) {
  return useQuery({
    queryKey: ["s3-keys", pid],
    queryFn: () => apiFetch<S3Key[]>(`/project/${pid}/s3-keys`),
    enabled: !!pid && enabled,
    retry: false,
    gcTime: 0, // a secret: dropped from the cache as soon as nothing shows it
  })
}
