// Physical servers: one of each state an operator acts on. A change stays for the session.
import { ApiError } from "@/lib/api"
import { on } from "../router"

type Doc = Record<string, any>
const base = "/admin/metal"
const at = "2026-05-01T12:00:00Z"
const machine = (n: number, stock_state: string, more: Doc = {}): Doc => ({
  id: `metal-${n}`, enrolled_at: at, enrolled_by: "operator", qualification_ref: `OPS-${n}`, class: "m1", stock_state,
  identity: {
    site: "default", serial: `SN-000${n}`, system_id: "System.Embedded.1", data_mac: `02:00:00:00:00:0${n}`, disk_serials: [`DISK-${n}A`, `DISK-${n}B`],
    switch: "leaf-1", switch_port: `Ethernet${n}`, wire_vlan: 3000 + n, proxmox_node: "pve1",
  },
  ...more,
})
const machines = [
  machine(1, "available", { node_uuid: "uuid-1", root_disk: "DISK-1A" }),
  machine(2, "leased", { class: undefined }),
  machine(3, "quarantined", { node_uuid: "uuid-3", root_disk: "DISK-3A", stock_reason: "disk DISK-3B was not found by the inspection" }),
]
const leases: Doc[] = [{
  id: "lease-1", project_id: "prj-0001", machine_id: "metal-2", request_id: "req-1", approval_ref: "OPS-9", generation: 4, revision: 3,
  state: "offline_handover_verified", assignment_mode: "dedicated", created_at: at, created_by: "operator",
}]
const receipts: Doc[] = [
  { revision: 2, state: "reserved", action: "reconcile_ironic", evidence_ref: "OPS-10", recorded_at: at, recorded_by: "operator", ironic: { outcome: "engine_record_only" } },
  { revision: 3, state: "offline_handover_verified", action: "verify_offline_handover", evidence_ref: "OPS-11", recorded_at: at, recorded_by: "operator" },
]
const limits: Doc[] = [{ project_id: "prj-0001", max_machines: 2, rentals: 0, iso: true }]
const nodes: Doc[] = [{ node: "pve1", evidence_ref: "WIRE-1", qualified_at: at, qualified_by: "operator" }]
const site = {
  site: "default", serviceId: "svc-proxmox-01", wire: { bridge: "vmbr9", mtu: 1450, portTemplate: "debian-13", portStorage: "local-lvm" },
  engine: { url: "https://engine.example:6386" },
  rental: {
    service: { bridge: "vmbr8", cidr: "192.0.2.0/24", gateway: "192.0.2.1", agentFirst: "192.0.2.20", agentLast: "192.0.2.60", allow: ["192.0.2.10:6385"], conductorCidr: "192.0.2.10/32" },
    dns: ["192.0.2.53"], images: [{ slug: "debian-13", name: "Debian 13" }], classes: [{ slug: "m1", name: "Small", vcpus: 16, ramMb: 65536, diskGb: 960 }],
  },
}
const missing = () => new ApiError(404, 404, "Metal record or project not found")
const find = (id: string) => {
  const m = machines.find((x) => x.id === id)
  if (!m) throw missing()
  return m
}

on(`GET ${base}/machines`, () => ({ data: structuredClone(machines) }))
on(`POST ${base}/machines`, ({ opts }) => {
  const n = machines.length + 1
  machines.push(machine(n, "enrolled", { ...(opts.body as Doc), class: undefined }))
  return { data: structuredClone(machines.at(-1)) }
})
on(`PUT ${base}/machines/:id/engine`, ({ params, opts }) => {
  const { class: c, root_disk } = opts.body as Doc
  return { data: structuredClone(Object.assign(find(params.id), { class: c, root_disk })) }
})
on(`PUT ${base}/machines/:id/identity`, ({ params, opts }) => ({ data: structuredClone(Object.assign(find(params.id), opts.body as Doc)) }))
on(`POST ${base}/machines/:id/retire`, ({ params, opts }) => ({
  data: structuredClone(Object.assign(find(params.id), { stock_state: "retired", stock_reason: `written off, evidence ${(opts.body as Doc).evidence_ref}` })),
}))
for (const action of ["prepare", "release-quarantine"]) {
  on(`POST ${base}/machines/:id/${action}`, ({ params }) => {
    Object.assign(find(params.id), { stock_state: "preparing", stock_reason: undefined, node_uuid: `uuid-${params.id}` })
    return { data: { machine_id: params.id, step: "enroll", since: at } }
  })
}
on(`GET ${base}/machines/:id/maintenance`, ({ params }) => ({
  data: { machine_id: params.id, since: at, ...(find(params.id).stock_state === "preparing" ? { step: "manage", waiting_for: "the server to be off" } : { step: "quarantined" }) },
}))
on(`GET ${base}/leases`, () => ({ data: structuredClone(leases) }))
on(`GET ${base}/leases/:id/receipts`, () => ({ data: structuredClone(receipts) }))
on(`GET ${base}/leases/:id/port`, () => ({ data: { stage_wanted: "customer", stage_seen: "customer", verified: true, checked_at: at } }))
on(`POST ${base}/leases/:id/port`, () => ({ data: { stage_wanted: "closed", stage_seen: "customer", verified: false } }))
on(`POST ${base}/leases/:id/transitions`, ({ opts }) => {
  const l = leases[0], { evidence_ref, action } = opts.body as Doc
  Object.assign(l, { state: "returning", revision: l.revision + 1 })
  receipts.push({ revision: l.revision, state: l.state, action, evidence_ref, recorded_at: at, recorded_by: "operator" })
  return { data: receipts.at(-1) }
})
on(`GET ${base}/site`, () => ({ data: site }))
on(`GET ${base}/projects`, () => ({ data: structuredClone(limits) }))
on(`PUT ${base}/projects/:id/limit`, ({ params, opts }) => {
  const { max_machines } = opts.body as Doc
  const row = limits.find((l) => l.project_id === params.id)
  if (row) row.max_machines = max_machines
  else limits.push({ project_id: params.id, max_machines, rentals: 0, iso: false })
  return { data: opts.body }
})
on(`GET ${base}/qualifications`, () => ({ data: structuredClone(nodes) }))
on(`POST ${base}/qualifications`, ({ opts }) => {
  nodes.push({ ...(opts.body as Doc), qualified_at: at, qualified_by: "operator" })
  return { data: nodes.at(-1) }
})
on(`GET ${base}/wire-script`, ({ query }) => ({ data: new Response(`# wire of ${query.get("node")} on ${query.get("port")}\n`) }))
