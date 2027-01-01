import { useState } from "react"
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query"
import { ApiError, apiFetch } from "@/lib/api"
import { sameService } from "@/lib/hooks"
import type { CloudResource } from "@/lib/types"
import { useOnChange } from "@/lib/use-on-change"
import type { TodoItem } from "./certificates"

// A public address the project holds and the name that reverse DNS gives for it. Absent from an API from before these routes.
export type PublicAddress = {
  serviceId: string; networkId?: string; ip: string
  resource?: { id: string } | null // the server or load balancer it is on, by the provider's id: a row's externalId
  reverse?: {
    offered?: boolean // false: the operator takes no new name for this address
    name?: string // what was asked for; state says how far it is
    state?: string
    message?: string
    kept?: boolean // the name was there before the portal looked after it
    forwardOk?: boolean // false: the name does not point at the address any more
    current?: string // what DNS still answers from before
    warning?: string // about a name of somebody who had the address before
    todo?: TodoItem[] | null
    checkedAt?: string
  } | null
}

// goes: what the user agrees to. changed: it is about another address than the page showed.
export type DetachQuestion = { goes: string; changed: boolean }

export const publicAddressesKey = (pid: string) => ["public-addresses", pid]

const gone = (e: unknown) => e instanceof ApiError && e.status === 404
const ofResource = (rows: PublicAddress[] | undefined, r?: CloudResource) =>
  (rows ?? []).filter((a) => !!r?.externalId && a.resource?.id === r.externalId && sameService(a, r))
// A previous holder's PTR can still be awaiting removal even without a new name.
const settled = ({ reverse: r }: PublicAddress) => !r?.warning && (!r?.state || r.state === "ACTIVE")

// The addresses of one server or load balancer that have something to show. held: what the resource has now, by its own
// row. Without one nothing is asked, each change of them asks again, and a row of an address that is gone is not shown:
// another resource of the project may have it by now.
export function useReverseNames(pid: string, resource: CloudResource | undefined, held: string[]) {
  const qc = useQueryClient()
  const ips = [...new Set(held)].sort()
  const [editing, setEditing] = useState<string>() // the address whose dialog is open
  useOnChange(() => { if (editing && !ips.includes(editing)) setEditing(undefined) }, [ips.join()])
  const mine = (rows?: PublicAddress[]) => ofResource(rows, resource).filter((a) => ips.includes(a.ip))
  const read = {
    queryKey: [...publicAddressesKey(pid), ...ips],
    queryFn: () => apiFetch<PublicAddress[]>(`/project/${pid}/public-addresses`),
    staleTime: 0, // another resource's page may have read the list before this address was taken
    retry: (count: number, e: unknown) => count < 1 && !gone(e),
  }
  const { data, error } = useQuery({
    ...read,
    enabled: !!pid && !!resource && ips.length > 0,
    placeholderData: keepPreviousData,
    // It stops by itself while the page is hidden.
    refetchInterval: (q) => !gone(q.state.error) && mine(q.state.data).some((a) => !settled(a)) && 15_000,
  })
  // What the resource has at this moment, also an address that its own row does not show yet. A read on its way is older.
  const fresh = async () => {
    await qc.cancelQueries({ queryKey: publicAddressesKey(pid) })
    return ofResource(await qc.fetchQuery(read), resource)
  }
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: publicAddressesKey(pid) })
    void qc.invalidateQueries({ queryKey: ["cloud-resource", pid, resource?.id] })
  }
  return {
    // A name that is being removed is none any more, also on an address that takes no new one. An open dialog stays, with
    // what was typed, when the offer ends meanwhile.
    addresses: gone(error) ? [] : mine(data).filter(({ ip, reverse: r }) => r && (r.offered || r.name || r.warning || r.state === "REMOVING" || ip === editing)),
    editing, setEditing, fresh, refresh,
    // What to ask before the addresses are given back: when one has a name, is not the one on the page, or cannot be read.
    detachQuestion: async (): Promise<DetachQuestion | undefined> => {
      try {
        const now = await fresh()
        const changed = now.some((a) => !ips.includes(a.ip))
        if (changed) refresh()
        if (!changed && !now.some((a) => a.reverse?.name)) return undefined
        return { changed, goes: now.map(({ ip, reverse: r }) =>
          `${ip} goes back to the pool.${r?.name ? ` Its reverse name ${r.name} goes with it.` : ""}`).join(" ") }
      } catch (e) {
        if (gone(e)) return undefined
        return { changed: false, goes: "The address goes back to the pool. Its reverse name could not be checked. If it has one, the name goes with it." }
      }
    },
  }
}
