import { ApiError } from "@/lib/api"
import { db } from "../db"
import { on } from "../router"

type Doc = Record<string, any>
const base = "/admin/migrations"
const network = { address: "192.0.2.14", prefix: 24, gateway: "192.0.2.1", mac: "02:00:00:00:00:01", dns: [] }
const inspection = {
  os: "linux", bootDisk: 0, clean: true, cloudInit: true, agentInstalled: false,
  nics: [{ name: "eth0", addresses: ["192.0.2.14"] }],
}
const rows: Doc[] = ["checking", "copying", "repairing", "ready-one", "ready-two", "attention", "going-live", "live", "cancelling", "cancelled"].map((id, i) => {
  const state = id.startsWith("ready-") ? "ready" : id
  const wasReady = ["ready", "going-live", "live"].includes(state)
  const done = wasReady || state === "repairing" || state === "attention"
  return {
    id, state, wasReady, revision: id === "ready-one" ? 8 : id === "ready-two" ? 12 : 5,
    serviceId: "svc-proxmox-01", projectId: id === "ready-two" ? "prj-0002" : "prj-0001",
    storage: "fast", node: "node1", firmware: "bios", updatedAt: "2026-05-01T12:00:00Z",
    disks: [{ source: `files:import/${id}.raw`, slot: "virtio0", bytes: 8 * 2 ** 30, result: done ? "ok" : "" }],
    vm: { vmid: 200 + i, task: state === "copying" ? { action: "copy", upid: "copy-task" } : {}, disks: done ? { virtio0: `fast:vm-${200 + i}-disk-0` } : {} },
    repair: id === "ready-one" ? { status: "repaired", iso: "local:iso/repair.iso", agent: "firstBoot", inspection, network }
      : state === "repairing" ? { status: "inspect", network }
      : state === "attention" ? { status: "failed", inspection: { ...inspection, clean: false }, network } : { status: "skipped" },
    reason: state === "attention" ? "Check the guest file system" : "",
    target: ["going-live", "live"].includes(state) ? { name: `copy-${i}`, flavorId: "small", networkId: "private-1" } : undefined,
    serverId: state === "live" ? "cr-0001" : undefined,
  }
})

on("GET /admin/flavors", () => ({ data: [{ slug: "small", vcpus: 2, ramMb: 2048, active: true }] }))
on(`GET ${base}`, () => ({ data: structuredClone(rows).map((m) => {
  if (m.state === "ready") {
    if (!db.projects.some((p) => p.id === m.projectId && p.status === "ENABLED")) m.projectInactive = true
    if (db.services.some((s) => s.id === m.serviceId && s.status === "DISABLED")) m.providerDisabled = true
  }
  return m
}) }))
on(`GET ${base}/:id`, ({ params }) => ({ data: structuredClone(rows.find((m) => m.id === params.id)) }))
on(`POST ${base}`, ({ opts }) => {
  const { disks, network, ...settings } = opts.body as Doc
  const m = {
    ...settings, id: db.nextId("copy"), revision: 1, state: "checking", wasReady: false, updatedAt: new Date().toISOString(),
    disks: disks.map((source: string, i: number) => ({ source, slot: `virtio${i}`, bytes: 2 ** 30 })), vm: { task: {} },
    repair: network ? { status: "pending", network } : { status: "skipped" },
  }
  rows.unshift(m)
  return { data: m }
})
for (const action of ["cancel", "retry"]) {
  on(`POST ${base}/:id/${action}`, ({ params, opts }) => {
    const m = rows.find((row) => row.id === params.id)
    if (!m || m.revision !== (opts.body as Doc).revision) throw new ApiError(409, 409, "Revision changed")
    m.revision++
    m.state = "cancelling"
    m.retry = action === "retry"
    m.reason = ""
    return { data: m }
  })
}
on(`POST ${base}/go-live`, ({ opts }) => ({
  data: (opts.body as Doc).migrations.map((target: Doc) => {
    const m = rows.find((row) => row.id === target.id)
    if (!m || m.state !== "ready" || m.projectId !== target.projectId || m.revision !== target.revision) {
      return { id: target.id, status: 409, error: "Migration changed" }
    }
    m.revision++
    m.state = "going-live"
    m.target = target
    return { id: target.id, status: 202, migration: m }
  }),
}))
