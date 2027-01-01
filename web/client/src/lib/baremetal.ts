import { useQuery } from "@tanstack/react-query"
import { ApiError, apiFetch } from "@/lib/api"

export type BareMetalClass = { id: string; name: string; vcpus: number; ramMb: number; diskGb: number; gpuModel?: string; gpuCount?: number; available: boolean; currency?: string; monthlyPrice?: number }
export type BareMetalOffers = {
  classes: BareMetalClass[]
  // gpu: approved for a class with GPUs, which takes no other image.
  images: { id: string; name: string; gpu?: boolean }[]
  networks: { id: string; name: string; cidr?: string }[]
  limit: number
  used: number
}
export type PowerAction = "on" | "off" | "reboot"
export type BareMetalServer = {
  id: string
  name: string
  state: "installing" | "delivered" | "suspended" | "failed" | "returning" | "returned"
  step?: string
  power?: "on" | "off" // absent: not known
  operation?: PowerAction // the power request under way
  fault?: string
  class: string
  image: string
  networkId: string
  keyName?: string
  ip?: string
  gateway?: string
  cidr?: string
  createdAt: string
  deliveredAt?: string
  returnedAt?: string
}
export type BareMetalOrder = { name: string; class: string; image: string; networkId: string; keyName?: string; sshPublicKey?: string }

// The image of an order that is installed from the customer's own ISO.
export const IMAGE_ISO = "iso"
export type BareMetalISO = {
  finishUrl: string
  ip: string
  gateway: string
  cidr: string
  dns: string[] | null
  mtu: number
  serviceId: string
  deadline?: string
}
export const bareMetalPath = (pid: string, id?: string) =>
  `/project/${encodeURIComponent(pid)}/baremetal${id ? `/${encodeURIComponent(id)}` : ""}`
export const bareMetalKey = (pid: string) => ["baremetal", pid]

// A refusal is an answer (not approved, not offered here), not a failure to try again.
export const retry = (count: number, e: Error) => count < 1 && !(e instanceof ApiError && e.status < 500)
const pollEvery = (servers: BareMetalServer[]) =>
  servers.some((s) => s.operation || s.state === "installing" || s.state === "suspended" || s.state === "returning") ? 5_000 : 30_000

export function useBareMetalServers(pid: string, watch = false) {
  return useQuery({
    queryKey: [...bareMetalKey(pid), "servers"],
    queryFn: () => apiFetch<BareMetalServer[]>(bareMetalPath(pid)),
    enabled: !!pid,
    retry,
    refetchInterval: (q) => watch && q.state.data?.length ? pollEvery(q.state.data) : false,
  })
}

export function useBareMetalServer(pid: string, id: string) {
  return useQuery({
    queryKey: [...bareMetalKey(pid), "server", id],
    queryFn: () => apiFetch<BareMetalServer>(bareMetalPath(pid, id)),
    enabled: !!pid && !!id,
    retry,
    refetchInterval: (q) => q.state.data && q.state.data.state !== "returned" ? pollEvery([q.state.data]) : false,
  })
}

export function useBareMetalOffers(pid: string, enabled = true) {
  return useQuery({
    queryKey: [...bareMetalKey(pid), "offers"],
    queryFn: () => apiFetch<BareMetalOffers>(`${bareMetalPath(pid)}/offers`),
    enabled: !!pid && enabled,
    retry,
  })
}

// Under the server's key, so that whatever refreshes the server reads its ISO values again.
export function useBareMetalISO(pid: string, s: BareMetalServer) {
  return useQuery({
    queryKey: [...bareMetalKey(pid), "server", s.id, "iso", s.step],
    queryFn: () => apiFetch<BareMetalISO>(`${bareMetalPath(pid, s.id)}/iso`),
    retry,
  })
}

// The page is there while something can be ordered. A project that still rents a server keeps it when the operator stops
// the orders: it is where the server is returned, and until then it is charged.
export function useBareMetalAccess(pid: string) {
  const servers = useBareMetalServers(pid)
  const rents = !!servers.data?.length
  const ask = servers.isSuccess && !rents
  const offers = useBareMetalOffers(pid, ask)
  return { allowed: rents || (ask && !!offers.data), pending: servers.isPending || (ask && offers.isPending) }
}

const STEPS = {
  installing: [["checking", "Checking the server"], ["writing_image", "Writing the image"], ["connecting", "Connecting it to your network"], ["starting", "Starting it"]],
  iso: [["waiting_for_iso", "Waiting for your ISO"], ["checking", "Checking the server"], ["connecting", "Connecting it to your network"], ["inserting_iso", "Inserting your ISO"], ["running_installer", "Running your installer"], ["starting", "Starting it"]],
  returning: [["disconnecting", "Disconnecting it from your network"], ["erasing", "Erasing every disk"]],
} as const

// The steps of the work under way, with the one it is at. None for a server at rest.
export function bareMetalSteps(s: BareMetalServer) {
  const steps = s.state === "installing" ? STEPS[s.image === IMAGE_ISO ? "iso" : "installing"] : s.state === "returning" ? STEPS.returning : []
  return steps.map(([id, label]) => ({ label, current: id === s.step }))
}

// What the API takes now: one request at a time, and no start for a server that is suspended.
export function powerActions(s: BareMetalServer): Record<PowerAction, boolean> {
  const delivered = s.state === "delivered" && !s.operation
  return {
    on: delivered && s.power !== "on",
    off: (delivered || (s.state === "suspended" && !s.operation)) && s.power !== "off",
    reboot: delivered && s.power !== "off",
  }
}

// The cards of a class, "" for one without.
export const gpuText = (c?: BareMetalClass) => (c?.gpuCount ? `${c.gpuCount} × ${c.gpuModel ?? "GPU"}` : "")

const OPERATION = { on: "Switching on…", off: "Switching off…", reboot: "Rebooting…" }
export const powerText = (s: BareMetalServer) =>
  s.operation ? OPERATION[s.operation] : s.power === "on" ? "On" : s.power === "off" ? "Off" : "Not known"
