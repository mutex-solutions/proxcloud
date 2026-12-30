// Container registry (/project/:pid/registry). prj-staging is a site without one; prj-icarus is a project that is not
// attached to the site's registry, so its menu has the entry (the menu is the site's). Every call of both is a 404.
// The secret of a token is in the answer to its create only.
import { ApiError } from "@/lib/api"
import type { RegistryAttachment } from "@/pages/registry/RegistryAttachments"
import type {
  Registry, RegistryTag, RegistryTagDeleted, RegistryToken, RegistryLifecycleDocument, RegistryLifecyclePreview,
  RegistryLifecycleRun, RegistryLifecycleRunDetails, RegistryLifecycleRunLine, RegistryLifecycleSettings, RegistryLifecycleState,
} from "@/lib/types"
import { db } from "../db"
import { PID } from "../fixtures/platform"
import { on } from "../router"

const GIB = 1024 ** 3
const digest = (c: string) => `sha256:${c.repeat(64)}`
const repositories: Record<string, RegistryTag[]> = {
  "apps/api": [
    { name: "stable", digest: `sha256:${"0123456789abcdef".repeat(4)}`, sizeBytes: GIB / 8, createdAt: "2026-05-14T15:30:00Z", usedBy: ["hello-api"] },
    { name: "1.4.0", digest: digest("a"), sizeBytes: GIB / 8, createdAt: "2026-05-02T09:00:00Z" },
    { name: "proxcloud-fnd-0001", digest: digest("b"), sizeBytes: GIB / 8, createdAt: "2026-04-20T09:00:00Z", usedBy: ["hello-api"] },
  ],
  "functions/fn-00000000000000a1": [{ name: "build-7", digest: digest("c"), sizeBytes: null, createdAt: null }],
  jobs: [],
  [`tools/${"x".repeat(120)}`]: [{ name: "v".repeat(128), digest: `sha512:${"a".repeat(128)}`, sizeBytes: null, createdAt: null }],
}
// The digest an image of the project's own registry names now; undefined for any other image.
export function ownDigest(pid: string, image: string) {
  const own = `registry.example.com/${pid}/`
  if (!image.startsWith(own)) return undefined
  const [name, digest] = image.slice(own.length).split("@")
  const [repository, tag] = name.split(":")
  const found = digest ?? repositories[repository]?.find((t) => t.name === (tag ?? "latest"))?.digest
  if (!found) throw new ApiError(400, 400, `image: the project's container registry has no ${repository} ${tag ?? "latest"}`)
  return found
}
let tokens: RegistryToken[] = [
  { id: "f".repeat(64), name: "ci-runner", hint: "pcr_12ab…9f0e", push: true, createdAt: "2026-11-02T09:00:00Z", lastUsedAt: "2026-11-15T16:20:00Z" },
  { id: "e".repeat(64), name: "laptop", hint: "pcr_77cd…01aa", push: false, createdAt: "2026-09-01T09:00:00Z", expiresAt: "2026-10-01T09:00:00Z" },
]

function offered(pid: string) {
  if (pid !== PID) throw new ApiError(404, 404, "This project has no container registry")
}
function tagsOf(pid: string, repository: string | null) {
  offered(pid)
  const tags = repositories[repository ?? ""]
  if (!tags) throw new ApiError(404, 404, "Repository not found")
  return tags
}

// __mockRegistry (a spec's hook): laid over the answer.
on("GET /project/:pid/registry", ({ params }) => {
  offered(params.pid)
  return {
    data: {
      host: "registry.example.com", prefix: params.pid, state: "READY", usedBytes: GIB,
      measuredAt: new Date(Date.now() - 3 * 60_000).toISOString(), quotaGiB: 4, functions: true,
      ...(globalThis as { __mockRegistry?: Partial<Registry> }).__mockRegistry,
    } satisfies Registry,
  }
})
// Two pages, however large the limit is: the list has to follow nextMarker. __mockNoImages: a registry nobody pushed to.
on("GET /project/:pid/registry/repositories", ({ params, query }) => {
  offered(params.pid)
  if ((globalThis as { __mockNoImages?: boolean }).__mockNoImages) return { data: [] }
  const names = Object.keys(repositories).sort()
  const rest = names.filter((n) => n > (query.get("after") ?? ""))
  const page = rest.slice(0, 3)
  return { data: page, paging: { limit: 3, offset: 0, total: names.length, ...(rest.length > 3 ? { nextMarker: page[2] } : {}) } }
})
on("GET /project/:pid/registry/tags", ({ params, query }) => ({ data: structuredClone(tagsOf(params.pid, query.get("repository"))) }))
// __mockTagDeleted (a spec's hook): laid over the answer.
on("DELETE /project/:pid/registry/tags", ({ params, query }) => {
  const tags = tagsOf(params.pid, query.get("repository"))
  const i = tags.findIndex((t) => t.name === query.get("tag"))
  if (i < 0) throw new ApiError(404, 404, "Tag not found")
  if (tags[i].usedBy?.length) throw new ApiError(409, 409, `Function ${tags[i].usedBy[0]} needs this image`)
  tags.splice(i, 1)
  return {
    data: {
      imageDeleted: true, cleanupPending: false,
      ...(globalThis as { __mockTagDeleted?: Partial<RegistryTagDeleted> }).__mockTagDeleted,
    } satisfies RegistryTagDeleted,
  }
})

on("GET /project/:pid/registry/tokens", ({ params }) => {
  offered(params.pid)
  return { data: structuredClone(tokens) }
})
on("POST /project/:pid/registry/tokens", ({ params, opts }) => {
  offered(params.pid)
  const body = opts.body as { name?: string; push?: boolean; expiresAt?: string }
  if (!body.name) throw new ApiError(400, 400, "name is required")
  const hex = Array.from({ length: 40 }, () => Math.floor(Math.random() * 16).toString(16)).join("")
  const row: RegistryToken = {
    id: hex + hex.slice(0, 24), name: body.name, hint: `pcr_${hex.slice(0, 4)}…${hex.slice(-4)}`, push: body.push === true,
    createdAt: new Date().toISOString(), ...(body.expiresAt ? { expiresAt: body.expiresAt } : {}),
  }
  tokens = [row, ...tokens]
  return { data: { ...row, token: `pcr_${hex}` } }
})
on("POST /project/:pid/registry/cluster-access", ({ params, opts }) => {
  offered(params.pid)
  const { clusterId, namespace } = opts.body as { clusterId: string; namespace: string }
  const cluster = db.cloud.find((r) => r.id === clusterId && r.type === "KUBERNETES_CLUSTER")
  if (!cluster) throw new ApiError(404, 404, "Kubernetes cluster not found")
  if (namespace !== "default") throw new ApiError(409, 409, `The cluster has no namespace ${namespace}. Create it first`)
  const name = `${cluster.data?.cluster?.name} / ${namespace}`
  const id = "c".repeat(64)
  tokens = [{ id, name, hint: "pcr_5e5e…c1c1", push: false, refId: cluster.externalId, createdAt: new Date().toISOString() }, ...tokens.filter((t) => t.id !== id)]
  return { data: { namespace, secretName: "proxcloud-registry", tokenId: id, tokenName: name } }
})
on("DELETE /project/:pid/registry/tokens/:id", ({ params }) => {
  offered(params.pid)
  tokens = tokens.filter((t) => t.id !== params.id)
  return { data: {} }
})

const registryAttachments = new Map<string, RegistryAttachment>()
const mockAttachmentCluster = (pid: string, id: string) => {
  offered(pid)
  const cluster = db.cloud.find((r) => r.id === id && r.type === "KUBERNETES_CLUSTER")
  if (!cluster) throw new ApiError(404, 404, "Kubernetes cluster not found")
  return cluster
}
const mockAttachmentKey = (service: string | undefined, id: string) => `${service ?? "svc-registry"}/${id}`
on("GET /project/:pid/registry/attachments", ({ params, opts }) => {
  offered(params.pid)
  return { data: [...registryAttachments.entries()].filter(([key, row]) => key === mockAttachmentKey(opts.cloud?.serviceId, row.clusterId)).map(([, row]) => row) }
})
on("PUT /project/:pid/registry/attachments/:id", ({ params, opts }) => {
  const cluster = mockAttachmentCluster(params.pid, params.id)
  const { scope, namespaces } = opts.body as Pick<RegistryAttachment, "scope" | "namespaces">
  registryAttachments.set(mockAttachmentKey(opts.cloud?.serviceId, params.id), {
    clusterId: params.id, clusterName: cluster.data?.cluster?.name ?? cluster.externalId, scope, namespaces,
    state: "ruleMissing", totalNodes: 3, readyNodes: 3,
  })
  return { data: { attached: true } }
})
on("DELETE /project/:pid/registry/attachments/:id", ({ params, opts }) => {
  mockAttachmentCluster(params.pid, params.id)
  registryAttachments.delete(mockAttachmentKey(opts.cloud?.serviceId, params.id))
  return { data: { attached: false } }
})
on("GET /project/:pid/registry/attachments/:id/namespaces", ({ params }) => {
  mockAttachmentCluster(params.pid, params.id)
  return { data: ["default", "shop"] }
})
on("POST /project/:pid/registry/attachments/:id/repair", ({ params, opts }) => {
  mockAttachmentCluster(params.pid, params.id)
  const row = registryAttachments.get(mockAttachmentKey(opts.cloud?.serviceId, params.id))
  if (!row) throw new ApiError(404, 404, "Registry attachment not found")
  row.state = "ready"
  return { data: { repaired: true } }
})

// The server owns retention decisions. These fixtures exercise the lifecycle wire format, including offset pages.
const lifeTarget = { projectId: PID, serviceId: "svc-registry" }
const historySince = "2026-01-01T00:00:00Z"
let life: RegistryLifecycleSettings = {
  ...lifeTarget,
  document: {
    policies: [
      { repositories: "ci/*", protect: ["latest", "v*"], rules: [{ tags: "pr-*", olderThanDays: 14 }, { tags: "*", keepNewest: 20, notPulledDays: 30 }] },
      { repositories: "*", protect: ["latest"], rules: [{ tags: "*", olderThanDays: 90 }] },
    ],
  },
  revision: 3,
  nextRunAt: "2026-05-14T02:00:00Z",
}
const lifeRuns: RegistryLifecycleRun[] = [
  { ...lifeTarget, id: "run-2026-05-13", revision: 3, status: "finished", historySince, startedAt: "2026-05-13T02:00:00Z", finishedAt: "2026-05-13T02:00:04Z", total: 5, deleted: 3, gone: 1, kept: 1, unknown: 0 },
  { ...lifeTarget, id: "run-2026-05-12", revision: 3, status: "finished", historySince, startedAt: "2026-05-12T02:00:00Z", finishedAt: "2026-05-12T02:00:02Z", total: 0, deleted: 0, gone: 0, kept: 0, unknown: 0 },
]
const line = (repository: string, tag: string, hex: string, policy: number) => ({
  repository, tag, digest: digest(hex), pushedAt: "2026-01-02T08:00:00Z", policy, rule: 1,
})
const lifeLines: Record<string, RegistryLifecycleRunLine[]> = {
  "run-2026-05-13": [
    { ...line("ci/build", "pr-41", "1", 1), status: "deleted" },
    { ...line("ci/build", "pr-40", "2", 1), status: "deleted" },
    { ...line("apps/api", "1.3.0", "3", 2), status: "deleted" },
    { ...line("apps/api", "1.2.0", "4", 2), status: "gone" },
    { ...line("apps/api", "1.4.0", "a", 2), status: "kept" },
  ],
}
type LifeHook = Partial<Pick<RegistryLifecycleSettings, "document" | "revision">> & {
  runs?: RegistryLifecycleRun[]
  pageSize?: number
  sent?: Array<{ method: string; body?: unknown }>
}
const lifeHook = () => (globalThis as { __mockLifecycle?: LifeHook })
const recordLife = (method: string, body?: unknown) => {
  const h = (lifeHook().__mockLifecycle ??= {})
  ;(h.sent ??= []).push({ method, body })
}
const currentLife = () => {
  const { document = life.document, revision = life.revision } = lifeHook().__mockLifecycle ?? {}
  return { ...life, document, revision }
}
const currentRuns = () => lifeHook().__mockLifecycle?.runs ?? lifeRuns
const lifePage = <T,>(all: T[], query: URLSearchParams) => {
  const offset = Number(query.get("offset") ?? 0)
  const requested = Number(query.get("limit"))
  if (!Number.isInteger(offset) || offset < 0 || !Number.isInteger(requested)) throw new ApiError(400, 400, "Invalid paging parameter")
  const limit = Math.min(requested > 0 ? requested : 50, lifeHook().__mockLifecycle?.pageSize ?? 200)
  return { data: all.slice(offset, offset + limit), paging: { limit, offset, total: all.length } }
}
const lifeDocument = (body: unknown) => {
  const document = (body as { document?: RegistryLifecycleDocument } | undefined)?.document
  if (!document || Object.keys(document.mirrors ?? {}).length) throw new ApiError(400, 400, "Supply a life cycle document without mirror policies")
  return document
}

on("GET /project/:pid/registry/lifecycle", ({ params }) => {
  offered(params.pid)
  return { data: structuredClone({ ...currentLife(), historySince, lastRun: currentRuns()[0] } satisfies RegistryLifecycleState) }
})
on("POST /project/:pid/registry/lifecycle/preview", ({ params, opts, query }) => {
  offered(params.pid)
  recordLife("POST preview", opts.body)
  const document = lifeDocument(opts.body)
  const index = document.policies?.findIndex((p) => p.repositories === "apps/api" || p.repositories === "*") ?? -1
  const rows = index >= 0 && document.policies?.[index].rules?.length ? [
    { ...line("apps/api", "0.9.0", "5", index + 1), lastPulledAt: "2026-02-01T08:00:00Z" },
    { ...line("apps/api", "0.8.0", "6", index + 1), pushedAt: "2025-12-20T08:00:00Z", firstSeen: true },
  ] : []
  const { data: lines, paging } = lifePage(rows, query)
  return { data: { lines, kept: { protected: 4, newest: 1 }, held: { function: 2, "platform tag": 1 } } satisfies RegistryLifecyclePreview, paging }
})
on("PUT /project/:pid/registry/lifecycle", ({ params, opts }) => {
  offered(params.pid)
  recordLife("PUT", opts.body)
  const document = lifeDocument(opts.body)
  const { revision } = opts.body as { revision: number }
  if (!Number.isInteger(revision) || revision < 0) throw new ApiError(400, 400, "Supply the current revision, or 0 for the first change")
  if (revision !== currentLife().revision) throw new ApiError(409, 409, "The life cycle rules changed. Reload them before saving")
  life = {
    ...lifeTarget, document: structuredClone(document), revision: revision + 1,
    ...(document.policies?.length ? { nextRunAt: new Date(Date.now() + 3_600_000).toISOString() } : {}),
  }
  Object.assign(lifeHook().__mockLifecycle ?? {}, { document: life.document, revision: life.revision })
  return { data: structuredClone(life) }
})
on("GET /project/:pid/registry/lifecycle/runs", ({ params, query }) => {
  offered(params.pid)
  return structuredClone(lifePage(currentRuns(), query))
})
on("GET /project/:pid/registry/lifecycle/runs/:run", ({ params, query }) => {
  offered(params.pid)
  const run = currentRuns().find((r) => r.id === params.run)
  if (!run) throw new ApiError(404, 404, "Life cycle run not found")
  const { data: lines, paging } = lifePage(lifeLines[run.id] ?? [], query)
  return { data: structuredClone({ run, lines } satisfies RegistryLifecycleRunDetails), paging }
})
