// Org members/roles/audit + project members + account profile.
import { ApiError, type Paging } from "@/lib/api"
import type { AccessGrant } from "@/lib/types"
import type { ProjectToken, ServiceAccount } from "@/pages/org/AccessTokens"
import type { NewWorkloadRule, WorkloadRule } from "@/pages/org/Workloads"
import { PID } from "../fixtures/platform"
import { on } from "../router"
import { accessSwitches, db } from "../db"
import { accountAuditEvents, accountDetails, accountSignInMethods, orgAuditEvents, permissionMeta } from "../fixtures/people"

// Cursor paging like the Go API: ?limit=&after=<last id> → paging.nextMarker.
function pageByCursor<T extends { id?: string }>(items: T[], query: URLSearchParams) {
  const limit = Math.max(1, Number(query.get("limit")) || 50)
  const after = query.get("after")
  const start = after ? items.findIndex((e) => e.id === after) + 1 : 0
  const page = items.slice(start, start + limit)
  const nextMarker = start + limit < items.length ? page[page.length - 1]?.id : undefined
  return { data: page, ...(nextMarker ? { paging: { nextMarker } as unknown as Paging } : {}) }
}

const guestSignInPath = "/sso/org-3f9a1c2b7d4e"
const guestMember = () => new URLSearchParams(window.location.search).has("guest-member")
on("GET /organizations/:orgId/members", () => ({
  data: guestMember() ? [...db.orgMembers, {
    sub: "user-guest", firstName: "Pat", lastName: "Guest", email: "pat@example.net", role: "OWNER",
    guest: { homeTenantId: "11111111-1111-4111-8111-111111111111" },
  }] : db.orgMembers,
}))
// An invitation, not a membership: the same answer for any address. This mock site sends no mail.
type OrgInvite = { id: string; email: string; role: string; projectIds: string[] | null; expiresAt: string; mailConfigured: boolean; inviteUrl: string }
let orgInvites: OrgInvite[] = []
on("POST /organizations/:orgId/member", ({ opts }) => {
  const body = opts.body as { email?: string; role?: string; projectIds?: string[] }
  const id = db.nextId("orginv")
  // Stands for the form the API stores an address in (equal for ASCII); the same address again replaces its invitation.
  const inv = {
    id, email: (body.email ?? "").trim().toLowerCase(), role: body.role ?? "MEMBER", projectIds: body.projectIds ?? null,
    expiresAt: new Date(Date.now() + 7 * 86400_000).toISOString(),
    mailConfigured: false, inviteUrl: `${window.location.origin}/join-organization?invite-token=tok-${id}`,
  }
  orgInvites = orgInvites.filter((x) => x.email !== inv.email)
  orgInvites.push(inv)
  const { projectIds: _, ...answer } = inv
  return { data: answer }
})
on("GET /organizations/:orgId/invites", () => ({ data: orgInvites }))
on("DELETE /organizations/:orgId/invites/:inviteId", ({ params }) => {
  orgInvites = orgInvites.filter((x) => x.id !== params.inviteId)
  return { data: {} }
})
on("PUT /organizations/:orgId/member/:sub/role", ({ params, opts }) => {
  const m = db.orgMembers.find((x) => x.sub === params.sub)
  if (m) m.role = (opts.body as { role?: string })?.role ?? m.role
  return { data: {} }
})
on("DELETE /organizations/:orgId/member/:sub", ({ params }) => {
  db.orgMembers = db.orgMembers.filter((x) => x.sub !== params.sub)
  return { data: {} }
})

// Basic is listed while it can be given, or while somebody has it.
on("GET /organizations/:orgId/roles", () => ({
  data: db.orgRoles.filter((r) => r.name !== "Basic" || accessSwitches()?.grants || db.orgMembers.some((m) => m.role === "Basic")),
}))
on("GET /organizations/:orgId/roles/permissions", () => ({ data: permissionMeta }))
on("POST /organizations/:orgId/roles", ({ opts }) => {
  const body = opts.body as { name?: string; description?: string; permissions?: string[] }
  db.orgRoles.push({ id: db.nextId("role"), name: body.name ?? "custom-role", description: body.description ?? "", permissions: body.permissions ?? [], expandedPermissions: body.permissions ?? [], builtIn: false })
  return { data: {} }
})
on("PUT /organizations/:orgId/roles/:roleId", () => ({ data: {} }))
on("DELETE /organizations/:orgId/roles/:roleId", ({ params }) => {
  db.orgRoles = db.orgRoles.filter((r) => r.id !== params.roleId)
  return { data: {} }
})

// Access grants and groups (docs/api.md). A spec empties them with __mockAccessEmpty, switches them off with __mockAccess (db.ts)
// and has one fail with __mockFail (router.ts).
if ((globalThis as { __mockAccessEmpty?: boolean }).__mockAccessEmpty) {
  db.accessGrants = []
  db.accessGroups = []
}
function needAccessSwitch() {
  if (!accessSwitches()?.grants) throw new ApiError(403, 403, "The operator has not switched on access grants and groups.")
}
const personOf = (sub: string) => {
  const m = db.orgMembers.find((x) => x.sub === sub)
  if (!m) throw new ApiError(404, 404, "No such person or group in this organization.")
  return { name: `${m.firstName} ${m.lastName}`, email: m.email }
}
const groupOf = (id: string) => {
  const g = db.accessGroups.find((x) => x.id === id)
  if (!g) throw new ApiError(404, 404, "No such person or group in this organization.")
  return g
}
for (const path of ["/organizations/:orgId/grants", "/project/:pid/grants"]) {
  on(`GET ${path}`, ({ params }) => ({
    data: db.accessGrants.filter((g) => !g.projectId || g.projectId === params.pid).map((g) => params.pid && !g.projectId ? { ...g, inherited: true } : g),
  }))
  on(`POST ${path}`, ({ params, opts }) => {
    needAccessSwitch()
    const { principal, level, resourceId, expiresAt } = opts.body as Pick<AccessGrant, "principal" | "level" | "resourceId" | "expiresAt">
    if (expiresAt && !(Date.parse(expiresAt) > Date.now())) throw new ApiError(400, 400, "expiresAt must be in the future.")
    if (principal.id === accountDetails.sub) throw new ApiError(403, 403, "You cannot give access to yourself.")
    const id = ["gr", params.pid, resourceId, principal.type, principal.id].filter(Boolean).join("_")
    const row: AccessGrant = {
      id, principal: { type: principal.type, id: principal.id, ...(principal.type === "user" ? personOf(principal.id) : { name: groupOf(principal.id).name }) },
      level, projectId: params.pid, resourceId, resourceName: db.cloud.find((r) => r.id === resourceId)?.name, expiresAt, expired: false,
      madeBy: accountDetails.sub, createdAt: new Date().toISOString(),
    }
    // One grant per person or group and place.
    db.accessGrants = [row, ...db.accessGrants.filter((g) =>
      g.principal.id !== principal.id || g.projectId !== params.pid || g.resourceId !== resourceId)]
    return { data: row }
  })
  on(`DELETE ${path}/:grantId`, ({ params }) => {
    const rest = db.accessGrants.filter((g) => g.id !== params.grantId || g.projectId !== params.pid)
    if (rest.length === db.accessGrants.length) throw new ApiError(404, 404, "Access grant not found")
    db.accessGrants = rest
    return { data: {} }
  })
}
function needProvider() {
  if (!sso.configured) throw new ApiError(409, 409, "The organization has no single sign-on provider.")
}
const groupsPath = "/organizations/:orgId/groups"
on(`GET ${groupsPath}`, () => ({ data: db.accessGroups.map((g) => ({
  ...g, memberCount: db.accessGroupMembers.filter((m) => m.groupId === g.id).length, grantCount: db.accessGrants.filter((x) => x.principal.id === g.id).length,
})) }))
const freeName = (name: string, id?: string) => {
  if (db.accessGroups.some((g) => g.id !== id && g.name.toLowerCase() === name.toLowerCase())) throw new ApiError(409, 409, "A group with this name exists already.")
}
on(`POST ${groupsPath}`, ({ opts }) => {
  needAccessSwitch()
  const { name, idpGroup } = opts.body as { name: string; idpGroup?: string }
  freeName(name)
  if (idpGroup) needProvider()
  const row = { id: db.nextId("grp"), name, idpGroup, madeBy: accountDetails.sub, createdAt: new Date().toISOString() }
  db.accessGroups.push(row)
  return { data: row }
})
// A group is filled by hand or by the provider: naming the provider's group, also the same one again, empties it.
on(`PATCH ${groupsPath}/:groupId`, ({ params, opts }) => {
  needAccessSwitch()
  const g = groupOf(params.groupId)
  const { name, idpGroup } = opts.body as { name?: string; idpGroup?: string }
  if (name) {
    freeName(name, g.id)
    g.name = name
    for (const x of db.accessGrants) if (x.principal.id === g.id) x.principal.name = name
  }
  if (idpGroup) needProvider()
  if (idpGroup !== undefined) {
    g.idpGroup = idpGroup || undefined
    db.accessGroupMembers = db.accessGroupMembers.filter((m) => m.groupId !== g.id)
  }
  return { data: g }
})
on(`DELETE ${groupsPath}/:groupId`, ({ params }) => {
  db.accessGroups = db.accessGroups.filter((g) => g.id !== params.groupId)
  db.accessGroupMembers = db.accessGroupMembers.filter((m) => m.groupId !== params.groupId)
  db.accessGrants = db.accessGrants.filter((g) => g.principal.id !== params.groupId)
  return { data: {} }
})
on(`GET ${groupsPath}/:groupId/members`, ({ params }) => ({ data: db.accessGroupMembers.filter((m) => m.groupId === params.groupId) }))
on(`POST ${groupsPath}/:groupId/members`, ({ params, opts }) => {
  needAccessSwitch()
  const { sub } = opts.body as { sub: string }
  if (groupOf(params.groupId).idpGroup) throw new ApiError(409, 409, "The identity provider fills this group.")
  const row = { groupId: params.groupId, sub, ...personOf(sub), lapsed: false, addedBy: accountDetails.sub, createdAt: new Date().toISOString() }
  db.accessGroupMembers.push(row)
  return { data: row }
})
on(`DELETE ${groupsPath}/:groupId/members/:sub`, ({ params }) => {
  db.accessGroupMembers = db.accessGroupMembers.filter((m) => m.groupId !== params.groupId || m.sub !== params.sub)
  return { data: {} }
})

// Single sign-on before it is set up: the draft the API answers on the first read (providerView in
// internal/platform/sso/handler.go), with one domain claimed and not yet verified.
const ssoIssuer = "https://auth.example.com/realms/clients/broker/org-3f9a1c2b7d4e/endpoint"
const ssoDraft = {
  configured: false, alias: "org-3f9a1c2b7d4e", redirectUri: ssoIssuer, spMetadataUrl: `${ssoIssuer}/descriptor`,
  hasSecret: false, groupRoleMap: {}, defaultProjectIds: [], autoProvision: false, trustEmail: false,
  enabled: false, enforceSso: false, breakGlassSubs: [], operatorDisabled: false,
  domains: [{ domain: "example.com", verified: false, recordName: "_proxcloud-challenge.example.com", recordValue: "c7e1d2f09a4b" }],
}
let sso: Record<string, unknown> = new URLSearchParams(window.location.search).has("guest-sso") ? {
  ...ssoDraft,
  configured: true, guestsPossible: true, guestAccess: "", protocol: "oidc", enabled: true,
  providerName: "Partner sign-in", clientId: "example-client", hasSecret: true,
  discoveryUrl: "https://login.microsoftonline.com/22222222-2222-4222-8222-222222222222/v2.0/.well-known/openid-configuration",
} : ssoDraft
export const ssoConfigured = () => sso.configured === true
on("GET /organizations/:orgId/sso", () => ({ data: sso }))
on("DELETE /organizations/:orgId/sso", () => {
  sso = ssoDraft
  return { data: {} }
})
// A save keeps what the body leaves out, as the API does for defaultProjectIds. For e2e specs,
// __mockSsoPuts lists the bodies sent.
on("PUT /organizations/:orgId/sso", ({ opts }) => {
  const body = opts.body as Record<string, unknown>
  ;((globalThis as { __mockSsoPuts?: unknown[] }).__mockSsoPuts ??= []).push(body)
  const { clientSecret, ...rest } = body
  sso = { ...sso, ...rest, configured: true, hasSecret: Boolean(clientSecret) || Boolean(sso.hasSecret) }
  if (sso.guestsPossible) sso.guestSignInPath = sso.guestAccess ? guestSignInPath : undefined
  return { data: sso }
})
on("GET /organizations/:orgId/audit", ({ query }) => pageByCursor(orgAuditEvents, query))
on("GET /organizations/:orgId/audit/export", () => ({
  data: new Response(new Blob(["id,timestamp,action,outcome\nevt-1,2026-07-10T09:15:00Z,server.start,SUCCESS\n"], { type: "text/csv" })),
}))

const accounts: (ServiceAccount & { projectId: string })[] = [
  { id: "sa_moved", name: "Old inventory", projectId: PID, madeBy: "user-alice", level: "read", disabled: true, disabledReason: "project_moved" },
  { id: "sa_workloads", name: "Build inventory", projectId: PID, madeBy: "user-alice", level: "read", disabled: false },
]
const workloads = new Map<string, WorkloadRule[]>([["sa_workloads", [{
  id: "wi_refused", kind: "github", repository: "example/inventory", branch: "main",
  audience: "proxcloud-wi_refused", tokenUrl: "https://api.example.com/api/v1/iam/token",
  madeBy: "user-alice", createdAt: "2026-12-28T09:00:00Z", lastUsedAt: "2026-12-29T10:00:00Z",
  lastRefusedAt: "2026-12-30T10:30:00Z", lastRefusal: "The workflow runs on another branch.",
}]]])
// Only the create response contains the secret, never the list or the mock store.
let projectTokens: (ProjectToken & { projectId: string; accountId?: string })[] = []
const servicePath = "/project/:pid/service-accounts"
on(`GET ${servicePath}`, ({ params, query }) => {
  const sub = query.get("tokenMadeBy")
  return { data: accounts.filter((a) => a.projectId === params.pid && (!sub || projectTokens.some((t) =>
    t.accountId === a.id && t.madeBy === sub && Date.parse(t.expiresAt) > Date.now()) || workloads.get(a.id)?.some((rule) => rule.madeBy === sub))) }
})
on(`POST ${servicePath}`, ({ params, opts }) => {
  const { name, level } = opts.body as { name: string; level: string }
  const row = { id: db.nextId("sa"), projectId: params.pid, name, level, madeBy: accountDetails.sub, disabled: false }
  accounts.unshift(row)
  return { data: row }
})
on(`PATCH ${servicePath}/:accountId`, ({ params, opts }) => {
  const row = accounts.find((a) => a.projectId === params.pid && a.id === params.accountId)
  if (!row) throw new ApiError(404, 404, "Service account not found")
  row.disabled = (opts.body as { disabled: boolean }).disabled
  if (row.disabled) projectTokens = projectTokens.filter((t) => t.accountId !== row.id)
  else delete row.disabledReason
  return { data: row }
})
on(`DELETE ${servicePath}/:accountId`, ({ params }) => {
  const index = accounts.findIndex((a) => a.projectId === params.pid && a.id === params.accountId)
  if (index < 0) throw new ApiError(404, 404, "Service account not found")
  accounts.splice(index, 1)
  projectTokens = projectTokens.filter((t) => t.accountId !== params.accountId)
  workloads.delete(params.accountId)
  return { data: {} }
})

const workloadPath = `${servicePath}/:accountId/workloads`
function workloadAccount({ pid, accountId }: Record<string, string>) {
  const account = accounts.find((a) => a.projectId === pid && a.id === accountId)
  if (!account) throw new ApiError(404, 404, "Service account not found")
  return account
}

on(`GET ${workloadPath}`, ({ params }) => ({
  data: workloads.get(workloadAccount(params).id) ?? [],
}))
on(`POST ${workloadPath}`, ({ params, opts }) => {
  const account = workloadAccount(params)
  if (!accessSwitches()?.workloadIdentity) throw new ApiError(403, 403, "The operator has switched off workload identity.")
  if (account.disabled || account.level === "full") throw new ApiError(409, 409, "This service account cannot have workloads.")
  const input = opts.body as NewWorkloadRule
  const current = workloads.get(account.id) ?? []
  const branch = input.kind === "github" ? input.branch || "main" : ""
  if (current.some((rule) => rule.kind === "github" && input.kind === "github"
    ? rule.repository.toLowerCase() === input.repository.toLowerCase() && rule.branch === branch
    : rule.kind === "kubernetes" && input.kind === "kubernetes" && rule.clusterId === input.clusterId &&
      rule.namespace === input.namespace && rule.account === input.account)) {
    throw new ApiError(409, 409, "A rule for this workload already exists.")
  }
  if (current.length >= 20) throw new ApiError(409, 409, "This service account already has 20 workload rules.")
  const id = db.nextId("wi")
  const row = {
    ...(input.kind === "github" ? { ...input, branch } : {
      ...input, clusterName: db.cloud.find((resource) => resource.id === input.clusterId)?.data?.cluster?.name,
    }),
    id, tokenUrl: "https://api.example.com/api/v1/iam/token", audience: `proxcloud-${id}`,
    madeBy: accountDetails.sub, createdAt: new Date().toISOString(),
  }
  workloads.set(account.id, [row, ...current])
  return { data: row }
})
on(`DELETE ${workloadPath}/:ruleId`, ({ params }) => {
  const account = workloadAccount(params)
  const current = workloads.get(account.id) ?? []
  const remaining = current.filter((rule) => rule.id !== params.ruleId)
  if (remaining.length === current.length) throw new ApiError(404, 404, "Workload not found")
  workloads.set(account.id, remaining)
  return { data: {} }
})

for (const path of ["/project/:pid/access-tokens", `${servicePath}/:accountId/access-tokens`]) {
  on(`GET ${path}`, ({ params }) => ({ data: projectTokens.filter((t) => t.projectId === params.pid && t.accountId === params.accountId) }))
  on(`POST ${path}`, ({ params, opts }) => {
    const { name, level, expiresAt } = opts.body as { name: string; level: string; expiresAt: string }
    const now = Date.now()
    if (!(Date.parse(expiresAt) > now && Date.parse(expiresAt) <= now + 365 * 86_400_000)) {
      throw new ApiError(400, 400, "expiresAt must be in the future and within 365 days.")
    }
    if (params.accountId) {
      const account = accounts.find((a) => a.projectId === params.pid && a.id === params.accountId)
      const levels = ["metrics", "read", "manage", "full"]
      if (!account || account.disabled || levels.indexOf(level) > levels.indexOf(account.level)) {
        throw new ApiError(403, 403, "The service account is disabled or does not hold this level.")
      }
    }
    const token = "pct_" + Array.from(crypto.getRandomValues(new Uint8Array(20)), (b) => b.toString(16).padStart(2, "0")).join("")
    const row = { id: db.nextId("pct"), projectId: params.pid, accountId: params.accountId, madeBy: accountDetails.sub,
      name, level, expiresAt, createdAt: new Date(now).toISOString(), hint: token.slice(0, 8) + "…" + token.slice(-4) }
    projectTokens.unshift(row)
    return { data: { ...row, token } }
  })
  on(`DELETE ${path}/:id`, ({ params }) => {
    projectTokens = projectTokens.filter((t) => t.projectId !== params.pid || t.accountId !== params.accountId || t.id !== params.id)
    return { data: {} }
  })
}

on("GET /project/:pid/members", () => ({ data: db.projectMembers }))
on("POST /project/:pid/members", () => ({ data: {} }))
on("PUT /project/:pid/members/:sub/role", ({ params, opts }) => {
  const m = db.projectMembers.find((x) => x.sub === params.sub)
  if (m) m.role = (opts.body as { role?: string })?.role ?? m.role
  return { data: {} }
})
on("DELETE /project/:pid/members", ({ query }) => {
  const sub = query.get("sub")
  db.projectMembers = db.projectMembers.filter((x) => x.sub !== sub)
  return { data: {} }
})

// "?unproven" previews an account whose address is not confirmed, "?unproven=mail" on a site whose sign-in service can
// mail a confirmation.
on("GET /account/details", () => {
  if (guestMember()) return { data: { ...accountDetails, emailConfirmedAt: undefined, guestSignInPath } }
  const unproven = new URLSearchParams(window.location.search).get("unproven")
  return { data: unproven === null ? accountDetails : { ...accountDetails, emailConfirmedAt: undefined, canConfirmEmail: unproven === "mail" } }
})
on("GET /account/audit", ({ query }) => pageByCursor(accountAuditEvents, query))
on("GET /account/sign-in-methods", () => ({ data: accountSignInMethods }))
on("POST /account/name", ({ opts }) => {
  const body = opts.body as { firstName?: string; lastName?: string }
  accountDetails.firstName = body.firstName ?? accountDetails.firstName
  accountDetails.lastName = body.lastName ?? accountDetails.lastName
  return { data: accountDetails }
})
