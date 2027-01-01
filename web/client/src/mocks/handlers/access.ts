// People who were given access, and the servers shared one by one. "?as=" picks the person for the life of the page:
//   shared          two servers and no project        shared-project  their own projects and a server
//   viewer          Viewer, role MEMBER               editor          Editor, role Basic
//   full            Full access, role Basic           reader          Full access, and a member whose role only reads
// Without it /init does not say what the person may do, as an API before 0.20. What is switched on: accessSwitches (../db).
import { ApiError, type Envelope } from "@/lib/api"
import type { SandboxApiKey, SharedServer } from "@/lib/types"
import { db } from "../db"
import { organizations } from "../fixtures/platform"
import { mockProfile } from "../enabled"
import { before, on, type MockRequest } from "../router"

const keys = ["project:cloud_resource:read", "project:cloud_resource:manage", "project:cloud_resource:api_access"]
const levels: Record<string, { level: string; role: string; held: string[]; member?: true }> = {
  viewer: { level: "read", role: "MEMBER", held: keys.slice(0, 1) },
  editor: { level: "manage", role: "Basic", held: keys.slice(0, 2) },
  full: { level: "full", role: "Basic", held: keys },
  reader: { level: "full", role: "AUDITOR", held: keys, member: true },
}
const as = new URLSearchParams(window.location.search).get("as") ?? ""
const grant = levels[as]

const server = (n: number, name: string, level: SharedServer["level"], expiresAt?: string): SharedServer => ({
  id: `shared-server-${n}`, name, status: "ACTIVE", addresses: [`192.0.2.${10 + n}`], vcpus: 2, memoryMB: 4096, diskGB: 40,
  projectName: "web-shop", organizationName: "Example Partner", level, expiresAt,
})
// A spec takes a server away by changing this list (e2e/shared-servers.spec.ts).
export const sharedServers: SharedServer[] = as.startsWith("shared")
  ? [server(1, "shop-web-01", "operate", "2030-06-30T12:00:00Z"), server(2, "shop-db-01", "read")]
  : []

// What GET /init/{projectId} adds.
export const menuAccess = grant || as.startsWith("shared")
  ? { currentUserPermissions: grant?.held ?? keys }
  : {}

if (as === "shared") {
  db.projects = []
  organizations.length = 0
}
if (grant) {
  db.projects = [{ ...db.projects[0], memberships: grant.member ? [{ sub: mockProfile.sub, role: "MEMBER" }] : [] }]
  organizations[0] = {
    ...organizations[0], currentUserRole: grant.role,
    currentUserPermissions: grant.role === "MEMBER" ? ["organization:read", "project:create", "project:cloud_resource:*"]
      : grant.member ? ["organization:read", keys[0]] : [],
  }
}

const closed = /^\/(project\/[^/]+\/(billing|members|access-tokens|service-accounts|sandbox-api-keys|registry\/tokens)|project-invites\/project\/)/
const reads = /\/(init|resource|preview)$/
const refuse = (permission: string, by: { role: string; roleIn: string }) => {
  const { id, name } = db.projects[0]
  throw new ApiError(403, 403, "You do not have permission to perform this action on this project", {
    code: "permission_missing", permission, project: { id, name }, ...by, grantedBy: ["OWNER", "ADMIN"],
  })
}
// A person's own keys: given access does not count for them.
const ownKeys = /^\/project\/[^/]+\/(sandbox-api-keys|registry\/tokens)/

// What the API answers somebody with given access, before the handler of the route.
before(({ method, path, opts }: MockRequest): Envelope<unknown> | undefined => {
  if (!grant) return
  if (grant.member) {
    if (ownKeys.test(path)) refuse(path.includes("/registry/") ? keys[2] : keys[1], { role: grant.role, roleIn: "organization" })
  } else if (closed.test(path)) throw new ApiError(404, 404, "Project not found")
  if (/^\/organizations\/[^/]+\/members$/.test(path) && grant.role === "Basic") throw new ApiError(403, 403, "You do not have permission to perform this action")
  if (!path.startsWith("/project/")) return
  if (path.endsWith("/cost-info")) return { data: { currency: "USD" } }
  const need = /\/s3-(credentials|keys)/.test(path) ? keys[2] : keys[1]
  const action = (opts.body as { action?: string } | undefined)?.action ?? ""
  const reading = need === keys[1] && ((method === "GET" && !path.includes("/registry/attachments")) || reads.test(path) || /^(LIST|GET|PUBLIC)_/.test(action))
  if (!reading && !grant.held.includes(need)) refuse(need, { role: grant.level, roleIn: "grant" })
})

const find = (id: string) => {
  const s = sharedServers.find((x) => x.id === id)
  if (!s) throw new ApiError(404, 404, "Server not found")
  return s
}
const sandboxKeys: SandboxApiKey[] = []
on("GET /project/:pid/sandbox-api-keys", () => ({ data: [...sandboxKeys] }))
on("POST /project/:pid/sandbox-api-keys", ({ opts }) => {
  const key: SandboxApiKey = { id: db.nextId("sbk"), name: (opts.body as { name?: string }).name ?? "", hint: "e2b_…mock", createdAt: new Date().toISOString() }
  sandboxKeys.push(key)
  return { data: { ...key, key: "e2b_mock-key-shown-once" } }
})
on("DELETE /project/:pid/sandbox-api-keys/:id", ({ params }) => {
  sandboxKeys.splice(0, sandboxKeys.length, ...sandboxKeys.filter((k) => k.id !== params.id))
  return { data: {} }
})
on("GET /shared-servers", () => ({ data: [...sharedServers] }))
on("GET /shared-servers/:id", ({ params }) => ({ data: { ...find(params.id) } }))
on("POST /shared-servers/:id/action", ({ params, opts }) => {
  const s = find(params.id)
  if (s.level !== "operate") {
    throw new ApiError(403, 403, "You do not have permission to perform this action on this server", {
      code: "permission_missing", permission: keys[1], role: s.level, roleIn: "grant",
    })
  }
  s.status = (opts.body as { action?: string }).action === "STOP" ? "SHUTOFF" : "ACTIVE"
  return { data: {} }
})
