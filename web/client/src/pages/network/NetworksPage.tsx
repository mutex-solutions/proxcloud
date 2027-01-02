import { useMemo, useState } from "react"
import { Link, useNavigate } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { MoreHorizontal, Network, Plus, RefreshCw, Trash2 } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { LoadMore } from "@/components/load-more"
import { StatusBadge } from "@/components/status-badge"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { WhileMayManage } from "@/components/while-allowed"
import { apiFetch } from "@/lib/api"
import { createOnce } from "@/lib/create-key"
import { timeAgo } from "@/lib/format"
import { useCloudCursorList, useCloudFeatures, useCloudScope, useCloudRight, useProject, useProjectId, useCanCreate } from "@/lib/hooks"
import type { CloudResource } from "@/lib/types"
import { isPeeringConflict, networkName, networkStatus, isPrivateNetwork, ownGatewayGuide } from "./networkFields"

export default function NetworksPage() {
  const pid = useProjectId()
  const canCreate = useCanCreate("NETWORK")
  const canManage = useCloudRight(pid, "manage")
  const scope = useCloudScope(pid)
  const canUseOwnGateway = useCloudFeatures(pid).has("customerGateway")
  const navigate = useNavigate()
  const qc = useQueryClient()
  const {
    rows: data, isLoading, refetch, isFetching, error, hasNextPage, fetchNextPage, isFetchingNextPage,
  } = useCloudCursorList(pid, "NETWORK")
  // Hidden external picker → show only the project's own private networks (drop shared/external infra).
  const netsVisible = useProject(pid).project?.publicNetworksVisible === true
  const rows = useMemo(
    () => (netsVisible ? data : data.filter(isPrivateNetwork)),
    [data, netsVisible],
  )
  const [createOpen, setCreateOpen] = useState(false)
  const [toDelete, setToDelete] = useState<CloudResource | null>(null)
  const hasPeering = useCloudFeatures(pid).has("networkPeering")
  const canLinkToConnections = useCloudFeatures(pid, toDelete?.serviceId).has("networkPeering") && !!toDelete && isPrivateNetwork(toDelete)

  // create form
  const [name, setName] = useState("")
  const [cidr, setCidr] = useState("") // blank = the next free range of the provider's pool
  const [snat, setSnat] = useState(true)
  const [ownGateway, setOwnGateway] = useState(false)
  const customerGateway = canUseOwnGateway && ownGateway

  const invalidate = () => void qc.invalidateQueries({ queryKey: ["cloud", pid, "NETWORK"] })

  const create = useMutation({
    mutationFn: () =>
      createOnce(`/project/${pid}/cloud`, {
        method: "POST",
        cloud: scope,
        // snat is sent only to turn it off: a ticked box takes the provider's default, which is off where the networks
        // are VLANs of the site (the API refuses snat: true there).
        body: { type: "NETWORK", data: { name, ...(customerGateway ? { gatewayMode: "customer" } : snat ? {} : { snat: false }), ...(cidr.trim() ? { cidr: cidr.trim() } : {}) } },
      }),
    onSuccess: () => {
      toast.success(`Network "${name}" created`)
      setCreateOpen(false)
      setName("")
      setCidr("")
      setSnat(true)
      setOwnGateway(false)
      invalidate()
    },
    onError: (e: Error) => { if (!createOpen) toast.error(e.message) }, // an open dialog says it itself
  })

  const openCreate = () => {
    if (!create.isPending) create.reset() // the refusal of the last time
    setCreateOpen(true)
  }

  const del = useMutation({
    mutationFn: (r: CloudResource) =>
      apiFetch(`/project/${pid}/cloud/${r.id}`, { method: "DELETE", cloud: scope }),
    onSuccess: () => {
      toast.success("Network deletion requested")
      setToDelete(null)
      setTimeout(invalidate, 1500)
    },
    onError: (e: Error) => { if (!canLinkToConnections || !isPeeringConflict(e)) toast.error(e.message) },
  })

  const columns = useMemo<ColumnDef<CloudResource, any>[]>(
    () => [
      {
        id: "name",
        accessorFn: (r) => networkName(r),
        header: sortableHeader("Name"),
        cell: ({ row, getValue }) => (
          <Link
            className="inline-block py-1 font-medium hover:underline"
            to={`/p/${pid}/networks/${row.original.id}`}
            onClick={(e) => e.stopPropagation()}
          >
            {getValue()}
          </Link>
        ),
      },
      {
        id: "status",
        accessorFn: (r) => networkStatus(r) ?? "",
        header: sortableHeader("Status"),
        cell: ({ getValue }) => <StatusBadge status={getValue()} />,
      },
      {
        id: "subnets",
        accessorFn: (r) => ((r.data?.network?.subnets as string[] | undefined) ?? []).length,
        header: sortableHeader("Subnets"),
        cell: ({ getValue }) => (
          <span className="text-sm tabular-nums text-muted-foreground">{getValue()}</span>
        ),
      },
      {
        id: "flags",
        accessorFn: (r) => {
          const net = (r.data?.network ?? {}) as Record<string, unknown>
          return [net.shared ? "shared" : "", net["router:external"] ? "external" : ""].filter(Boolean).join(" ")
        },
        header: "Flags",
        enableSorting: false,
        cell: ({ row }) => {
          const net = (row.original.data?.network ?? {}) as Record<string, unknown>
          return (
            <div className="flex gap-1">
              {net.shared ? <Badge variant="secondary">Shared</Badge> : null}
              {net["router:external"] ? <Badge variant="secondary">External</Badge> : null}
              {!net.shared && !net["router:external"] ? (
                <span className="text-sm text-muted-foreground">—</span>
              ) : null}
            </div>
          )
        },
      },
      {
        id: "created",
        accessorFn: (r) => r.info?.createdAt ?? r.createdAt ?? "",
        header: sortableHeader("Created"),
        cell: ({ getValue }) => (
          <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span>
        ),
      },
      {
        id: "actions",
        header: () => null,
        enableSorting: false,
        cell: ({ row }) => {
          const r = row.original
          return (
            <div className="text-right" onClick={(e) => e.stopPropagation()}>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${networkName(r)}`}>
                    <MoreHorizontal className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem onClick={() => navigate(`/p/${pid}/networks/${r.id}`)}>
                    View details
                  </DropdownMenuItem>
                  <DropdownMenuItem variant="destructive" onClick={() => setToDelete(r)}>
                    <Trash2 className="size-4" /> Delete
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )
        },
      },
    ],
    // pid is stable per mount; setters/navigate are stable.
    [pid, navigate],
  )

  return (
    <WhileMayManage pid={pid}>
      <PageHeader
        title="Networks"
        eyebrow="Network"
        description="Private networks in this project."
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => void refetch()} disabled={isFetching} aria-label="Refresh">
              <RefreshCw className={isFetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
            {canManage && <Button size="sm" disabled={!canCreate} onClick={openCreate}>
              <Plus className="size-4" /> Create network
            </Button>}
          </>
        }
      />

      {!isLoading && !error && !rows.length && !hasNextPage ? (
        <EmptyState
          resourceType="NETWORK"
          icon={Network}
          title="No networks yet"
          hint="Create a private network to connect your servers."
          action={canManage &&
            <Button disabled={!canCreate} onClick={openCreate}>
              <Plus className="size-4" /> Create network
            </Button>
          }
        />
      ) : (
        <>
          <DataTable
            columns={columns}
            data={rows}
            isLoading={isLoading}
            error={error as Error | null}
            pagination={false}
            readOnly={!canManage}
            onRowClick={(r) => navigate(`/p/${pid}/networks/${r.id}`)}
          />
          <LoadMore
            hasNextPage={hasNextPage}
            isFetching={isFetchingNextPage}
            onClick={() => void fetchNextPage()}
            count={rows.length}
            noun="network"
          />
        </>
      )}

      <Dialog open={createOpen} onOpenChange={setCreateOpen} hasDraft={!!(name || cidr || !snat || customerGateway)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Create network</DialogTitle>
            <DialogDescription>A private network with one IPv4 subnet, isolated from other projects{hasPeering ? " unless you connect the networks" : ""}.</DialogDescription>
          </DialogHeader>
          <form id="net-create" className="grid gap-4 py-2" onSubmit={(e) => { e.preventDefault(); if (canCreate && name && !create.isPending) create.mutate() }}>
            <div className="grid gap-2">
              <Label htmlFor="net-name">Name</Label>
              <Input id="net-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="my-network" />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="net-cidr">Subnet CIDR (optional)</Label>
              <Input id="net-cidr" className="font-mono" value={cidr} onChange={(e) => setCidr(e.target.value)} placeholder="Next free range" />
              <p className="text-xs text-muted-foreground">Must sit inside the range your operator set for networks.</p>
            </div>
            {canUseOwnGateway && (
              <fieldset className="grid gap-2">
                <legend className="mb-2 text-sm font-medium">Gateway</legend>
                <label className="flex items-center gap-2 text-sm">
                  <input type="radio" name="gateway-mode" checked={!ownGateway} onChange={() => setOwnGateway(false)} />
                  Provided by the platform
                </label>
                <label className="flex items-center gap-2 text-sm">
                  <input type="radio" name="gateway-mode" checked={ownGateway} onChange={() => setOwnGateway(true)} />
                  My own server (OPNsense, pfSense)
                </label>
              </fieldset>
            )}
            {customerGateway ? (
              <p className="text-xs text-muted-foreground">
                Servers have no internet access until your gateway is running and forwarding traffic. Load balancers,
                Kubernetes, runners and file shares cannot use this network. <Link className="underline" to={ownGatewayGuide}>Learn about your own gateway</Link>.
              </p>
            ) : (
              <>
                <div className="flex items-center gap-2">
                  <Checkbox id="net-snat" checked={snat} onCheckedChange={(v) => setSnat(v === true)} />
                  <Label htmlFor="net-snat">Outbound internet access (SNAT)</Label>
                </div>
                <p className="text-xs text-muted-foreground">
                  Where your operator's own router serves the networks (VLANs), there is no SNAT and no DHCP: the router
                  decides on outbound access, and the network's details show it as off.
                </p>
              </>
            )}
          </form>
          {create.isPending && (
            <p className="text-sm text-muted-foreground" role="status" data-testid="network-create-progress">
              Creating the network and applying it on every node of the site. This usually takes up to 20 seconds, and
              the network is usable as soon as it is done. Keep this dialog open.
            </p>
          )}
          {create.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{create.error.message}</p>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)}>
              Cancel
            </Button>
            <Button type="submit" form="net-create" disabled={!canCreate || !name || create.isPending}>
              {create.isPending ? "Applying…" : "Create network"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!toDelete} onOpenChange={(o) => { if (!o) { del.reset(); setToDelete(null) } }}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete network</DialogTitle>
            <DialogDescription>
              Delete network "{toDelete ? networkName(toDelete) : ""}"? Its subnets are deleted with it. This
              cannot be undone.
            </DialogDescription>
          </DialogHeader>
          {canLinkToConnections && isPeeringConflict(del.error) && (
            <p role="alert" className="text-sm text-destructive-text">
              {del.error.message}. <Link className="underline" to={`/p/${pid}/networks/${toDelete.id}?tab=connections`}>Open Connections</Link>
            </p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => { del.reset(); setToDelete(null) }}>
              Cancel
            </Button>
            <Button variant="destructive" onClick={() => toDelete && del.mutate(toDelete)} disabled={del.isPending}>
              {del.isPending ? "Deleting…" : "Delete network"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </WhileMayManage>
  )
}
