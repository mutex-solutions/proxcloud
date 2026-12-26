// GET /admin/service/{id}/gpu-info (cloudadmin.go gpuInfo), as far as the numbers go: the cards of a region by model. gpus are the
// cards for servers, kubernetes those set apart for the nodes of clusters, by Proxmox node and mapping. No card is both. problems say
// why the numbers may be wrong: when the clusters cannot be read, a card held for one of their nodes counts as free.
export type GpuRegionCapacity = {
  region: string
  gpus: Array<{ name: string; total: number; inUse: number }>
  kubernetes?: Array<{ model: string; total: number; free: number }>
  problems?: string[]
}

export type GpuCount = { total: number; free: number }
export type GpuModelCount = GpuCount & { model: string; servers: GpuCount; nodes: GpuCount }

export function normalizeGPUModel(value: string): string {
  const trimmed = value.trim()
  return trimmed === "*" ? "*" : trimmed.toLowerCase().replaceAll("_", "-")
}

// gpuByModel counts the cards of each model over regions: all of them, and each kind. A card that nobody can get is not free, whoever
// has it, so the free ones are counted and not the holders.
export function gpuByModel(regions: GpuRegionCapacity[]): GpuModelCount[] {
  const out = new Map<string, GpuModelCount>()
  const add = (name: string, kind: "servers" | "nodes", total: number, free: number) => {
    const model = normalizeGPUModel(name)
    if (!model) return
    const m = out.get(model) ?? { model, total: 0, free: 0, servers: { total: 0, free: 0 }, nodes: { total: 0, free: 0 } }
    for (const c of [m, m[kind]]) {
      c.total += total
      c.free += free
    }
    out.set(model, m)
  }
  for (const r of regions) {
    for (const g of r.gpus) add(g.name, "servers", g.total, Math.max(0, g.total - g.inUse))
    for (const p of r.kubernetes ?? []) add(p.model, "nodes", p.total, p.free)
  }
  return [...out.values()]
}

// gpuKinds is the line below a model that has cards for nodes: "6 of 24 for servers, 1 of 4 for Kubernetes nodes". "" for any other.
export function gpuKinds(m: GpuModelCount, count: (c: GpuCount) => number): string {
  if (!m.nodes.total) return ""
  return ([[m.servers, "servers"], [m.nodes, "Kubernetes nodes"]] as const)
    .filter(([c]) => c.total > 0).map(([c, what]) => `${count(c)} of ${c.total} for ${what}`).join(", ")
}
