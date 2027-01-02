import { on } from "../router"

const mail = {
  serviceId: "svc-proxmox-01", serviceName: "Primary Proxmox", appName: "mail", note: "", by: "", decidedAt: null as string | null,
  wanted: true, applied: true, open: false, askedAt: "2026-12-30T08:15:00Z",
}
const requests = [
  { ...mail, id: "app-mail-01", state: "ASKED", projectId: "prj-0001", projectName: "acme-production", domain: "example.org", hostName: "mx.example.org",
    serverId: "114", uuid: "6f0c6c52-5a0e-4a7e-9a39-0d5d1c1b0a01", publicIp: "203.0.113.24", mailboxIp: "203.0.113.25", pointer: ["static-24.example.net."] },
  { ...mail, id: "app-mail-02", state: "REFUSED", wanted: false, projectId: "prj-0002", projectName: "acme-staging", domain: "example.com", hostName: "mx.example.com",
    serverId: "131", uuid: "6f0c6c52-5a0e-4a7e-9a39-0d5d1c1b0a02", publicIp: "203.0.113.31", mailboxIp: "203.0.113.32", pointer: [],
    note: "Use the relay of this site.", by: "operator", decidedAt: "2026-12-29T10:00:00Z" },
]
let held = [
  { id: "app-mail-00-gateway", ip: "203.0.113.19", networkId: "public", serviceId: "svc-proxmox-01", serviceName: "Primary Proxmox", projectId: "prj-0001",
    domain: "example.net", points: "mx.example.net leads here", heldSince: "2026-12-28T16:40:00Z" },
]

on("GET /admin/outbound-mail", () => ({ data: { requests: requests.map((r) => ({ ...r })), held } }))
on("PUT /admin/outbound-mail/:appId", ({ params, opts }) => {
  const row = requests.find((r) => r.id === params.appId)
  if (!row) return { errors: { code: 404, message: "App not found" } }
  const { state, uuid, note } = (opts.body ?? {}) as { state: string; uuid: string; note?: string }
  if (uuid !== row.uuid) return { errors: { code: 409, message: "The mail gateway has changed. Reload the request." } }
  Object.assign(row, { state, note: note ?? "", by: "operator", decidedAt: new Date().toISOString(), open: row.wanted && state === "ALLOWED" })
  return { data: { ...row } }
})
on("DELETE /admin/outbound-mail/held/:id", ({ params }) => {
  if (!held.some((a) => a.id === params.id)) return { errors: { code: 404, message: "Held address not found" } }
  held = held.filter((a) => a.id !== params.id)
  return {}
})
