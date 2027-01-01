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
  hosts: {
    iso: "proxmox.iso", isoSHA256: "0".repeat(64), baseURL: "http://192.0.2.10:3000", cidr: "198.51.100.0/24", gateway: "198.51.100.1", dns: "192.0.2.53", domain: "pve.example",
    filesystem: "zfs", sshKeys: ["ssh-ed25519 AAAA ops@example"], mailto: "ops@example.com", country: "de", keyboard: "en-us", timezone: "Europe/Berlin", testTarget: "192.0.2.80:443",
  },
  rental: {
    service: { bridge: "vmbr8", cidr: "192.0.2.0/24", gateway: "192.0.2.1", agentFirst: "192.0.2.20", agentLast: "192.0.2.60", allow: ["192.0.2.10:6385"], conductorCidr: "192.0.2.10/32" },
    dns: ["192.0.2.53"], images: [{ slug: "debian-13", name: "Debian 13" }], classes: [{ slug: "m1", name: "Small", vcpus: 16, ramMb: 65536, diskGb: 960 }],
  },
}
// New nodes. The API has one on its way at a time; here two show more of the page.
const host = (n: number, node: string, state: string, more: Doc = {}): Doc => ({
  id: `host-${n}`, service_id: "svc-proxmox-01", node, address: `198.51.100.1${n}`, serial: `NEW-000${n}a`, data_mac: `02:00:00:00:01:0${n}`, system_id: "1",
  bmc_address: `https://192.0.2.7${n}`, state, closed: false, created_at: at, created_by: "operator",
  found: {
    check: 7, at, hardware: { Manufacturer: "Example", Model: "Server 2U", BIOSVersion: "2.1", CPU: "Example CPU 32-Core", Sockets: 2, PCI: [] },
    macs: [`02:00:00:00:01:0${n}`, `02:00:00:00:02:0${n}`],
    disks: [{ name: "/dev/nvme0n1", serial: `SYS-${n}A`, size_bytes: 480103981056 }, { name: "/dev/nvme1n1", serial: `DATA-${n}B`, size_bytes: 3840755982336 }],
  },
  ...more,
})
const approved = (n: number): Doc => ({ root_disk: `SYS-${n}A`, approved_by: "operator", approved_at: at, installed_at: at, joined_at: at, bmc_address: "" })
const hosts: Doc[] = [
  host(6, "pve6", "checked"),
  host(5, "pve5", "stopped", {
    ...approved(5), closed: true, reason: "From a customer network on pve5: 198.51.100.15:8006 answered.",
    test: { state: "failed", message: "From a customer network on pve5: 198.51.100.15:8006 answered.", left: ["network pcprobe"] },
  }),
  host(4, "pve4", "open", { ...approved(4), opened_at: at, test: { state: "passed", message: "Customers' networks end on this node, as they must." } }),
]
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

const changeHost = (id: string, from: string[], to: (h: Doc) => Doc) => {
  const h = hosts.find((x) => x.id === id)
  if (!h) throw missing()
  if (!from.includes(h.state)) throw new ApiError(409, 409, `a node that is ${h.state} cannot be changed like this`)
  return { data: structuredClone(Object.assign(h, { reason: undefined, step: undefined, waiting_for: undefined }, to(h))) }
}
on(`GET ${base}/hosts`, () => ({ data: structuredClone(hosts) }))
on(`GET ${base}/hosts/:id`, ({ params }) => {
  const h = hosts.find((x) => x.id === params.id)
  if (!h) throw missing()
  return { data: structuredClone(h) }
})
on(`POST ${base}/hosts`, ({ opts }) => {
  const { bmc_username: _user, bmc_password: _password, ...identity } = opts.body as Doc
  if (hosts.some((h) => !["open", "cancelled"].includes(h.state))) throw new ApiError(409, 409, "another new node is still on its way for this provider")
  hosts.unshift(host(hosts.length + 4, "", "checking", { found: undefined, step: "host_enroll", waiting_for: "the engine is logging in to the BMC", ...identity }))
  return { data: structuredClone(hosts[0]) }
})
on(`POST ${base}/hosts/:id/install`, ({ params, opts }) => changeHost(params.id, ["checked"], (h) => {
  const { serial, root_disk, check } = opts.body as Doc
  if (serial !== h.serial) throw new ApiError(409, 409, "the typed chassis serial does not match")
  if (check !== h.found.check) throw new ApiError(409, 409, "the server needs approval for its latest check")
  return { state: "installing", root_disk, approved_by: "operator", approved_at: at, step: "host_install_run", waiting_for: "the Proxmox installer to switch the server off" }
}))
on(`POST ${base}/hosts/:id/retry`, ({ params }) => changeHost(params.id, ["stopped"], (h) => h.installed_at
  ? { state: "joining" } : { state: "checking", found: undefined, approved_by: undefined, approved_at: undefined, root_disk: undefined, step: "host_enroll" }))
on(`POST ${base}/hosts/:id/cancel`, ({ params }) => changeHost(params.id, ["checked", "installed", "stopped", "tested", "cancelled"], () => (
  { state: "cancelled", closed: false, bmc_address: "", reason: "The power of the server was not touched: if it still runs, switch it off by hand" })))
