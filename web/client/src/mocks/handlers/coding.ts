// Coding tasks (/project/:pid/coding) and the GitHub links (/project/:pid/github, /github/callback). prj-aurora has
// repositories, keys and tasks; prj-staging starts with nothing. An unfinished task goes one state on with each read of
// the list. Of a key only its name and kind are kept, never its value.
// For the specs: __mockCodingOff hides the feature, __mockCodingStarts lists the Idempotency-Key and the fields of each
// start, __mockCodingAnswers holds refusals that the next starts give instead of running ("lost": the task is made all the
// same), __mockCodingPlaces replaces the locations; one that is "off" is not offered, but counts for a start that names none
// (__mockCodingServices in ./platform.ts: their templates and limits).
import { ApiError } from "@/lib/api"
import type { Installation } from "@/lib/function-builds"
import type { CodingChange, CodingKey, CodingOptions, CodingPlace, CodingTaskDetail } from "@/pages/coding/useCoding"
import { db } from "../db"
import { mockProfile } from "../enabled"
import { PID } from "../fixtures/platform"
import { on } from "../router"

type Hooks = {
  __mockCodingOff?: boolean
  __mockCodingStarts?: Record<string, unknown>[]
  __mockCodingAnswers?: { status: number; message: string; lost?: boolean }[]
  __mockCodingPlaces?: (CodingPlace & { off?: boolean })[]
  __mockCodingSeed?: Record<string, Partial<CodingTaskDetail>>
  __mockCodingLargeChange?: boolean
  __mockCodingDraftAnswers?: ("moved" | "lost")[]
  __mockCodingDrafts?: { digest: string; title: string }[]
  __mockCodingMessageConflict?: boolean
}
const hooks = globalThis as Hooks

const available: Installation[] = [{
  id: 12, account: "acme", repositories: [
    { id: 45, full_name: "acme/api", default_branch: "main" },
    { id: 46, full_name: "acme/website", default_branch: "trunk" },
  ],
}]
// By purpose and project: the repositories chosen for it.
const granted = new Map<string, number[]>([[`agents ${PID}`, [45, 46]]])
const installations = (purpose: string, pid: string): Installation[] => {
  const ids = granted.get(`${purpose} ${pid}`) ?? []
  return available.map((i) => ({ ...i, repositories: (i.repositories ?? []).filter((r) => ids.includes(r.id)) })).filter((i) => i.repositories.length)
}

const agents: CodingOptions["agents"] = [
  { id: "claude", title: "Claude Code", keyKinds: ["anthropic"], modelRequired: false },
  { id: "codex", title: "Codex", keyKinds: ["openai"], modelRequired: false },
  { id: "opencode", title: "opencode", keyKinds: ["anthropic", "openai", "openrouter", "deepseek"], modelRequired: true },
  { id: "dsh", title: "DeepSeek Harness", keyKinds: ["deepseek"], modelRequired: false, modelFixed: true },
]
const keyKinds: CodingOptions["keyKinds"] = [
  { id: "anthropic", title: "Anthropic API key", help: "Made in the Anthropic console, under API keys." },
  { id: "openai", title: "OpenAI API key", help: "Made on the OpenAI platform, under API keys." },
  { id: "openrouter", title: "OpenRouter API key", help: "Made at OpenRouter, under Keys." },
  { id: "deepseek", title: "DeepSeek API key", help: "Made on the DeepSeek platform, under API keys." },
]
const keys = new Map<string, CodingKey[]>([[PID, [
  { id: "ck-1", name: "team-anthropic", kind: "anthropic", createdAt: "2026-12-20T09:00:00Z" },
  { id: "ck-2", name: "team-deepseek", kind: "deepseek", createdAt: "2026-12-21T09:00:00Z" },
]]])

const base = "a".repeat(40)
const sandboxId = (t: CodingTaskDetail) => `sbx-${t.id}-${t.turn}`
const task = (t: Partial<CodingTaskDetail>): CodingTaskDetail => ({
  id: t.id ?? db.nextId("ct"), title: "", state: "queued", turn: 1, agent: "claude", keyId: "ck-1", repository: { id: 45, fullName: "acme/api" },
  branch: "main", minutes: 30, createdBy: mockProfile.sub, createdAt: new Date().toISOString(),
  serviceId: "svc-sandbox-1", messages: [], ...t, ...hooks.__mockCodingSeed?.[t.id ?? ""],
})
const changeInfo = (turn: number) => ({ turn, digest: `sha256:${String(turn).padStart(64, "0")}`, files: 4, added: 3, deleted: 2 })
const unusualPath = "<img onerror>.\u202etxt"
const fixtureFiles: CodingChange["files"] = [
  { path: unusualPath, status: "added", added: 2, deleted: 0 },
  { path: "obsolete.txt", status: "deleted", added: 0, deleted: 1 },
  { path: "users.txt", status: "changed", added: 1, deleted: 1 },
  { path: "verify.sh", status: "changed", added: 0, deleted: 0 },
]
const addedFile = (path: string, n: number, lines: string) =>
  `diff --git a/${path} b/${path}\nnew file mode 100644\nindex ${"0".repeat(40)}..${base}\n--- /dev/null\n+++ b/${path}\n@@ -0,0 +1,${n} @@\n${lines}`
const fixturePatch = addedFile(unusualPath, 2, "+<script>not JavaScript</script>\n+<img onerror=example>\u202e\n") +
  `diff --git a/obsolete.txt b/obsolete.txt\ndeleted file mode 100644\nindex ${base}..${"0".repeat(40)}\n--- a/obsolete.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-obsolete\n` +
  `diff --git a/users.txt b/users.txt\nindex ${base}..${"b".repeat(40)} 100644\n--- a/users.txt\n+++ b/users.txt\n@@ -1 +1 @@\n-allow empty names\n+require a name\n` +
  "diff --git a/verify.sh b/verify.sh\nold mode 100644\nnew mode 100755\n"
const tasks = new Map<string, CodingTaskDetail[]>([[PID, [
  task({ id: "ct-1", title: "Refuse an empty name when a user is created", state: "ready", base, createdAt: "2026-12-31T10:00:00Z", change: changeInfo(1), messages: [
    { turn: 1, from: "person", text: "Require a name when someone signs up.", at: "2026-12-31T10:00:00Z" },
    { turn: 1, from: "agent", text: "The answer includes <script>plain text</script> and <img onerror=example>.", at: "2026-12-31T10:01:00Z" },
  ] }),
  task({
    id: "ct-2", title: "Add a health endpoint", state: "published", agent: "opencode", model: "deepseek/deepseek-chat", keyId: "ck-2", createdAt: "2026-12-30T10:00:00Z",
    pull: { number: 7, url: "https://github.com/acme/api/pull/7", branch: "proxcloud/ct-2" },
  }),
  task({ id: "ct-3", title: "Move the tests to the new runner", state: "failed", reason: "time_limit", error: "warning: <b>the cache</b> is off", createdAt: "2026-12-29T10:00:00Z", repository: { id: 46, fullName: "acme/website" }, branch: "trunk" }),
]]])
const list = <T,>(of: Map<string, T[]>, pid: string) => of.get(pid) ?? of.set(pid, []).get(pid)!

const steps = ["queued", "starting", "working", "saving", "ready"]
const unfinished = (t: CodingTaskDetail) => steps.indexOf(t.state) >= 0 && t.state !== "ready"
function advance(pid: string, t: CodingTaskDetail) {
  if (!unfinished(t)) {
    if (t.sandboxId) db.cloud = db.cloud.filter((r) => r.projectId !== pid || r.type !== "SANDBOX" || r.externalId !== t.sandboxId)
    delete t.sandboxId
    return
  }
  t.state = steps[steps.indexOf(t.state) + 1]
  if (t.state === "working") {
    t.base = base
    t.sandboxId = sandboxId(t)
    t.deadline = new Date(Date.now() + t.minutes * 60_000).toISOString()
    db.cloud.push({
      id: db.nextId("res-sandbox"), externalId: t.sandboxId, projectId: pid, serviceId: t.serviceId,
      type: "SANDBOX", name: t.id, status: "ACTIVE", createdAt: new Date().toISOString(),
      data: { name: t.id, template: t.agent, cpu: 2, memoryGiB: 4, status: "RUNNING", shutdownTime: t.deadline },
    })
  }
  if (t.state === "ready") {
    t.change = changeInfo(t.turn)
    t.messages = [...(t.messages ?? []), { turn: t.turn, from: "agent", text: "The change is ready to review.", at: new Date().toISOString() }]
  }
}
const places = (): NonNullable<Hooks["__mockCodingPlaces"]> => hooks.__mockCodingPlaces ?? [{ serviceId: "svc-sandbox-1", name: "Hanoi", agents: agents.map((a) => a.id) }]
const refuse = (status: number, message: string): never => { throw new ApiError(status, status, message) }
const enabled = () => { if (hooks.__mockCodingOff) refuse(404, "not found") }

on("GET /project/:pid/coding/options", ({ params }) => {
  enabled()
  const repositories = installations("agents", params.pid).flatMap((i) => i.repositories ?? [])
  return { data: {
    agents, keyKinds, cpu: 2, memoryGiB: 4, minutes: { min: 10, max: 60, default: 30 },
    places: places().filter((p) => !p.off),
    repositories: repositories.map((r) => ({ id: r.id, fullName: r.full_name, defaultBranch: r.default_branch ?? "main", private: true })),
  } satisfies CodingOptions }
})

on("GET /project/:pid/coding/keys", ({ params }) => { enabled(); return { data: [...list(keys, params.pid)] } })
on("POST /project/:pid/coding/keys", ({ params, opts }) => {
  enabled()
  const body = opts.body as { name: string; kind: string; value: string }
  // A sign-in token of a person is not an API key.
  if (body.value.startsWith("sk-ant-oat")) refuse(400, "value: this is a sign-in token. Make an API key at the vendor and enter that")
  const key: CodingKey = { id: db.nextId("ck"), name: body.name, kind: body.kind, createdAt: new Date().toISOString() }
  list(keys, params.pid).push(key)
  return { data: key }
})
on("DELETE /project/:pid/coding/keys/:key", ({ params }) => {
  const own = list(keys, params.pid), i = own.findIndex((k) => k.id === params.key)
  if (i < 0) refuse(404, "key not found")
  if (list(tasks, params.pid).some((t) => unfinished(t) && t.keyId === params.key)) refuse(409, "A run uses this key. Wait for it to end, or stop it, and delete the key then. To end the key at once, do it at your vendor")
  own.splice(i, 1)
  return { data: {} }
})

on("GET /project/:pid/coding/tasks", ({ params }) => {
  enabled()
  const own = list(tasks, params.pid)
  const data = structuredClone(own.map(({ messages: _messages, base: _base, ...t }) => t))
  for (const t of own.filter(unfinished)) advance(params.pid, t)
  return { data }
})
const started = new Map<string, { body: string; task: CodingTaskDetail }>()
on("POST /project/:pid/coding/tasks", ({ params, opts }) => {
  enabled()
  const fields = opts.body as { serviceId?: string; repositoryId: number; branch: string; agent: string; model?: string; keyId: string; minutes: number; text: string }
  const idempotencyKey = opts.headers?.["Idempotency-Key"] ?? refuse(400, "Idempotency-Key is required")
  ;(hooks.__mockCodingStarts ??= []).push({ idempotencyKey, ...fields })
  const answer = hooks.__mockCodingAnswers?.shift()
  if (answer && !answer.lost) refuse(answer.status, answer.message)
  const seen = started.get(`${params.pid} ${idempotencyKey}`)
  if (seen) return seen.body === JSON.stringify(opts.body) ? { data: seen.task } : refuse(409, "This Idempotency-Key was used with a different request")
  const repository = installations("agents", params.pid).flatMap((i) => i.repositories ?? []).find((r) => r.id === fields.repositoryId)
  const agent = agents.find((a) => a.id === fields.agent)
  const key = list(keys, params.pid).find((k) => k.id === fields.keyId)
  if (!repository) return refuse(400, "repositoryId: this repository is not connected")
  if (!agent || !key || !agent.keyKinds.includes(key.kind)) return refuse(400, "keyId: this key does not fit the agent")
  if (!fields.serviceId && places().filter((p) => p.agents.includes(agent.id)).length > 1) refuse(400, `This project has ${agent.title} in several locations: name the service`)
  if (agent.modelRequired && !fields.model) refuse(400, "model is required for this agent")
  if (agent.modelFixed && fields.model) refuse(400, `model: ${agent.title} chooses its model itself. Leave the model out`)
  if (list(tasks, params.pid).filter(unfinished).length >= 2) refuse(409, "Two coding tasks of this project are running. Wait for one to end, or stop it")
  const made = task({
    title: fields.text.split("\n")[0].trim().slice(0, 80) || "Coding task", agent: agent.id, model: fields.model, keyId: key.id, branch: fields.branch, minutes: fields.minutes,
    repository: { id: repository.id, fullName: repository.full_name }, serviceId: fields.serviceId ?? places()[0]?.serviceId,
    messages: [{ turn: 1, from: "person", text: fields.text, at: new Date().toISOString() }],
  })
  list(tasks, params.pid).unshift(made)
  started.set(`${params.pid} ${idempotencyKey}`, { body: JSON.stringify(opts.body), task: made })
  if (answer) refuse(answer.status, answer.message)
  return { data: structuredClone(made) }
})

const taskRoute = "/project/:pid/coding/tasks/:task"
function findTask(params: Record<string, string>) {
  enabled()
  return list(tasks, params.pid).find((t) => t.id === params.task) ?? refuse(404, "The coding task was not found")
}
const answer = (t: CodingTaskDetail) => ({ data: structuredClone(t) })
on(`GET ${taskRoute}`, ({ params }) => {
  const t = findTask(params)
  const snapshot = answer(t)
  advance(params.pid, t)
  return snapshot
})
on(`GET ${taskRoute}/change`, ({ params }) => {
  const t = findTask(params)
  const summary = t.change ?? refuse(404, "This task has no saved change yet")
  const why = t.pull ? "published" : unfinished(t) ? "running" : ""
  const n = 8190
  return { data: {
    turn: summary.turn, digest: summary.digest, base, why, canPublish: !why,
    patch: hooks.__mockCodingLargeChange ? addedFile("large.txt", n, (`+${"x".repeat(510)}\n`).repeat(n)) :
      fixturePatch.replace("+require a name\n", `+require a name${summary.turn > 1 ? ` (turn ${summary.turn})` : ""}\n`),
    files: hooks.__mockCodingLargeChange ? [{ path: "large.txt", status: "added", added: n, deleted: 0 }] : fixtureFiles,
    warnings: hooks.__mockCodingLargeChange ? [] : [{ code: "hidden", path: unusualPath, line: 0 }, { code: "credential", path: unusualPath, line: 2 }],
  } satisfies CodingChange }
})
on(`POST ${taskRoute}/messages`, ({ params, opts }) => {
  const t = findTask(params)
  const { turn, text, keyId } = opts.body as { turn: number; text: string; keyId?: string }
  if (t.publishing || t.pull || unfinished(t) || turn !== t.turn) refuse(409, "This task cannot take a message now")
  if (t.sandboxId || hooks.__mockCodingMessageConflict) {
    hooks.__mockCodingMessageConflict = false
    t.sandboxId = sandboxId(t)
    return refuse(409, "The sandbox of the last run is still being removed. Try again in a moment")
  }
  t.turn++
  t.state = "queued"
  delete t.reason
  delete t.deadline
  if (keyId) t.keyId = keyId
  t.messages = [...(t.messages ?? []), { turn: t.turn, from: "person", text, at: new Date().toISOString() }]
  return answer(t)
})
on(`POST ${taskRoute}/stop`, ({ params }) => {
  const t = findTask(params)
  if (unfinished(t)) t.state = "stopped"
  return answer(t)
})
on(`DELETE ${taskRoute}`, ({ params }) => {
  const t = findTask(params)
  if (t.publishing) refuse(409, "Publication is in progress")
  if (t.sandboxId || unfinished(t)) {
    t.state = "stopped"
    return refuse(409, "The task is stopping. Delete it again in a moment")
  }
  const own = list(tasks, params.pid)
  own.splice(own.indexOf(t), 1)
  return { data: undefined }
})
const pendingDrafts = new WeakMap<CodingTaskDetail, { digest: string; title: string }>()
on(`POST ${taskRoute}/draft`, ({ params, opts }) => {
  const t = findTask(params)
  const body = opts.body as { digest: string; title: string }
  ;(hooks.__mockCodingDrafts ??= []).push(body)
  const next = hooks.__mockCodingDraftAnswers?.shift()
  if (next === "moved") t.change = changeInfo(++t.turn)
  if (body.digest !== t.change?.digest || unfinished(t)) return refuse(409, "The change is not the one you read. Reload it and review it again")
  const previous = pendingDrafts.get(t)
  if (previous && previous.title !== body.title) throw new ApiError(409, 409, "Retry with the saved title", { title: previous.title })
  if (t.pull) return answer(t)
  pendingDrafts.set(t, body)
  if (next === "lost") {
    t.publishing = true
    throw new ApiError(503, 503, "Publication could not be confirmed. Retry with the same title and digest", undefined, new Headers({ "Retry-After": "1" }))
  }
  t.publishing = false
  t.state = "published"
  t.pull = { number: 8, url: `https://github.com/${t.repository.fullName}/pull/8`, branch: `proxcloud/${t.id}` }
  return answer(t)
})

// Builds and runners are not offered here, so their pages look as without GitHub; their return is answered all the same.
on("GET /project/:pid/github", ({ params, query }) => {
  if (query.get("purpose") !== "agents" || hooks.__mockCodingOff) refuse(404, "not found")
  return { data: { purpose: "agents", installations: installations("agents", params.pid) } }
})
on("GET /project/:pid/github/branches", ({ params, query }) => {
  const repository = installations(query.get("purpose") ?? "builds", params.pid).find((i) => String(i.id) === query.get("linkId"))?.repositories?.find((r) => String(r.id) === query.get("repositoryId"))
  return repository ? { data: { branches: [repository.default_branch, "release/2"] } } : refuse(404, "not found")
})
on("POST /project/:pid/github/connect", ({ params, opts }) => {
  const { purpose } = opts.body as { purpose: string }
  return { data: { url: `https://github.com/login/oauth/authorize?state=${encodeURIComponent(`${purpose}:${params.pid}`)}` } }
})
// The mock's state is "<purpose>:<project>".
on("POST /github/callback", ({ opts }) => {
  const body = opts.body as { state: string; repositoryIds?: number[] }
  const [purpose, projectId] = body.state.split(":")
  if (purpose === "runners") return { data: { purpose, organization: "acme", projectId } }
  if (body.repositoryIds) granted.set(`${purpose} ${projectId}`, body.repositoryIds)
  return { data: { purpose, projectId, installations: body.repositoryIds ? installations(purpose, projectId) : available } }
})
