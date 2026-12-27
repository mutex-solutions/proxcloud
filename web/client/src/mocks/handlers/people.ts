// Org members/roles/audit + project members + account profile.
import { ApiError, type Paging } from "@/lib/api"
import { on } from "../router"
import { db } from "../db"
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

on("GET /organizations/:orgId/members", () => ({ data: db.orgMembers }))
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

on("GET /organizations/:orgId/roles", () => ({ data: db.orgRoles }))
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

// Single sign-on before it is set up: the draft the API answers on the first read (providerView in
// internal/platform/sso/handler.go), with one domain claimed and not yet verified.
const ssoIssuer = "https://auth.example.com/realms/clients/broker/org-3f9a1c2b7d4e/endpoint"
let sso: Record<string, unknown> = {
  configured: false, alias: "org-3f9a1c2b7d4e", redirectUri: ssoIssuer, spMetadataUrl: `${ssoIssuer}/descriptor`,
  hasSecret: false, groupRoleMap: {}, defaultProjectIds: [], autoProvision: false, trustEmail: false,
  enabled: false, enforceSso: false, breakGlassSubs: [], operatorDisabled: false,
  domains: [{ domain: "example.com", verified: false, recordName: "_proxcloud-challenge.example.com", recordValue: "c7e1d2f09a4b" }],
}
on("GET /organizations/:orgId/sso", () => ({ data: sso }))
// A save keeps what the body leaves out, as the API does for defaultProjectIds. For e2e specs,
// __mockSsoPuts lists the bodies sent.
on("PUT /organizations/:orgId/sso", ({ opts }) => {
  const body = opts.body as Record<string, unknown>
  ;((globalThis as { __mockSsoPuts?: unknown[] }).__mockSsoPuts ??= []).push(body)
  const { clientSecret, ...rest } = body
  sso = { ...sso, ...rest, configured: true, hasSecret: Boolean(clientSecret) || Boolean(sso.hasSecret) }
  return { data: sso }
})
on("GET /organizations/:orgId/audit", ({ query }) => pageByCursor(orgAuditEvents, query))
on("GET /organizations/:orgId/audit/export", () => ({
  data: new Response(new Blob(["id,timestamp,action,outcome\nevt-1,2026-07-10T09:15:00Z,server.start,SUCCESS\n"], { type: "text/csv" })),
}))

// Only the create response contains the secret, never the list or the mock store.
let projectTokens: { id: string; projectId: string; name: string; level: string; hint: string; createdAt: string; expiresAt: string }[] = []
on("GET /project/:pid/access-tokens", ({ params }) => ({ data: projectTokens.filter((t) => t.projectId === params.pid) }))
on("POST /project/:pid/access-tokens", ({ params, opts }) => {
  const { name, level, expiresAt } = opts.body as { name: string; level: string; expiresAt: string }
  const now = Date.now()
  if (!(Date.parse(expiresAt) > now && Date.parse(expiresAt) <= now + 365 * 86_400_000)) {
    throw new ApiError(400, 400, "expiresAt must be in the future and within 365 days.")
  }
  const token = "pct_" + Array.from(crypto.getRandomValues(new Uint8Array(20)), (b) => b.toString(16).padStart(2, "0")).join("")
  const row = { id: db.nextId("pct"), projectId: params.pid, name, level, expiresAt, createdAt: new Date(now).toISOString(), hint: token.slice(0, 8) + "…" + token.slice(-4) }
  projectTokens.unshift(row)
  return { data: { ...row, token } }
})
on("DELETE /project/:pid/access-tokens/:id", ({ params }) => {
  projectTokens = projectTokens.filter((t) => t.projectId !== params.pid || t.id !== params.id)
  return { data: {} }
})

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

// "?unproven" previews an account whose address is not confirmed.
on("GET /account/details", () => ({
  data: new URLSearchParams(window.location.search).has("unproven") ? { ...accountDetails, emailConfirmedAt: undefined } : accountDetails,
}))
on("GET /account/audit", ({ query }) => pageByCursor(accountAuditEvents, query))
on("GET /account/sign-in-methods", () => ({ data: accountSignInMethods }))
on("POST /account/name", ({ opts }) => {
  const body = opts.body as { firstName?: string; lastName?: string }
  accountDetails.firstName = body.firstName ?? accountDetails.firstName
  accountDetails.lastName = body.lastName ?? accountDetails.lastName
  return { data: accountDetails }
})
