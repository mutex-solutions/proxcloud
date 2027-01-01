// GET /admin/cloud-resource (handler.go cloudResourcesAll) — single(list), NO paging:
// [{id, data, createdAt, externalId, info, region, type, serviceId, project:{id,name}}].
// The live object sits under data.<typeKey> (data.server / data.network / …).
import { useCallback, useEffect } from "react"
import { useQuery } from "@tanstack/react-query"
import { apiFetchEnvelope } from "@/lib/api"
import { fmtBytes } from "@/lib/format"

export type CloudResourceRow = Record<string, any>

// The display name lives on the type-keyed object inside `data` (data.server.name, …);
// buckets are flat (data.bucketName), and so are functions and the container registry (data.name, data.status).
export function resourceName(cr: CloudResourceRow): string {
  const d = (cr.data ?? {}) as Record<string, any>
  if (typeof d.bucketName === "string" && d.bucketName) return d.bucketName
  for (const v of Object.values(d)) {
    if (v && typeof v === "object" && typeof (v as any).name === "string" && (v as any).name) {
      return (v as any).name as string
    }
  }
  if (typeof d.name === "string" && d.name) return d.name
  return (cr.externalId as string) || (cr.id as string) || "—"
}

export function resourceStatus(cr: CloudResourceRow): string | undefined {
  const d = (cr.data ?? {}) as Record<string, any>
  for (const v of Object.values(d)) {
    if (v && typeof v === "object" && typeof (v as any).status === "string" && (v as any).status) {
      return (v as any).status as string
    }
  }
  return typeof d.status === "string" && d.status ? d.status : undefined
}

// What the resource's row says about its state, as the customer's page shows it: a database whose disk is full, for example.
// disk_full comes with its own status_message, so what the last reading of the disk said is left out then.
export function resourceMessage(cr: CloudResourceRow): string | undefined {
  for (const v of Object.values((cr.data ?? {}) as Record<string, any>)) {
    if (!v || typeof v !== "object") continue
    const said = [v.status_message, v.disk_full ? "" : v.disk?.message].filter((m) => typeof m === "string" && m)
    if (said.length > 0) return said.join(" ")
  }
  return undefined
}

// How full the disk of each instance of a database is, as its owner's page shows it; undefined for what has no such reading,
// and for a database that has stopped with a full disk, whose message says it.
export function resourceDiskUse(cr: CloudResourceRow): string | undefined {
  const d = cr.data?.database
  if (!d?.disk || d.disk_full) return undefined
  const each = (d.disk.instances ?? []) as { name: string; used_percent: number }[]
  const replicas = Number(d.replicas ?? 1)
  if (each.length === 0) return d.disk.state === "full" ? "Full" : "Not known"
  const list = replicas === 1 && each.length === 1 ? `${each[0].used_percent} %` : each.map((i) => `${i.name} ${i.used_percent} %`).join(", ")
  return each.length < replicas ? `${list}, the others are not known` : list
}

// What a project has stored in the container registry, by the last count.
export function resourceStored(cr: CloudResourceRow): string | undefined {
  return cr.type === "REGISTRY" && typeof cr.data?.usedBytes === "number" ? fmtBytes(cr.data.usedBytes) : undefined
}

export function resourceCreatedAt(cr: CloudResourceRow): string | undefined {
  return (cr.info?.createdAt as string) ?? (cr.createdAt as string)
}

// The Kubernetes cluster a server is a machine of: data.server.k8sCluster is its external id, and the row of that cluster in
// the server's project gives the rest. The clusters are read only when a row names one: anew for each set of clusters the rows
// name, and again whenever the rows were read (readAt, their dataUpdatedAt). So a cluster without a row is gone, and what is
// left of it is a server like any other. Until there is an answer the name is the id, and there is no page to link.
export type ResourceCluster = { name: string; id?: string; serviceId?: string }
const clusterIdOf = (r: CloudResourceRow) => r.data?.server?.k8sCluster as string | undefined
export const projectOf = (r: CloudResourceRow) => r.project?.id ?? r.projectId
export function useResourceCluster(rows: CloudResourceRow[], readAt: number): (r: CloudResourceRow) => ResourceCluster | undefined {
  const ids = [...new Set(rows.map(clusterIdOf).filter(Boolean))].sort().join()
  const path = "/admin/cloud-resource?type=KUBERNETES_CLUSTER"
  const { data, refetch } = useQuery({
    queryKey: ["admin-list", path, ids],
    queryFn: () => apiFetchEnvelope<CloudResourceRow[]>(path),
    enabled: !!ids,
    gcTime: 0, // an older answer for the same clusters says nothing about now
  })
  useEffect(() => {
    if (ids) void refetch()
  }, [ids, readAt, refetch])
  const clusters = data?.data
  return useCallback((r) => {
    const id = clusterIdOf(r)
    if (!id) return undefined
    if (!clusters) return { name: id }
    const c = clusters.find((x) => x.externalId === id && projectOf(x) === projectOf(r))
    return c && { name: resourceName(c), id: c.id, serviceId: c.serviceId }
  }, [clusters])
}
