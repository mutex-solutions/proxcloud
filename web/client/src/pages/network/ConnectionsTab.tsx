import { useRef, useState, type MouseEvent } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { DetailItem, DetailList } from "@/components/detail-list"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { ApiError, apiFetch } from "@/lib/api"
import { locationName, useCloudList, useLocations, useUIMenu } from "@/lib/hooks"
import type { CloudResource, NetworkPeering } from "@/lib/types"
import { Field } from "@/pages/platform/apps/AppFields"
import { isCustomerGatewayNetwork, isPrivateNetwork, networkName } from "./networkFields"

const incoming = (row: NetworkPeering) => row.status === "waiting" && row.direction === "incoming"

function statusText(row: NetworkPeering) {
  return {
    waiting: incoming(row) ? "Waiting for you" : "Waiting for the other side",
    connecting: "Connecting",
    connected: "Connected",
    tunnel_down: "No answer between the locations",
    unconfirmed: "Cannot be confirmed",
    removing: "Ending",
  }[row.status]
}

function WhatIsOpen({ sameLocation }: { sameLocation?: boolean }) {
  return (
    <div className="space-y-1 border border-border-strong bg-muted p-3 text-sm">
      <p className="font-semibold">What is open at once</p>
      <p>{sameLocation === false
        ? "Nothing is open until you add a rule to the security group, and for Kubernetes to the group of its workers."
        : "At the same location, servers in the unchanged default security group and Kubernetes node ports (30000 to 32767) in the unchanged worker group are open to the other network as soon as it is connected. Change those groups first if you do not want this."}</p>
      {sameLocation === undefined && (
        <p>At another location, nothing is open until you add a rule to the security group, and for Kubernetes to the group of its workers.</p>
      )}
    </div>
  )
}

function WhatToCheck({ pid }: { pid: string }) {
  return (
    <div className="space-y-1 border-t pt-3 text-sm">
      <p className="font-semibold">What to check</p>
      <ul className="list-disc space-y-1 pl-5 text-muted-foreground">
        <li>Add a rule to the <Link className="underline" to={`/p/${pid}/security-groups`}>security group</Link> for the peer’s range and the ports you need, if not already allowed.</li>
        <li>On a server with a public address, add a route for each peer range: <code className="break-words">{"sudo ip route add <range> via <gateway of this network>"}</code>. The route lasts until the server restarts.</li>
        <li>Use a load balancer’s public address. You cannot reach other networks through this connection.</li>
      </ul>
    </div>
  )
}

type DialogState = { kind: "request" } | { kind: "accept" | "reject" | "end"; row: NetworkPeering }
type PeeringList = { items: NetworkPeering[]; canManage: boolean }

export function ConnectionsTab({ pid, network }: { pid: string; network: CloudResource }) {
  const base = `/project/${pid}/network-peerings`
  const qc = useQueryClient()
  const query = useQuery({
    queryKey: ["network-peerings", pid, network.id],
    queryFn: () => apiFetch<PeeringList>(`${base}?networkId=${encodeURIComponent(network.id)}`),
    refetchInterval: ({ state: { data } }) => {
      if (data?.items.some((row) => row.status === "connecting")) return 5_000
      return data?.items.some((row) => row.status === "removing") ? 30_000 : false
    },
  })
  const canManage = !query.isError && query.data?.canManage === true
  const { data: locations } = useLocations(pid, { all: true })
  const { data: menu } = useUIMenu(pid)
  const at = (id: string) => {
    const place = locations?.find((l) => l.serviceId === id)
    return place ? locationName({ ...place, location: place.location || id }) : id
  }
  const [dialog, setDialog] = useState<DialogState | null>(null)
  const [crossProject, setCrossProject] = useState(false)
  const [peerProjectId, setPeerProjectId] = useState("")
  const [peerNetworkId, setPeerNetworkId] = useState("")
  const [review, setReview] = useState<{ message: string; ready: boolean }>()
  const heading = useRef<HTMLHeadingElement>(null)
  const opener = useRef<HTMLButtonElement>(null)
  const picking = canManage && dialog?.kind === "request" && !crossProject
  const networks = useCloudList(picking ? pid : "", "NETWORK", "", false, "all")
  const choices = (networks.data ?? []).filter((n) => n.id !== network.id && isPrivateNetwork(n) && !isCustomerGatewayNetwork(n) &&
    n.serviceId && n.serviceId !== network.serviceId && menu?.features?.[n.serviceId]?.includes("networkPeering"))
  const net = network.data?.network
  const cidrs = [...new Set<string>([net?.cidr, ...(net?.subnets ?? [])].filter((cidr) => typeof cidr === "string" && cidr.includes("/")))].sort()
  const idPattern = /^[A-Za-z0-9_-]{1,64}$/
  const idProblem = (id: string, own: string, isOwn: string) => !id ? undefined : id === own ? isOwn
    : idPattern.test(id) ? undefined : "An ID has only letters, digits, hyphens and underscores."
  const targetId = peerNetworkId.trim()
  const targetProject = crossProject ? peerProjectId.trim() : pid
  const act = useMutation({
    mutationFn: (action: DialogState) => {
      if (action.kind === "request") {
        return apiFetch<NetworkPeering | undefined>(base, {
          method: "POST", body: { networkId: network.id, peerProjectId: targetProject, peerNetworkId: targetId },
        })
      }
      const row = action.row
      const path = `${base}/${encodeURIComponent(row.id)}`
      if (action.kind === "end") return apiFetch<NetworkPeering | undefined>(path, { method: "DELETE" })
      if (action.kind === "reject") return apiFetch<NetworkPeering | undefined>(`${path}/reject`, { method: "POST" })
      return apiFetch<NetworkPeering>(`${path}/accept`, {
        method: "POST",
        body: {
          localNetworkId: row.local.networkId, localCidrs: row.local.cidrs,
          peerNetworkId: row.peer.networkId, peerCidrs: row.peer.cidrs,
        },
      })
    },
    onSuccess: async (_, action) => {
      await qc.invalidateQueries({ queryKey: ["network-peerings", pid] })
      // A row action can disappear or become a different action when the list refreshes.
      if (action.kind !== "request") opener.current = null
      setDialog(null)
    },
    onError: async (error, action) => {
      if (action.kind !== "accept" || !(error instanceof ApiError) || error.status !== 409) return
      const fresh = await query.refetch()
      const row = !fresh.isError && fresh.data?.items.find((item) => item.id === action.row.id && incoming(item))
      if (row) setDialog({ kind: "accept", row })
      setReview({
        ready: !!row,
        message: fresh.error?.message ?? (row ? "" : "This request is no longer available to accept."),
      })
    },
  })
  function open(event: MouseEvent<HTMLButtonElement>, next: DialogState) {
    opener.current = event.currentTarget
    setCrossProject(false)
    setPeerProjectId("")
    setPeerNetworkId("")
    setReview(undefined)
    act.reset()
    setDialog(next)
  }

  const items = [...(query.data?.items ?? [])].sort((a, b) => Number(incoming(b)) - Number(incoming(a)))
  const row = dialog?.kind !== "request" ? dialog?.row : undefined
  const title = dialog?.kind === "accept" ? "Accept connection" : dialog?.kind === "reject" ? "Reject request"
    : dialog?.kind === "end" ? (row?.status === "waiting" ? "Cancel request" : "End connection") : "Connect a network"
  const confirm = dialog?.kind === "request" ? (crossProject ? "Send request" : "Connect network")
    : dialog?.kind === "accept" ? "Accept" : title
  const canSubmit = canManage && (dialog?.kind === "request"
    ? cidrs.length > 0 && (crossProject
      ? idPattern.test(targetProject) && idPattern.test(targetId) && targetProject !== pid && targetId !== network.id
      : !networks.isError && choices.some((n) => n.id === targetId))
    : dialog?.kind === "accept" ? !!(row?.local.cidrs?.length && row.peer.cidrs?.length) && review?.ready !== false : !!dialog)

  return (
    <section className="grid max-w-3xl min-w-0 gap-4" aria-labelledby="network-connections">
      <Card className="py-4">
        <CardContent className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <h2 id="network-connections" tabIndex={-1} ref={heading} className="font-semibold">Connections</h2>
            {canManage && <Button size="sm" onClick={(event) => open(event, { kind: "request" })}><Plus className="size-4" /> Connect a network</Button>}
          </div>
          <p className="text-sm text-muted-foreground">Give these to the person who wants to connect to this network.</p>
          <DetailList>
            <DetailItem label="Project ID" mono copy={canManage ? pid : undefined}>{pid}</DetailItem>
            <DetailItem label="Network ID" mono copy={canManage ? network.id : undefined}>{network.id}</DetailItem>
          </DetailList>
        </CardContent>
      </Card>
      {query.isLoading && <Skeleton className="h-24" />}
      {query.error && <p role="alert" className="text-sm text-destructive-text">{query.error.message}</p>}
      {query.isSuccess && !items.length && <p role="status" className="text-sm text-muted-foreground">No connections or requests.</p>}
      <ul className="grid gap-3">
        {items.map((item) => (
          <li key={item.id} className="grid min-w-0 gap-3 break-words border bg-card p-4">
            <div className="flex flex-wrap items-start justify-between gap-2">
              <h3 className="min-w-0 font-semibold">{item.peer.name || item.peer.networkId}</h3>
              <span role="status"><Badge variant="secondary" className="max-w-full whitespace-normal normal-case">{statusText(item)}</Badge></span>
            </div>
            <DetailList>
              <DetailItem label="Project">{item.peer.projectName ? `${item.peer.projectName} (${item.peer.projectId})` : item.peer.projectId}</DetailItem>
              {item.peer.organizationName && <DetailItem label="Organization">{item.peer.organizationName}</DetailItem>}
              {item.peer.name && <DetailItem label="Network ID" mono>{item.peer.networkId}</DetailItem>}
              {item.peer.serviceId && <DetailItem label="Location">{item.sameLocation ? "Same location" : at(item.peer.serviceId)}</DetailItem>}
              {item.peer.cidrs?.length ? <DetailItem label="Address ranges" mono>{item.peer.cidrs.join(", ")}</DetailItem> : null}
            </DetailList>
            {item.status === "unconfirmed" && <p className="text-sm text-muted-foreground">Your provider has to check this location.</p>}
            {item.status === "connected" && <WhatToCheck pid={pid} />}
            {canManage && item.status !== "removing" && (
              <div className="flex flex-wrap gap-2">
                {incoming(item) ? <>
                  <Button size="sm" onClick={(event) => open(event, { kind: "accept", row: item })}>Accept</Button>
                  <Button size="sm" variant="outline" onClick={(event) => open(event, { kind: "reject", row: item })}>Reject</Button>
                </> : <Button size="sm" variant="outline" onClick={(event) => open(event, { kind: "end", row: item })}>
                  {item.status === "waiting" ? "Cancel request" : "End connection"}
                </Button>}
              </div>
            )}
          </li>
        ))}
      </ul>
      <Dialog open={!!dialog} onOpenChange={(value) => { if (!value && !act.isPending) setDialog(null) }} hasDraft={!!peerProjectId || !!peerNetworkId}>
        <DialogContent className="max-h-[90dvh] overflow-y-auto" onCloseAutoFocus={(event) => {
          event.preventDefault()
          const button = opener.current
          if (button?.isConnected && !button.disabled) button.focus()
          else heading.current?.focus()
        }}>
          <form className="grid min-w-0 gap-4 break-words" onSubmit={(event) => {
            event.preventDefault()
            if (dialog && canSubmit && !act.isPending) {
              setReview(undefined)
              act.mutate(dialog)
            }
          }}>
            <DialogHeader>
              <DialogTitle>{title}</DialogTitle>
              <DialogDescription>{dialog?.kind === "request" ? "Choose which private network to connect."
                : dialog?.kind === "accept" ? "Review both networks. Their subnets cannot be changed while connected."
                : dialog?.kind === "reject" ? "The request will be removed without connecting either network."
                : row?.status === "waiting" ? "The request will be removed. You can send a new one later."
                : "Both sides lose access. New connections are refused as soon as the rules are gone, normally within seconds. Open connections can continue; the location ends them if your operator installed connection clean-up. There is no guaranteed cutoff time. To reconnect, send a new request once this connection is gone, usually a few minutes later."}
              </DialogDescription>
            </DialogHeader>
            {dialog?.kind === "request" && <>
              <fieldset className="grid gap-2 text-sm" disabled={act.isPending}>
                <legend className="mb-2 font-medium">Where is the other network?</legend>
                <label className="flex items-center gap-2"><input type="radio" name="target-project" checked={!crossProject} onChange={() => { setCrossProject(false); setPeerNetworkId("") }} /> A network in this project</label>
                <label className="flex items-center gap-2"><input type="radio" name="target-project" checked={crossProject} onChange={() => { setCrossProject(true); setPeerNetworkId("") }} /> A network in another project</label>
              </fieldset>
              {crossProject ? <>
                <Field id="peer-project-id" label="Other project ID" problem={idProblem(targetProject, pid, "This is the ID of this project. To connect one of its networks, choose “A network in this project”.")}>
                  {(props) => <Input {...props} maxLength={64} value={peerProjectId} disabled={act.isPending} onChange={(e) => setPeerProjectId(e.target.value)} />}
                </Field>
                <Field id="peer-network-id" label="Other network ID" problem={idProblem(targetId, network.id, "This is the ID of this network. Enter the ID of the other network.")}>
                  {(props) => <Input {...props} maxLength={64} value={peerNetworkId} disabled={act.isPending} onChange={(e) => setPeerNetworkId(e.target.value)} />}
                </Field>
                <p className="text-sm text-muted-foreground">If these IDs are right, the other side sees your request and this network’s address ranges. You see its ranges when it has accepted. If you change the subnets before that, you have to ask again. The request expires after 7 days.</p>
              </> : <div className="grid min-w-0 gap-2">
                <Label htmlFor="peer-network">Other network</Label>
                <select id="peer-network" className="h-9 w-full min-w-0 border bg-background px-2 text-sm" value={peerNetworkId}
                  disabled={act.isPending || !choices.length} onChange={(e) => setPeerNetworkId(e.target.value)}>
                  <option value="">{networks.isLoading ? "Loading networks…" : "Choose a network"}</option>
                  {choices.map((n) => <option key={n.id} value={n.id}>{networkName(n)} ({at(n.serviceId!)})</option>)}
                </select>
                <p className="text-sm text-muted-foreground">Networks in this project at the same location are connected already.</p>
                {networks.error ? <p className="text-sm text-destructive-text" role="alert">{networks.error.message}</p>
                  : networks.isSuccess && !choices.length && <p className="text-sm text-muted-foreground">No networks to connect at another location.</p>}
              </div>}
              <DetailList><DetailItem label="Address ranges the peer can reach" mono>{cidrs.join(", ") || "This network has no address ranges."}</DetailItem></DetailList>
              <WhatIsOpen sameLocation={crossProject ? undefined : false} />
            </>}
            {dialog?.kind === "accept" && <>
              <DetailList>
                <DetailItem label="This network">{dialog.row.local.name || networkName(network)} ({dialog.row.local.networkId})</DetailItem>
                <DetailItem label="Its address ranges" mono>{dialog.row.local.cidrs?.join(", ")}</DetailItem>
                <DetailItem label="Other network">{dialog.row.peer.name || dialog.row.peer.networkId}{dialog.row.peer.name ? ` (${dialog.row.peer.networkId})` : ""}</DetailItem>
                <DetailItem label="Other address ranges" mono>{dialog.row.peer.cidrs?.join(", ")}</DetailItem>
              </DetailList>
              <WhatIsOpen sameLocation={dialog.row.sameLocation} />
            </>}
            {act.error && <p role="alert" className="text-sm text-destructive-text">{act.error.message} {review?.message}</p>}
            <DialogFooter>
              <Button type="button" variant="outline" disabled={act.isPending} onClick={() => setDialog(null)}>Cancel</Button>
              <Button type="submit" variant={dialog?.kind === "end" || dialog?.kind === "reject" ? "destructive" : "default"} disabled={!canSubmit || act.isPending}>
                {act.isPending ? "Working…" : confirm}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </section>
  )
}
